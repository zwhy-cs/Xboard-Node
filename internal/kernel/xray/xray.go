package xray

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/uuid"
	xrayCore "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/inbound"
	"github.com/xtls/xray-core/features/stats"
	"github.com/xtls/xray-core/infra/conf/serial"
	xrayProxy "github.com/xtls/xray-core/proxy"
	"github.com/xtls/xray-core/proxy/shadowsocks"
	ss2022 "github.com/xtls/xray-core/proxy/shadowsocks_2022"
	"github.com/xtls/xray-core/proxy/vless"
	"golang.org/x/time/rate"

	_ "github.com/xtls/xray-core/main/distro/all"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/kernel/geodata"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/nlog"
)

const (
	// drainTimeout is how long Stop waits for in-flight connections to finish
	// before hard-killing the instance. Skipped during hot-reload for speed.
	drainTimeout = 5 * time.Second
	// startTimeout caps how long instance.Start() may block.
	startTimeout = 30 * time.Second
)

// Xray implements kernel.Kernel by embedding upstream xtls/xray-core as a Go library.
//
// Lifecycle:  Start  →  running  →  Stop / Reload
//
// Lock discipline:
//   - mu is held only for brief field swaps (microseconds).
//   - instance.Start() and instance.Close() run OUTSIDE the lock.
//   - running (atomic) gates fast-path checks in IsRunning / GetConnections.
type Xray struct {
	cfg config.KernelConfig

	// mu protects instance, limitDispatcher, users, protocol, inboundTag,
	// lastKernelHash, and cumTraffic. Never held during slow I/O.
	mu              sync.Mutex
	instance        *xrayCore.Instance
	limitDispatcher *LimitDispatcher
	users           []model.UserSpec
	nodeConfig      *model.NodeSpec
	protocol        string
	inboundTag      string
	lastKernelHash  string
	cumTraffic      map[int][2]int64
	speedLimitFunc  func(string) *rate.Limiter

	// running is set after a successful Start and cleared before shutdown.
	// Atomic so IsRunning / GetConnections never block.
	running atomic.Bool

	// Optional test hooks (nil in production).
	userManagerOverride xrayProxy.UserManager
	rebuildFn           func(*model.NodeSpec, []model.UserSpec) error
}

func New(cfg config.KernelConfig) *Xray {
	return &Xray{
		cfg:        cfg,
		cumTraffic: make(map[int][2]int64),
	}
}

func (x *Xray) Name() string { return "xray" }

func (x *Xray) Capabilities() kernel.Capabilities {
	return kernel.Capabilities{
		PerUserSpeedLimit:    true,
		DeviceLimit:          true,
		BuiltInTrafficStats:  true,
		AliveIPTracking:      true,
		ForceCloseConnection: false,
		ForceCloseUser:       true,
	}
}

func (x *Xray) Protocols() []string {
	return []string{
		"vless", "shadowsocks",
	}
}

// ─── Lifecycle ──────────────────────────────────────────────────────────────

// Start builds a new xray-core instance and atomically replaces the old
// one. The new configuration is parsed and instantiated BEFORE touching the
// running instance so invalid configs never disrupt active service.
//
// When replacing an existing instance on the same port or switching protocol,
// the old instance is closed immediately before starting the new listener so
// SO_REUSEPORT never routes fresh connections to stale config and UDP/QUIC
// binds never collide with "address already in use". If starting the new
// instance fails after stopping the old one, Start attempts to roll back.
func (x *Xray) Start(nodeConfig *model.NodeSpec, users []model.UserSpec) error {
	// ── Phase 1: Build and validate config (no shared state) ────────────
	x.ensureGeoData(nodeConfig)

	effectiveCfg := x.cfg
	effectiveCfg.LogLevel = fixedXrayLogLevel

	data, err := marshalConfig(effectiveCfg, nodeConfig, users)
	if err != nil {
		return err
	}

	pbConfig, err := loadJSONConfigWithAssetDir(data, x.cfg.GeoDataDir)
	if err != nil {
		return fmt.Errorf("parse xray config: %w", err)
	}

	// ── Phase 2: Create new instance (global lock for LD capture) ───────
	xrayCreationMu.Lock()
	globalLimitDispatcher.Store(nil)
	inst, err := xrayCore.New(pbConfig)
	ld := globalLimitDispatcher.Swap(nil)
	xrayCreationMu.Unlock()
	if err != nil {
		return fmt.Errorf("create xray: %w", err)
	}

	// Snapshot existing state to decide whether the old listener must be
	// released before binding the new one.
	x.mu.Lock()
	old := x.instance
	oldLD := x.limitDispatcher
	oldConfig := x.nodeConfig
	oldUsers := append([]model.UserSpec(nil), x.users...)
	fn := x.speedLimitFunc
	samePortOrProto := old != nil && oldConfig != nil &&
		(oldConfig.ServerPort == nodeConfig.ServerPort || oldConfig.Protocol != nodeConfig.Protocol)
	if samePortOrProto && old != nil {
		// Harvest unread stats from the old instance before closing it so
		// hot-reload never loses traffic accumulated since the last tick.
		x.harvestStatsLocked(old, oldUsers)
	}
	x.mu.Unlock()

	// Pre-populate dispatcher policy and rate limiter callback BEFORE starting
	// the new listener so the very first accepted connection is gated properly.
	applyDispatcherConfig(ld, nodeConfig.Protocol, nodeConfig, users, fn)

	if samePortOrProto {
		// Release the old listener synchronously so the new config takes
		// effect immediately on the same port without SO_REUSEPORT split-brain
		// or UDP/QUIC port conflicts.
		closeOldImmediate(old, oldLD)
		x.mu.Lock()
		x.harvestStatsLocked(old, oldUsers)
		x.mu.Unlock()
		old = nil
		oldLD = nil
	}

	// ── Phase 3: Start new (no lock, potentially slow) ──────────────────
	if err := startWithTimeout(inst, startTimeout); err != nil {
		inst.Close()
		if samePortOrProto && oldConfig != nil {
			nlog.Core().Warn("xray: new instance failed to start after releasing port, attempting rollback", "error", err)
			if rbErr := x.rollbackStart(oldConfig, oldUsers); rbErr != nil {
				nlog.Core().Error("xray: rollback failed", "error", rbErr)
				x.mu.Lock()
				x.instance = nil
				x.limitDispatcher = nil
				x.running.Store(false)
				x.mu.Unlock()
			}
		}
		return err
	}

	// ── Phase 4: Swap old → new (brief kernel lock) ─────────────────────
	x.mu.Lock()
	if old != nil {
		x.harvestStatsLocked(old, oldUsers)
	}
	x.instance = inst
	x.limitDispatcher = ld
	x.users = append([]model.UserSpec(nil), users...)
	x.nodeConfig = nodeConfig
	x.protocol = nodeConfig.Protocol
	x.inboundTag = nodeConfig.Protocol + "-in"
	if x.cumTraffic == nil {
		x.cumTraffic = make(map[int][2]int64)
	}
	x.lastKernelHash = kernel.ComputeHash(nodeConfig, users)
	latestFn := x.speedLimitFunc
	x.running.Store(true)
	x.mu.Unlock()

	// ── Phase 5: Release old listener immediately (port changed) ────────
	// New listener is already live; closing old synchronously prevents port
	// collisions on rapid back-and-forth port edits.
	if !samePortOrProto && old != nil {
		closeOldImmediate(old, oldLD)
		x.mu.Lock()
		x.harvestStatsLocked(old, oldUsers)
		x.mu.Unlock()
	}

	if ld != nil && latestFn != nil {
		ld.SetSpeedLimitFunc(latestFn)
	}

	nlog.Core().Info("xray started",
		"users", len(users),
		"protocol", nodeConfig.Protocol,
		"port", nodeConfig.ServerPort,
	)
	return nil
}

func (x *Xray) rollbackStart(nodeConfig *model.NodeSpec, users []model.UserSpec) error {
	effectiveCfg := x.cfg
	effectiveCfg.LogLevel = fixedXrayLogLevel
	data, err := marshalConfig(effectiveCfg, nodeConfig, users)
	if err != nil {
		return err
	}
	pbConfig, err := loadJSONConfigWithAssetDir(data, x.cfg.GeoDataDir)
	if err != nil {
		return err
	}
	xrayCreationMu.Lock()
	globalLimitDispatcher.Store(nil)
	inst, err := xrayCore.New(pbConfig)
	ld := globalLimitDispatcher.Swap(nil)
	xrayCreationMu.Unlock()
	if err != nil {
		return err
	}
	x.mu.Lock()
	fn := x.speedLimitFunc
	x.mu.Unlock()
	applyDispatcherConfig(ld, nodeConfig.Protocol, nodeConfig, users, fn)
	if err := startWithTimeout(inst, startTimeout); err != nil {
		inst.Close()
		return err
	}
	x.mu.Lock()
	latestFn := x.speedLimitFunc
	x.instance = inst
	x.limitDispatcher = ld
	x.running.Store(true)
	x.mu.Unlock()
	if ld != nil && latestFn != nil {
		ld.SetSpeedLimitFunc(latestFn)
	}
	return nil
}

// Reload updates dispatcher limits and handles configuration changes.
// Since Xray does not support granular inbound reconstruction without an
// instance restart for most transport/REALITY settings, it triggers a full
// restart if any kernel-affecting fields (hash mismatch) have changed.
func (x *Xray) Reload(nodeConfig *model.NodeSpec, users []model.UserSpec) error {
	newHash := kernel.ComputeHash(nodeConfig, users)

	x.mu.Lock()
	same := x.lastKernelHash == newHash
	if same {
		x.users = append([]model.UserSpec(nil), users...)
		x.mu.Unlock()
		x.updateDispatcherLimits(users)
		nlog.Core().Debug("xray: limits updated, kernel configuration unchanged")
		return nil
	}
	x.mu.Unlock()

	nlog.Core().Info("xray: configuration changed, performing full restart")
	return x.Start(nodeConfig, users)
}

// Stop gracefully shuts down the kernel, draining active connections first.
func (x *Xray) Stop() {
	x.running.Store(false)

	x.mu.Lock()
	inst := x.instance
	ld := x.limitDispatcher
	users := append([]model.UserSpec(nil), x.users...)
	if inst != nil {
		x.harvestStatsLocked(inst, users)
	}
	x.instance = nil
	x.limitDispatcher = nil
	x.mu.Unlock()

	if ld != nil {
		drainConns(ld, drainTimeout)
	}
	closeOldImmediate(inst, ld)
	if inst != nil {
		x.mu.Lock()
		x.harvestStatsLocked(inst, users)
		x.mu.Unlock()
	}
}

func (x *Xray) IsRunning() bool { return x.running.Load() }

// ─── Observability ──────────────────────────────────────────────────────────

// GetUserTraffic returns per-user cumulative traffic from xray's built-in
// stats pipeline and connection state from the admission dispatcher when
// available.
func (x *Xray) GetUserTraffic(_ context.Context) (traffic map[int][2]int64, aliveIPs map[int]map[string]bool, connCount int, err error) {
	if !x.running.Load() {
		return nil, nil, 0, nil
	}

	x.mu.Lock()
	ld := x.limitDispatcher
	traffic, err = x.aggregateStats()
	x.mu.Unlock()
	if err != nil {
		return nil, nil, 0, err
	}

	if ld != nil {
		aliveIPs, connCount = ld.GetConnectionState()
	}
	return traffic, aliveIPs, connCount, nil
}

func (x *Xray) CloseConnection(_ context.Context, _ string) error {
	// No-op: xray doesn't support force-closing individual connections.
	// User removal goes through RemoveUsers which removes the inbound user.
	return nil
}

func (x *Xray) CloseUserConnections(_ context.Context, targetUUID string) error {
	x.mu.Lock()
	ld := x.limitDispatcher
	x.mu.Unlock()
	if ld != nil {
		ld.CloseUserByUUID(targetUUID)
	}
	return nil
}

func (x *Xray) closeUsersInDispatcher(users []model.UserSpec) {
	if len(users) == 0 {
		return
	}
	x.mu.Lock()
	ld := x.limitDispatcher
	x.mu.Unlock()
	if ld == nil {
		return
	}
	for _, u := range users {
		ld.CloseUser(userEmail(u.ID))
		if u.UUID != "" {
			ld.CloseUser(u.UUID)
		}
	}
}

// SetSpeedLimitFunc wires the shared per-user rate limiter callback used by
// the service layer into the LimitDispatcher.
func (x *Xray) SetSpeedLimitFunc(fn func(string) *rate.Limiter) {
	x.mu.Lock()
	x.speedLimitFunc = fn
	ld := x.limitDispatcher
	x.mu.Unlock()
	if ld != nil {
		ld.SetSpeedLimitFunc(fn)
	}
}

// SetDeviceLimitFunc is a no-op for xray — device limits are already
// gate-kept by LimitDispatcher.checkDeviceLimit at Dispatch time.
func (x *Xray) SetDeviceLimitFunc(_ func(string) (int, bool)) {}

// UpdateGlobalDevices is a no-op for xray — xray handles device limits locally.
func (x *Xray) UpdateGlobalDevices(_ map[int][]string) {}

// ClearGlobalDevices is a no-op for xray.
func (x *Xray) ClearGlobalDevices() {}

// ─── User management (non-disruptive where possible) ────────────────────────

// AddUsers adds new users to the running kernel via xray's UserManager API.
// For the supported protocols (vless REALITY and shadowsocks), this is hitless
// — no restart, no connection disruption. If UserManager is unavailable, or if
// removing an old credential on UUID rotation or adding a user fails, AddUsers
// falls back to a full instance rebuild so stale credentials can never survive.
//
// Delta "add" events also carry property updates (speed/device limits) for
// existing users, so this method always merges properties and refreshes the
// dispatcher limits — even when no brand-new users need to be added.
func (x *Xray) AddUsers(users []model.UserSpec) (int, error) {
	x.mu.Lock()
	if x.instance == nil {
		x.mu.Unlock()
		return 0, fmt.Errorf("not running")
	}

	// Merge: overwrite existing users' properties, collect new users and
	// existing users whose UUID changed (e.g. subscription reset).
	userMap := make(map[int]model.UserSpec, len(x.users))
	for _, u := range x.users {
		userMap[u.ID] = u
	}
	var toAdd []model.UserSpec
	var toReplaceOld []model.UserSpec
	for _, u := range users {
		if old, exists := userMap[u.ID]; !exists {
			toAdd = append(toAdd, u)
		} else if old.UUID != u.UUID {
			toReplaceOld = append(toReplaceOld, old)
			toAdd = append(toAdd, u)
		}
		userMap[u.ID] = u // always overwrite properties
	}
	merged := make([]model.UserSpec, 0, len(userMap))
	for _, u := range userMap {
		merged = append(merged, u)
	}

	if len(toAdd) == 0 {
		// No new or rotated kernel users, but properties (limits) may have changed.
		x.users = merged
		x.mu.Unlock()
		x.updateDispatcherLimits(merged)
		return 0, nil
	}

	um, err := x.getUserManager()
	if err != nil {
		// Protocol doesn't support UserManager → full restart
		nc := x.nodeConfig
		x.mu.Unlock()
		nlog.Core().Debug("xray: AddUsers fallback to restart", "reason", err)
		if err := x.rebuild(nc, merged); err != nil {
			return 0, err
		}
		return len(toAdd), nil
	}

	proto := x.protocol
	nc := x.nodeConfig
	x.mu.Unlock()

	// Pre-build all new accounts before mutating UserManager or dispatcher
	// so invalid credentials never leave the kernel half-updated.
	memUsers := make([]*protocol.MemoryUser, len(toAdd))
	for i, u := range toAdd {
		mu, err := toMemoryUser(proto, nc, u)
		if err != nil {
			return 0, fmt.Errorf("build user %d: %w", u.ID, err)
		}
		memUsers[i] = mu
	}

	ctx := context.Background()
	needsRebuild := false
	var rebuildReason error

	// For UUID-rotated users: remove old credentials before registering new ones.
	// Any error other than benign "not found" triggers a full rebuild so revoked
	// credentials can never survive in the inbound validator.
	for _, old := range toReplaceOld {
		email := userEmail(old.ID)
		if err := um.RemoveUser(ctx, email); err != nil {
			if isUserNotFoundErr(err) {
				nlog.Core().Debug("xray: RemoveUser skipped before UUID rotation (already absent)", "user", old.ID, "error", err)
				continue
			}
			nlog.Core().Warn("xray: RemoveUser failed during UUID rotation, falling back to full rebuild", "user", old.ID, "error", err)
			needsRebuild = true
			rebuildReason = fmt.Errorf("remove rotated user %d: %w", old.ID, err)
			break
		}
	}

	added := 0
	if !needsRebuild {
		x.updateDispatcherLimits(merged)
		if len(toReplaceOld) > 0 {
			x.closeUsersInDispatcher(toReplaceOld)
		}

		for i, mu := range memUsers {
			if err := um.AddUser(ctx, mu); err != nil {
				nlog.Core().Warn("xray: AddUser failed, falling back to full rebuild", "user", toAdd[i].ID, "error", err)
				needsRebuild = true
				rebuildReason = fmt.Errorf("add user %d: %w", toAdd[i].ID, err)
				break
			}
			added++
		}
	}

	if needsRebuild {
		if err := x.rebuild(nc, merged); err != nil {
			return 0, fmt.Errorf("rebuild xray after %v: %w", rebuildReason, err)
		}
		return len(toAdd), nil
	}

	// Update bookkeeping with full merged list (new users + updated properties).
	x.mu.Lock()
	x.users = merged
	x.lastKernelHash = kernel.ComputeHash(x.nodeConfig, merged)
	x.mu.Unlock()

	nlog.Core().Info("xray: users added via UserManager", "added", added, "rotated", len(toReplaceOld), "total", len(merged))
	return added, nil
}

// RemoveUsers removes users from the running kernel via xray's UserManager API.
// Truly hitless for supported protocols — remaining connections unaffected,
// while removed users' active connections are terminated immediately.
func (x *Xray) RemoveUsers(users []model.UserSpec) (int, error) {
	x.mu.Lock()
	if x.instance == nil {
		x.mu.Unlock()
		return 0, fmt.Errorf("not running")
	}
	removeSet := make(map[int]struct{}, len(users))
	for _, u := range users {
		removeSet[u.ID] = struct{}{}
	}
	var kept []model.UserSpec
	var removedSpecs []model.UserSpec
	for _, u := range x.users {
		if _, rm := removeSet[u.ID]; rm {
			removedSpecs = append(removedSpecs, u)
		} else {
			kept = append(kept, u)
		}
	}
	removed := len(removedSpecs)
	if removed == 0 {
		x.mu.Unlock()
		return 0, nil
	}

	if len(kept) == 0 {
		inst := x.instance
		x.harvestStatsLocked(inst, removedSpecs)
		x.users = nil
		x.lastKernelHash = ""
		x.mu.Unlock()
		x.updateDispatcherLimits(nil)
		x.closeUsersInDispatcher(removedSpecs)
		x.Stop()
		x.mu.Lock()
		x.harvestStatsLocked(inst, removedSpecs)
		x.mu.Unlock()
		return removed, nil
	}

	um, err := x.getUserManager()
	if err != nil {
		nc := x.nodeConfig
		x.mu.Unlock()
		nlog.Core().Debug("xray: RemoveUsers fallback to restart", "reason", err)
		if err := x.rebuild(nc, kept); err != nil {
			return 0, err
		}
		return removed, nil
	}
	nc := x.nodeConfig
	x.mu.Unlock()

	ctx := context.Background()
	actualRemoved := 0
	needsRebuild := false
	var rebuildReason error
	for _, u := range removedSpecs {
		email := userEmail(u.ID)
		if err := um.RemoveUser(ctx, email); err != nil {
			if isUserNotFoundErr(err) {
				nlog.Core().Debug("xray: RemoveUser skipped (already absent)", "user", u.ID, "error", err)
				continue
			}
			nlog.Core().Warn("xray: RemoveUser failed, falling back to full rebuild", "user", u.ID, "error", err)
			needsRebuild = true
			rebuildReason = fmt.Errorf("remove user %d: %w", u.ID, err)
			break
		}
		actualRemoved++
	}

	if needsRebuild {
		if err := x.rebuild(nc, kept); err != nil {
			return 0, fmt.Errorf("rebuild xray after %v: %w", rebuildReason, err)
		}
		return removed, nil
	}

	x.mu.Lock()
	x.harvestStatsLocked(x.instance, removedSpecs)
	x.users = kept
	x.lastKernelHash = kernel.ComputeHash(x.nodeConfig, kept)
	x.mu.Unlock()
	x.updateDispatcherLimits(kept)
	x.closeUsersInDispatcher(removedSpecs)
	x.mu.Lock()
	x.harvestStatsLocked(x.instance, removedSpecs)
	x.mu.Unlock()

	nlog.Core().Info("xray: users removed via UserManager", "removed", actualRemoved, "total", len(kept))
	return actualRemoved, nil
}

// UpdateUsers replaces the entire user set. If only speed/device limits
// changed, updates the dispatcher without restarting. Otherwise uses
// UserManager for hitless add/remove where supported, terminating active
// connections of removed or UUID-rotated users immediately.
func (x *Xray) UpdateUsers(users []model.UserSpec) (added, removed int, err error) {
	x.mu.Lock()
	if x.instance == nil {
		x.mu.Unlock()
		return 0, 0, fmt.Errorf("not running")
	}
	if len(users) == 0 {
		inst := x.instance
		oldUsers := append([]model.UserSpec(nil), x.users...)
		x.harvestStatsLocked(inst, oldUsers)
		x.users = nil
		x.lastKernelHash = ""
		x.mu.Unlock()
		x.updateDispatcherLimits(nil)
		x.closeUsersInDispatcher(oldUsers)
		x.Stop()
		x.mu.Lock()
		x.harvestStatsLocked(inst, oldUsers)
		x.mu.Unlock()
		return 0, len(oldUsers), nil
	}
	toAdd, toRemove := kernel.UserDiff(x.users, users)
	added, removed = len(toAdd), len(toRemove)

	if added == 0 && removed == 0 {
		// Only limits changed — update dispatcher without restart.
		x.users = users
		x.mu.Unlock()
		x.updateDispatcherLimits(users)
		nlog.Core().Info("xray: limits updated, kernel unchanged")
		return 0, 0, nil
	}

	um, umErr := x.getUserManager()
	if umErr != nil {
		// Protocol doesn't support UserManager → full restart
		nc := x.nodeConfig
		x.mu.Unlock()
		nlog.Core().Debug("xray: UpdateUsers fallback to restart", "reason", umErr)
		if err = x.rebuild(nc, users); err != nil {
			return 0, 0, err
		}
		return
	}

	proto := x.protocol
	nc := x.nodeConfig
	x.mu.Unlock()

	// Pre-build all added/rotated accounts before mutating UserManager or dispatcher
	// so invalid credentials never leave the kernel half-updated.
	memUsers := make([]*protocol.MemoryUser, len(toAdd))
	for i, u := range toAdd {
		mu, buildErr := toMemoryUser(proto, nc, u)
		if buildErr != nil {
			return 0, 0, fmt.Errorf("build user %d: %w", u.ID, buildErr)
		}
		memUsers[i] = mu
	}

	ctx := context.Background()
	needsRebuild := false
	var rebuildReason error

	// Remove first, update dispatcher policy, terminate old active connections,
	// then add new/rotated credentials so fresh connections are never disrupted.
	// Any RemoveUser error other than benign "not found", or any AddUser error,
	// falls back to a full rebuild so stale credentials can never survive.
	for _, u := range toRemove {
		email := userEmail(u.ID)
		if rmErr := um.RemoveUser(ctx, email); rmErr != nil {
			if isUserNotFoundErr(rmErr) {
				nlog.Core().Debug("xray: RemoveUser skipped in UpdateUsers (already absent)", "user", u.ID, "error", rmErr)
				continue
			}
			nlog.Core().Warn("xray: RemoveUser failed in UpdateUsers, falling back to full rebuild", "user", u.ID, "error", rmErr)
			needsRebuild = true
			rebuildReason = fmt.Errorf("remove user %d: %w", u.ID, rmErr)
			break
		}
	}

	if !needsRebuild {
		x.updateDispatcherLimits(users)
		x.closeUsersInDispatcher(toRemove)

		for i, mu := range memUsers {
			if addErr := um.AddUser(ctx, mu); addErr != nil {
				nlog.Core().Warn("xray: AddUser failed in UpdateUsers, falling back to full rebuild", "user", toAdd[i].ID, "error", addErr)
				needsRebuild = true
				rebuildReason = fmt.Errorf("add user %d: %w", toAdd[i].ID, addErr)
				break
			}
		}
	}

	if needsRebuild {
		if err = x.rebuild(nc, users); err != nil {
			return 0, 0, fmt.Errorf("rebuild xray after %v: %w", rebuildReason, err)
		}
		return added, removed, nil
	}

	x.mu.Lock()
	x.harvestStatsLocked(x.instance, toRemove)
	x.users = append([]model.UserSpec(nil), users...)
	x.lastKernelHash = kernel.ComputeHash(x.nodeConfig, users)
	x.mu.Unlock()

	nlog.Core().Info("xray: users updated via UserManager", "added", added, "removed", removed, "total", len(users))
	return
}

var _ kernel.Kernel = (*Xray)(nil)

// ─── Internal helpers ───────────────────────────────────────────────────────

func (x *Xray) rebuild(nc *model.NodeSpec, users []model.UserSpec) error {
	if x.rebuildFn != nil {
		return x.rebuildFn(nc, users)
	}
	return x.Start(nc, users)
}

func isUserNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "not found")
}

// getUserManager extracts the UserManager from the running xray instance's
// inbound handler. Must be called with x.mu held.
func (x *Xray) getUserManager() (xrayProxy.UserManager, error) {
	if x.instance == nil {
		return nil, fmt.Errorf("instance is nil")
	}
	if x.userManagerOverride != nil {
		return x.userManagerOverride, nil
	}

	im := x.instance.GetFeature(inbound.ManagerType())
	if im == nil {
		return nil, fmt.Errorf("inbound manager not available")
	}
	inboundMgr, ok := im.(inbound.Manager)
	if !ok {
		return nil, fmt.Errorf("inbound manager type assertion failed")
	}

	handler, err := inboundMgr.GetHandler(context.Background(), x.inboundTag)
	if err != nil {
		return nil, fmt.Errorf("get handler %q: %w", x.inboundTag, err)
	}

	gi, ok := handler.(xrayProxy.GetInbound)
	if !ok {
		return nil, fmt.Errorf("handler does not implement GetInbound")
	}

	um, ok := gi.GetInbound().(xrayProxy.UserManager)
	if !ok {
		return nil, fmt.Errorf("protocol %q does not support UserManager", x.protocol)
	}

	return um, nil
}

// toMemoryUser converts a model.UserSpec into an xray protocol.MemoryUser for
// the supported protocols (VLESS REALITY and Shadowsocks).
func toMemoryUser(proto string, nc *model.NodeSpec, u model.UserSpec) (*protocol.MemoryUser, error) {
	email := userEmail(u.ID)
	mu := &protocol.MemoryUser{Email: email, Level: 0}

	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "vless":
		id, err := uuid.ParseString(u.UUID)
		if err != nil {
			return nil, fmt.Errorf("parse vless UUID: %w", err)
		}
		account := &vless.MemoryAccount{
			ID:         protocol.NewID(id),
			Encryption: "none",
		}
		if flow := effectiveVLESSFlow(nc); flow != "" {
			account.Flow = flow
		}
		mu.Account = account

	case "shadowsocks":
		cipher := ""
		if nc != nil {
			cipher = normalizeShadowsocksCipher(nc.Cipher)
		}
		if cipher == "2022-blake3-chacha20-poly1305" {
			return nil, fmt.Errorf("shadowsocks cipher %q does not support multi-user mode in xray-core; use 2022-blake3-aes-128-gcm or 2022-blake3-aes-256-gcm", nc.Cipher)
		}
		if key, isSS2022 := ss2022UserKey(cipher, u.UUID); isSS2022 {
			// 2022-blake3 multi-user mode: must match Helper::uuidToBase64 encoding.
			acc, err := (&ss2022.Account{Key: key}).AsAccount()
			if err != nil {
				return nil, fmt.Errorf("build ss2022 account: %w", err)
			}
			mu.Account = acc
		} else {
			// Traditional AEAD SS — build via AsAccount path.
			ct, err := parseCipherType(cipher)
			if err != nil {
				return nil, err
			}
			cipherObj, err := (&shadowsocks.Account{CipherType: ct, Password: u.UUID}).AsAccount()
			if err != nil {
				return nil, fmt.Errorf("build ss account: %w", err)
			}
			mu.Account = cipherObj
		}

	default:
		return nil, fmt.Errorf("protocol %q is not supported (only vless REALITY and shadowsocks)", proto)
	}

	return mu, nil
}

// parseCipherType maps a traditional Shadowsocks AEAD cipher name string to
// the xray CipherType enum. Unknown ciphers return an error instead of
// silently falling back.
func parseCipherType(cipher string) (shadowsocks.CipherType, error) {
	switch normalizeShadowsocksCipher(cipher) {
	case "aes-128-gcm", "aead_aes_128_gcm":
		return shadowsocks.CipherType_AES_128_GCM, nil
	case "aes-256-gcm", "aead_aes_256_gcm":
		return shadowsocks.CipherType_AES_256_GCM, nil
	case "chacha20-ietf-poly1305", "chacha20-poly1305", "aead_chacha20_poly1305":
		return shadowsocks.CipherType_CHACHA20_POLY1305, nil
	case "xchacha20-ietf-poly1305", "xchacha20-poly1305", "aead_xchacha20_poly1305":
		return shadowsocks.CipherType_XCHACHA20_POLY1305, nil
	default:
		return shadowsocks.CipherType_UNKNOWN, fmt.Errorf("unsupported shadowsocks cipher %q", cipher)
	}
}

// ensureGeoData downloads geo databases when routes or custom route rules
// reference geoip/geosite.
func (x *Xray) ensureGeoData(nc *model.NodeSpec) {
	if nc == nil {
		return
	}
	needIP := kernel.NeedsGeoIP(nc.Routes) || kernel.NeedsGeoIPRules(nc.CustomRouteRules)
	needSite := kernel.NeedsGeoSite(nc.Routes) || kernel.NeedsGeoSiteRules(nc.CustomRouteRules)
	if !needIP && !needSite {
		return
	}
	dir := x.cfg.GeoDataDir
	if err := geodata.Ensure(dir, needIP, needSite, "xray"); err != nil {
		nlog.Core().Warn("geo database unavailable", "error", err)
	}
}

// loadJSONConfigWithAssetDir serializes setting XRAY_LOCATION_ASSET around
// serial.LoadJSONConfig so concurrent multi-node/machine startups never race
// on process-global environment state while loading geoip/geosite assets.
func loadJSONConfigWithAssetDir(data []byte, assetDir string) (*xrayCore.Config, error) {
	xrayAssetEnvMu.Lock()
	defer xrayAssetEnvMu.Unlock()
	if assetDir != "" && os.Getenv("XRAY_LOCATION_ASSET") != assetDir {
		_ = os.Setenv("XRAY_LOCATION_ASSET", assetDir)
	}
	return serial.LoadJSONConfig(bytes.NewReader(data))
}

// marshalConfig builds the xray JSON config and returns the raw bytes.
func marshalConfig(cfg config.KernelConfig, nc *model.NodeSpec, users []model.UserSpec) ([]byte, error) {
	cfgMap, err := buildConfigValidated(cfg, nc, users)
	if err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(cfgMap, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	nlog.Core().Debug("xray config generated", "len", len(data))
	return data, nil
}

// startWithTimeout runs instance.Start() with a bounded deadline.
func startWithTimeout(inst *xrayCore.Instance, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- inst.Start() }()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("start xray: %w", err)
		}
		return nil
	case <-time.After(timeout):
		go inst.Close()
		return fmt.Errorf("start xray: timeout after %v", timeout)
	}
}

// closeOldImmediate synchronously shuts down an instance, forcefully terminates
// all tracked active connections on its dispatcher, and resets dispatcher state
// so the bound port and old long-lived connections are released immediately on
// hot-reload, rebuild fallback, and stop.
func closeOldImmediate(inst *xrayCore.Instance, ld *LimitDispatcher) {
	if inst != nil {
		_ = inst.Close()
	}
	if ld != nil {
		ld.CloseAll()
		ld.ResetConns()
	}
}

// drainConns waits up to timeout for the dispatcher's active connections to
// reach zero. Used only during graceful Stop, not during hot-reload.
func drainConns(ld *LimitDispatcher, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ld.connCount.Load() == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// statsKeyForUser returns the email identifier used by xray-core's stats
// pipeline for the given user.
func statsKeyForUser(_ string, u model.UserSpec) string {
	return userEmail(u.ID)
}

// harvestStatsLocked drains unread per-user counters from inst into x.cumTraffic.
// Must be called with x.mu held.
func (x *Xray) harvestStatsLocked(inst *xrayCore.Instance, users []model.UserSpec) {
	if inst == nil {
		return
	}
	sm := inst.GetFeature(stats.ManagerType())
	if sm == nil {
		return
	}
	mgr, ok := sm.(stats.Manager)
	if !ok {
		return
	}
	if x.cumTraffic == nil {
		x.cumTraffic = make(map[int][2]int64)
	}
	for _, u := range users {
		key := statsKeyForUser(x.protocol, u)
		var dUp, dDown int64
		if c := mgr.GetCounter(fmt.Sprintf("user>>>%s>>>traffic>>>uplink", key)); c != nil {
			dUp = c.Set(0)
		}
		if c := mgr.GetCounter(fmt.Sprintf("user>>>%s>>>traffic>>>downlink", key)); c != nil {
			dDown = c.Set(0)
		}
		if dUp > 0 || dDown > 0 {
			cum := x.cumTraffic[u.ID]
			cum[0] += dUp
			cum[1] += dDown
			x.cumTraffic[u.ID] = cum
		}
	}
}

// aggregateStats reads xray's built-in stats counters and returns per-user
// cumulative traffic (including counters preserved across hot-reloads).
// Must be called with x.mu held.
func (x *Xray) aggregateStats() (map[int][2]int64, error) {
	if x.instance != nil {
		x.harvestStatsLocked(x.instance, x.users)
	}
	if len(x.cumTraffic) == 0 {
		return nil, nil
	}
	traffic := make(map[int][2]int64, len(x.cumTraffic))
	for uid, cum := range x.cumTraffic {
		if cum[0] > 0 || cum[1] > 0 {
			traffic[uid] = cum
		}
	}
	return traffic, nil
}

// updateDispatcherLimits configures the LimitDispatcher with per-user
// device-limit, speed-limit, and credential verification metadata.
func (x *Xray) updateDispatcherLimits(users []model.UserSpec) {
	x.mu.Lock()
	ld := x.limitDispatcher
	proto := x.protocol
	nc := x.nodeConfig
	x.mu.Unlock()
	applyDispatcherConfig(ld, proto, nc, users, nil)
}

func applyDispatcherConfig(ld *LimitDispatcher, proto string, nc *model.NodeSpec, users []model.UserSpec, speedLimitFn func(string) *rate.Limiter) {
	if ld == nil {
		return
	}
	if speedLimitFn != nil {
		ld.SetSpeedLimitFunc(speedLimitFn)
	}

	emailToUID := make(map[string]int, len(users)*2)
	emailToUUID := make(map[string]string, len(users)*2)
	var validAccounts map[string]protocol.Account
	if proto != "" {
		validAccounts = make(map[string]protocol.Account, len(users))
	}
	deviceLimits := make(map[string]int)
	speedLimits := make(map[string]int)

	for _, u := range users {
		email := userEmail(u.ID)
		emailToUID[email] = u.ID
		emailToUID[u.UUID] = u.ID
		emailToUUID[email] = u.UUID
		emailToUUID[u.UUID] = u.UUID
		if u.DeviceLimit > 0 {
			deviceLimits[email] = u.DeviceLimit
			deviceLimits[u.UUID] = u.DeviceLimit
		}
		if u.SpeedLimit > 0 {
			speedLimits[email] = u.SpeedLimit
			speedLimits[u.UUID] = u.SpeedLimit
		}
		if proto != "" {
			mu, err := toMemoryUser(proto, nc, u)
			if err != nil || mu == nil || mu.Account == nil {
				// Fail-closed: omit from validAccounts so verifyActiveUser rejects
				// any session for this user rather than letting it bypass verification.
				nlog.Core().Error("xray: failed to build user credentials for dispatcher verification, rejecting user",
					"user", u.ID, "protocol", proto, "error", err)
				continue
			}
			validAccounts[email] = mu.Account
		}
	}

	ld.UpdateLimitsWithAccounts(emailToUID, emailToUUID, validAccounts, deviceLimits, speedLimits)
}

// xrayCreationMu serialises xrayCore.New() + globalLimitDispatcher capture
// so concurrent multi-node startups cannot cross-assign each other's
// LimitDispatcher.
var xrayCreationMu sync.Mutex

// xrayAssetEnvMu serialises XRAY_LOCATION_ASSET updates around serial.LoadJSONConfig.
var xrayAssetEnvMu sync.Mutex
