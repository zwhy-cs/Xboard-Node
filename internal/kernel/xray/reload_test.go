package xray

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/proxy/shadowsocks"
)

func TestXrayReloadRestoresListenerRulesAndCurrentUUID(t *testing.T) {
	busy, err := net.Listen("tcp4", "127.0.0.2:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	cfg := model.NodeSpec{
		Protocol: "vless", Network: "tcp", TLS: 2, ListenIP: "127.0.0.1", ServerPort: busy.Addr().(*net.TCPAddr).Port,
		TLSSettings: M{"private_key": base64.RawURLEncoding.EncodeToString(make([]byte, 32)), "server_name": "example.org", "dest": "127.0.0.1:443"},
	}
	x := New(config.KernelConfig{})
	if err := x.Start(&cfg, []model.UserSpec{{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"}}); err != nil {
		t.Fatal(err)
	}
	defer x.Stop()
	initial := x.instance
	users := []model.UserSpec{{ID: 1, UUID: "4d5965c8-a60c-452a-a943-af83ec0bb0db"}}
	if _, err := x.AddUsers(users); err != nil {
		t.Fatal(err)
	}
	bad := cfg
	bad.ListenIP = "127.0.0.2"
	bad.Routes = []model.RouteRule{{Match: []string{"example.org"}, Action: "block"}}
	if err := x.Reload(&bad, users); err == nil || !x.IsRunning() || initial != x.instance {
		t.Fatalf("expected failed bind with original instance still running, got %v", err)
	}
	if rules := initial.Router.ListRule(); len(rules) != 0 {
		t.Fatalf("failed bind left new routes installed: %v", rules)
	}
	manager, err := x.getUserManager()
	if err != nil {
		t.Fatal(err)
	}
	want, err := toMemoryUser(cfg.Protocol, &cfg, users[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := manager.GetUser(t.Context(), userEmail(1)); got == nil || !want.Account.Equals(got.Account) {
		t.Fatal("rollback did not retain the rotated UUID")
	}
}

func TestXrayReloadShadowsocksTCP(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	listen := func() net.Listener {
		t.Helper()
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		check(err)
		return ln
	}
	freePort := func() int {
		ln := listen()
		defer ln.Close()
		return ln.Addr().(*net.TCPAddr).Port
	}
	echo := listen()
	echoPort := echo.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() { echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
			}()
		}
	}()

	x := New(config.KernelConfig{Type: "xray"})
	spec := model.NodeSpec{
		Protocol: "shadowsocks", Cipher: "aes-128-gcm", ListenIP: "127.0.0.1", ServerPort: freePort(),
		Routes: []model.RouteRule{{Match: []string{"example.org"}, Action: "block"}},
		// Xray blocks loopback by default. Permit only the local echo server for this test.
		CustomOutbounds: []model.OutboundConfig{{Tag: "direct", Protocol: "freedom", Settings: M{
			"firewall": []M{{"action": "allow", "network": "tcp", "ip": []string{"127.0.0.1"}, "port": echoPort}},
		}}},
	}
	users := []model.UserSpec{
		{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"},
		{ID: 2, UUID: "3ce726aa-feba-4897-82c0-a53ad75de074"},
	}
	check(x.Start(&spec, users))
	t.Cleanup(x.Stop)

	// Keep the very same encrypted stream across reloads. A reconnect would mask a dropped session.
	dial := func(port int) (net.Conn, error) {
		return net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	}
	open := func(port int, u model.UserSpec) (net.Conn, func()) {
		t.Helper()
		c, err := dial(port)
		check(err)
		t.Cleanup(func() { c.Close() })
		check(c.SetDeadline(time.Now().Add(3 * time.Second)))
		user, err := toMemoryUser(spec.Protocol, &spec, u)
		check(err)
		writer, err := shadowsocks.WriteTCPRequest(&protocol.RequestHeader{
			User: user, Address: xnet.LocalHostIP, Port: xnet.Port(echoPort),
		}, c)
		check(err)
		var reader buf.BufferedReader
		ping := func() {
			t.Helper()
			check(c.SetDeadline(time.Now().Add(3 * time.Second)))
			check(writer.WriteMultiBuffer(buf.MergeBytes(nil, []byte("ping"))))
			if reader.Reader == nil {
				reader.Reader, err = shadowsocks.ReadTCPResponse(user, c)
				check(err)
			}
			var reply [4]byte
			_, err := io.ReadFull(&reader, reply[:])
			check(err)
			if string(reply[:]) != "ping" {
				t.Fatalf("unexpected echo %q", reply)
			}
		}
		ping()
		return c, ping
	}

	old, pingOld := open(spec.ServerPort, users[0])
	routed := spec
	routed.Routes = []model.RouteRule{{Match: []string{"example.net"}, Action: "block"}}
	check(x.Reload(&routed, users))
	pingOld()
	check(x.Reload(&spec, users))
	pingOld()

	next := spec
	next.ServerPort = freePort()
	check(x.Reload(&next, users))
	// In xray-core v26.12+, removing an inbound closes connections owned by the
	// old listener (#7545), while keeping the instance and accumulated stats intact.
	check(old.SetReadDeadline(time.Now().Add(3 * time.Second)))
	if _, err := old.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("old listener connection still open after port change: %v", err)
	}
	if c, err := dial(spec.ServerPort); err == nil {
		c.Close()
		t.Fatal("old port still accepts connections")
	}

	current, pingCurrent := open(next.ServerPort, users[0])
	conflict := next
	conflict.ServerPort = echoPort
	if err := x.Reload(&conflict, users); err == nil {
		t.Fatal("reload to occupied port succeeded")
	}
	// Probing the conflicting port before RemoveHandler keeps current alive.
	pingCurrent()

	traffic, _, count, err := x.GetUserTraffic(t.Context())
	check(err)
	// Five four-byte round trips across old (3) and current (2) preserved on the same instance.
	if count != 1 || traffic[1][0] < 20 || traffic[1][1] < 20 {
		t.Fatalf("lost connection or traffic across reload: count=%d traffic=%v", count, traffic)
	}

	_, pingOther := open(next.ServerPort, users[1])
	rotated := model.UserSpec{ID: 1, UUID: "4d5965c8-a60c-452a-a943-af83ec0bb0db"}
	_, err = x.AddUsers([]model.UserSpec{rotated})
	check(err)
	check(current.SetReadDeadline(time.Now().Add(3 * time.Second)))
	if _, err := current.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("old credential still connected on %v: %v", current.RemoteAddr(), err)
	}
	pingOther()
	open(next.ServerPort, rotated)
}
