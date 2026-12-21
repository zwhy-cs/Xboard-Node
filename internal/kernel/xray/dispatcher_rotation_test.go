package xray

import (
	"testing"

	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/transport"
	"golang.org/x/time/rate"
)

func TestLimitDispatcher_RotationDuringDispatch(t *testing.T) {
	old := model.UserSpec{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde", DeviceLimit: 1}
	next := old
	next.UUID = "4d5965c8-a60c-452a-a943-af83ec0bb0db"

	for _, tc := range []struct {
		name string
		node model.NodeSpec
		lim  *rate.Limiter
	}{
		{"Dispatch", model.NodeSpec{Protocol: "shadowsocks", Cipher: "aes-128-gcm"}, nil},
		{"DispatchRateLimited", model.NodeSpec{Protocol: "shadowsocks", Cipher: "2022-blake3-aes-128-gcm"}, rate.NewLimiter(1024, 1024)},
		{"DispatchLink", model.NodeSpec{Protocol: "vless", TLS: 2, Network: "tcp"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDispatcher()
			d.innerDisp = &mockInnerDispatcher{}
			defer d.CloseAll()
			nc := &tc.node
			applyDispatcherConfig(d, nc.Protocol, nc, []model.UserSpec{old}, nil)

			// Reproduce the reset between authorization and registration without
			// depending on goroutine scheduling or a production test hook.
			rotated := false
			d.SetSpeedLimitFunc(func(id string) *rate.Limiter {
				if id == old.UUID {
					applyDispatcherConfig(d, nc.Protocol, nc, []model.UserSpec{next}, nil)
					d.CloseUser(userEmail(old.ID))
					rotated = true
				}
				return tc.lim
			})

			dispatch := func(u model.UserSpec, conn *mockCloseConn) error {
				user, err := toMemoryUser(nc.Protocol, nc, u)
				if err != nil {
					t.Fatal(err)
				}
				ctx := session.ContextWithInbound(t.Context(), &session.Inbound{
					Source: net.TCPDestination(net.LocalHostIP, 12345), User: user, Conn: conn,
				})
				dest := net.TCPDestination(net.LocalHostIP, 443)
				if nc.Protocol == "vless" {
					return d.DispatchLink(ctx, dest, &transport.Link{Reader: nopReader{}, Writer: buf.Discard})
				}
				_, err = d.Dispatch(ctx, dest)
				return err
			}

			stale := &mockCloseConn{}
			if err := dispatch(old, stale); err == nil || !stale.closed.Load() {
				t.Errorf("old connection must be rejected and closed: err=%v closed=%v", err, stale.closed.Load())
			}
			if !rotated {
				t.Fatal("reset never ran")
			}
			if ips, count := d.GetConnectionState(); count != 0 || len(ips) != 0 {
				t.Errorf("old connection retained after reset: count=%d ips=%v", count, ips)
			}
			fresh := &mockCloseConn{}
			if err := dispatch(next, fresh); err != nil || fresh.closed.Load() {
				t.Fatalf("new credential rejected: err=%v closed=%v", err, fresh.closed.Load())
			}
		})
	}
}
