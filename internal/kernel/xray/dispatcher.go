package xray

import (
	"context"
	"errors"
	"io"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	_ "unsafe"

	xrayDispatcher "github.com/xtls/xray-core/app/dispatcher"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/features/routing"
	"github.com/xtls/xray-core/transport"
	"github.com/xtls/xray-core/transport/pipe"
	"golang.org/x/time/rate"

	"github.com/cedar2025/xboard-node/internal/nlog"
)

// Access xray's internal config creator registry so we can replace the
// default dispatcher factory with ours. This runs AFTER xray's init()
// functions because our package imports xray (dependency order guarantee).
//
//go:linkname typeCreatorRegistry github.com/xtls/xray-core/common.typeCreatorRegistry
var typeCreatorRegistry map[reflect.Type]common.ConfigCreator

var origDispatcherFactory common.ConfigCreator

// globalLimitDispatcher is set when the factory creates a LimitDispatcher.
// The Xray kernel reads it to configure limits and get connections.
var globalLimitDispatcher atomic.Pointer[LimitDispatcher]

func init() {
	configType := reflect.TypeOf((*xrayDispatcher.Config)(nil))
	origDispatcherFactory = typeCreatorRegistry[configType]
	typeCreatorRegistry[configType] = limitDispatcherFactory
}

func limitDispatcherFactory(ctx context.Context, config interface{}) (interface{}, error) {
	orig, err := origDispatcherFactory(ctx, config)
	if err != nil {
		return nil, err
	}
	inner, ok := orig.(routing.Dispatcher)
	if !ok {
		return orig, nil
	}
	ld := &LimitDispatcher{
		inner:       orig,
		innerDisp:   inner,
		limitedIPs:  make(map[string]map[string]int),
		activeConns: make(map[string]map[uint64]func()),
	}
	globalLimitDispatcher.Store(ld)
	nlog.Core().Debug("xray: limit dispatcher installed")
	return ld, nil
}

// LimitDispatcher wraps xray's DefaultDispatcher to enforce per-user
// device limits, per-user speed limits, and connection lifecycle tracking
// against unmodified upstream github.com/xtls/xray-core.
//
// Compatibility note:
// Xray's mux/XUDP close path performs a concrete type assertion
// `s.input.(*pipe.Reader)` on the Reader returned by Dispatch().
// Therefore Dispatch() NEVER wraps the returned inboundLink.Reader:
//   - For unlimited users, Dispatch() delegates directly to innerDisp.Dispatch()
//     and wraps only inboundLink.Writer for lifecycle tracking.
//   - For speed-limited users, Dispatch() allocates a pair of native pipes,
//     returns the raw *pipe.Reader to the caller (keeping mux/XUDP intact),
//     and applies rate limiting to both directions via innerDisp.DispatchLink().
type LimitDispatcher struct {
	inner     interface{}        // original DefaultDispatcher (Feature + Dispatcher)
	innerDisp routing.Dispatcher // same object, typed as Dispatcher

	// limitedUsers: users with device limit > 0, protected by mu.
	// Needs deterministic IP ordering for kick decisions.
	mu             sync.RWMutex
	limitedIPs     map[string]map[string]int   // email → sourceIP → refcount
	deviceLimits   map[string]int              // email → max devices
	speedLimits    map[string]int              // email → Mbps (fallback when speedLimitFunc is nil)
	emailToUID     map[string]int              // email → panel user ID
	emailToUUID    map[string]string           // email → user UUID (for speedLimitFunc lookup)
	validAccounts  map[string]protocol.Account // email → current valid account (rejects rotated credentials)
	hasUserPolicy  bool                        // true once UpdateLimits* has populated active users
	speedLimitFunc func(string) *rate.Limiter

	// activeConns tracks currently open links per user email so removed or
	// subscription-reset users have their active connections interrupted immediately.
	activeConnsMu sync.Mutex
	activeConns   map[string]map[uint64]func()
	nextConnID    atomic.Uint64

	// fallbackLimiters caches per-email *rate.Limiter when speedLimitFunc is nil.
	fallbackLimiters sync.Map // email → *rate.Limiter

	// unlimitedIPs: users without device limit — sync.Map for lock-free access.
	// Each entry is *ipCounter{ips sync.Map}.
	unlimitedIPs sync.Map // email → *ipCounter

	connCount atomic.Int64 // total active connections tracked by dispatcher
}

// ipCounter tracks IPs for unlimited users without any lock.
type ipCounter struct {
	ips sync.Map // sourceIP → *atomic.Int64 (refcount)
}

// aliveIPs returns a snapshot of distinct IPs.
func (ic *ipCounter) aliveIPs() map[string]bool {
	result := make(map[string]bool)
	ic.ips.Range(func(key, _ interface{}) bool {
		if rv, ok := ic.ips.Load(key); ok && rv.(*atomic.Int64).Load() > 0 {
			result[key.(string)] = true
		}
		return true
	})
	return result
}

// ─── routing.Dispatcher ──────────────────────────────────────────────────────

func (d *LimitDispatcher) Dispatch(ctx context.Context, dest net.Destination) (*transport.Link, error) {
	email, sourceIP, isTCP, err := d.identifyAndCheck(ctx, dest)
	if err != nil {
		return nil, err
	}

	if email == "" {
		return d.innerDisp.Dispatch(ctx, dest)
	}

	if lim := d.resolveSpeedLimiter(email); lim != nil {
		return d.dispatchRateLimited(ctx, dest, email, sourceIP, isTCP, lim)
	}

	dispatchCtx, cancel := context.WithCancel(ctx)
	link, err := d.innerDisp.Dispatch(dispatchCtx, dest)
	if err != nil {
		cancel()
		if isTCP {
			d.delConn(email, sourceIP)
		}
		return nil, err
	}

	if _, err := d.trackLinkWithCancel(link, email, sourceIP, isTCP, nil, dispatchCtx, cancel); err != nil {
		return nil, err
	}
	return link, nil
}

// dispatchRateLimited bridges Dispatch() through innerDisp.DispatchLink() using
// native pipes so that inboundLink.Reader remains a raw *pipe.Reader (required
// by xray's mux/XUDP close path) while both uplink and downlink are rate-limited.
func (d *LimitDispatcher) dispatchRateLimited(
	ctx context.Context,
	dest net.Destination,
	email, sourceIP string,
	isTCP bool,
	lim *rate.Limiter,
) (*transport.Link, error) {
	dispatchCtx, cancel := context.WithCancel(ctx)
	account, inboundConn := inboundDetails(ctx)

	opt := pipe.OptionsFromContext(dispatchCtx)
	uplinkReader, uplinkWriter := pipe.New(opt...)
	downlinkReader, downlinkWriter := pipe.New(opt...)

	d.connCount.Add(1)
	connID := d.nextConnID.Add(1)
	var closed atomic.Bool
	onClose := func() {
		if closed.CompareAndSwap(false, true) {
			cancel()
			d.unregisterConn(email, connID)
			if isTCP {
				d.delConn(email, sourceIP)
			}
			d.connCount.Add(-1)
		}
	}

	err := d.registerConnWithID(email, account, connID, func() {
		cancel()
		common.Interrupt(downlinkReader)
		common.Interrupt(uplinkWriter)
		common.Interrupt(uplinkReader)
		common.Interrupt(downlinkWriter)
		if inboundConn != nil {
			_ = inboundConn.Close()
		}
		onClose()
	})
	if err != nil {
		return nil, err
	}

	inboundLink := &transport.Link{
		Reader: downlinkReader, // raw *pipe.Reader — preserves mux/XUDP compatibility
		Writer: &closeTrackingWriter{
			Writer:  uplinkWriter,
			ctx:     dispatchCtx,
			limiter: lim,
			onClose: onClose,
		},
	}

	outboundLink := &transport.Link{
		Reader: uplinkReader,
		Writer: &closeTrackingWriter{
			Writer:  downlinkWriter,
			ctx:     dispatchCtx,
			limiter: lim,
		},
	}

	go func() {
		if err := d.innerDisp.DispatchLink(dispatchCtx, dest, outboundLink); err != nil {
			common.Interrupt(uplinkReader)
			common.Interrupt(downlinkWriter)
		}
		onClose()
	}()

	return inboundLink, nil
}

func (d *LimitDispatcher) DispatchLink(ctx context.Context, dest net.Destination, link *transport.Link) error {
	email, sourceIP, isTCP, err := d.identifyAndCheck(ctx, dest)
	if err != nil {
		return err
	}

	var release func()
	var cancel context.CancelFunc
	if email != "" {
		ctx, cancel = context.WithCancel(ctx)
		lim := d.resolveSpeedLimiter(email)
		release, err = d.trackLinkWithCancel(link, email, sourceIP, isTCP, lim, ctx, cancel)
		if err != nil {
			return err
		}
		if lim != nil {
			link.Reader = &rateLimitedReader{
				Reader:  link.Reader,
				ctx:     ctx,
				limiter: lim,
			}
		}
	}

	err = d.innerDisp.DispatchLink(ctx, dest, link)
	if release != nil {
		release()
	}
	if cancel != nil {
		cancel()
	}
	return err
}

// identifyAndCheck extracts user identity from the session context, enforces
// device limits, and returns the user's email, source IP, and TCP flag.
// Returns a non-nil error only when the connection should be rejected.
func (d *LimitDispatcher) identifyAndCheck(ctx context.Context, dest net.Destination) (email, sourceIP string, isTCP bool, err error) {
	si := session.InboundFromContext(ctx)
	if si == nil || si.User == nil || len(si.User.Email) == 0 {
		return "", "", false, nil
	}
	email = si.User.Email
	if err := d.verifyActiveUser(email, si.User.Account); err != nil {
		nlog.Core().Debug("xray: rejected stale or revoked user session", "email", email, "error", err)
		return "", "", false, err
	}

	sourceIP = si.Source.Address.IP().String()
	isTCP = dest.Network == net.Network_TCP

	if d.checkDeviceLimit(email, sourceIP, isTCP) {
		nlog.Core().Debug("xray: device limit exceeded", "email", email, "ip", sourceIP)
		return "", "", false, errors.New("device limit exceeded for " + email)
	}
	return email, sourceIP, isTCP, nil
}

// verifyActiveUser ensures the session's user is still authorized and that
// already-authenticated multiplexed/QUIC sessions cannot continue opening new
// streams after a subscription reset (UUID rotation) or user removal.
func (d *LimitDispatcher) verifyActiveUser(email string, account protocol.Account) error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.verifyActiveUserLocked(email, account)
}

func (d *LimitDispatcher) verifyActiveUserLocked(email string, account protocol.Account) error {
	if !d.hasUserPolicy {
		return nil
	}
	if d.emailToUID[email] == 0 {
		return errors.New("user revoked: " + email)
	}
	if d.validAccounts != nil {
		expectedAcc := d.validAccounts[email]
		if expectedAcc == nil {
			return errors.New("user credentials unavailable: " + email)
		}
		if account == nil || !expectedAcc.Equals(account) {
			return errors.New("user credentials invalidated: " + email)
		}
	}
	return nil
}

func inboundDetails(ctx context.Context) (protocol.Account, io.Closer) {
	si := session.InboundFromContext(ctx)
	if si == nil {
		return nil, nil
	}
	if si.User == nil {
		return nil, si.Conn
	}
	return si.User.Account, si.Conn
}

// trackLink wraps link.Writer for connection lifecycle tracking (and optional
// rate limiting) without touching link.Reader, keeping mux/XUDP compatible.
// Returns the idempotent release callback.
func (d *LimitDispatcher) trackLink(link *transport.Link, email, sourceIP string, isTCP bool, lim *rate.Limiter, ctx context.Context) (func(), error) {
	return d.trackLinkWithCancel(link, email, sourceIP, isTCP, lim, ctx, nil)
}

func (d *LimitDispatcher) trackLinkWithCancel(link *transport.Link, email, sourceIP string, isTCP bool, lim *rate.Limiter, ctx context.Context, cancel context.CancelFunc) (func(), error) {
	d.connCount.Add(1)
	connID := d.nextConnID.Add(1)
	origReader := link.Reader
	origWriter := link.Writer

	account, inboundConn := inboundDetails(ctx)

	var closed atomic.Bool
	onClose := func() {
		if closed.CompareAndSwap(false, true) {
			d.unregisterConn(email, connID)
			if isTCP {
				d.delConn(email, sourceIP)
			}
			d.connCount.Add(-1)
		}
	}

	err := d.registerConnWithID(email, account, connID, func() {
		if cancel != nil {
			cancel()
		}
		common.Interrupt(origReader)
		common.Interrupt(origWriter)
		if inboundConn != nil {
			_ = inboundConn.Close()
		}
		onClose()
	})
	if err != nil {
		return nil, err
	}

	link.Writer = &closeTrackingWriter{
		Writer:  origWriter,
		ctx:     ctx,
		limiter: lim,
		onClose: onClose,
	}
	return onClose, nil
}

func (d *LimitDispatcher) registerConnWithID(email string, account protocol.Account, connID uint64, kick func()) error {
	// Rotation publishes the new policy before calling CloseUser. Keep the
	// read lock through registration so CloseUser cannot miss an old session.
	d.mu.RLock()
	if err := d.verifyActiveUserLocked(email, account); err != nil {
		d.mu.RUnlock()
		kick() // Only this link is stale. Cleanup may reacquire both locks.
		return err
	}
	d.activeConnsMu.Lock()
	if d.activeConns == nil {
		d.activeConns = make(map[string]map[uint64]func())
	}
	conns := d.activeConns[email]
	if conns == nil {
		conns = make(map[uint64]func())
		d.activeConns[email] = conns
	}
	conns[connID] = kick
	d.activeConnsMu.Unlock()
	d.mu.RUnlock()
	return nil
}

func (d *LimitDispatcher) unregisterConn(email string, connID uint64) {
	d.activeConnsMu.Lock()
	if conns, ok := d.activeConns[email]; ok {
		delete(conns, connID)
		if len(conns) == 0 {
			delete(d.activeConns, email)
		}
	}
	d.activeConnsMu.Unlock()
}

// CloseUser immediately interrupts all currently tracked active connections
// for the given user email.
func (d *LimitDispatcher) CloseUser(email string) int {
	if email == "" {
		return 0
	}
	d.activeConnsMu.Lock()
	conns := d.activeConns[email]
	delete(d.activeConns, email)
	kicks := make([]func(), 0, len(conns))
	for _, fn := range conns {
		kicks = append(kicks, fn)
	}
	d.activeConnsMu.Unlock()

	for _, fn := range kicks {
		fn()
	}
	return len(kicks)
}

// CloseUserByUUID immediately interrupts all active connections matching the
// given user UUID (covering both "user@<id>" email keys and raw UUID keys).
func (d *LimitDispatcher) CloseUserByUUID(targetUUID string) int {
	if targetUUID == "" {
		return 0
	}
	emails := map[string]struct{}{
		targetUUID: {},
	}
	d.mu.RLock()
	for email, u := range d.emailToUUID {
		if u == targetUUID {
			emails[email] = struct{}{}
		}
	}
	d.mu.RUnlock()

	closed := 0
	for email := range emails {
		closed += d.CloseUser(email)
	}
	return closed
}

// ─── features.Feature (delegated) ───────────────────────────────────────────

func (d *LimitDispatcher) Type() interface{} { return routing.DispatcherType() }

func (d *LimitDispatcher) Start() error {
	if s, ok := d.inner.(interface{ Start() error }); ok {
		return s.Start()
	}
	return nil
}

func (d *LimitDispatcher) Close() error {
	if c, ok := d.inner.(interface{ Close() error }); ok {
		return c.Close()
	}
	return nil
}

// ─── Limit management (called by Xray kernel) ──────────────────────────────

// SetSpeedLimitFunc wires the shared per-user rate limiter lookup callback.
func (d *LimitDispatcher) SetSpeedLimitFunc(fn func(string) *rate.Limiter) {
	d.mu.Lock()
	d.speedLimitFunc = fn
	d.mu.Unlock()
}

func (d *LimitDispatcher) UpdateLimits(emailToUID map[string]int, deviceLimits, speedLimits map[string]int) {
	d.UpdateLimitsWithAccounts(emailToUID, nil, nil, deviceLimits, speedLimits)
}

func (d *LimitDispatcher) UpdateLimitsWithUUID(emailToUID map[string]int, emailToUUID map[string]string, deviceLimits, speedLimits map[string]int) {
	d.UpdateLimitsWithAccounts(emailToUID, emailToUUID, nil, deviceLimits, speedLimits)
}

func (d *LimitDispatcher) UpdateLimitsWithAccounts(emailToUID map[string]int, emailToUUID map[string]string, validAccounts map[string]protocol.Account, deviceLimits, speedLimits map[string]int) {
	d.mu.Lock()
	d.emailToUID = emailToUID
	d.emailToUUID = emailToUUID
	d.validAccounts = validAccounts
	d.deviceLimits = deviceLimits
	d.speedLimits = speedLimits
	d.hasUserPolicy = true
	d.mu.Unlock()

	// Refresh or remove cached fallback limiters when speed limits change.
	d.fallbackLimiters.Range(func(key, value interface{}) bool {
		email := key.(string)
		mbps := speedLimits[email]
		if mbps <= 0 {
			d.fallbackLimiters.Delete(email)
			return true
		}
		bytesPerSec, burst := mbpsToRate(mbps)
		lim := value.(*rate.Limiter)
		lim.SetLimit(rate.Limit(bytesPerSec))
		lim.SetBurst(burst)
		return true
	})
}

func (d *LimitDispatcher) resolveSpeedLimiter(email string) *rate.Limiter {
	d.mu.RLock()
	fn := d.speedLimitFunc
	uuid := d.emailToUUID[email]
	mbps := d.speedLimits[email]
	d.mu.RUnlock()

	if fn != nil {
		if uuid != "" {
			if lim := fn(uuid); lim != nil {
				return lim
			}
		}
		if uuid != email {
			return fn(email)
		}
		return nil
	}

	if mbps <= 0 {
		return nil
	}

	bytesPerSec, burst := mbpsToRate(mbps)
	v, loaded := d.fallbackLimiters.LoadOrStore(email, rate.NewLimiter(rate.Limit(bytesPerSec), burst))
	lim := v.(*rate.Limiter)
	if loaded {
		lim.SetLimit(rate.Limit(bytesPerSec))
		lim.SetBurst(burst)
	}
	return lim
}

func mbpsToRate(mbps int) (bytesPerSec, burst int) {
	bytesPerSec = mbps * 1_000_000 / 8
	burst = bytesPerSec
	if burst < 64*1024 {
		burst = 64 * 1024
	}
	return bytesPerSec, burst
}

// CloseAll immediately interrupts all currently tracked active connections
// across all users and returns the number of connections interrupted.
func (d *LimitDispatcher) CloseAll() int {
	d.activeConnsMu.Lock()
	if len(d.activeConns) == 0 {
		d.activeConnsMu.Unlock()
		return 0
	}
	var kicks []func()
	for _, conns := range d.activeConns {
		for _, fn := range conns {
			kicks = append(kicks, fn)
		}
	}
	d.activeConns = make(map[string]map[uint64]func())
	d.activeConnsMu.Unlock()

	for _, fn := range kicks {
		fn()
	}
	return len(kicks)
}

func (d *LimitDispatcher) ResetConns() {
	// Terminate any remaining tracked active connections before clearing
	// connection counters and IP maps so hot-reloads/stops never orphan
	// long-lived TCP/UDP sessions.
	d.CloseAll()

	d.mu.Lock()
	d.limitedIPs = make(map[string]map[string]int)
	d.mu.Unlock()

	d.activeConnsMu.Lock()
	d.activeConns = make(map[string]map[uint64]func())
	d.activeConnsMu.Unlock()

	// Clear unlimited IPs
	d.unlimitedIPs.Range(func(key, _ interface{}) bool {
		d.unlimitedIPs.Delete(key)
		return true
	})

	d.connCount.Store(0)
}

// GetConnectionState returns dispatcher-tracked alive IPs and connection count.
// Traffic bytes are intentionally left to xray's built-in stats pipeline.
func (d *LimitDispatcher) GetConnectionState() (aliveIPs map[int]map[string]bool, connCount int) {
	aliveIPs = make(map[int]map[string]bool)

	// Deep-copy limitedIPs while holding RLock to prevent concurrent map iteration/write panics.
	d.mu.RLock()
	emailToUID := d.emailToUID
	for email, ipsMap := range d.limitedIPs {
		uid := emailToUID[email]
		if uid == 0 || len(ipsMap) == 0 {
			continue
		}
		ipSet := aliveIPs[uid]
		if ipSet == nil {
			ipSet = make(map[string]bool, len(ipsMap))
			aliveIPs[uid] = ipSet
		}
		for ip := range ipsMap {
			ipSet[ip] = true
		}
	}
	d.mu.RUnlock()

	// Collect IPs from unlimited users (lock-free).
	d.unlimitedIPs.Range(func(key, value interface{}) bool {
		email := key.(string)
		uid := emailToUID[email]
		if uid == 0 {
			return true
		}
		ic := value.(*ipCounter)
		if ips := ic.aliveIPs(); len(ips) > 0 {
			// Merge with limited IPs if any
			if existing, ok := aliveIPs[uid]; ok {
				for ip := range ips {
					existing[ip] = true
				}
			} else {
				aliveIPs[uid] = ips
			}
		}
		return true
	})

	connCount = int(d.connCount.Load())
	return
}

// ─── Internal helpers ───────────────────────────────────────────────────────

// checkDeviceLimit enforces per-user device limits.
// Fast path: unlimited users use lock-free sync.Map.
// Slow path: limited users use RWMutex with deterministic IP ordering.
func (d *LimitDispatcher) checkDeviceLimit(email, sourceIP string, isTCP bool) bool {
	d.mu.RLock()
	limit, hasLimit := d.deviceLimits[email]
	d.mu.RUnlock()

	// Fast path: no device limit — use lock-free sync.Map.
	if !hasLimit || limit <= 0 {
		if isTCP {
			v, _ := d.unlimitedIPs.LoadOrStore(email, &ipCounter{})
			ic := v.(*ipCounter)

			// Increment IP refcount atomically.
			rv, _ := ic.ips.LoadOrStore(sourceIP, &atomic.Int64{})
			rv.(*atomic.Int64).Add(1)
		}
		return false
	}

	// A reset can release the last session and delete this user's IP map.
	// Check and reserve the slot under the same lock.
	d.mu.Lock()
	defer d.mu.Unlock()

	ips := d.limitedIPs[email]
	if ips == nil {
		ips = make(map[string]int)
		d.limitedIPs[email] = ips
	}

	if ips[sourceIP] > 0 {
		if isTCP {
			ips[sourceIP]++
		}
		return false
	}

	if len(ips) < limit {
		if isTCP {
			ips[sourceIP]++
		}
		return false
	}

	// Over limit — deterministic: allow lowest IPs lexicographically.
	ipList := make([]string, 0, len(ips)+1)
	for ip := range ips {
		ipList = append(ipList, ip)
	}
	ipList = append(ipList, sourceIP)
	sort.Strings(ipList)

	for i := 0; i < limit && i < len(ipList); i++ {
		if ipList[i] == sourceIP {
			if isTCP {
				ips[sourceIP]++
			}
			return false
		}
	}
	return true
}

// delConn decrements the IP refcount when a connection closes.
func (d *LimitDispatcher) delConn(email, sourceIP string) {
	// Check if this is an unlimited user first (lock-free).
	if v, ok := d.unlimitedIPs.Load(email); ok {
		ic := v.(*ipCounter)
		if rv, ok := ic.ips.Load(sourceIP); ok {
			counter := rv.(*atomic.Int64)
			if counter.Add(-1) <= 0 {
				ic.ips.Delete(sourceIP)
			}
		}
		return
	}

	// Limited user — use write lock.
	d.mu.Lock()
	defer d.mu.Unlock()
	if ips, ok := d.limitedIPs[email]; ok {
		ips[sourceIP]--
		if ips[sourceIP] <= 0 {
			delete(ips, sourceIP)
		}
		if len(ips) == 0 {
			delete(d.limitedIPs, email)
		}
	}
}

// ─── I/O wrappers ───────────────────────────────────────────────────────────

func waitRateLimit(ctx context.Context, lim *rate.Limiter, n int) error {
	if lim == nil || n <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	burst := lim.Burst()
	if burst <= 0 {
		return nil
	}
	for n > 0 {
		chunk := n
		if chunk > burst {
			chunk = burst
		}
		if err := lim.WaitN(ctx, chunk); err != nil {
			return err
		}
		n -= chunk
	}
	return nil
}

type closeTrackingWriter struct {
	buf.Writer
	ctx     context.Context
	limiter *rate.Limiter
	onClose func()
	closed  atomic.Bool
}

func (w *closeTrackingWriter) WriteMultiBuffer(mb buf.MultiBuffer) error {
	if w.limiter != nil {
		if n := int(mb.Len()); n > 0 {
			if err := waitRateLimit(w.ctx, w.limiter, n); err != nil {
				buf.ReleaseMulti(mb)
				return err
			}
		}
	}
	return w.Writer.WriteMultiBuffer(mb)
}

func (w *closeTrackingWriter) Close() error {
	if w.onClose != nil && w.closed.CompareAndSwap(false, true) {
		w.onClose()
	}
	return common.Close(w.Writer)
}

func (w *closeTrackingWriter) Interrupt() {
	if w.onClose != nil && w.closed.CompareAndSwap(false, true) {
		w.onClose()
	}
	common.Interrupt(w.Writer)
}

type rateLimitedReader struct {
	buf.Reader
	ctx     context.Context
	limiter *rate.Limiter
}

func (r *rateLimitedReader) ReadMultiBuffer() (buf.MultiBuffer, error) {
	mb, err := r.Reader.ReadMultiBuffer()
	if n := int(mb.Len()); n > 0 && r.limiter != nil {
		if waitErr := waitRateLimit(r.ctx, r.limiter, n); waitErr != nil {
			buf.ReleaseMulti(mb)
			return nil, waitErr
		}
	}
	return mb, err
}

func (r *rateLimitedReader) ReadMultiBufferTimeout(d time.Duration) (buf.MultiBuffer, error) {
	tr, ok := r.Reader.(buf.TimeoutReader)
	if !ok {
		return r.ReadMultiBuffer()
	}
	mb, err := tr.ReadMultiBufferTimeout(d)
	if n := int(mb.Len()); n > 0 && r.limiter != nil {
		if waitErr := waitRateLimit(r.ctx, r.limiter, n); waitErr != nil {
			buf.ReleaseMulti(mb)
			return nil, waitErr
		}
	}
	return mb, err
}

func (r *rateLimitedReader) Close() error { return common.Close(r.Reader) }
func (r *rateLimitedReader) Interrupt()   { common.Interrupt(r.Reader) }
