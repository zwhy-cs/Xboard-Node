package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cedar2025/xboard-node/internal/cert"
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

	lastStartTLS kernel.TLSCert

	onUpdateUsers func([]model.UserSpec)
	onAddUsers    func([]model.UserSpec)
	onRemoveUsers func([]model.UserSpec)

	speedLimitFunc  func(string) *rate.Limiter
	deviceLimitFunc func(string) (int, bool)
}

func (f *fakeKernel) Name() string        { return "fake" }
func (f *fakeKernel) Protocols() []string { return []string{"vless", "shadowsocks"} }
func (f *fakeKernel) Capabilities() kernel.Capabilities { return kernel.Capabilities{} }
func (f *fakeKernel) Start(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	_, _ = nodeConfig, users
	f.startCalls++
	f.lastStartTLS = tls
	if f.startErr != nil {
		return f.startErr
	}
	f.running = true
	return nil
}
func (f *fakeKernel) Stop() { f.running = false }
func (f *fakeKernel) IsRunning() bool { return f.running }
func (f *fakeKernel) Reload(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	_, _, _ = nodeConfig, users, tls
	f.reloadCalls++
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
		kernel:       k,
		limiter:      sharedLimiter,
		speedTracker: limiter.NewSpeedTracker(sharedLimiter),
		cert:         cert.NewManager(config.CertConfig{}),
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
}

func TestApplyRemoteOverridesClearsCertWhenPanelRemovesCertConfig(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.cfg = &config.Config{Cert: config.CertConfig{CertDir: t.TempDir()}}
	s.localCertCfg = s.cfg.Cert

	changed, err := s.applyRemoteOverrides(context.Background(), &model.NodeSpec{
		Protocol: "vless",
		CertConfig: &config.CertConfig{
			CertMode: "self",
			Domain:   "node.example.com",
		},
	})
	if err != nil || !changed || !s.cert.HasCert() {
		t.Fatalf("expected panel self cert to be activated (changed=%v, hasCert=%v, err=%v)", changed, s.cert.HasCert(), err)
	}

	changed, err = s.applyRemoteOverrides(context.Background(), &model.NodeSpec{
		Protocol:   "vless",
		CertConfig: nil,
	})
	if err != nil || !changed || s.cert.HasCert() {
		t.Fatalf("expected panel cert to be cleared when cert_config removed (changed=%v, hasCert=%v, err=%v)", changed, s.cert.HasCert(), err)
	}
}

type fakeSource struct {
	bootstrap  controlplane.Bootstrap
	resetCount int
}

func (f *fakeSource) ResetETags() { f.resetCount++ }

func (f *fakeSource) Initial(context.Context, func() map[string]interface{}, chan<- controlplane.Event, chan<- controlplane.StatusChange) (controlplane.Bootstrap, error) {
	return f.bootstrap, nil
}
func (f *fakeSource) Poll(context.Context) (controlplane.Snapshot, error) {
	return controlplane.Snapshot{}, nil
}
func (f *fakeSource) Discover(context.Context, func() map[string]interface{}, chan<- controlplane.Event, chan<- controlplane.StatusChange) (controlplane.PushClient, error) {
	return nil, nil
}
func (f *fakeSource) Metrics() controlplane.APIMetrics { return controlplane.APIMetrics{} }
func (f *fakeSource) SupportsPolling() bool            { return false }
func (f *fakeSource) SupportsDiscovery() bool          { return false }

func TestInitialSetupAppliesRemoteOverridesWhenZeroUsers(t *testing.T) {
	k := &fakeKernel{}
	s := newTestService(k)
	s.cfg = &config.Config{
		Kernel: config.KernelConfig{Type: "xray", LogLevel: "warn"},
		Cert:   config.CertConfig{CertDir: t.TempDir()},
	}
	s.localCertCfg = s.cfg.Cert
	s.source = &fakeSource{
		bootstrap: controlplane.Bootstrap{
			Config: &model.NodeSpec{
				Protocol:       "vless",
				ServerPort:     443,
				TLS:            2,
				TLSSettings:    map[string]any{"private_key": "test-key", "server_name": "zero-users.example.com"},
				KernelLogLevel: "info",
				CertConfig: &config.CertConfig{
					CertMode: "self",
					Domain:   "zero-users.example.com",
				},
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
	if !s.cert.HasCert() {
		t.Fatal("expected panel cert_config to be applied during zero-user initialSetup")
	}
	if s.cfg.Kernel.LogLevel != "info" {
		t.Fatalf("Kernel.LogLevel = %q, want info", s.cfg.Kernel.LogLevel)
	}

	// When the first user arrives later, kernel starts with the already-applied cert.
	s.applyUserDelta(context.Background(), "add", []model.UserSpec{{ID: 1, UUID: "uuid-1"}})
	if k.startCalls != 1 {
		t.Fatalf("expected kernel to start after first user added, got startCalls=%d", k.startCalls)
	}
	if !k.lastStartTLS.HasCert() {
		t.Fatal("expected kernel.Start to receive panel TLS cert after zero-user cold start")
	}
}

func TestHandleWSEventSyncConfigRollsBackAndResetsETagsOnCertError(t *testing.T) {
	k := &fakeKernel{running: true}
	s := newTestService(k)
	s.cfg = &config.Config{
		Kernel: config.KernelConfig{Type: "xray", LogLevel: "warn"},
		Cert:   config.CertConfig{CertDir: t.TempDir()},
	}
	s.localCertCfg = s.cfg.Cert
	src := &fakeSource{}
	s.source = src

	initialCfg := &model.NodeSpec{
		Protocol:    "vless",
		ServerPort:  443,
		TLS:         2,
		TLSSettings: map[string]any{"private_key": "test-key", "server_name": "ok.example.com"},
		CertConfig:  &config.CertConfig{CertMode: "self", Domain: "ok.example.com"},
	}
	if _, err := s.applyRemoteOverrides(context.Background(), initialCfg); err != nil {
		t.Fatalf("initial applyRemoteOverrides() error = %v", err)
	}
	s.lastConfig = initialCfg
	s.lastConfigHash = computeConfigHash(initialCfg)
	s.updateUserState([]model.UserSpec{{ID: 1, UUID: "uuid-1"}})
	origCert := s.cert.TLSCert()

	// Push config update with an unreadable cert_file — must NOT commit hash or reload kernel.
	badCfg := &model.NodeSpec{
		Protocol:    "vless",
		ServerPort:  8443,
		TLS:         2,
		TLSSettings: map[string]any{"private_key": "test-key", "server_name": "ok.example.com"},
		CertConfig: &config.CertConfig{
			CertMode: "file",
			CertFile: "/nonexistent/cert.pem",
			KeyFile:  "/nonexistent/key.pem",
		},
	}
	s.handleWSEvent(context.Background(), controlplane.Event{
		Type:   controlplane.EventSyncConfig,
		Config: badCfg,
	})

	if k.reloadCalls != 0 {
		t.Fatalf("expected 0 kernel reload calls on cert error, got %d", k.reloadCalls)
	}
	if s.lastConfig != initialCfg {
		t.Fatal("expected lastConfig to remain initialCfg after failed cert override")
	}
	if s.lastConfigHash != computeConfigHash(initialCfg) {
		t.Fatal("expected lastConfigHash unchanged so next poll can retry")
	}
	if src.resetCount == 0 {
		t.Fatal("expected ResetETags to be called on failed WS cert override")
	}
	if string(s.cert.TLSCert().CertPEM) != string(origCert.CertPEM) {
		t.Fatal("expected original TLS cert to stay active after failed cert override")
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
		Cert:   config.CertConfig{CertDir: t.TempDir()},
	}
	s.localCertCfg = s.cfg.Cert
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


func TestValidateNodeRuntimeRejectsUnsupportedDNSProvider(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "xray"}}
	err := validateNodeRuntime(cfg, []string{"vless", "shadowsocks"}, &model.NodeSpec{
		Protocol: "shadowsocks",
		CertConfig: &config.CertConfig{
			CertMode:    "dns",
			DNSProvider: "3123123",
			Domain:      "example.com",
		},
	}, kernel.TLSCert{})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() == "" {
		t.Fatal("expected non-empty error")
	}
	if got := err.Error(); !strings.HasPrefix(got, `unsupported cert_config.dns_provider "3123123" (supported: `) {
		t.Fatalf("unexpected error: %v", got)
	}
}

func TestValidateNodeRuntimeRejectsNonRealityVLESSAndOtherProtocols(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "xray"}}
	supported := []string{"vless", "shadowsocks"}

	if err := validateNodeRuntime(cfg, supported, &model.NodeSpec{
		Protocol: "vless",
		TLS:      1,
	}, kernel.TLSCert{}); err == nil {
		t.Fatal("expected non-REALITY vless to be rejected")
	}

	if err := validateNodeRuntime(cfg, supported, &model.NodeSpec{
		Protocol: "vmess",
	}, kernel.TLSCert{}); err == nil {
		t.Fatal("expected unsupported vmess protocol to be rejected")
	}

	if err := validateNodeRuntime(cfg, supported, &model.NodeSpec{
		Protocol: "shadowsocks",
		Cipher:   "2022-blake3-aes-128-gcm",
	}, kernel.TLSCert{}); err != nil {
		t.Fatalf("expected shadowsocks to pass validation, got %v", err)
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
	}, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
	if err != nil {
		t.Fatalf("expected xray reality validation to pass, got %v", err)
	}
}

func TestValidateNodeRuntimeRejectsRealityWithoutTLSSettings(t *testing.T) {
	cfg := &config.Config{Kernel: config.KernelConfig{Type: "xray"}}
	err := validateNodeRuntime(cfg, []string{"vless"}, &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
	}, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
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
	}, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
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
	}, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if got := err.Error(); got != "reality tls requires tls_settings.server_name or tls_settings.dest" {
		t.Fatalf("unexpected error: %v", got)
	}
}
