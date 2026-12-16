package service

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/controlplane"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/kernel/xray"
	"github.com/cedar2025/xboard-node/internal/limiter"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/monitor"
	"github.com/cedar2025/xboard-node/internal/nlog"
	"github.com/cedar2025/xboard-node/internal/tracker"
)

const (
	finalReportTimeout  = 3 * time.Second
	fixedKernelLogLevel = "warning"
)

type Service struct {
	cfg                 *config.Config
	source              controlplane.Source
	sink                controlplane.Sink
	kernel              kernel.Kernel
	tracker             *tracker.Tracker
	limiter             *limiter.Limiter
	speedTracker        *limiter.SpeedTracker
	localKernelLogLevel string

	lastConfig *model.NodeSpec
	lastUsers  []model.UserSpec

	// nodeLog is the logger with node context for this service instance.
	nodeLog *nlog.NodeLog

	// appliedState tracks the configuration and users that are currently
	// successfully running in the kernel.
	appliedState struct {
		Config *model.NodeSpec
		Users  []model.UserSpec
	}

	pushInterval int // seconds
	pullInterval int // seconds
	reportTicker *time.Ticker
	pullTicker   *time.Ticker

	lastUserHash   string     // hash of user list for change detection
	lastConfigHash string     // hash of full config for change detection
	pullBackoff    apiBackoff // backoff for panel pull failures
	pushBackoff    apiBackoff // backoff for panel push failures

	// pushActive prevents overlapping push/pull goroutines.
	pushActive atomic.Bool
	pullActive atomic.Bool
	// resyncQueued records a forced WS reconnect/resync pull requested while
	// another pull was already in-flight so it runs immediately afterwards.
	resyncQueued    atomic.Bool
	resyncTriggerCh chan struct{}
	// pullResults delivers async pullViaAPI results back to the main goroutine.
	pullResults chan pullResult

	wsClient         controlplane.PushClient        // Push client (nil if push is not enabled)
	wsEvents         chan controlplane.Event        // receives data events from push transport
	wsStatusCh       chan controlplane.StatusChange // receives push connectivity notifications
	wsCancel         context.CancelFunc             // cancels the WS client goroutine
	wsDisconnectAt   time.Time                      // when WS last disconnected (zero if connected)
	wsConfigSeq      uint64                         // monotonic counter bumped on WS config updates
	wsUsersSeq       uint64                         // monotonic counter bumped on WS user updates
	machineMailbox   *controlplane.NodeMailbox
	machineMailboxCh <-chan struct{}

	// metricsMu: lastUsers, lastConfig, wsClient, wsDisconnectAt (buildMetrics vs main loop).
	metricsMu sync.RWMutex
}

// pullResult carries the outcome of an async pullViaAPI back to the main goroutine.
type pullResult struct {
	config                  *model.NodeSpec
	users                   []model.UserSpec
	configHash              string
	userHash                string
	pushInterval            int
	pullInterval            int
	wsConfigSeq             uint64
	hasWSConfigSeq          bool
	mailboxConfigVersion    uint64
	hasMailboxConfigVersion bool
	wsUsersSeq              uint64
	hasWSUsersSeq           bool
	mailboxUsersVersion     uint64
	hasMailboxVersion       bool
}

// apiBackoff implements simple exponential backoff for API failures.
type apiBackoff struct {
	mu            sync.Mutex
	skipRemaining int
}

func (b *apiBackoff) shouldSkip() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.skipRemaining > 0 {
		b.skipRemaining--
		return true
	}
	return false
}

func (b *apiBackoff) onSuccess() {
	b.mu.Lock()
	b.skipRemaining = 0
	b.mu.Unlock()
}

func (b *apiBackoff) onFailure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.skipRemaining <= 0 {
		b.skipRemaining = 1
	} else if b.skipRemaining < 8 {
		b.skipRemaining *= 2
	}
}

func New(cfg *config.Config) *Service {
	var cp controlplane.ControlPlane
	if cfg.IsStandalone() {
		cp = controlplane.NewLocalControlPlane(cfg)
	} else {
		cp = controlplane.NewPanelControlPlane(cfg.Panel, cfg.WS, cfg.Kernel)
	}
	return newService(cfg, cp)
}

// NewWithControlPlane creates a Service with an externally-provided
// ControlPlane. Used by the machine orchestrator to inject a
// MachinePanelControlPlane with WS mux routing.
func NewWithControlPlane(cfg *config.Config, cp controlplane.ControlPlane) *Service {
	return newService(cfg, cp)
}

func newService(cfg *config.Config, cp controlplane.ControlPlane) *Service {
	k := xray.New(cfg.Kernel)

	l := limiter.New()
	st := limiter.NewSpeedTracker(l)

	return &Service{
		cfg:                 cfg,
		source:              cp,
		sink:                cp,
		kernel:              k,
		tracker:             tracker.New(),
		limiter:             l,
		speedTracker:        st,
		localKernelLogLevel: cfg.Kernel.LogLevel,
		wsEvents:            make(chan controlplane.Event, 16),
		wsStatusCh:          make(chan controlplane.StatusChange, 4),
		pullResults:         make(chan pullResult, 1),
		resyncTriggerCh:     make(chan struct{}, 1),
	}
}

func (s *Service) Run(ctx context.Context) error {
	if s.resyncTriggerCh == nil {
		s.resyncTriggerCh = make(chan struct{}, 1)
	}

	// Handshake: get WS config + initial data in one call
	if err := s.initialSetup(ctx); err != nil {
		return fmt.Errorf("initial setup: %w", err)
	}
	var stopKernelOnce sync.Once
	stopKernel := func() {
		stopKernelOnce.Do(s.kernel.Stop)
	}
	defer stopKernel()

	// Set up tickers
	trackTicker := time.NewTicker(time.Duration(s.cfg.Node.TrackInterval) * time.Second)
	pushInterval := time.Duration(math.Max(float64(s.pushInterval), 5)) * time.Second
	pullInterval := time.Duration(math.Max(float64(s.pullInterval), 5)) * time.Second
	reportTicker := time.NewTicker(pushInterval)
	pullTicker := time.NewTicker(pullInterval)
	s.reportTicker = reportTicker
	s.pullTicker = pullTicker
	deviceReportTicker := time.NewTicker(time.Duration(s.cfg.Node.DeviceReportInterval) * time.Second)

	// WS discovery: when in REST-only mode, periodically re-handshake to check
	// if WS has been enabled. When WS is disconnected for too long, re-check
	// if it's still available.
	wsDiscoveryTicker := time.NewTicker(time.Duration(s.cfg.WS.DiscoveryInterval) * time.Second)

	defer trackTicker.Stop()
	defer func() {
		reportTicker.Stop()
		pullTicker.Stop()
		s.reportTicker = nil
		s.pullTicker = nil
	}()
	defer deviceReportTicker.Stop()
	defer wsDiscoveryTicker.Stop()

	s.startWSClient(ctx)

	for {
		select {
		case <-ctx.Done():
			// Stop kernel first so the listening port is released immediately,
			// then send the final report with a bounded timeout so an
			// unreachable panel never blocks shutdown or node replacement.
			stopKernel()
			s.pushReportSync()
			return nil

		case <-trackTicker.C:
			s.trackAndEnforce(ctx)

		case <-reportTicker.C:
			s.pushReportAsync()

		case <-deviceReportTicker.C:
			s.reportDevices()

		case <-pullTicker.C:
			// Poll via ETag-conditional REST requests. When WebSocket is connected,
			// unchanged state returns a lightweight 304 Not Modified, while acting as
			// a safety net for any update not delivered over WS.
			if s.wsClient != nil && s.wsClient.IsConnected() {
				nlog.Core().Debug("reconciling from API (ws connected, ETag conditional)")
			} else {
				nlog.Core().Debug("polling from API (ws not connected)")
			}
			s.pullViaAPIAsync(ctx)

		case <-s.resyncTriggerCh:
			s.pullViaAPIAsyncForce(ctx)

		case result := <-s.pullResults:
			s.applyPullResult(ctx, result)

		case <-wsDiscoveryTicker.C:
			s.wsDiscovery(ctx)

		case status := <-s.wsStatusCh:
			s.handleWSStatus(ctx, status)

		case <-s.machineMailboxCh:
			s.drainMachineMailbox(ctx)

		case event := <-s.wsEvents:
			s.handleWSEvent(ctx, event)
		}
	}
}

func (s *Service) initialSetup(ctx context.Context) error {
	// Register speed limit lookup with kernel unconditionally (before push/poll branch).
	s.kernel.SetSpeedLimitFunc(s.speedTracker.GetLimiter)
	s.kernel.SetDeviceLimitFunc(s.limiter.GetDeviceLimitByUUID)

	bootstrap, err := s.source.Initial(ctx, s.wsMetrics, s.wsEvents, s.wsStatusCh)
	if err != nil {
		return err
	}

	if s.cfg.Node.PushInterval == 0 && bootstrap.PushInterval > 0 {
		s.pushInterval = bootstrap.PushInterval
	} else {
		s.pushInterval = s.cfg.Node.PushInterval
	}
	if s.pushInterval == 0 {
		s.pushInterval = 60
	}

	if s.cfg.Node.PullInterval == 0 && bootstrap.PullInterval > 0 {
		s.pullInterval = bootstrap.PullInterval
	} else {
		s.pullInterval = s.cfg.Node.PullInterval
	}
	if s.pullInterval == 0 {
		s.pullInterval = 60
	}

	if bootstrap.Push != nil {
		s.wsClient = bootstrap.Push
	}
	s.machineMailbox = bootstrap.Mailbox
	if s.machineMailbox != nil {
		s.machineMailboxCh = s.machineMailbox.NotifyCh()
	}
	if bootstrap.Config == nil {
		if bootstrap.Push != nil {
			// In machine mode a shared WS client may be available before the first
			// per-node snapshot arrives. In that case we wait for subsequent WS/REST
			// updates instead of failing startup.
			return nil
		}
		return fmt.Errorf("initial config is nil")
	}
	if err := validateNodeRuntime(s.cfg, s.kernel.Protocols(), bootstrap.Config); err != nil {
		return err
	}

	s.metricsMu.Lock()
	s.lastConfig = bootstrap.Config
	s.metricsMu.Unlock()
	s.lastConfigHash = computeConfigHash(bootstrap.Config)
	s.updateUserState(bootstrap.Users)

	nlog.Core().Info("initial snapshot ready",
		"protocol", bootstrap.Config.Protocol,
		"port", bootstrap.Config.ServerPort,
		"users", len(bootstrap.Users),
	)

	if _, err := s.applyRemoteOverrides(ctx, bootstrap.Config); err != nil {
		return fmt.Errorf("apply remote overrides: %w", err)
	}

	if len(bootstrap.Users) == 0 {
		nlog.Core().Warn("no users, kernel will not start until users are available")
		s.markMailboxReadyAndDrain(ctx)
		return nil
	}

	if !s.startKernel(bootstrap.Config, bootstrap.Users) {
		return fmt.Errorf("start kernel")
	}
	s.markMailboxReadyAndDrain(ctx)
	return nil
}

// applyRemoteOverrides enforces the fixed xray kernel log level ("warning")
// regardless of panel-delivered kernel_log_level or local config overrides.
func (s *Service) applyRemoteOverrides(_ context.Context, nc *model.NodeSpec) (bool, error) {
	if nc == nil {
		return false, nil
	}

	if s.cfg != nil && s.cfg.Kernel.LogLevel != fixedKernelLogLevel {
		s.cfg.Kernel.LogLevel = fixedKernelLogLevel
	}

	return false, nil
}

// startWSClient starts the push client goroutine if a client is configured.
func (s *Service) startWSClient(ctx context.Context) {
	if s.wsClient == nil {
		return
	}
	wsCtx, wsCancel := context.WithCancel(ctx)
	s.wsCancel = wsCancel
	go s.wsClient.Run(wsCtx)
}

func (s *Service) markMailboxReadyAndDrain(ctx context.Context) {
	if s.machineMailbox == nil {
		return
	}
	// Seed mailbox with bootstrap state so delta events can be applied
	// incrementally instead of always triggering REST reconciliation.
	s.metricsMu.RLock()
	users := s.lastUsers
	config := s.lastConfig
	s.metricsMu.RUnlock()
	s.machineMailbox.SeedBaseline(users, config)
	s.machineMailbox.MarkReady()
	s.drainMachineMailbox(ctx)
}

func (s *Service) drainMachineMailbox(ctx context.Context) {
	if s.machineMailbox == nil {
		return
	}
	state := s.machineMailbox.DrainIfReady()
	if state.HasConfig {
		s.handleWSEvent(ctx, controlplane.Event{Type: controlplane.EventSyncConfig, Config: state.Config})
	}
	if state.HasUsers {
		s.handleWSEvent(ctx, controlplane.Event{Type: controlplane.EventSyncUsers, Users: state.Users})
	}
	if state.HasDevices {
		s.handleWSEvent(ctx, controlplane.Event{Type: controlplane.EventSyncDevices, DeviceUsers: state.DeviceUsers})
	}
	if state.NeedsReconcile {
		s.requestWSResync(ctx, "machine_mailbox_reconcile")
	}
}

func (s *Service) syncMailboxUsers(users []model.UserSpec, expectedVersion uint64, hasVersion bool) {
	if s.machineMailbox == nil {
		return
	}
	if hasVersion {
		if !s.machineMailbox.SyncUsersBaselineIfUnchanged(users, expectedVersion) {
			nlog.Core().Debug("skipping mailbox baseline sync: newer WS user update arrived during REST poll")
		}
		return
	}
	s.machineMailbox.SyncUsersBaseline(users)
}

func (s *Service) requestWSResync(ctx context.Context, reason string) {
	if s.nodeLog != nil {
		s.nodeLog.Warn("ws state may be stale, scheduling REST reconciliation", "reason", reason)
	} else {
		nlog.Core().Warn("ws state may be stale, scheduling REST reconciliation", "reason", reason)
	}
	s.resetSourceETags()
	s.pullViaAPIAsyncForce(ctx)
}

func (s *Service) wsMetrics() map[string]interface{} {
	status := monitor.Collect()
	m := s.buildMetrics(status)
	m["kernel_status"] = s.kernel.IsRunning()
	return m
}

// handleWSStatus reacts to WS connectivity changes.

// - On disconnect: record timestamp, immediately REST poll.
// - On reconnect: clear disconnect timestamp, REST poll to catch missed events.
func (s *Service) handleWSStatus(ctx context.Context, status controlplane.StatusChange) {
	if status.NeedsResync {
		s.requestWSResync(ctx, "drop_detected")
	}
	if status.Connected {
		s.metricsMu.Lock()
		s.wsDisconnectAt = time.Time{}
		s.metricsMu.Unlock()
		// Use nodeLog if available, otherwise core
		if s.nodeLog != nil {
			s.nodeLog.Info("ws connected")
		} else {
			nlog.Core().Info("ws connected")
		}
		// After reconnect, proactively pull once to ensure we haven't missed
		// any updates during the disconnection window (bypassing pull backoff
		// and queueing if a poll is already in-flight).
		s.pullViaAPIAsyncForce(ctx)
	} else {
		s.metricsMu.Lock()
		if s.wsDisconnectAt.IsZero() {
			s.wsDisconnectAt = time.Now()
		}
		s.metricsMu.Unlock()
		if s.nodeLog != nil {
			s.nodeLog.Info("ws disconnected")
		} else {
			nlog.Core().Info("ws disconnected")
		}
		// Clear global device state on disconnect
		s.kernel.ClearGlobalDevices()
		s.pullViaAPIAsyncForce(ctx)
	}
}

// wsDiscovery periodically checks WS availability:
//
//  1. REST-only mode (wsClient == nil): Re-handshake to check if panel now has
//     WS enabled. If so, create and start a WS client. This handles the case
//     where WS was not enabled at startup but enabled later.
//
//  2. WS disconnected for >10 min: Re-handshake to check if WS config changed.
//     If WS is now disabled, stop the WS client and switch to REST-only.
//     If WS config changed (different URL/channel), restart with new config.
func (s *Service) wsDiscovery(ctx context.Context) {
	if !s.source.SupportsDiscovery() {
		return
	}

	needsCheck := false
	if s.wsClient == nil {
		needsCheck = true
		nlog.Core().Debug("push discovery: no push client, checking if control plane enabled push")
	} else if !s.wsDisconnectAt.IsZero() && time.Since(s.wsDisconnectAt) > 10*time.Minute {
		needsCheck = true
		nlog.Core().Debug("push discovery: push disconnected for >10min, re-checking")
	}
	if !needsCheck {
		return
	}

	pushClient, err := s.source.Discover(ctx, s.wsMetrics, s.wsEvents, s.wsStatusCh)
	if err != nil {
		nlog.Core().Debug("push discovery failed", "error", err)
		return
	}
	if s.source.SupportsPolling() {
		s.pullViaAPIAsyncForce(ctx)
	}

	if pushClient != nil {
		if s.wsClient == nil {
			nlog.Core().Info("push discovery: control plane enabled push, creating client")
			s.metricsMu.Lock()
			s.wsClient = pushClient
			s.wsDisconnectAt = time.Time{}
			s.metricsMu.Unlock()
			s.startWSClient(ctx)
		}
	} else if s.wsClient != nil {
		nlog.Core().Info("push discovery: control plane disabled push, switching to polling")
		if s.wsCancel != nil {
			s.wsCancel()
		}
		s.metricsMu.Lock()
		s.wsClient = nil
		s.wsDisconnectAt = time.Time{}
		s.metricsMu.Unlock()
		s.wsCancel = nil
	}
}

func (s *Service) resetSourceETags() {
	if s.source == nil {
		return
	}
	if resetter, ok := s.source.(interface{ ResetETags() }); ok {
		resetter.ResetETags()
	}
}

// handleWSEvent processes data events received via WebSocket
func (s *Service) handleWSEvent(ctx context.Context, event controlplane.Event) {
	switch event.Type {
	case controlplane.EventSyncConfig:
		if event.Config == nil {
			return
		}
		newConfigHash := computeConfigHash(event.Config)
		if newConfigHash == s.lastConfigHash {
			s.wsConfigSeq++
			return
		}
		if err := validateNodeRuntime(s.cfg, s.kernel.Protocols(), event.Config); err != nil {
			nlog.Core().Warn("ws config validation failed, ignoring update", "error", err)
			return
		}
		s.resetSourceETags()
		if _, err := s.applyRemoteOverrides(ctx, event.Config); err != nil {
			nlog.Core().Warn("ws remote overrides failed, keeping previous config for retry", "error", err)
			return
		}
		// Keep nodeLog aligned whenever protocol or port changes.
		prevNodeLog := s.nodeLog
		s.nodeLog = nlog.ForNode(event.Config.Protocol, event.Config.ServerPort)
		s.metricsMu.Lock()
		prevConfig := s.lastConfig
		userCount := len(s.lastUsers)
		s.lastConfig = event.Config
		s.metricsMu.Unlock()
		prevHash := s.lastConfigHash
		s.lastConfigHash = newConfigHash
		s.nodeLog.Info(fmt.Sprintf("config update received via ws, %d users", userCount))
		if !s.applyChanges(ctx, true, false) {
			s.metricsMu.Lock()
			s.lastConfig = prevConfig
			s.metricsMu.Unlock()
			s.lastConfigHash = prevHash
			s.nodeLog = prevNodeLog
			if prevConfig != nil {
				_, _ = s.applyRemoteOverrides(ctx, prevConfig)
			}
			s.resetSourceETags()
			return
		}
		s.wsConfigSeq++

	case controlplane.EventSyncUsers:
		if event.Users == nil {
			return
		}
		s.wsUsersSeq++
		newHash := computeUserHash(event.Users)
		if newHash == s.lastUserHash {
			return
		}
		s.resetSourceETags()
		if s.nodeLog != nil {
			s.nodeLog.Info(fmt.Sprintf("users updated, %d users", len(event.Users)))
		}
		s.applyUserUpdate(ctx, event.Users, newHash)

	case controlplane.EventSyncUserDelta:
		if len(event.DeltaUsers) == 0 {
			return
		}
		s.wsUsersSeq++
		s.resetSourceETags()
		if s.nodeLog != nil {
			s.nodeLog.Info(fmt.Sprintf("users delta: %s, %d users", event.DeltaAction, len(event.DeltaUsers)))
		}
		s.applyUserDelta(ctx, event.DeltaAction, event.DeltaUsers)

	case controlplane.EventSyncDevices:
		// Sync global device state
		if event.DeviceUsers != nil {
			s.kernel.UpdateGlobalDevices(event.DeviceUsers)
		}

	default:
		nlog.Core().Debug(fmt.Sprintf("unknown ws event: %v", event.Type))
	}
}

// pullViaAPIAsync fetches config/users from the panel API in a background
// goroutine and sends the result to pullResults for the main goroutine to apply.
func (s *Service) pullViaAPIAsync(ctx context.Context) {
	s.pullViaAPIAsyncWithOptions(ctx, false)
}

// pullViaAPIAsyncForce schedules a high-priority REST reconciliation (used on
// WS connect/disconnect/drop). It bypasses pullBackoff and queues a follow-up
// pull if another poll is already in-flight so reconciliation is never dropped.
func (s *Service) pullViaAPIAsyncForce(ctx context.Context) {
	s.pullViaAPIAsyncWithOptions(ctx, true)
}

func (s *Service) pullViaAPIAsyncWithOptions(ctx context.Context, force bool) {
	if s.source == nil || !s.source.SupportsPolling() {
		return
	}
	if !force && s.pullBackoff.shouldSkip() {
		nlog.Core().Debug("skipping pull due to backoff")
		return
	}

	for !s.pullActive.CompareAndSwap(false, true) {
		if !force {
			nlog.Core().Debug("pull already in progress, skipping")
			return
		}
		s.resyncQueued.Store(true)
		// Double-check in case the in-flight pull finished right before we set
		// resyncQueued so the trigger is never lost across the Store/Load boundary.
		if !s.pullActive.Load() && s.resyncQueued.Swap(false) {
			continue
		}
		return
	}

	currentConfigHash := s.lastConfigHash
	startWSConfigSeq := s.wsConfigSeq
	startWSUsersSeq := s.wsUsersSeq
	var startMailboxConfigVersion uint64
	var startMailboxVersion uint64
	hasMailboxVersion := s.machineMailbox != nil
	if hasMailboxVersion {
		startMailboxConfigVersion = s.machineMailbox.ConfigVersion()
		startMailboxVersion = s.machineMailbox.UsersVersion()
	}

	go func() {
		defer func() {
			s.pullActive.Store(false)
			if s.resyncQueued.Swap(false) && s.resyncTriggerCh != nil {
				select {
				case s.resyncTriggerCh <- struct{}{}:
				default:
				}
			}
		}()

		snapshot, err := s.source.Poll(ctx)
		if err != nil {
			nlog.Core().Error("poll control plane failed", "error", err)
			if snapshot.Users == nil {
				s.pullBackoff.onFailure()
				return
			}
			// Partial poll result: config failed validation (its ETag was reset
			// by the control plane), while fresh users (e.g. subscription resets)
			// were fetched and must still be applied immediately.
		} else {
			s.pullBackoff.onSuccess()
		}

		result := pullResult{
			pushInterval:            snapshot.PushInterval,
			pullInterval:            snapshot.PullInterval,
			wsConfigSeq:             startWSConfigSeq,
			hasWSConfigSeq:          true,
			mailboxConfigVersion:    startMailboxConfigVersion,
			hasMailboxConfigVersion: hasMailboxVersion,
			wsUsersSeq:              startWSUsersSeq,
			hasWSUsersSeq:           true,
			mailboxUsersVersion:     startMailboxVersion,
			hasMailboxVersion:       hasMailboxVersion,
		}
		if snapshot.Config != nil {
			result.config = snapshot.Config
			result.configHash = computeConfigHash(snapshot.Config)
			if result.configHash == currentConfigHash {
				result.config = nil
			}
		}
		if snapshot.Users != nil {
			result.users = snapshot.Users
			result.userHash = computeUserHash(snapshot.Users)
		}

		select {
		case s.pullResults <- result:
		case <-ctx.Done():
		}
	}()
}

// updateIntervals dynamically resets reportTicker / pullTicker when the panel
// updates base_config intervals (unless explicitly pinned in local config.yml).
func (s *Service) updateIntervals(pushSec, pullSec int) {
	localPushPinned := s.cfg != nil && s.cfg.Node.PushInterval > 0
	localPullPinned := s.cfg != nil && s.cfg.Node.PullInterval > 0

	if !localPushPinned && pushSec > 0 {
		effPush := pushSec
		if effPush < 5 {
			effPush = 5
		}
		curPush := s.pushInterval
		if curPush < 5 {
			curPush = 5
		}
		if effPush != curPush {
			s.pushInterval = effPush
			if s.reportTicker != nil {
				s.reportTicker.Reset(time.Duration(effPush) * time.Second)
				nlog.Core().Info("push interval updated", "old_sec", curPush, "new_sec", effPush)
			}
		}
	}

	if !localPullPinned && pullSec > 0 {
		effPull := pullSec
		if effPull < 5 {
			effPull = 5
		}
		curPull := s.pullInterval
		if curPull < 5 {
			curPull = 5
		}
		if effPull != curPull {
			s.pullInterval = effPull
			if s.pullTicker != nil {
				s.pullTicker.Reset(time.Duration(effPull) * time.Second)
				nlog.Core().Info("pull interval updated", "old_sec", curPull, "new_sec", effPull)
			}
		}
	}
}

// applyPullResult processes the result of an async pullViaAPI on the main goroutine.
func (s *Service) applyPullResult(ctx context.Context, result pullResult) {
	s.updateIntervals(result.pushInterval, result.pullInterval)

	configChanged := false

	var (
		prevConfig  *model.NodeSpec
		prevHash    string
		prevNodeLog *nlog.NodeLog
		configSet   bool
	)

	// Guard against stale in-flight REST polls clobbering newer real-time WS
	// config updates that arrived while Poll() was running.
	if result.config != nil {
		staleConfig := false
		if result.hasMailboxConfigVersion && s.machineMailbox != nil && s.machineMailbox.ConfigVersion() != result.mailboxConfigVersion {
			staleConfig = true
		}
		if result.hasWSConfigSeq && s.wsConfigSeq != result.wsConfigSeq {
			staleConfig = true
		}
		if staleConfig {
			nlog.Core().Debug("ignoring stale REST config snapshot: newer WS config update arrived during poll")
			s.resetSourceETags()
			result.config = nil
		}
	}

	if result.config != nil && result.configHash == s.lastConfigHash {
		result.config = nil
	}

	if result.config != nil {
		if err := validateNodeRuntime(s.cfg, s.kernel.Protocols(), result.config); err != nil {
			nlog.Core().Warn("runtime config validation failed", "error", err)
			s.resetSourceETags()
			result.config = nil
		} else if _, err := s.applyRemoteOverrides(ctx, result.config); err != nil {
			nlog.Core().Warn("poll remote overrides failed, keeping previous config for retry", "error", err)
			s.resetSourceETags()
			result.config = nil
		} else {
			configChanged = true
			configSet = true
			// Update node logger whenever protocol or port changes.
			prevNodeLog = s.nodeLog
			s.nodeLog = nlog.ForNode(result.config.Protocol, result.config.ServerPort)
			s.metricsMu.Lock()
			prevConfig = s.lastConfig
			userCount := len(s.lastUsers)
			s.lastConfig = result.config
			s.metricsMu.Unlock()
			prevHash = s.lastConfigHash
			s.lastConfigHash = result.configHash
			s.nodeLog.Info(fmt.Sprintf("config update received via poll, %d users", userCount))
		}
	}

	// Guard against stale in-flight REST polls clobbering newer real-time WS
	// user updates (such as subscription resets) that arrived while Poll() was
	// running.
	if result.users != nil {
		staleUsers := false
		if result.hasMailboxVersion && s.machineMailbox != nil && s.machineMailbox.UsersVersion() != result.mailboxUsersVersion {
			staleUsers = true
		}
		if result.hasWSUsersSeq && s.wsUsersSeq != result.wsUsersSeq {
			staleUsers = true
		}
		if staleUsers {
			nlog.Core().Debug("ignoring stale REST user snapshot: newer WS user update arrived during poll")
			s.resetSourceETags()
			result.users = nil
		}
	}

	var (
		usersChanged bool
		prevUsers    []model.UserSpec
		prevUserHash string
	)
	if result.users != nil {
		usersChanged = result.userHash != s.lastUserHash

		if usersChanged && !configChanged {
			if s.applyUserUpdate(ctx, result.users, result.userHash) {
				s.syncMailboxUsers(result.users, result.mailboxUsersVersion, result.hasMailboxVersion)
			} else {
				s.resetSourceETags()
			}
		} else if usersChanged {
			prevUsers, prevUserHash = s.prepareUserState(result.users)
		} else if !configChanged {
			// Keep Machine mode NodeMailbox baseline authoritative when no newer
			// WS user update arrived during the poll.
			s.syncMailboxUsers(result.users, result.mailboxUsersVersion, result.hasMailboxVersion)
		}
	}

	if configChanged {
		if s.applyChanges(ctx, true, false) {
			if result.users != nil {
				s.syncMailboxUsers(result.users, result.mailboxUsersVersion, result.hasMailboxVersion)
			}
		} else {
			if configSet {
				s.metricsMu.Lock()
				s.lastConfig = prevConfig
				s.metricsMu.Unlock()
				s.lastConfigHash = prevHash
				s.nodeLog = prevNodeLog
				if prevConfig != nil {
					_, _ = s.applyRemoteOverrides(ctx, prevConfig)
				}
				s.resetSourceETags()
			}
			if usersChanged {
				// Restore pre-poll user state first and apply the new user set
				// to the still-running kernel so user/UUID changes (especially
				// subscription resets) are never silently lost on config reload failure.
				s.restoreUserState(prevUsers, prevUserHash)
				if s.applyUserUpdate(ctx, result.users, result.userHash) {
					s.syncMailboxUsers(result.users, result.mailboxUsersVersion, result.hasMailboxVersion)
				} else {
					s.resetSourceETags()
				}
			}
		}
	}
}

// ─── User state helpers ─────────────────────────────────────────────────────

func (s *Service) updateUserState(users []model.UserSpec) {
	if users == nil {
		users = []model.UserSpec{}
	}
	_, _ = s.prepareUserState(users)
}

func (s *Service) prepareUserState(users []model.UserSpec) (prevUsers []model.UserSpec, prevHash string) {
	if users == nil {
		users = []model.UserSpec{}
	}

	s.metricsMu.RLock()
	prevUsers = append([]model.UserSpec(nil), s.lastUsers...)
	s.metricsMu.RUnlock()
	prevHash = s.lastUserHash

	s.limiter.UpdateUsers(users)
	s.speedTracker.UpdateBuckets()

	s.metricsMu.Lock()
	s.lastUsers = append([]model.UserSpec(nil), users...)
	s.metricsMu.Unlock()
	s.lastUserHash = computeUserHash(users)
	return prevUsers, prevHash
}

func (s *Service) restoreUserState(users []model.UserSpec, hash string) {
	if users == nil {
		users = []model.UserSpec{}
	}
	s.limiter.UpdateUsers(users)
	s.speedTracker.UpdateBuckets()
	s.metricsMu.Lock()
	s.lastUsers = append([]model.UserSpec(nil), users...)
	s.metricsMu.Unlock()
	s.lastUserHash = hash
}

// startKernel starts (or restarts) the kernel with the given config/users and
// records the successfully applied state. Returns false on error.
func (s *Service) startKernel(nc *model.NodeSpec, users []model.UserSpec) bool {
	if err := s.kernel.Start(nc, users); err != nil {
		nlog.Core().Error("failed to start kernel", "error", err)
		return false
	}

	s.appliedState.Config = nc
	s.appliedState.Users = users

	// Initialize node logger on first successful start
	if s.nodeLog == nil {
		s.nodeLog = nlog.ForNode(nc.Protocol, nc.ServerPort)
	}
	s.speedTracker.SetLogCallback(func(msg string) {
		fullMsg := fmt.Sprintf("speedtracker: %s active_limiters=%d", msg, s.speedTracker.LimitedUserCount())
		s.nodeLog.Info(fullMsg)
	})
	s.nodeLog.Info(fmt.Sprintf("started, %d users", len(users)))
	return true
}

// ensureRunning starts the kernel if it is not running and there are users +
// config available. Returns true if the kernel is running afterwards.
func (s *Service) ensureRunning() bool {
	if s.kernel.IsRunning() {
		return true
	}
	if len(s.lastUsers) > 0 && s.lastConfig != nil {
		return s.startKernel(s.lastConfig, s.lastUsers)
	}
	return false
}

// ─── User update entry points ───────────────────────────────────────────────

// applyUserUpdate replaces the full user set and hot-swaps the kernel.
// Called from WS sync.users and REST polling. Returns true if the new user
// state was committed (or no kernel start is needed yet), false if rolled back.
func (s *Service) applyUserUpdate(ctx context.Context, users []model.UserSpec, newHash string) bool {
	if len(users) == 0 {
		s.updateUserState(users)
		if newHash != "" {
			s.lastUserHash = newHash
		}
		if s.kernel.IsRunning() {
			s.kernel.Stop()
		}
		s.appliedState.Users = nil
		if s.nodeLog != nil {
			s.nodeLog.Info("users cleared, kernel stopped")
		}
		return true
	}

	if !s.kernel.IsRunning() {
		prevUsers, prevHash := s.prepareUserState(users)
		if newHash != "" {
			s.lastUserHash = newHash
		}
		if s.lastConfig != nil {
			if !s.startKernel(s.lastConfig, users) {
				s.restoreUserState(prevUsers, prevHash)
				return false
			}
		}
		return true
	}

	prevUsers, prevHash := s.prepareUserState(users)
	added, removed, err := s.kernel.UpdateUsers(users)
	if err != nil {
		nlog.Core().Warn(fmt.Sprintf("UpdateUsers failed, restarting kernel: %v", err))
		if !s.startKernel(s.lastConfig, users) {
			s.restoreUserState(prevUsers, prevHash)
			return false
		}
		return true
	}
	if newHash != "" {
		s.lastUserHash = newHash
	}
	s.appliedState.Users = append([]model.UserSpec(nil), users...)
	if s.nodeLog != nil && (added > 0 || removed > 0) {
		s.nodeLog.Info(fmt.Sprintf("users updated: +%d -%d", added, removed))
	}
	return true
}

// applyUserDelta applies an incremental user change (add or remove) directly
// via the kernel's atomic user API. Limiter state is prepared before mutating
// the kernel so newly admitted connections immediately observe updated limits.
func (s *Service) applyUserDelta(ctx context.Context, action string, deltaUsers []model.UserSpec) {
	switch action {
	case "add":
		// Defensive check for empty or nil deltaUsers
		if len(deltaUsers) == 0 {
			return
		}
		merged := mergeUsers(s.lastUsers, deltaUsers)

		if !s.kernel.IsRunning() {
			prevUsers, prevHash := s.prepareUserState(merged)
			if s.lastConfig != nil {
				if !s.startKernel(s.lastConfig, merged) {
					s.restoreUserState(prevUsers, prevHash)
				}
			}
			return
		}

		prevUsers, prevHash := s.prepareUserState(merged)
		added, err := s.kernel.AddUsers(deltaUsers)
		if err != nil {
			nlog.Core().Warn(fmt.Sprintf("AddUsers failed: %v, falling back to UpdateUsers", err))
			if _, _, err := s.kernel.UpdateUsers(merged); err != nil {
				nlog.Core().Error(fmt.Sprintf("UpdateUsers fallback failed: %v", err))
				s.restoreUserState(prevUsers, prevHash)
				return
			}
		}
		s.appliedState.Users = append([]model.UserSpec(nil), merged...)
		if s.nodeLog != nil && added > 0 {
			s.nodeLog.Info(fmt.Sprintf("users added: +%d", added))
		}

	case "remove":
		// Defensive check for empty or nil deltaUsers
		if len(deltaUsers) == 0 {
			return
		}
		filtered := subtractUsers(s.lastUsers, deltaUsers)

		if !s.kernel.IsRunning() {
			s.updateUserState(filtered)
			return
		}

		prevUsers, prevHash := s.prepareUserState(filtered)
		removed, err := s.kernel.RemoveUsers(deltaUsers)
		if err != nil {
			nlog.Core().Warn(fmt.Sprintf("RemoveUsers failed: %v, falling back to UpdateUsers", err))
			if _, _, err := s.kernel.UpdateUsers(filtered); err != nil {
				nlog.Core().Error(fmt.Sprintf("UpdateUsers fallback failed: %v", err))
				s.restoreUserState(prevUsers, prevHash)
				return
			}
		}
		if len(filtered) == 0 {
			s.appliedState.Users = nil
		} else {
			s.appliedState.Users = append([]model.UserSpec(nil), filtered...)
		}
		if s.nodeLog != nil && removed > 0 {
			s.nodeLog.Info(fmt.Sprintf("users removed: -%d", removed))
		}

	default:
		nlog.Core().Warn(fmt.Sprintf("unknown user delta action: %s", action))
	}
}

// mergeUsers overlays deltaUsers onto base (keyed by ID). New users are
// appended, existing users have their properties overwritten.
func mergeUsers(base, delta []model.UserSpec) []model.UserSpec {
	// Handle nil slices
	if base == nil {
		base = []model.UserSpec{}
	}
	if delta == nil {
		return base
	}

	m := make(map[int]model.UserSpec, len(base))
	for _, u := range base {
		m[u.ID] = u
	}
	for _, u := range delta {
		m[u.ID] = u
	}
	out := make([]model.UserSpec, 0, len(m))
	for _, u := range m {
		out = append(out, u)
	}
	return out
}

// subtractUsers returns base with all users in delta removed.
func subtractUsers(base, delta []model.UserSpec) []model.UserSpec {
	if base == nil {
		return nil
	}
	if delta == nil || len(delta) == 0 {
		return base
	}
	removeSet := make(map[int]struct{}, len(delta))
	for _, u := range delta {
		removeSet[u.ID] = struct{}{}
	}
	out := make([]model.UserSpec, 0, len(base))
	for _, u := range base {
		if _, ok := removeSet[u.ID]; !ok {
			out = append(out, u)
		}
	}
	return out
}

// applyChanges applies config changes to the kernel. User-only changes are
// handled by applyUserUpdate/applyUserDelta directly via the atomic user API.
// Returns true if the desired state was applied successfully (or no kernel start
// was needed yet), and false if kernel reload/start failed.
func (s *Service) applyChanges(ctx context.Context, configChanged, usersChanged bool) bool {
	if !configChanged {
		return true
	}

	if s.lastConfig == nil || len(s.lastUsers) == 0 {
		if len(s.lastUsers) == 0 {
			s.kernel.Stop()
			s.appliedState.Users = nil
		}
		return true
	}

	// If config changed, delegate to kernel.Reload.
	if configChanged && s.kernel.IsRunning() {
		if err := s.kernel.Reload(s.lastConfig, s.lastUsers); err != nil {
			// Xray.Reload already rolls back to the previous healthy instance
			// when hot-reload fails. Do not call startKernel again while the
			// rolled-back kernel is still running, or we would tear down the
			// healthy old instance and fail a second time with the same config.
			if s.kernel.IsRunning() {
				nlog.Core().Warn(fmt.Sprintf("reload failed, keeping rolled-back kernel running: %v", err))
				return false
			}
			nlog.Core().Warn(fmt.Sprintf("reload failed and kernel stopped, restarting: %v", err))
			return s.startKernel(s.lastConfig, s.lastUsers)
		}
		s.appliedState.Config = s.lastConfig
		s.appliedState.Users = s.lastUsers
		if s.nodeLog != nil {
			s.nodeLog.Info(fmt.Sprintf("config hot-reloaded, %d users", len(s.lastUsers)))
		}
		return true
	}
	return s.startKernel(s.lastConfig, s.lastUsers)
}

func (s *Service) trackAndEnforce(ctx context.Context) {
	if !s.kernel.IsRunning() {
		return
	}

	traffic, aliveIPs, connCount, err := s.kernel.GetUserTraffic(ctx)
	if err != nil {
		nlog.Core().Debug("get user traffic failed", "error", err)
		return
	}

	s.tracker.Process(traffic, aliveIPs, connCount)

	// Only log stats if there's actual traffic or connections
	if connCount > 0 || len(traffic) > 0 {
		if s.nodeLog != nil {
			s.nodeLog.Debug(fmt.Sprintf("tracker: %d conns, %d users online", connCount, len(traffic)))
		} else {
			nlog.TrackerStats(connCount, len(traffic))
		}
	}
}

// pushReportAsync sends the report in a background goroutine so the select
// loop is never blocked by slow HTTP. Only one push runs at a time.
func (s *Service) pushReportAsync() {
	if !s.sink.SupportsReporting() {
		return
	}
	if !s.pushActive.CompareAndSwap(false, true) {
		nlog.Core().Debug("push already in progress, skipping")
		return
	}
	if s.pushBackoff.shouldSkip() {
		nlog.Core().Debug("skipping report due to backoff")
		s.pushActive.Store(false)
		return
	}

	traffic := s.tracker.FlushTraffic()
	aliveIPs := s.tracker.FlushAliveIPs()
	online := s.tracker.CurrentOnline()
	status := monitor.Collect()
	metrics := s.buildMetrics(status)
	metrics["kernel_status"] = s.kernel.IsRunning()

	go func() {
		defer s.pushActive.Store(false)
		if err := s.sink.Report(controlplane.ReportPayload{Traffic: traffic, Alive: aliveIPs, Online: online, CPU: status.CPU, Mem: [2]uint64{status.MemTotal, status.MemUsed}, Swap: [2]uint64{status.SwapTotal, status.SwapUsed}, Disk: [2]uint64{status.DiskTotal, status.DiskUsed}, Metrics: metrics}); err != nil {
			nlog.Core().Warn("failed to push report", "error", err)
			if len(traffic) > 0 {
				s.tracker.RestoreTraffic(traffic)
			}
			if len(aliveIPs) > 0 {
				s.tracker.RestoreAliveIPs(aliveIPs)
			}
			s.pushBackoff.onFailure()
			return
		}
		s.pushBackoff.onSuccess()
		nlog.ReportPushed(len(traffic), len(online))
	}()
}

// pushReportSync is used only during shutdown to send final data with a
// bounded timeout so a slow/unreachable panel never blocks node teardown.
func (s *Service) pushReportSync() {
	if s.sink == nil || !s.sink.SupportsReporting() {
		return
	}
	traffic := s.tracker.FlushTraffic()
	aliveIPs := s.tracker.FlushAliveIPs()
	online := s.tracker.CurrentOnline()
	status := monitor.Collect()
	metrics := s.buildMetrics(status)
	metrics["kernel_status"] = s.kernel.IsRunning()

	payload := controlplane.ReportPayload{
		Traffic: traffic,
		Alive:   aliveIPs,
		Online:  online,
		CPU:     status.CPU,
		Mem:     [2]uint64{status.MemTotal, status.MemUsed},
		Swap:    [2]uint64{status.SwapTotal, status.SwapUsed},
		Disk:    [2]uint64{status.DiskTotal, status.DiskUsed},
		Metrics: metrics,
	}

	done := make(chan error, 1)
	go func() {
		done <- s.sink.Report(payload)
	}()

	timer := time.NewTimer(finalReportTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			nlog.Core().Warn("failed to push final report", "error", err)
		}
	case <-timer.C:
		nlog.Core().Warn("final report timed out, continuing shutdown", "timeout", finalReportTimeout)
	}
}

// buildMetrics aggregates node-level metrics to be reported to the panel.
// This includes active connections, per-core CPU, GC stats, API call stats,
// WebSocket status, and limiter hit counts.
func (s *Service) buildMetrics(status monitor.Status) map[string]interface{} {
	s.metricsMu.RLock()
	lastUsers := s.lastUsers
	wsClient := s.wsClient
	s.metricsMu.RUnlock()

	m := make(map[string]interface{})
	online := s.tracker.CurrentOnline()

	m["uptime"] = status.Uptime
	m["goroutines"] = status.Goroutines

	// Active connections (last measured during tracker.Process()).
	m["active_connections"] = s.tracker.ActiveConnections()
	m["total_connections"] = s.tracker.TotalConnections()
	m["active_users"] = len(online)
	m["total_users"] = len(lastUsers)

	// Speed
	m["inbound_speed"] = s.tracker.InboundSpeed()
	m["outbound_speed"] = s.tracker.OutboundSpeed()

	// Per-core CPU usage (if available).
	if len(status.CPUPerCore) > 0 {
		m["cpu_per_core"] = status.CPUPerCore
	}

	m["load"] = map[string]interface{}{
		"load1":  status.Load1,
		"load5":  status.Load5,
		"load15": status.Load15,
	}

	// Speed Limiter metrics
	m["speed_limiter"] = map[string]interface{}{
		"has_limits":    s.speedTracker.HasLimits(),
		"limited_users": s.speedTracker.LimitedUserCount(),
	}

	// GC metrics.
	m["gc"] = map[string]interface{}{
		"num_gc":        status.NumGC,
		"last_pause_ms": status.LastPauseMS,
	}

	// API metrics.
	api := s.source.Metrics()
	m["api"] = map[string]interface{}{
		"success": api.Success,
		"failure": api.Failure,
	}

	// WebSocket status.
	wsEnabled := wsClient != nil
	wsConnected := wsEnabled && wsClient.IsConnected()
	m["ws"] = map[string]interface{}{
		"enabled":   wsEnabled,
		"connected": wsConnected,
	}

	// Limiter metrics.
	lm := s.limiter.SnapshotMetrics()
	m["limits"] = map[string]interface{}{
		"device_limit_events": lm.DeviceLimitEvents,
		"speed_limited_users": s.speedTracker.LimitedUserCount(),
	}

	return m
}

// computeConfigHash returns a deterministic hash of the node config.
// It uses JSON marshaling to ensure all fields are captured, ensuring that
// any configuration change correctly triggers a kernel reload.
func computeConfigHash(cfg *model.NodeSpec) string {
	if cfg == nil {
		return ""
	}
	h := sha256.New()
	// We marshal the entire config to be safe. Node config updates are low-frequency,
	// so the robustness of capturing all fields outweighs the micro-performance of manual hashing.
	data, _ := json.Marshal(cfg)
	h.Write(data)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// computeUserHash returns a deterministic hash of the user list for change detection.
// Uses direct byte encoding instead of binary.Write to avoid reflection overhead.
func computeUserHash(users []model.UserSpec) string {
	sorted := make([]model.UserSpec, len(users))
	copy(sorted, users)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })

	h := sha256.New()
	var buf [8]byte
	for _, u := range sorted {
		binary.LittleEndian.PutUint64(buf[:], uint64(u.ID))
		h.Write(buf[:])
		io.WriteString(h, u.UUID)
		binary.LittleEndian.PutUint64(buf[:], uint64(u.SpeedLimit))
		h.Write(buf[:])
		binary.LittleEndian.PutUint64(buf[:], uint64(u.DeviceLimit))
		h.Write(buf[:])
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// ─── Device management ──────────────────────────────────────────────────

// sendDeviceBatch reports local device snapshot to panel via WS.
func (s *Service) sendDeviceBatch() {
	if s.wsClient == nil || !s.wsClient.IsConnected() {
		return
	}

	devices := s.tracker.FlushAliveIPs()
	// FlushAliveIPs returns nil if no changes since last flush
	if devices == nil {
		nlog.Core().Debug("device snapshot unchanged, skipping")
		return
	}
	s.sink.ReportDevices(s.wsClient, devices)
	nlog.Core().Debug("device snapshot sent", "users", len(devices))
}

// reportDevices periodically reports device snapshot to panel.
func (s *Service) reportDevices() {
	s.sendDeviceBatch()
}

// ─── Runtime validation ─────────────────────────────────────────────────

func validateNodeRuntime(cfg *config.Config, kcfgSupported []string, spec *model.NodeSpec) error {
	if spec == nil {
		return fmt.Errorf("node spec is nil")
	}
	if !containsString(kcfgSupported, spec.Protocol) {
		return fmt.Errorf("protocol %q is not supported by kernel %q", spec.Protocol, cfgKernelType(cfg))
	}
	if err := validateProtocolRequirements(spec, cfgKernelType(cfg)); err != nil {
		return err
	}
	return nil
}

func validateProtocolRequirements(spec *model.NodeSpec, kernelType string) error {
	switch spec.Protocol {
	case "vless":
		if spec.TLS != 2 {
			return fmt.Errorf("protocol %q only supports REALITY (tls=2)", spec.Protocol)
		}
		return validateRealityRequirements(spec, kernelType)
	case "shadowsocks":
		return validateShadowsocksRequirements(spec)
	default:
		return fmt.Errorf("protocol %q is not supported (only vless REALITY and shadowsocks)", spec.Protocol)
	}
}

func validateShadowsocksRequirements(spec *model.NodeSpec) error {
	cipher := strings.ToLower(strings.TrimSpace(spec.Cipher))
	if cipher == "" {
		return fmt.Errorf("shadowsocks requires cipher")
	}
	switch cipher {
	case "2022-blake3-chacha20-poly1305":
		return fmt.Errorf("shadowsocks cipher %q does not support multi-user mode in xray-core; use 2022-blake3-aes-128-gcm or 2022-blake3-aes-256-gcm", spec.Cipher)
	case "2022-blake3-aes-128-gcm", "2022-blake3-aes-256-gcm":
		if strings.TrimSpace(spec.ServerKey) == "" {
			return fmt.Errorf("shadowsocks %s requires server_key", cipher)
		}
		return nil
	case "aes-128-gcm", "aead_aes_128_gcm",
		"aes-256-gcm", "aead_aes_256_gcm",
		"chacha20-ietf-poly1305", "chacha20-poly1305", "aead_chacha20_poly1305",
		"xchacha20-ietf-poly1305", "xchacha20-poly1305", "aead_xchacha20_poly1305":
		return nil
	default:
		return fmt.Errorf("unsupported shadowsocks cipher %q", spec.Cipher)
	}
}

func validateRealityRequirements(spec *model.NodeSpec, _ string) error {
	network := strings.ToLower(strings.TrimSpace(spec.Network))
	switch network {
	case "", "tcp", "raw", "xhttp", "splithttp", "grpc":
	default:
		return fmt.Errorf("reality tls only supports tcp/raw, xhttp/splithttp, or grpc transport (got %q)", spec.Network)
	}
	if spec.TLSSettings == nil {
		return fmt.Errorf("reality tls requires tls_settings")
	}
	privateKey := strings.TrimSpace(stringValue(spec.TLSSettings["private_key"]))
	serverName := strings.TrimSpace(stringValue(spec.TLSSettings["server_name"]))
	dest := strings.TrimSpace(stringValue(spec.TLSSettings["dest"]))
	target := strings.TrimSpace(stringValue(spec.TLSSettings["target"]))
	hasServerNames := hasNonEmptyStringSlice(spec.TLSSettings["server_names"])
	if privateKey == "" {
		return fmt.Errorf("reality tls requires tls_settings.private_key")
	}
	if serverName == "" && !hasServerNames {
		if dest == "" && target == "" {
			return fmt.Errorf("reality tls requires tls_settings.server_name or tls_settings.dest")
		}
		if extractRealityHost(target) == "" && extractRealityHost(dest) == "" {
			return fmt.Errorf("reality tls requires tls_settings.server_name or a hostname in tls_settings.dest")
		}
	}
	return nil
}

func extractRealityHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "@") {
		return ""
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		return strings.TrimSpace(host)
	}
	// Bare numeric port (e.g. "443") has no hostname.
	allDigits := true
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return ""
	}
	return s
}

func hasNonEmptyStringSlice(v any) bool {
	switch items := v.(type) {
	case string:
		return strings.TrimSpace(items) != ""
	case []string:
		for _, item := range items {
			if strings.TrimSpace(item) != "" {
				return true
			}
		}
	case []any:
		for _, item := range items {
			if item != nil && strings.TrimSpace(fmt.Sprintf("%v", item)) != "" {
				return true
			}
		}
	}
	return false
}

func cfgKernelType(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(cfg.Kernel.Type))
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func stringValue(v any) string {
	switch value := v.(type) {
	case string:
		return value
	default:
		return ""
	}
}
