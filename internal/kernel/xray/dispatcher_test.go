package xray

import (
	"context"
	stdnet "net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/common/uuid"
	"github.com/xtls/xray-core/proxy/vless"
	"github.com/xtls/xray-core/transport"
	"github.com/xtls/xray-core/transport/pipe"
	"golang.org/x/time/rate"
)

func newTestDispatcher() *LimitDispatcher {
	return &LimitDispatcher{
		limitedIPs: make(map[string]map[string]int),
	}
}

type nopReader struct{}

func (nopReader) ReadMultiBuffer() (buf.MultiBuffer, error) { return nil, nil }

type mockInnerDispatcher struct {
	dispatchLinkCalled atomic.Bool
}

func (m *mockInnerDispatcher) Type() interface{} { return nil }
func (m *mockInnerDispatcher) Start() error      { return nil }
func (m *mockInnerDispatcher) Close() error      { return nil }
func (m *mockInnerDispatcher) Dispatch(_ context.Context, _ net.Destination) (*transport.Link, error) {
	return &transport.Link{Reader: nopReader{}, Writer: buf.Discard}, nil
}
func (m *mockInnerDispatcher) DispatchLink(_ context.Context, _ net.Destination, link *transport.Link) error {
	m.dispatchLinkCalled.Store(true)
	return nil
}

func TestLimitDispatcher_DeviceLimitCheck(t *testing.T) {
	ld := newTestDispatcher()

	users := []model.UserSpec{
		{ID: 1, UUID: "uuid-1", DeviceLimit: 2, SpeedLimit: 0},
		{ID: 2, UUID: "uuid-2", DeviceLimit: 0, SpeedLimit: 10},
	}

	emailToUID := make(map[string]int)
	deviceLimits := make(map[string]int)
	speedLimits := make(map[string]int)
	for _, u := range users {
		email := userEmail(u.ID)
		emailToUID[email] = u.ID
		if u.DeviceLimit > 0 {
			deviceLimits[email] = u.DeviceLimit
		}
		if u.SpeedLimit > 0 {
			speedLimits[email] = u.SpeedLimit
		}
	}
	ld.UpdateLimits(emailToUID, deviceLimits, speedLimits)

	email1 := userEmail(1)

	// First IP should be allowed
	if ld.checkDeviceLimit(email1, "1.1.1.1", true) {
		t.Error("first IP should be allowed")
	}

	// Second IP should be allowed (limit=2)
	if ld.checkDeviceLimit(email1, "2.2.2.2", true) {
		t.Error("second IP should be allowed")
	}

	// Third unique IP should be rejected
	if !ld.checkDeviceLimit(email1, "3.3.3.3", true) {
		t.Error("third IP should be rejected (limit=2)")
	}

	// Same IP as first should be allowed (already connected)
	if ld.checkDeviceLimit(email1, "1.1.1.1", true) {
		t.Error("same IP should always be allowed")
	}

	// User 2 has no device limit — should always be allowed
	email2 := userEmail(2)
	for i := 0; i < 10; i++ {
		ip := "10.0.0." + string(rune('0'+i))
		if ld.checkDeviceLimit(email2, ip, true) {
			t.Errorf("user with no device limit should always be allowed (ip=%s)", ip)
		}
	}
}

func TestLimitDispatcher_DelConn(t *testing.T) {
	ld := newTestDispatcher()

	email := userEmail(1)
	deviceLimits := map[string]int{email: 2}
	ld.UpdateLimits(map[string]int{email: 1}, deviceLimits, nil)

	// Add 2 IPs
	ld.checkDeviceLimit(email, "1.1.1.1", true)
	ld.checkDeviceLimit(email, "2.2.2.2", true)

	// Third should be rejected
	if !ld.checkDeviceLimit(email, "3.3.3.3", true) {
		t.Error("third IP should be rejected")
	}

	// Remove first IP
	ld.delConn(email, "1.1.1.1")

	// Now third IP should be allowed
	if ld.checkDeviceLimit(email, "3.3.3.3", true) {
		t.Error("after deleting one IP, new IP should be allowed")
	}
}

func TestLimitDispatcher_GetConnectionState(t *testing.T) {
	ld := newTestDispatcher()

	email1 := userEmail(1)
	email2 := userEmail(2)
	ld.UpdateLimits(map[string]int{email1: 1, email2: 2}, nil, nil)

	ic1 := &ipCounter{}
	r1 := &atomic.Int64{}
	r1.Store(1)
	ic1.ips.Store("1.1.1.1", r1)
	r2 := &atomic.Int64{}
	r2.Store(1)
	ic1.ips.Store("2.2.2.2", r2)
	ld.unlimitedIPs.Store(email1, ic1)

	ic2 := &ipCounter{}
	r3 := &atomic.Int64{}
	r3.Store(1)
	ic2.ips.Store("3.3.3.3", r3)
	ld.unlimitedIPs.Store(email2, ic2)

	ld.connCount.Store(5)

	aliveIPs, connCount := ld.GetConnectionState()

	if connCount != 5 {
		t.Errorf("expected connCount=5, got %d", connCount)
	}
	if len(aliveIPs[1]) != 2 {
		t.Errorf("user 1 IPs: got %d, want 2", len(aliveIPs[1]))
	}
	if len(aliveIPs[2]) != 1 {
		t.Errorf("user 2 IPs: got %d, want 1", len(aliveIPs[2]))
	}
}

func TestLimitDispatcher_ResetConns(t *testing.T) {
	ld := newTestDispatcher()

	ld.mu.Lock()
	ld.limitedIPs["user@1"] = map[string]int{"1.1.1.1": 1}
	ld.mu.Unlock()
	ld.connCount.Store(3)

	ld.ResetConns()

	ld.mu.RLock()
	ipCount := len(ld.limitedIPs)
	ld.mu.RUnlock()
	if ipCount != 0 {
		t.Error("limitedIPs should be empty after reset")
	}

	if ld.connCount.Load() != 0 {
		t.Error("connCount should be 0 after reset")
	}
}

func TestLimitDispatcher_UnlimitedUserFastPath(t *testing.T) {
	ld := newTestDispatcher()

	email := userEmail(1)
	ld.UpdateLimits(map[string]int{email: 1}, nil, nil)

	for i := 0; i < 100; i++ {
		ip := "10.0.0." + string(rune('0'+i%10))
		if ld.checkDeviceLimit(email, ip, true) {
			t.Errorf("unlimited user should always be allowed (ip=%s)", ip)
		}
	}

	v, ok := ld.unlimitedIPs.Load(email)
	if !ok {
		t.Error("unlimited user should have entry in unlimitedIPs")
	}
	ic := v.(*ipCounter)
	ips := ic.aliveIPs()
	if len(ips) == 0 {
		t.Error("should have tracked some IPs")
	}
}

func TestLimitDispatcher_TrackLinkPreservesReader(t *testing.T) {
	ld := newTestDispatcher()
	email := userEmail(1)
	ld.UpdateLimits(map[string]int{email: 1}, map[string]int{email: 1}, nil)

	origReader := nopReader{}
	origWriter := &closeTrackingWriter{Writer: buf.Discard, onClose: func() {}}
	link := &transport.Link{Reader: origReader, Writer: origWriter}

	ld.trackLink(link, email, "1.1.1.1", true, nil, context.Background())

	if link.Reader != origReader {
		t.Fatal("trackLink must not replace link.Reader")
	}
	if link.Writer == origWriter {
		t.Fatal("trackLink should wrap link.Writer for lifecycle callbacks")
	}
}

func TestLimitDispatcher_CloseTrackingWriterReleasesConn(t *testing.T) {
	ld := newTestDispatcher()
	email := userEmail(1)
	ld.UpdateLimits(map[string]int{email: 1}, map[string]int{email: 1}, nil)
	if ld.checkDeviceLimit(email, "1.1.1.1", true) {
		t.Fatal("first connection should be allowed")
	}

	link := &transport.Link{Reader: nopReader{}, Writer: buf.Discard}
	ld.trackLink(link, email, "1.1.1.1", true, nil, context.Background())

	if got := ld.connCount.Load(); got != 1 {
		t.Fatalf("expected connCount=1 after tracking, got %d", got)
	}
	cw, ok := link.Writer.(*closeTrackingWriter)
	if !ok {
		t.Fatal("expected closeTrackingWriter wrapper")
	}
	if err := cw.Close(); err != nil {
		t.Fatalf("closeTrackingWriter.Close() error = %v", err)
	}
	if got := ld.connCount.Load(); got != 0 {
		t.Fatalf("expected connCount=0 after close, got %d", got)
	}
	if ld.checkDeviceLimit(email, "2.2.2.2", true) {
		t.Fatal("device slot should be released after writer close")
	}
}

func TestLimitDispatcher_DispatchPreservesPipeReaderWhenRateLimited(t *testing.T) {
	inner := &mockInnerDispatcher{}
	ld := &LimitDispatcher{
		inner:      inner,
		innerDisp:  inner,
		limitedIPs: make(map[string]map[string]int),
	}
	email := userEmail(1)
	ld.UpdateLimitsWithUUID(
		map[string]int{email: 1},
		map[string]string{email: "uuid-1"},
		nil,
		map[string]int{email: 10},
	)

	ctx := session.ContextWithInbound(context.Background(), &session.Inbound{
		Source: net.TCPDestination(net.ParseAddress("1.2.3.4"), 12345),
		User:   &protocol.MemoryUser{Email: email},
	})
	dest := net.TCPDestination(net.ParseAddress("8.8.8.8"), 443)

	link, err := ld.Dispatch(ctx, dest)
	if err != nil {
		t.Fatalf("Dispatch() error = %v", err)
	}
	if _, ok := link.Reader.(*pipe.Reader); !ok {
		t.Fatalf("Dispatch() must return raw *pipe.Reader for mux/XUDP compatibility, got %T", link.Reader)
	}
	if cw, ok := link.Writer.(*closeTrackingWriter); !ok || cw.limiter == nil {
		t.Fatalf("Dispatch() must wrap Writer with rate-limited closeTrackingWriter, got %T", link.Writer)
	}
}

func TestLimitDispatcher_ResolveSpeedLimiterCallbackAndFallback(t *testing.T) {
	ld := newTestDispatcher()
	email := userEmail(1)
	ld.UpdateLimitsWithUUID(
		map[string]int{email: 1},
		map[string]string{email: "uuid-1"},
		nil,
		map[string]int{email: 8},
	)

	// Without callback: fallback limiter derived from speedLimits
	fallback := ld.resolveSpeedLimiter(email)
	if fallback == nil {
		t.Fatal("expected fallback limiter when speedLimitFunc is nil")
	}

	// With callback: shared limiter returned via UUID lookup
	shared := rate.NewLimiter(rate.Limit(1024), 1024)
	ld.SetSpeedLimitFunc(func(uuid string) *rate.Limiter {
		if uuid == "uuid-1" {
			return shared
		}
		return nil
	})
	if got := ld.resolveSpeedLimiter(email); got != shared {
		t.Fatal("expected shared limiter from speedLimitFunc")
	}
}

type interruptTrackingReader struct {
	interrupted atomic.Bool
}

func (r *interruptTrackingReader) ReadMultiBuffer() (buf.MultiBuffer, error) { return nil, nil }
func (r *interruptTrackingReader) Interrupt()                                { r.interrupted.Store(true) }

type interruptTrackingWriter struct {
	interrupted atomic.Bool
}

func (w *interruptTrackingWriter) WriteMultiBuffer(mb buf.MultiBuffer) error { return nil }
func (w *interruptTrackingWriter) Interrupt()                                { w.interrupted.Store(true) }

func TestLimitDispatcher_CloseUserInterruptsActiveConnections(t *testing.T) {
	ld := newTestDispatcher()
	email := userEmail(1)
	ld.UpdateLimitsWithUUID(
		map[string]int{email: 1},
		map[string]string{email: "old-uuid"},
		map[string]int{email: 1},
		nil,
	)

	if ld.checkDeviceLimit(email, "1.1.1.1", true) {
		t.Fatal("expected initial connection to be allowed")
	}

	r := &interruptTrackingReader{}
	w := &interruptTrackingWriter{}
	link := &transport.Link{Reader: r, Writer: w}
	ld.trackLink(link, email, "1.1.1.1", true, nil, context.Background())

	if got := ld.connCount.Load(); got != 1 {
		t.Fatalf("connCount = %d, want 1", got)
	}

	closed := ld.CloseUser(email)
	if closed != 1 {
		t.Fatalf("CloseUser() closed = %d, want 1", closed)
	}
	if !r.interrupted.Load() || !w.interrupted.Load() {
		t.Fatalf("expected both reader and writer to be interrupted: r=%v w=%v", r.interrupted.Load(), w.interrupted.Load())
	}
	if got := ld.connCount.Load(); got != 0 {
		t.Fatalf("connCount after CloseUser = %d, want 0", got)
	}
}

func TestLimitDispatcher_VerifyActiveUserRejectsRevokedAndRotatedCredentials(t *testing.T) {
	ld := newTestDispatcher()
	email := userEmail(1)
	oldID, _ := uuid.ParseString("279d4f89-3a2c-488d-a67c-2d39a72acdde")
	newID, _ := uuid.ParseString("4d5965c8-a60c-452a-a943-af83ec0bb0db")
	oldAcc := &vless.MemoryAccount{ID: protocol.NewID(oldID), Encryption: "none"}
	newAcc := &vless.MemoryAccount{ID: protocol.NewID(newID), Encryption: "none"}

	// Initial valid credentials should pass.
	ld.UpdateLimitsWithAccounts(
		map[string]int{email: 1},
		map[string]string{email: oldID.String()},
		map[string]protocol.Account{email: oldAcc},
		nil,
		nil,
	)
	if err := ld.verifyActiveUser(email, oldAcc); err != nil {
		t.Fatalf("expected initial credentials to pass, got %v", err)
	}

	// After subscription reset (UUID rotation), old credentials must be rejected
	// while new credentials pass.
	ld.UpdateLimitsWithAccounts(
		map[string]int{email: 1},
		map[string]string{email: newID.String()},
		map[string]protocol.Account{email: newAcc},
		nil,
		nil,
	)
	if err := ld.verifyActiveUser(email, oldAcc); err == nil {
		t.Fatal("expected rotated-out old credentials to be rejected")
	}
	if err := ld.verifyActiveUser(email, newAcc); err != nil {
		t.Fatalf("expected new credentials to pass, got %v", err)
	}

	// After user removal, user must be rejected even with nil account.
	ld.UpdateLimitsWithAccounts(map[string]int{}, map[string]string{}, map[string]protocol.Account{}, nil, nil)
	if err := ld.verifyActiveUser(email, nil); err == nil {
		t.Fatal("expected revoked user to be rejected")
	}

	// Fail-closed: when validAccounts map is populated (non-nil) but missing an entry
	// for an active uid, or when session account is nil, verification must reject.
	ld.UpdateLimitsWithAccounts(
		map[string]int{email: 1},
		map[string]string{email: newID.String()},
		map[string]protocol.Account{},
		nil,
		nil,
	)
	if err := ld.verifyActiveUser(email, newAcc); err == nil {
		t.Fatal("expected missing validAccounts entry to fail closed")
	}
	ld.UpdateLimitsWithAccounts(
		map[string]int{email: 1},
		map[string]string{email: newID.String()},
		map[string]protocol.Account{email: newAcc},
		nil,
		nil,
	)
	if err := ld.verifyActiveUser(email, nil); err == nil {
		t.Fatal("expected nil session account to fail closed when account policy is active")
	}
}

type mockCloseConn struct {
	stdnet.Conn
	closed atomic.Bool
}

func (c *mockCloseConn) Close() error {
	c.closed.Store(true)
	return nil
}

type blockingInnerDispatcher struct {
	ctxCancelled atomic.Bool
	started      chan struct{}
}

func (b *blockingInnerDispatcher) Type() interface{} { return nil }
func (b *blockingInnerDispatcher) Start() error      { return nil }
func (b *blockingInnerDispatcher) Close() error      { return nil }
func (b *blockingInnerDispatcher) Dispatch(_ context.Context, _ net.Destination) (*transport.Link, error) {
	return &transport.Link{Reader: nopReader{}, Writer: buf.Discard}, nil
}
func (b *blockingInnerDispatcher) DispatchLink(ctx context.Context, _ net.Destination, _ *transport.Link) error {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	b.ctxCancelled.Store(true)
	return ctx.Err()
}

func TestLimitDispatcher_CloseUserClosesInboundConnAndCancelsRateLimitedDispatch(t *testing.T) {
	t.Run("trackLinkWithCancel closes si.Conn on CloseUser", func(t *testing.T) {
		ld := newTestDispatcher()
		email := userEmail(1)
		ld.UpdateLimits(map[string]int{email: 1}, nil, nil)

		conn := &mockCloseConn{}
		ctx, cancel := context.WithCancel(session.ContextWithInbound(context.Background(), &session.Inbound{
			Source: net.TCPDestination(net.ParseAddress("1.2.3.4"), 12345),
			User:   &protocol.MemoryUser{Email: email},
			Conn:   conn,
		}))
		defer cancel()

		link := &transport.Link{Reader: nopReader{}, Writer: buf.Discard}
		ld.trackLinkWithCancel(link, email, "1.2.3.4", true, nil, ctx, cancel)

		if closed := ld.CloseUser(email); closed != 1 {
			t.Fatalf("CloseUser() = %d, want 1", closed)
		}
		if !conn.closed.Load() {
			t.Fatal("expected si.Conn.Close() to be called on CloseUser")
		}
		if ctx.Err() == nil {
			t.Fatal("expected context to be cancelled on CloseUser")
		}
	})

	t.Run("dispatchRateLimited cancels child ctx and closes si.Conn on CloseUser", func(t *testing.T) {
		inner := &blockingInnerDispatcher{started: make(chan struct{}, 1)}
		ld := &LimitDispatcher{
			inner:      inner,
			innerDisp:  inner,
			limitedIPs: make(map[string]map[string]int),
		}
		email := userEmail(1)
		ld.UpdateLimitsWithUUID(
			map[string]int{email: 1},
			map[string]string{email: "uuid-1"},
			nil,
			map[string]int{email: 10},
		)

		conn := &mockCloseConn{}
		ctx := session.ContextWithInbound(context.Background(), &session.Inbound{
			Source: net.TCPDestination(net.ParseAddress("1.2.3.4"), 12345),
			User:   &protocol.MemoryUser{Email: email},
			Conn:   conn,
		})
		dest := net.TCPDestination(net.ParseAddress("8.8.8.8"), 443)

		if _, err := ld.Dispatch(ctx, dest); err != nil {
			t.Fatalf("Dispatch() error = %v", err)
		}
		select {
		case <-inner.started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for inner DispatchLink")
		}

		if closed := ld.CloseUser(email); closed != 1 {
			t.Fatalf("CloseUser() = %d, want 1", closed)
		}
		if !conn.closed.Load() {
			t.Fatal("expected si.Conn.Close() on rate-limited CloseUser")
		}
		deadline := time.Now().Add(time.Second)
		for !inner.ctxCancelled.Load() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !inner.ctxCancelled.Load() {
			t.Fatal("expected child context passed to inner DispatchLink to be cancelled on CloseUser")
		}
	})
}

func TestLimitDispatcher_GetConnectionStateConcurrentSafety(t *testing.T) {
	ld := newTestDispatcher()
	email := userEmail(1)
	ld.UpdateLimits(map[string]int{email: 1}, map[string]int{email: 4}, nil)

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Concurrent writers mutating limitedIPs via checkDeviceLimit / delConn.
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ip := "10.0.0." + string(rune('1'+id))
			for {
				select {
				case <-stop:
					return
				default:
					ld.checkDeviceLimit(email, ip, true)
					ld.delConn(email, ip)
				}
			}
		}(g)
	}

	// Concurrent readers calling GetConnectionState (previously raced on limitedIPs).
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					alive, _ := ld.GetConnectionState()
					_ = len(alive)
				}
			}
		}()
	}

	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()
}

type captureCtxInnerDispatcher struct {
	mu          sync.Mutex
	dispatched  context.Context
}

func (c *captureCtxInnerDispatcher) Type() interface{} { return nil }
func (c *captureCtxInnerDispatcher) Start() error      { return nil }
func (c *captureCtxInnerDispatcher) Close() error      { return nil }
func (c *captureCtxInnerDispatcher) Dispatch(ctx context.Context, _ net.Destination) (*transport.Link, error) {
	c.mu.Lock()
	c.dispatched = ctx
	c.mu.Unlock()
	return &transport.Link{Reader: nopReader{}, Writer: buf.Discard}, nil
}
func (c *captureCtxInnerDispatcher) DispatchLink(_ context.Context, _ net.Destination, _ *transport.Link) error {
	return nil
}

func TestLimitDispatcher_UnlimitedDispatchCancelsChildContextOnCloseUser(t *testing.T) {
	inner := &captureCtxInnerDispatcher{}
	ld := &LimitDispatcher{
		inner:       inner,
		innerDisp:   inner,
		limitedIPs:  make(map[string]map[string]int),
		activeConns: make(map[string]map[uint64]func()),
	}
	email := userEmail(1)
	ld.UpdateLimitsWithUUID(
		map[string]int{email: 1},
		map[string]string{email: "uuid-1"},
		nil,
		nil, // unlimited speed -> exercises non-rate-limited Dispatch() path
	)

	conn := &mockCloseConn{}
	ctx := session.ContextWithInbound(context.Background(), &session.Inbound{
		Source: net.TCPDestination(net.ParseAddress("1.2.3.4"), 12345),
		User:   &protocol.MemoryUser{Email: email},
		Conn:   conn,
	})
	dest := net.TCPDestination(net.ParseAddress("8.8.8.8"), 443)

	if _, err := ld.Dispatch(ctx, dest); err != nil {
		t.Fatalf("Dispatch() error = %v", err)
	}

	inner.mu.Lock()
	childCtx := inner.dispatched
	inner.mu.Unlock()
	if childCtx == nil {
		t.Fatal("expected inner Dispatch to receive child context")
	}
	if childCtx.Err() != nil {
		t.Fatalf("expected child context active before CloseUser, got %v", childCtx.Err())
	}

	if closed := ld.CloseUser(email); closed != 1 {
		t.Fatalf("CloseUser() = %d, want 1", closed)
	}
	if childCtx.Err() == nil {
		t.Fatal("expected child context passed to unlimited inner Dispatch to be cancelled on CloseUser")
	}
	if !conn.closed.Load() {
		t.Fatal("expected si.Conn.Close() on unlimited CloseUser")
	}
}

func TestLimitDispatcher_CloseAllAndResetConnsInterruptAllActiveConnections(t *testing.T) {
	t.Run("CloseAll interrupts all users across TCP and UDP connections", func(t *testing.T) {
		ld := newTestDispatcher()
		ld.UpdateLimitsWithUUID(
			map[string]int{userEmail(1): 1, userEmail(2): 2},
			map[string]string{userEmail(1): "u1", userEmail(2): "u2"},
			nil,
			nil,
		)

		r1, w1 := &interruptTrackingReader{}, &interruptTrackingWriter{}
		c1 := &mockCloseConn{}
		ctx1, cancel1 := context.WithCancel(session.ContextWithInbound(context.Background(), &session.Inbound{
			Source: net.TCPDestination(net.ParseAddress("1.1.1.1"), 10001),
			User:   &protocol.MemoryUser{Email: userEmail(1)},
			Conn:   c1,
		}))
		ld.trackLinkWithCancel(&transport.Link{Reader: r1, Writer: w1}, userEmail(1), "1.1.1.1", true, nil, ctx1, cancel1)

		r2, w2 := &interruptTrackingReader{}, &interruptTrackingWriter{}
		ctx2, cancel2 := context.WithCancel(session.ContextWithInbound(context.Background(), &session.Inbound{
			Source: net.UDPDestination(net.ParseAddress("2.2.2.2"), 10002),
			User:   &protocol.MemoryUser{Email: userEmail(2)},
		}))
		ld.trackLinkWithCancel(&transport.Link{Reader: r2, Writer: w2}, userEmail(2), "2.2.2.2", false, nil, ctx2, cancel2)

		if closed := ld.CloseAll(); closed != 2 {
			t.Fatalf("CloseAll() = %d, want 2", closed)
		}
		if !r1.interrupted.Load() || !w1.interrupted.Load() || !c1.closed.Load() || ctx1.Err() == nil {
			t.Fatal("expected user 1 TCP connection to be fully interrupted on CloseAll")
		}
		if !r2.interrupted.Load() || !w2.interrupted.Load() || ctx2.Err() == nil {
			t.Fatal("expected user 2 UDP connection to be fully interrupted on CloseAll")
		}
		if got := ld.connCount.Load(); got != 0 {
			t.Fatalf("connCount after CloseAll = %d, want 0", got)
		}
		// Calling CloseAll a second time is a safe no-op.
		if closed := ld.CloseAll(); closed != 0 {
			t.Fatalf("second CloseAll() = %d, want 0", closed)
		}
	})

	t.Run("ResetConns interrupts tracked connections before clearing state", func(t *testing.T) {
		ld := newTestDispatcher()
		r, w := &interruptTrackingReader{}, &interruptTrackingWriter{}
		c := &mockCloseConn{}
		ctx, cancel := context.WithCancel(session.ContextWithInbound(context.Background(), &session.Inbound{
			Source: net.TCPDestination(net.ParseAddress("3.3.3.3"), 10003),
			User:   &protocol.MemoryUser{Email: userEmail(3)},
			Conn:   c,
		}))
		ld.trackLinkWithCancel(&transport.Link{Reader: r, Writer: w}, userEmail(3), "3.3.3.3", true, nil, ctx, cancel)

		ld.ResetConns()

		if !r.interrupted.Load() || !w.interrupted.Load() || !c.closed.Load() || ctx.Err() == nil {
			t.Fatal("expected ResetConns to interrupt tracked active connection")
		}
		if got := ld.connCount.Load(); got != 0 {
			t.Fatalf("connCount after ResetConns = %d, want 0", got)
		}
	})
}
