package xray

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	appstats "github.com/xtls/xray-core/app/stats"
	xrayCore "github.com/xtls/xray-core/core"
	xraystats "github.com/xtls/xray-core/features/stats"
	hysteriaAccount "github.com/xtls/xray-core/proxy/hysteria/account"
	ss2022 "github.com/xtls/xray-core/proxy/shadowsocks_2022"
	"github.com/xtls/xray-core/transport"
	"golang.org/x/time/rate"
)

func newStatsManager(t *testing.T) xraystats.Manager {
	t.Helper()
	mgr, err := appstats.NewManager(context.Background(), &appstats.Config{})
	if err != nil {
		t.Fatalf("stats.NewManager() error = %v", err)
	}
	return mgr
}

func mustRegisterCounter(t *testing.T, mgr xraystats.Manager, name string) xraystats.Counter {
	t.Helper()
	counter, err := mgr.RegisterCounter(name)
	if err != nil {
		t.Fatalf("RegisterCounter(%q) error = %v", name, err)
	}
	return counter
}

func counterName(userID int, direction string) string {
	return fmt.Sprintf("user>>>%s>>>traffic>>>%s", userEmail(userID), direction)
}

func newStatsBackedXray(t *testing.T, proto string, users []model.UserSpec, ld *LimitDispatcher) (*Xray, xraystats.Manager) {
	t.Helper()
	mgr := newStatsManager(t)
	inst := new(xrayCore.Instance)
	if err := inst.AddFeature(mgr); err != nil {
		t.Fatalf("Instance.AddFeature(stats) error = %v", err)
	}
	x := New(config.KernelConfig{Type: "xray"})
	x.instance = inst
	x.limitDispatcher = ld
	x.protocol = proto
	x.users = users
	x.cumTraffic = make(map[int][2]int64)
	x.running.Store(true)
	return x, mgr
}

func TestXrayProtocolsIncludesAllSupported(t *testing.T) {
	x := New(config.KernelConfig{Type: "xray"})
	got := x.Protocols()
	expected := []string{"vmess", "vless", "trojan", "shadowsocks", "hysteria", "socks", "http"}
	if len(got) != len(expected) {
		t.Fatalf("Protocols() = %v, want %v", got, expected)
	}
	set := make(map[string]bool, len(got))
	for _, p := range got {
		set[p] = true
	}
	for _, p := range expected {
		if !set[p] {
			t.Errorf("Protocols() missing %q", p)
		}
	}
}

func TestXrayGetUserTrafficUsesBuiltInStatsAndDispatcherState(t *testing.T) {
	users := []model.UserSpec{
		{ID: 1, UUID: "uuid-1"},
		{ID: 2, UUID: "uuid-2"},
	}

	ld := newTestDispatcher()
	email1 := userEmail(1)
	email2 := userEmail(2)
	ld.UpdateLimits(map[string]int{email1: 1, email2: 2}, nil, nil)
	ld.mu.Lock()
	ld.limitedIPs[email1] = map[string]int{"1.1.1.1": 1}
	ld.mu.Unlock()
	ref := &atomic.Int64{}
	ref.Store(1)
	ic := &ipCounter{}
	ic.ips.Store("2.2.2.2", ref)
	ld.unlimitedIPs.Store(email2, ic)
	ld.connCount.Store(7)

	x, mgr := newStatsBackedXray(t, "vless", users, ld)
	up1 := mustRegisterCounter(t, mgr, counterName(1, "uplink"))
	down1 := mustRegisterCounter(t, mgr, counterName(1, "downlink"))
	up2 := mustRegisterCounter(t, mgr, counterName(2, "uplink"))
	down2 := mustRegisterCounter(t, mgr, counterName(2, "downlink"))
	up1.Add(100)
	down1.Add(200)
	up2.Add(50)
	down2.Add(80)

	traffic, aliveIPs, connCount, err := x.GetUserTraffic(context.Background())
	if err != nil {
		t.Fatalf("GetUserTraffic() error = %v", err)
	}
	if connCount != 7 {
		t.Fatalf("connCount = %d, want 7", connCount)
	}
	if got := traffic[1]; got != [2]int64{100, 200} {
		t.Fatalf("traffic[1] = %v, want [100 200]", got)
	}
	if got := traffic[2]; got != [2]int64{50, 80} {
		t.Fatalf("traffic[2] = %v, want [50 80]", got)
	}
	if !aliveIPs[1]["1.1.1.1"] {
		t.Fatal("expected limited-user IP to be reported")
	}
	if !aliveIPs[2]["2.2.2.2"] {
		t.Fatal("expected unlimited-user IP to be reported")
	}

	up1.Add(30)
	down1.Add(40)
	traffic, _, _, err = x.GetUserTraffic(context.Background())
	if err != nil {
		t.Fatalf("second GetUserTraffic() error = %v", err)
	}
	if got := traffic[1]; got != [2]int64{130, 240} {
		t.Fatalf("traffic[1] after second poll = %v, want [130 240]", got)
	}
	if got := traffic[2]; got != [2]int64{50, 80} {
		t.Fatalf("traffic[2] after second poll = %v, want [50 80]", got)
	}
}

func TestXrayAggregateStatsSocksAndHTTPUsesUUID(t *testing.T) {
	for _, proto := range []string{"socks", "http"} {
		t.Run(proto, func(t *testing.T) {
			users := []model.UserSpec{{ID: 3, UUID: "socks-user-uuid"}}
			x, mgr := newStatsBackedXray(t, proto, users, nil)

			up := mustRegisterCounter(t, mgr, "user>>>socks-user-uuid>>>traffic>>>uplink")
			down := mustRegisterCounter(t, mgr, "user>>>socks-user-uuid>>>traffic>>>downlink")
			up.Add(512)
			down.Add(1024)

			traffic, _, _, err := x.GetUserTraffic(context.Background())
			if err != nil {
				t.Fatalf("GetUserTraffic() error = %v", err)
			}
			if got := traffic[3]; got != [2]int64{512, 1024} {
				t.Fatalf("traffic[3] = %v, want [512 1024]", got)
			}
		})
	}
}

func TestXrayUpdateDispatcherLimitsPropagatesDeviceAndSpeedMetadata(t *testing.T) {
	x := New(config.KernelConfig{Type: "xray"})
	ld := newTestDispatcher()
	x.limitDispatcher = ld

	users := []model.UserSpec{
		{ID: 7, UUID: "uuid-7", DeviceLimit: 2, SpeedLimit: 12},
		{ID: 9, UUID: "uuid-9", DeviceLimit: 0, SpeedLimit: 0},
	}

	x.updateDispatcherLimits(users)

	if got := ld.deviceLimits[userEmail(7)]; got != 2 {
		t.Fatalf("deviceLimits[email] = %d, want 2", got)
	}
	if got := ld.deviceLimits["uuid-7"]; got != 2 {
		t.Fatalf("deviceLimits[uuid] = %d, want 2", got)
	}
	if got := ld.speedLimits[userEmail(7)]; got != 12 {
		t.Fatalf("speedLimits[email] = %d, want 12", got)
	}
	if got := ld.emailToUUID[userEmail(7)]; got != "uuid-7" {
		t.Fatalf("emailToUUID[email] = %q, want uuid-7", got)
	}
	if _, ok := ld.deviceLimits[userEmail(9)]; ok {
		t.Fatal("unexpected device limit entry for unlimited user")
	}
}

func TestXraySetSpeedLimitFuncWiresDispatcher(t *testing.T) {
	x := New(config.KernelConfig{Type: "xray"})
	ld := newTestDispatcher()
	x.limitDispatcher = ld
	x.users = []model.UserSpec{{ID: 1, UUID: "uuid-1", SpeedLimit: 8}}
	x.updateDispatcherLimits(x.users)

	shared := rate.NewLimiter(7, 7)
	x.SetSpeedLimitFunc(func(uuid string) *rate.Limiter {
		if uuid != "uuid-1" {
			t.Fatalf("unexpected uuid: %s", uuid)
		}
		return shared
	})

	if got := ld.resolveSpeedLimiter(userEmail(1)); got != shared {
		t.Fatal("expected LimitDispatcher to resolve shared limiter from speedLimitFunc")
	}
}

func TestXrayDispatcherFallsBackToUserSpeedLimit(t *testing.T) {
	x := New(config.KernelConfig{Type: "xray"})
	ld := newTestDispatcher()
	x.limitDispatcher = ld
	x.updateDispatcherLimits([]model.UserSpec{{ID: 2, UUID: "uuid-2", SpeedLimit: 16}})

	if got := ld.resolveSpeedLimiter(userEmail(2)); got == nil {
		t.Fatal("expected fallback limiter derived from user speed limit")
	}
}

func TestXrayCapabilities(t *testing.T) {
	x := New(config.KernelConfig{Type: "xray"})
	caps := x.Capabilities()
	if !caps.PerUserSpeedLimit || !caps.DeviceLimit || !caps.BuiltInTrafficStats || !caps.AliveIPTracking || !caps.ForceCloseUser {
		t.Fatalf("unexpected positive xray capabilities: %+v", caps)
	}
	if caps.ForceCloseConnection {
		t.Fatalf("unexpected force-close-connection xray capability: %+v", caps)
	}
}

func TestXrayToMemoryUserSS2022AndHysteria(t *testing.T) {
	u := model.UserSpec{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"}

	// SS2022: toMemoryUser must encode user key identically to buildShadowsocks
	muSS, err := toMemoryUser("shadowsocks", &model.NodeSpec{
		Protocol: "shadowsocks",
		Cipher:   "2022-blake3-aes-128-gcm",
	}, u)
	if err != nil {
		t.Fatalf("toMemoryUser(ss2022) error = %v", err)
	}
	accSS, ok := muSS.Account.(*ss2022.MemoryAccount)
	if !ok {
		t.Fatalf("expected *ss2022.MemoryAccount, got %T", muSS.Account)
	}
	wantKey, _ := ss2022UserKey("2022-blake3-aes-128-gcm", u.UUID)
	if accSS.Key != wantKey {
		t.Fatalf("ss2022 key = %q, want %q", accSS.Key, wantKey)
	}

	// Hysteria2: toMemoryUser must build hysteriaAccount.MemoryAccount for hitless updates
	muHy, err := toMemoryUser("hysteria", &model.NodeSpec{
		Protocol: "hysteria",
		Version:  2,
	}, u)
	if err != nil {
		t.Fatalf("toMemoryUser(hysteria) error = %v", err)
	}
	accHy, ok := muHy.Account.(*hysteriaAccount.MemoryAccount)
	if !ok {
		t.Fatalf("expected *hysteriaAccount.MemoryAccount, got %T", muHy.Account)
	}
	if accHy.Auth != u.UUID {
		t.Fatalf("hysteria auth = %q, want %q", accHy.Auth, u.UUID)
	}
}

func TestXrayUpdateUsersLimitOnlyRefreshesDispatcher(t *testing.T) {
	x := New(config.KernelConfig{Type: "xray"})
	ld := newTestDispatcher()
	x.instance = new(xrayCore.Instance)
	x.limitDispatcher = ld
	x.users = []model.UserSpec{{ID: 1, UUID: "uuid-1", DeviceLimit: 1, SpeedLimit: 8}}

	added, removed, err := x.UpdateUsers([]model.UserSpec{{ID: 1, UUID: "uuid-1", DeviceLimit: 3, SpeedLimit: 16}})
	if err != nil {
		t.Fatalf("UpdateUsers() error = %v", err)
	}
	if added != 0 || removed != 0 {
		t.Fatalf("UpdateUsers() counts = (%d, %d), want (0, 0)", added, removed)
	}
	if got := ld.deviceLimits[userEmail(1)]; got != 3 {
		t.Fatalf("device limit after refresh = %d, want 3", got)
	}
	if got := ld.speedLimits[userEmail(1)]; got != 16 {
		t.Fatalf("speed limit after refresh = %d, want 16", got)
	}
}

func TestXrayRemoveUsersStopsKernelWhenLastUserRemoved(t *testing.T) {
	x := New(config.KernelConfig{Type: "xray"})
	x.instance = new(xrayCore.Instance)
	ld := newTestDispatcher()
	x.limitDispatcher = ld
	x.users = []model.UserSpec{{ID: 1, UUID: "uuid-1"}}
	x.running.Store(true)

	removed, err := x.RemoveUsers([]model.UserSpec{{ID: 1, UUID: "uuid-1"}})
	if err != nil {
		t.Fatalf("RemoveUsers() error = %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if x.IsRunning() {
		t.Fatal("expected xray to stop when last user is removed")
	}
}

func TestUserDiff_UUIDChangeRemovesOldAndAddsNew(t *testing.T) {
	oldUsers := []model.UserSpec{{ID: 1, UUID: "old-uuid"}}
	newUsers := []model.UserSpec{{ID: 1, UUID: "new-uuid"}}

	toAdd, toRemove := kernel.UserDiff(oldUsers, newUsers)
	if len(toRemove) != 1 || toRemove[0].ID != 1 || toRemove[0].UUID != "old-uuid" {
		t.Fatalf("toRemove = %+v, want old-uuid entry", toRemove)
	}
	if len(toAdd) != 1 || toAdd[0].ID != 1 || toAdd[0].UUID != "new-uuid" {
		t.Fatalf("toAdd = %+v, want new-uuid entry", toAdd)
	}
}

func TestXrayCloseUserConnectionsInterruptsDispatcher(t *testing.T) {
	x := New(config.KernelConfig{Type: "xray"})
	ld := newTestDispatcher()
	x.limitDispatcher = ld
	x.protocol = "trojan"
	x.updateDispatcherLimits([]model.UserSpec{{ID: 1, UUID: "old-uuid"}})

	r := &interruptTrackingReader{}
	w := &interruptTrackingWriter{}
	ld.trackLink(&transport.Link{Reader: r, Writer: w}, userEmail(1), "1.2.3.4", true, nil, context.Background())

	if err := x.CloseUserConnections(context.Background(), "old-uuid"); err != nil {
		t.Fatalf("CloseUserConnections() error = %v", err)
	}
	if !r.interrupted.Load() || !w.interrupted.Load() {
		t.Fatalf("expected active connection to be interrupted for old-uuid")
	}
}
