package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/controlplane"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/limiter"
	"github.com/cedar2025/xboard-node/internal/model"
	"golang.org/x/time/rate"
)

type fakeKernel struct {
	running bool

	startErr  error
	reloadErr error
	updateErr error
	addErr    error

	startCalls  int
	reloadCalls int
	updateCalls int
	addCalls    int
	removeCalls int

	onReload      func()
	onUpdateUsers func([]model.UserSpec)
	onAddUsers    func([]model.UserSpec)
	onRemoveUsers func([]model.UserSpec)

	speedLimitFunc  func(string) *rate.Limiter
	deviceLimitFunc func(string) (int, bool)
}

func (f *fakeKernel) Name() string        { return "fake" }
func (f *fakeKernel) Protocols() []string { return []string{"vless", "shadowsocks"} }
func (f *fakeKernel) Capabilities() kernel.Capabilities { return kernel.Capabilities{} }
func (f *fakeKernel) Start(nodeConfig *model.NodeSpec, users []model.UserSpec) error {
	_, _ = nodeConfig, users
	f.startCalls++
	if f.startErr != nil {
		return f.startErr
	}
	f.running = true
	return nil
}
func (f *fakeKernel) Stop() { f.running = false }
func (f *fakeKernel) IsRunning() bool { return f.running }
func (f *fakeKernel) Reload(nodeConfig *model.NodeSpec, users []model.UserSpec) error {
	_, _ = nodeConfig, users
	f.reloadCalls++
	if f.onReload != nil {
		f.onReload()
	}
	return f.reloadErr
}
func (f *fakeKernel) AddUsers(users []model.UserSpec) (int, error) {
	f.addCalls++
	if f.onAddUsers != nil {
		f.onAddUsers(users)
	}
	if f.addErr != nil {
		return 0, f.addErr
	}
	return len(users), nil
}
func (f *fakeKernel) RemoveUsers(users []model.UserSpec) (int, error) {
	f.removeCalls++
	if f.onRemoveUsers != nil {
		f.onRemoveUsers(users)
	}
	return len(users), nil
}
func (f *fakeKernel) UpdateUsers(users []model.UserSpec) (int, int, error) {
	f.updateCalls++
	if f.onUpdateUsers != nil {
		f.onUpdateUsers(users)
	}
	if f.updateErr != nil {
		return 0, 0, f.updateErr
	}
	return len(users), 0, nil
}
func (f *fakeKernel) GetUserTraffic(ctx context.Context) (map[int][2]int64, map[int]map[string]bool, int, error) {
	_ = ctx
	return nil, nil, 0, nil
}
func (f *fakeKernel) CloseConnection(ctx context.Context, connID string) error {
	_, _ = ctx, connID
	return nil
}
func (f *fakeKernel) CloseUserConnections(ctx context.Context, uuid string) error {
	_, _ = ctx, uuid
	return nil
}
func (f *fakeKernel) SetSpeedLimitFunc(fn func(uuid string) *rate.Limiter) { f.speedLimitFunc = fn }
func (f *fakeKernel) SetDeviceLimitFunc(fn func(uuid string) (int, bool)) { f.deviceLimitFunc = fn }
func (f *fakeKernel) UpdateGlobalDevices(users map[int][]string) { _ = users }
func (f *fakeKernel) ClearGlobalDevices() {}

func newTestService(k *fakeKernel) *Service {
	sharedLimiter := limiter.New()
	s := &Service{
		kernel:          k,
		limiter:         sharedLimiter,
		speedTracker:    limiter.NewSpeedTracker(sharedLimiter),
		pullResults:     make(chan pullResult, 1),
		resyncTriggerCh: make(chan struct{}, 1),
	}
	k.SetSpeedLimitFunc(s.speedTracker.GetLimiter)
	k.SetDeviceLimitFunc(s.limiter.GetDeviceLimitByUUID)
	return s
}

func TestApplyUserUpdatePreparesLimiterBeforeKernelUpdate(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.lastConfig = &model.NodeSpec{Protocol: "vless"}
	oldUsers := []model.UserSpec{{ID: 1, UUID: "uuid-old", SpeedLimit: 4}}
	s.updateUserState(oldUsers)

	newUsers := []model.UserSpec{{ID: 2, UUID: "uuid-new", SpeedLimit: 8}}
	k.onUpdateUsers = func(users []model.UserSpec) {
		if len(users) != 1 || users[0].UUID != "uuid-new" {
			t.Fatalf("unexpected users passed to UpdateUsers: %#v", users)
		}
		if got := k.speedLimitFunc("uuid-new"); got == nil {
			t.Fatal("expected new user's limiter to be visible before kernel UpdateUsers")
		}
	}

	s.applyUserUpdate(context.Background(), newUsers, computeUserHash(newUsers))

	if got := k.updateCalls; got != 1 {
		t.Fatalf("UpdateUsers call count = %d, want 1", got)
	}
	if len(s.lastUsers) != 1 || s.lastUsers[0].UUID != "uuid-new" {
		t.Fatalf("lastUsers = %#v, want new users", s.lastUsers)
	}
	if len(s.appliedState.Users) != 1 || s.appliedState.Users[0].UUID != "uuid-new" {
		t.Fatalf("appliedState.Users = %#v, want new users", s.appliedState.Users)
	}
	if s.speedTracker.GetLimiter("uuid-new") == nil {
		t.Fatal("expected limiter for new user after successful update")
	}
}

func TestApplyUserUpdateRestoresStateWhenKernelAndRestartFail(t *testing.T) {
	k := &fakeKernel{
		running:   true,
		updateErr: errors.New("update failed"),
		startErr:  errors.New("restart failed"),
	}
	s := newTestService(k)
	s.lastConfig = &model.NodeSpec{Protocol: "vless"}
	oldUsers := []model.UserSpec{{ID: 1, UUID: "uuid-old", SpeedLimit: 4}}
	s.updateUserState(oldUsers)
	oldHash := s.lastUserHash

	newUsers := []model.UserSpec{{ID: 2, UUID: "uuid-new", SpeedLimit: 8}}
	s.applyUserUpdate(context.Background(), newUsers, computeUserHash(newUsers))

	if got := k.startCalls; got != 1 {
		t.Fatalf("Start call count = %d, want 1", got)
	}
	if len(s.lastUsers) != 1 || s.lastUsers[0].UUID != "uuid-old" {
		t.Fatalf("lastUsers = %#v, want restored old users", s.lastUsers)
	}
	if s.lastUserHash != oldHash {
		t.Fatalf("lastUserHash = %q, want %q", s.lastUserHash, oldHash)
	}
	if s.speedTracker.GetLimiter("uuid-old") == nil {
		t.Fatal("expected old limiter to be restored after rollback")
	}
	if s.speedTracker.GetLimiter("uuid-new") != nil {
		t.Fatal("expected new limiter to be removed after rollback")
	}
}

func TestApplyUserDeltaAddPreparesLimiterBeforeKernelUpdate(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.lastConfig = &model.NodeSpec{Protocol: "vless"}
	oldUsers := []model.UserSpec{{ID: 1, UUID: "uuid-old", SpeedLimit: 4}}
	s.updateUserState(oldUsers)

	delta := []model.UserSpec{{ID: 2, UUID: "uuid-new", SpeedLimit: 8}}
	k.onAddUsers = func(users []model.UserSpec) {
		if len(users) != 1 || users[0].UUID != "uuid-new" {
			t.Fatalf("unexpected users passed to AddUsers: %#v", users)
		}
		if got := k.speedLimitFunc("uuid-new"); got == nil {
			t.Fatal("expected delta user's limiter to be visible before kernel AddUsers")
		}
	}

	s.applyUserDelta(context.Background(), "add", delta)

	if got := k.addCalls; got != 1 {
		t.Fatalf("AddUsers call count = %d, want 1", got)
	}
	if s.speedTracker.GetLimiter("uuid-new") == nil {
		t.Fatal("expected limiter for delta-added user after successful update")
	}
}

func TestApplyUserDeltaAddRotatesUUIDOnSingleUserWithoutStoppingKernel(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.lastConfig = &model.NodeSpec{Protocol: "vless"}
	s.updateUserState([]model.UserSpec{{ID: 1, UUID: "uuid-old", SpeedLimit: 4}})

	delta := []model.UserSpec{{ID: 1, UUID: "uuid-reset", SpeedLimit: 4}}
	s.applyUserDelta(context.Background(), "add", delta)

	if k.removeCalls != 0 {
		t.Fatalf("RemoveUsers should not be called separately during delta add UUID rotation (would stop single-user kernel), got %d calls", k.removeCalls)
	}
	if k.addCalls != 1 {
		t.Fatalf("AddUsers call count = %d, want 1", k.addCalls)
	}
	if !k.IsRunning() {
		t.Fatal("kernel must remain running after single-user UUID rotation")
	}
	if len(s.lastUsers) != 1 || s.lastUsers[0].UUID != "uuid-reset" {
		t.Fatalf("lastUsers = %#v, want uuid-reset", s.lastUsers)
	}
	if len(s.appliedState.Users) != 1 || s.appliedState.Users[0].UUID != "uuid-reset" {
		t.Fatalf("appliedState.Users = %#v, want uuid-reset", s.appliedState.Users)
	}
}

func TestApplyRemoteOverridesKeepsKernelLogLevelWarning(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.cfg = &config.Config{Kernel: config.KernelConfig{Type: "xray", LogLevel: "info"}}
	s.localKernelLogLevel = "info"

	changed, err := s.applyRemoteOverrides(context.Background(), &model.NodeSpec{
		Protocol:       "vless",
		KernelLogLevel: "debug",
	})
	if err != nil {
		t.Fatalf("applyRemoteOverrides error: %v", err)
	}
	if changed {
		t.Fatal("expected changed=false")
	}
	if s.cfg.Kernel.LogLevel != "warning" {
		t.Fatalf("Kernel.LogLevel = %q, want warning", s.cfg.Kernel.LogLevel)
	}
}

type fakeSource struct {
	bootstrap       controlplane.Bootstrap
	resetCount      int
	supportsPolling bool
	pollFn          func(context.Context) (controlplane.Snapshot, error)
}

func (f *fakeSource) ResetETags() { f.resetCount++ }

func (f *fakeSource) Initial(context.Context, func() map[string]interface{}, chan<- controlplane.Event, chan<- controlplane.StatusChange) (controlplane.Bootstrap, error) {
	return f.bootstrap, nil
}
func (f *fakeSource) Poll(ctx context.Context) (controlplane.Snapshot, error) {
	if f.pollFn != nil {
		return f.pollFn(ctx)
	}
	return controlplane.Snapshot{}, nil
}
func (f *fakeSource) Discover(context.Context, func() map[string]interface{}, chan<- controlplane.Event, chan<- controlplane.StatusChange) (controlplane.PushClient, error) {
	return nil, nil
}
func (f *fakeSource) Metrics() controlplane.APIMetrics { return controlplane.APIMetrics{} }
func (f *fakeSource) SupportsPolling() bool            { return f.supportsPolling }
func (f *fakeSource) SupportsDiscovery() bool          { return false }

func TestInitialSetupAppliesRemoteOverridesWhenZeroUsers(t *testing.T) {
	k := &fakeKernel{}
	s := newTestService(k)
	s.cfg = &config.Config{
		Kernel: config.KernelConfig{Type: "xray", LogLevel: "warn"},
	}
	s.localKernelLogLevel = "warn"
	s.source = &fakeSource{
		bootstrap: controlplane.Bootstrap{
			Config: &model.NodeSpec{
				Protocol:       "vless",
				ServerPort:     443,
				TLS:            2,
				TLSSettings:    map[string]any{"private_key": "test-key", "server_name": "zero-users.example.com"},
				KernelLogLevel: "info",
			},
			Users: nil,
		},
	}

	if err := s.initialSetup(context.Background()); err != nil {
		t.Fatalf("initialSetup() error = %v", err)
	}
	if k.startCalls != 0 {
		t.Fatalf("expected kernel not to start with 0 users, got startCalls=%d", k.startCalls)
	}
	if s.cfg.Kernel.LogLevel != "warning" {
		t.Fatalf("Kernel.LogLevel = %q, want warning", s.cfg.Kernel.LogLevel)
	}

	// When the first user arrives later, kernel starts cleanly.
	s.applyUserDelta(context.Background(), "add", []model.UserSpec{{ID: 1, UUID: "uuid-1"}})
	if k.startCalls != 1 {
		t.Fatalf("expected kernel to start after first user added, got startCalls=%d", k.startCalls)
	}
}

func TestHandleWSEventSyncConfigRollsBackAndResetsETagsOnReloadFailure(t *testing.T) {
	k := &fakeKernel{
		running:   true,
		reloadErr: errors.New("reload failed"),
		startErr:  errors.New("start failed"),
	}
	s := newTestService(k)
	s.cfg = &config.Config{
		Kernel: config.KernelConfig{Type: "xray", LogLevel: "warn"},
	}
	s.localKernelLogLevel = "warn"
	src := &fakeSource{}
	s.source = src

	initialCfg := &model.NodeSpec{
		Protocol:       "vless",
		ServerPort:     443,
		TLS:            2,
		KernelLogLevel: "warn",
		TLSSettings:    map[string]any{"private_key": "test-key", "server_name": "ok.example.com"},
	}
	s.lastConfig = initialCfg
	s.lastConfigHash = computeConfigHash(initialCfg)
	s.updateUserState([]model.UserSpec{{ID: 1, UUID: "uuid-1"}})

	nextCfg := &model.NodeSpec{
		Protocol:       "vless",
		ServerPort:     8443,
		TLS:            2,
		KernelLogLevel: "debug",
		TLSSettings:    map[string]any{"private_key": "test-key", "server_name": "ok.example.com"},
	}
	s.handleWSEvent(context.Background(), controlplane.Event{
		Type:   controlplane.EventSyncConfig,
		Config: nextCfg,
	})

	if k.reloadCalls != 1 {
		t.Fatalf("expected 1 kernel reload call, got %d", k.reloadCalls)
	}
	if s.lastConfig != initialCfg {
		t.Fatal("expected lastConfig to roll back to initialCfg after failed reload")
	}
	if s.lastConfigHash != computeConfigHash(initialCfg) {
		t.Fatal("expected lastConfigHash unchanged so next poll can retry")
	}
	if s.cfg.Kernel.LogLevel != "warning" {
		t.Fatalf("expected Kernel.LogLevel fixed at warning, got %q", s.cfg.Kernel.LogLevel)
	}
	if src.resetCount == 0 {
		t.Fatal("expected ResetETags to be called on failed WS reload")
	}
}

func TestApplyPullResultResetsETagsOnReloadFailure(t *testing.T) {
	k := &fakeKernel{
		running:   true,
		reloadErr: errors.New("reload failed"),
		startErr:  errors.New("start failed"),
	}
	s := newTestService(k)
	s.cfg = &config.Config{
		Kernel: config.KernelConfig{Type: "xray", LogLevel: "warn"},
	}
	src := &fakeSource{}
	s.source = src

	initialCfg := &model.NodeSpec{
		Protocol:    "vless",
		ServerPort:  443,
		TLS:         2,
		TLSSettings: map[string]any{"private_key": "test-key", "server_name": "ok.example.com"},
	}
	s.lastConfig = initialCfg
	s.lastConfigHash = computeConfigHash(initialCfg)
	s.updateUserState([]model.UserSpec{{ID: 1, UUID: "uuid-1"}})

	nextCfg := &model.NodeSpec{
		Protocol:    "vless",
		ServerPort:  8443,
		TLS:         2,
		TLSSettings: map[string]any{"private_key": "test-key", "server_name": "ok.example.com"},
	}
	s.applyPullResult(context.Background(), pullResult{
		config:     nextCfg,
		configHash: computeConfigHash(nextCfg),
	})

	if s.lastConfig != initialCfg {
		t.Fatal("expected lastConfig rolled back after failed reload")
	}
	if s.lastConfigHash != computeConfigHash(initialCfg) {
		t.Fatal("expected lastConfigHash rolled back after failed reload")
	}
	if src.resetCount == 0 {
		t.Fatal("expected ResetETags called after failed poll reload so next poll retries instead of 304")
	}
}

func TestApplyPullResultAppliesUsersWhenConfigReloadFails(t *testing.T) {
	k := &fakeKernel{
		running:   true,
		reloadErr: errors.New("port in use"),
		startErr:  errors.New("port in use"),
	}
	s := newTestService(k)
	s.cfg = &config.Config{
		Kernel: config.KernelConfig{Type: "xray", LogLevel: "warn"},
	}
	src := &fakeSource{}
	s.source = src
	mb := controlplane.NewNodeMailbox()
	mb.SeedBaseline([]model.UserSpec{{ID: 1, UUID: "uuid-old"}}, nil)
	mb.MarkReady()
	s.machineMailbox = mb

	initialCfg := &model.NodeSpec{
		Protocol:    "vless",
		ServerPort:  443,
		TLS:         2,
		TLSSettings: map[string]any{"private_key": "test-key", "server_name": "ok.example.com"},
	}
	s.lastConfig = initialCfg
	s.lastConfigHash = computeConfigHash(initialCfg)
	s.updateUserState([]model.UserSpec{{ID: 1, UUID: "uuid-old"}})

	var appliedUsers []model.UserSpec
	k.onUpdateUsers = func(users []model.UserSpec) {
		appliedUsers = append([]model.UserSpec(nil), users...)
	}

	nextCfg := &model.NodeSpec{
		Protocol:    "vless",
		ServerPort:  8443,
		TLS:         2,
		TLSSettings: map[string]any{"private_key": "test-key", "server_name": "ok.example.com"},
	}
	rotatedUsers := []model.UserSpec{{ID: 1, UUID: "uuid-rotated"}}
	s.applyPullResult(context.Background(), pullResult{
		config:     nextCfg,
		configHash: computeConfigHash(nextCfg),
		users:      rotatedUsers,
		userHash:   computeUserHash(rotatedUsers),
	})

	if s.lastConfig != initialCfg {
		t.Fatal("expected lastConfig rolled back after failed reload")
	}
	if k.updateCalls != 1 {
		t.Fatalf("expected UpdateUsers to be called on running kernel when config reload fails, got %d", k.updateCalls)
	}
	if len(appliedUsers) != 1 || appliedUsers[0].UUID != "uuid-rotated" {
		t.Fatalf("appliedUsers = %+v, want uuid-rotated", appliedUsers)
	}
	if len(s.lastUsers) != 1 || s.lastUsers[0].UUID != "uuid-rotated" {
		t.Fatalf("lastUsers = %+v, want uuid-rotated", s.lastUsers)
	}

	// Verify mailbox baseline was synced so subsequent WS delta does not resurrect uuid-old.
	mb.Apply(controlplane.Event{
		Type:        controlplane.EventSyncUserDelta,
		DeltaAction: "add",
		DeltaUsers:  []model.UserSpec{{ID: 2, UUID: "uuid-2"}},
	})
	drained := mb.DrainIfReady()
	byID := make(map[int]string, len(drained.Users))
	for _, u := range drained.Users {
		byID[u.ID] = u.UUID
	}
	if byID[1] != "uuid-rotated" {
		t.Fatalf("mailbox user 1 UUID = %q, want uuid-rotated", byID[1])
	}
}

func TestApplyPullResultSyncsMachineMailboxBaseline(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.cfg = &config.Config{Kernel: config.KernelConfig{Type: "xray", LogLevel: "warn"}}
	s.lastConfig = &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 8388, Cipher: "aes-128-gcm"}
	s.updateUserState([]model.UserSpec{{ID: 1, UUID: "old-uuid"}})

	mb := controlplane.NewNodeMailbox()
	mb.SeedBaseline([]model.UserSpec{{ID: 1, UUID: "old-uuid"}}, s.lastConfig)
	mb.MarkReady()
	s.machineMailbox = mb

	newUsers := []model.UserSpec{{ID: 1, UUID: "new-uuid"}}
	s.applyPullResult(context.Background(), pullResult{
		users:    newUsers,
		userHash: computeUserHash(newUsers),
	})

	mb.Apply(controlplane.Event{
		Type:        controlplane.EventSyncUserDelta,
		DeltaAction: "add",
		DeltaUsers:  []model.UserSpec{{ID: 2, UUID: "u2"}},
	})
	state := mb.DrainIfReady()
	byID := make(map[int]string, len(state.Users))
	for _, u := range state.Users {
		byID[u.ID] = u.UUID
	}
	if byID[1] != "new-uuid" || byID[2] != "u2" {
		t.Fatalf("unexpected mailbox users after REST sync + WS delta: %+v", byID)
	}
}

func TestPullViaAPIAsyncForceQueuesWhenInFlightAndBypassesBackoff(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.pullBackoff.onFailure() // would cause non-forced pull to skip

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	src := &fakeSource{
		supportsPolling: true,
		pollFn: func(ctx context.Context) (controlplane.Snapshot, error) {
			started <- struct{}{}
			<-release
			return controlplane.Snapshot{}, nil
		},
	}
	s.source = src

	// Forced pull must bypass backoff and start immediately.
	s.pullViaAPIAsyncForce(context.Background())
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("expected forced pull to bypass backoff and start immediately")
	}

	// Second forced pull while first is in-flight must queue a resync trigger.
	s.pullViaAPIAsyncForce(context.Background())
	if !s.resyncQueued.Load() {
		t.Fatal("expected resyncQueued=true while another pull is in-flight")
	}

	close(release)
	select {
	case <-s.resyncTriggerCh:
	case <-time.After(time.Second):
		t.Fatal("expected resyncTriggerCh to fire after in-flight pull finished")
	}
}

func TestUpdateIntervalsResetsTickersAndRespectsLocalOverride(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.cfg = &config.Config{}
	s.pushInterval = 60
	s.pullInterval = 60
	s.reportTicker = time.NewTicker(60 * time.Second)
	s.pullTicker = time.NewTicker(60 * time.Second)
	defer s.reportTicker.Stop()
	defer s.pullTicker.Stop()

	s.updateIntervals(20, 10)
	if s.pushInterval != 20 || s.pullInterval != 10 {
		t.Fatalf("intervals = (%d, %d), want (20, 10)", s.pushInterval, s.pullInterval)
	}

	// Clamp below 5s minimum.
	s.updateIntervals(1, 2)
	if s.pushInterval != 5 || s.pullInterval != 5 {
		t.Fatalf("clamped intervals = (%d, %d), want (5, 5)", s.pushInterval, s.pullInterval)
	}

	// Local config pins must take precedence over panel base_config.
	s.cfg.Node.PullInterval = 30
	s.pullInterval = 30
	s.updateIntervals(45, 10)
	if s.pushInterval != 45 || s.pullInterval != 30 {
		t.Fatalf("pinned intervals = (%d, %d), want (45, 30)", s.pushInterval, s.pullInterval)
	}
}

func TestApplyPullResultIgnoresStaleRESTUsersAfterConcurrentWSUpdate(t *testing.T) {
	t.Run("machine mailbox generation guards against in-flight REST poll clobbering WS reset", func(t *testing.T) {
		k := &fakeKernel{running: true}
		s := newTestService(k)
		s.cfg = &config.Config{Kernel: config.KernelConfig{Type: "xray", LogLevel: "warn"}}
		s.lastConfig = &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 8388, Cipher: "aes-128-gcm"}
		s.updateUserState([]model.UserSpec{{ID: 1, UUID: "old-uuid"}})
		src := &fakeSource{}
		s.source = src

		mb := controlplane.NewNodeMailbox()
		mb.SeedBaseline([]model.UserSpec{{ID: 1, UUID: "old-uuid"}}, s.lastConfig)
		mb.MarkReady()
		s.machineMailbox = mb

		verBeforePoll := mb.UsersVersion()

		// WS delivers subscription reset while REST poll is in-flight.
		mb.Apply(controlplane.Event{
			Type:        controlplane.EventSyncUserDelta,
			DeltaAction: "add",
			DeltaUsers:  []model.UserSpec{{ID: 1, UUID: "reset-uuid"}},
		})

		// Stale REST poll finishes with old-uuid and captured verBeforePoll.
		s.applyPullResult(context.Background(), pullResult{
			users:               []model.UserSpec{{ID: 1, UUID: "old-uuid"}},
			userHash:            computeUserHash([]model.UserSpec{{ID: 1, UUID: "old-uuid"}}),
			mailboxUsersVersion: verBeforePoll,
			hasMailboxVersion:   true,
		})

		if src.resetCount == 0 {
			t.Fatal("expected ResetETags when stale REST user snapshot is ignored")
		}
		// Mailbox must still retain the unread WS subscription reset.
		state := mb.DrainIfReady()
		if !state.HasUsers || len(state.Users) != 1 || state.Users[0].UUID != "reset-uuid" {
			t.Fatalf("expected mailbox to keep reset-uuid, got %+v", state)
		}
	})

	t.Run("node mode wsUsersSeq guards against in-flight REST poll reverting WS reset", func(t *testing.T) {
		k := &fakeKernel{running: true}
		s := newTestService(k)
		s.cfg = &config.Config{Kernel: config.KernelConfig{Type: "xray", LogLevel: "warn"}}
		s.lastConfig = &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 8388, Cipher: "aes-128-gcm"}
		s.updateUserState([]model.UserSpec{{ID: 1, UUID: "old-uuid"}})
		src := &fakeSource{}
		s.source = src

		seqBeforePoll := s.wsUsersSeq
		s.handleWSEvent(context.Background(), controlplane.Event{
			Type:        controlplane.EventSyncUserDelta,
			DeltaAction: "add",
			DeltaUsers:  []model.UserSpec{{ID: 1, UUID: "reset-uuid"}},
		})

		// Stale REST poll finishes with old-uuid.
		s.applyPullResult(context.Background(), pullResult{
			users:         []model.UserSpec{{ID: 1, UUID: "old-uuid"}},
			userHash:      computeUserHash([]model.UserSpec{{ID: 1, UUID: "old-uuid"}}),
			wsUsersSeq:    seqBeforePoll,
			hasWSUsersSeq: true,
		})

		if len(s.lastUsers) != 1 || s.lastUsers[0].UUID != "reset-uuid" {
			t.Fatalf("lastUsers = %+v, want reset-uuid (stale poll must not revert WS reset)", s.lastUsers)
		}
	})
}

func TestValidateNodeRuntimeRejectsNonRealityVLESSAndOtherProtocols(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "xray"}}
	supported := []string{"vless", "shadowsocks"}

	if err := validateNodeRuntime(cfg, supported, &model.NodeSpec{
		Protocol: "vless",
		TLS:      1,
	}); err == nil {
		t.Fatal("expected non-REALITY vless to be rejected")
	}

	if err := validateNodeRuntime(cfg, supported, &model.NodeSpec{
		Protocol: "vmess",
	}); err == nil {
		t.Fatal("expected unsupported vmess protocol to be rejected")
	}

	if err := validateNodeRuntime(cfg, supported, &model.NodeSpec{
		Protocol:  "shadowsocks",
		Cipher:    "2022-blake3-aes-128-gcm",
		ServerKey: "test-server-key",
	}); err != nil {
		t.Fatalf("expected shadowsocks 2022 with server_key to pass validation, got %v", err)
	}

	if err := validateNodeRuntime(cfg, supported, &model.NodeSpec{
		Protocol: "shadowsocks",
		Cipher:   "2022-blake3-aes-128-gcm",
	}); err == nil || !strings.Contains(err.Error(), "server_key") {
		t.Fatalf("expected SS-2022 without server_key to be rejected, got %v", err)
	}

	if err := validateNodeRuntime(cfg, supported, &model.NodeSpec{
		Protocol:  "shadowsocks",
		Cipher:    "2022-blake3-chacha20-poly1305",
		ServerKey: "test-server-key",
	}); err == nil {
		t.Fatal("expected 2022-blake3-chacha20-poly1305 multi-user to be rejected")
	}
}

func TestValidateNodeRuntimeAllowsRealityWithDestHostnameAndRejectsBadTransport(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "xray"}}

	if err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
		Network:  "tcp",
		TLSSettings: map[string]any{
			"private_key": "test-key",
			"dest":        "www.example.com:443",
		},
	}); err != nil {
		t.Fatalf("expected REALITY with dest hostname to pass, got %v", err)
	}

	if err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
		Network:  "tcp",
		TLSSettings: map[string]any{
			"private_key": "test-key",
			"dest":        ":443",
		},
	}); err == nil {
		t.Fatal("expected REALITY with port-only dest and no server_name to be rejected")
	}

	if err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
		Network:  "ws",
		TLSSettings: map[string]any{
			"private_key": "test-key",
			"server_name": "www.example.com",
		},
	}); err == nil {
		t.Fatal("expected REALITY with ws transport to be rejected")
	}
}

func TestValidateNodeRuntimeAllowsXrayRealityWithRequiredFields(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "xray"}}
	err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
		TLSSettings: map[string]any{
			"private_key": "test-key",
			"server_name": "example.com",
		},
	})
	if err != nil {
		t.Fatalf("expected xray reality validation to pass, got %v", err)
	}
}

func TestValidateNodeRuntimeRejectsRealityWithoutTLSSettings(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "xray"}}
	err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if got := err.Error(); got != "reality tls requires tls_settings" {
		t.Fatalf("unexpected error: %v", got)
	}
}

func TestValidateNodeRuntimeRejectsRealityWithoutPrivateKey(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "xray"}}
	err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
		TLSSettings: map[string]any{
			"server_name": "example.com",
		},
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if got := err.Error(); got != "reality tls requires tls_settings.private_key" {
		t.Fatalf("unexpected error: %v", got)
	}
}

func TestValidateNodeRuntimeRejectsRealityWithoutServerNameOrDest(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "xray"}}
	err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
		TLSSettings: map[string]any{
			"private_key": "test-key",
		},
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if got := err.Error(); got != "reality tls requires tls_settings.server_name or tls_settings.dest" {
		t.Fatalf("unexpected error: %v", got)
	}
}

func TestApplyPullResultIgnoresStaleRESTConfigAfterConcurrentWSUpdate(t *testing.T) {
	t.Run("machine mailbox ConfigVersion guards against in-flight REST poll reverting WS config", func(t *testing.T) {
		k := &fakeKernel{running: true}
		s := newTestService(k)
		s.cfg = &config.Config{Kernel: config.KernelConfig{Type: "xray", LogLevel: "info"}}
		oldCfg := &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 8388, Cipher: "aes-128-gcm"}
		s.lastConfig = oldCfg
		s.lastConfigHash = computeConfigHash(oldCfg)
		s.updateUserState([]model.UserSpec{{ID: 1, UUID: "u1"}})
		src := &fakeSource{}
		s.source = src

		mb := controlplane.NewNodeMailbox()
		mb.SeedBaseline([]model.UserSpec{{ID: 1, UUID: "u1"}}, oldCfg)
		mb.MarkReady()
		s.machineMailbox = mb

		verBeforePoll := mb.ConfigVersion()

		// WS delivers newer config while REST poll is in-flight.
		wsCfg := &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 9443, Cipher: "aes-256-gcm"}
		mb.Apply(controlplane.Event{
			Type:   controlplane.EventSyncConfig,
			Config: wsCfg,
		})

		// Stale REST poll finishes with intermediate config C1.
		staleCfg := &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 8443, Cipher: "aes-128-gcm"}
		s.applyPullResult(context.Background(), pullResult{
			config:                  staleCfg,
			configHash:              computeConfigHash(staleCfg),
			mailboxConfigVersion:    verBeforePoll,
			hasMailboxConfigVersion: true,
		})

		if k.reloadCalls != 0 {
			t.Fatalf("stale REST config must not trigger kernel reload, got %d reload calls", k.reloadCalls)
		}
		if src.resetCount == 0 {
			t.Fatal("expected ResetETags when stale REST config snapshot is ignored")
		}
		state := mb.DrainIfReady()
		if !state.HasConfig || state.Config == nil || state.Config.ServerPort != 9443 {
			t.Fatalf("expected mailbox to retain newer WS config port 9443, got %+v", state.Config)
		}
	})

	t.Run("node mode wsConfigSeq guards against in-flight REST poll reverting WS config", func(t *testing.T) {
		k := &fakeKernel{running: true}
		s := newTestService(k)
		s.cfg = &config.Config{Kernel: config.KernelConfig{Type: "xray", LogLevel: "info"}}
		initialCfg := &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 8388, Cipher: "aes-128-gcm"}
		s.lastConfig = initialCfg
		s.lastConfigHash = computeConfigHash(initialCfg)
		s.updateUserState([]model.UserSpec{{ID: 1, UUID: "u1"}})
		src := &fakeSource{}
		s.source = src

		seqBeforePoll := s.wsConfigSeq
		wsCfg := &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 9443, Cipher: "aes-256-gcm"}
		s.handleWSEvent(context.Background(), controlplane.Event{
			Type:   controlplane.EventSyncConfig,
			Config: wsCfg,
		})
		if k.reloadCalls != 1 {
			t.Fatalf("expected 1 reload from WS config update, got %d", k.reloadCalls)
		}

		// Stale REST poll finishes with older config C1.
		staleCfg := &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 8443, Cipher: "aes-128-gcm"}
		s.applyPullResult(context.Background(), pullResult{
			config:         staleCfg,
			configHash:     computeConfigHash(staleCfg),
			wsConfigSeq:    seqBeforePoll,
			hasWSConfigSeq: true,
		})

		if k.reloadCalls != 1 {
			t.Fatalf("stale REST config must not reload kernel, got %d reload calls", k.reloadCalls)
		}
		if s.lastConfig == nil || s.lastConfig.ServerPort != 9443 {
			t.Fatalf("lastConfig = %+v, want port 9443 (stale poll must not revert WS config)", s.lastConfig)
		}
	})
}

func TestApplyChangesDoesNotRestartHealthyKernelAfterReloadRollback(t *testing.T) {
	t.Run("keeps rolled-back healthy kernel running without second Start", func(t *testing.T) {
		k := &fakeKernel{
			running:   true,
			reloadErr: errors.New("port bind failed; rolled back to previous instance"),
		}
		s := newTestService(k)
		s.lastConfig = &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 9443, Cipher: "aes-128-gcm"}
		s.updateUserState([]model.UserSpec{{ID: 1, UUID: "u1"}})

		if ok := s.applyChanges(context.Background(), true, false); ok {
			t.Fatal("expected applyChanges to return false on reload failure")
		}
		if k.reloadCalls != 1 {
			t.Fatalf("reloadCalls = %d, want 1", k.reloadCalls)
		}
		if k.startCalls != 0 {
			t.Fatalf("startCalls = %d, want 0 (must not disrupt healthy rolled-back kernel)", k.startCalls)
		}
		if !k.IsRunning() {
			t.Fatal("expected healthy rolled-back kernel to remain running")
		}
	})

	t.Run("attempts Start fallback only when kernel is no longer running after Reload error", func(t *testing.T) {
		k := &fakeKernel{
			running:   true,
			reloadErr: errors.New("reload and rollback both failed"),
			startErr:  errors.New("start failed"),
		}
		k.onReload = func() { k.running = false }
		s := newTestService(k)
		s.lastConfig = &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 9443, Cipher: "aes-128-gcm"}
		s.updateUserState([]model.UserSpec{{ID: 1, UUID: "u1"}})

		if ok := s.applyChanges(context.Background(), true, false); ok {
			t.Fatal("expected applyChanges to return false when start fallback fails")
		}
		if k.reloadCalls != 1 || k.startCalls != 1 {
			t.Fatalf("calls = (reload=%d, start=%d), want (1, 1)", k.reloadCalls, k.startCalls)
		}
	})
}

func TestPullViaAPIAsyncAppliesUsersOnPartialPollConfigValidationError(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.cfg = &config.Config{Kernel: config.KernelConfig{Type: "xray", LogLevel: "warning"}}
	s.lastConfig = &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 8388, Cipher: "aes-128-gcm"}
	s.lastConfigHash = computeConfigHash(s.lastConfig)
	s.updateUserState([]model.UserSpec{{ID: 1, UUID: "uuid-old"}})

	rotated := []model.UserSpec{{ID: 1, UUID: "uuid-reset"}}
	s.source = &fakeSource{
		supportsPolling: true,
		pollFn: func(ctx context.Context) (controlplane.Snapshot, error) {
			return controlplane.Snapshot{Users: rotated}, errors.New("poll config normalize: invalid tls")
		},
	}

	s.pullViaAPIAsync(context.Background())

	var res pullResult
	select {
	case res = <-s.pullResults:
	case <-time.After(time.Second):
		t.Fatal("expected partial pullResult with fresh users to be delivered despite config validation error")
	}

	s.applyPullResult(context.Background(), res)

	if k.updateCalls != 1 {
		t.Fatalf("UpdateUsers calls = %d, want 1", k.updateCalls)
	}
	if len(s.lastUsers) != 1 || s.lastUsers[0].UUID != "uuid-reset" {
		t.Fatalf("lastUsers = %+v, want uuid-reset", s.lastUsers)
	}
}
