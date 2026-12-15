package xray

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	appstats "github.com/xtls/xray-core/app/stats"
	"github.com/xtls/xray-core/common/protocol"
	xrayCore "github.com/xtls/xray-core/core"
	xraystats "github.com/xtls/xray-core/features/stats"
	"github.com/xtls/xray-core/proxy/shadowsocks"
	ss2022 "github.com/xtls/xray-core/proxy/shadowsocks_2022"
	"github.com/xtls/xray-core/proxy/vless"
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

func TestXrayProtocolsOnlyRealityAndShadowsocks(t *testing.T) {
	x := New(config.KernelConfig{Type: "xray"})
	got := x.Protocols()
	expected := []string{"vless", "shadowsocks"}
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

func TestXrayToMemoryUserSS2022AndVLESS(t *testing.T) {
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
	if gotKey := base64.StdEncoding.EncodeToString(accSS.Key); gotKey != wantKey {
		t.Fatalf("ss2022 key = %q (len=%d), want %q", gotKey, len(accSS.Key), wantKey)
	}

	// VLESS REALITY: toMemoryUser must build *vless.MemoryAccount with flow preserved
	muVLESS, err := toMemoryUser("vless", &model.NodeSpec{
		Protocol: "vless",
		TLS:      2,
		Flow:     "xtls-rprx-vision",
	}, u)
	if err != nil {
		t.Fatalf("toMemoryUser(vless) error = %v", err)
	}
	accVLESS, ok := muVLESS.Account.(*vless.MemoryAccount)
	if !ok {
		t.Fatalf("expected *vless.MemoryAccount, got %T", muVLESS.Account)
	}
	if accVLESS.Flow != "xtls-rprx-vision" {
		t.Fatalf("vless flow = %q, want xtls-rprx-vision", accVLESS.Flow)
	}

	// Unsupported protocols must be rejected
	if _, err := toMemoryUser("vmess", &model.NodeSpec{Protocol: "vmess"}, u); err == nil {
		t.Fatal("expected unsupported protocol vmess to fail toMemoryUser")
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
	x.protocol = "shadowsocks"
	x.nodeConfig = &model.NodeSpec{Protocol: "shadowsocks", Cipher: "aes-128-gcm"}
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

func TestParseCipherTypeAndToMemoryUserStrictShadowsocks(t *testing.T) {
	ct, err := parseCipherType(" AES-128-GCM ")
	if err != nil || ct != shadowsocks.CipherType_AES_128_GCM {
		t.Fatalf("parseCipherType(AES-128-GCM) = (%v, %v), want AES_128_GCM", ct, err)
	}
	if _, err := parseCipherType("aes-128-cfb"); err == nil {
		t.Fatal("expected unknown cipher aes-128-cfb to return error")
	}
	if _, err := parseCipherType(""); err == nil {
		t.Fatal("expected empty cipher to return error")
	}

	u := model.UserSpec{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"}
	if _, err := toMemoryUser("shadowsocks", &model.NodeSpec{
		Protocol: "shadowsocks",
		Cipher:   "2022-blake3-chacha20-poly1305",
	}, u); err == nil {
		t.Fatal("expected 2022-blake3-chacha20-poly1305 to fail toMemoryUser")
	}
	if _, err := toMemoryUser("shadowsocks", &model.NodeSpec{
		Protocol: "shadowsocks",
		Cipher:   "unknown-cipher",
	}, u); err == nil {
		t.Fatal("expected unknown shadowsocks cipher to fail toMemoryUser")
	}
	if mu, err := toMemoryUser("shadowsocks", &model.NodeSpec{
		Protocol: "shadowsocks",
		Cipher:   " 2022-BLAKE3-AES-128-GCM ",
	}, u); err != nil || mu == nil {
		t.Fatalf("expected normalized SS2022 cipher to succeed, got (%v, %v)", mu, err)
	}
}

type stubUserManager struct {
	addErr     error
	removeErr  error
	added      []*protocol.MemoryUser
	removed    []string
	addCalls   int
	remCalls   int
}

func (s *stubUserManager) AddUser(_ context.Context, u *protocol.MemoryUser) error {
	s.addCalls++
	if s.addErr != nil {
		return s.addErr
	}
	s.added = append(s.added, u)
	return nil
}

func (s *stubUserManager) RemoveUser(_ context.Context, email string) error {
	s.remCalls++
	s.removed = append(s.removed, email)
	if s.removeErr != nil {
		return s.removeErr
	}
	return nil
}

func (s *stubUserManager) GetUser(_ context.Context, _ string) *protocol.MemoryUser   { return nil }
func (s *stubUserManager) GetUsers(_ context.Context) []*protocol.MemoryUser          { return nil }
func (s *stubUserManager) GetUsersCount(_ context.Context) int64                      { return int64(len(s.added)) }

func TestXrayAddUsersUUIDRotationFallbackOnFailure(t *testing.T) {
	oldUsers := []model.UserSpec{{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"}}
	newUsers := []model.UserSpec{{ID: 1, UUID: "4d5965c8-a60c-452a-a943-af83ec0bb0db"}}
	nc := &model.NodeSpec{Protocol: "vless", TLS: 2, ServerPort: 443}
	initialHash := kernel.ComputeHash(nc, oldUsers)

	t.Run("benign not-found on RemoveUser proceeds without rebuild", func(t *testing.T) {
		um := &stubUserManager{removeErr: errors.New("User user@1 not found.")}
		rebuildCalled := false
		x := New(config.KernelConfig{Type: "xray"})
		x.instance = new(xrayCore.Instance)
		x.limitDispatcher = newTestDispatcher()
		x.protocol = "vless"
		x.nodeConfig = nc
		x.users = oldUsers
		x.lastKernelHash = initialHash
		x.userManagerOverride = um
		x.rebuildFn = func(*model.NodeSpec, []model.UserSpec, kernel.TLSCert) error {
			rebuildCalled = true
			return nil
		}

		added, err := x.AddUsers(newUsers)
		if err != nil {
			t.Fatalf("AddUsers() error = %v", err)
		}
		if added != 1 {
			t.Fatalf("added = %d, want 1", added)
		}
		if rebuildCalled {
			t.Fatal("did not expect rebuild on benign not-found error")
		}
		if um.addCalls != 1 {
			t.Fatalf("addCalls = %d, want 1", um.addCalls)
		}
	})

	t.Run("non-not-found RemoveUser error triggers rebuild and preserves state on rebuild failure", func(t *testing.T) {
		um := &stubUserManager{removeErr: errors.New("validator locked")}
		rebuildCalled := false
		x := New(config.KernelConfig{Type: "xray"})
		x.instance = new(xrayCore.Instance)
		x.limitDispatcher = newTestDispatcher()
		x.protocol = "vless"
		x.nodeConfig = nc
		x.users = oldUsers
		x.lastKernelHash = initialHash
		x.userManagerOverride = um
		x.rebuildFn = func(_ *model.NodeSpec, users []model.UserSpec, _ kernel.TLSCert) error {
			rebuildCalled = true
			if len(users) != 1 || users[0].UUID != newUsers[0].UUID {
				t.Fatalf("unexpected rebuild users: %+v", users)
			}
			return errors.New("bind failed")
		}

		if _, err := x.AddUsers(newUsers); err == nil {
			t.Fatal("expected error when rebuild fails")
		}
		if !rebuildCalled {
			t.Fatal("expected fallback rebuild when RemoveUser returns non-not-found error")
		}
		if um.addCalls != 0 {
			t.Fatalf("expected AddUser not called after RemoveUser failure, got %d", um.addCalls)
		}
		if x.users[0].UUID != oldUsers[0].UUID || x.lastKernelHash != initialHash {
			t.Fatalf("expected x.users and lastKernelHash preserved on rebuild failure")
		}
	})

	t.Run("AddUser error triggers rebuild", func(t *testing.T) {
		um := &stubUserManager{addErr: errors.New("User user@1 already exists.")}
		rebuildCalled := false
		x := New(config.KernelConfig{Type: "xray"})
		x.instance = new(xrayCore.Instance)
		x.limitDispatcher = newTestDispatcher()
		x.protocol = "vless"
		x.nodeConfig = nc
		x.users = oldUsers
		x.lastKernelHash = initialHash
		x.userManagerOverride = um
		x.rebuildFn = func(_ *model.NodeSpec, users []model.UserSpec, _ kernel.TLSCert) error {
			rebuildCalled = true
			if len(users) != 1 || users[0].UUID != newUsers[0].UUID {
				t.Fatalf("unexpected rebuild users: %+v", users)
			}
			return nil
		}

		added, err := x.AddUsers(newUsers)
		if err != nil {
			t.Fatalf("AddUsers() error = %v", err)
		}
		if !rebuildCalled {
			t.Fatal("expected fallback rebuild when AddUser fails")
		}
		if added != 1 {
			t.Fatalf("added = %d, want 1", added)
		}
	})
}

func TestXrayUpdateUsersFallbackOnRemoveOrAddFailure(t *testing.T) {
	oldUsers := []model.UserSpec{{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"}}
	newUsers := []model.UserSpec{{ID: 1, UUID: "4d5965c8-a60c-452a-a943-af83ec0bb0db"}}
	nc := &model.NodeSpec{Protocol: "shadowsocks", Cipher: "aes-128-gcm", ServerPort: 8388}
	initialHash := kernel.ComputeHash(nc, oldUsers)

	t.Run("RemoveUser failure triggers rebuild and preserves state if rebuild fails", func(t *testing.T) {
		um := &stubUserManager{removeErr: errors.New("internal failure")}
		rebuildCalled := false
		x := New(config.KernelConfig{Type: "xray"})
		x.instance = new(xrayCore.Instance)
		x.limitDispatcher = newTestDispatcher()
		x.protocol = "shadowsocks"
		x.nodeConfig = nc
		x.users = oldUsers
		x.lastKernelHash = initialHash
		x.userManagerOverride = um
		x.rebuildFn = func(*model.NodeSpec, []model.UserSpec, kernel.TLSCert) error {
			rebuildCalled = true
			return errors.New("restart failed")
		}

		if _, _, err := x.UpdateUsers(newUsers); err == nil {
			t.Fatal("expected error when rebuild fails")
		}
		if !rebuildCalled {
			t.Fatal("expected fallback rebuild on non-not-found RemoveUser error")
		}
		if um.addCalls != 0 {
			t.Fatalf("expected AddUser not called after RemoveUser failure, got %d", um.addCalls)
		}
		if x.users[0].UUID != oldUsers[0].UUID || x.lastKernelHash != initialHash {
			t.Fatalf("expected x.users and lastKernelHash preserved on failed rebuild")
		}
	})

	t.Run("AddUser failure triggers rebuild and succeeds when rebuild succeeds", func(t *testing.T) {
		um := &stubUserManager{addErr: errors.New("duplicate")}
		rebuildCalled := false
		x := New(config.KernelConfig{Type: "xray"})
		x.instance = new(xrayCore.Instance)
		x.limitDispatcher = newTestDispatcher()
		x.protocol = "shadowsocks"
		x.nodeConfig = nc
		x.users = oldUsers
		x.lastKernelHash = initialHash
		x.userManagerOverride = um
		x.rebuildFn = func(_ *model.NodeSpec, users []model.UserSpec, _ kernel.TLSCert) error {
			rebuildCalled = true
			if len(users) != 1 || users[0].UUID != newUsers[0].UUID {
				t.Fatalf("unexpected rebuild users: %+v", users)
			}
			return nil
		}

		added, removed, err := x.UpdateUsers(newUsers)
		if err != nil {
			t.Fatalf("UpdateUsers() error = %v", err)
		}
		if !rebuildCalled {
			t.Fatal("expected fallback rebuild on AddUser error")
		}
		if added != 1 || removed != 1 {
			t.Fatalf("UpdateUsers() = (%d, %d), want (1, 1)", added, removed)
		}
	})
}

func TestXrayRemoveUsersFallbackOnFailure(t *testing.T) {
	allUsers := []model.UserSpec{
		{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"},
		{ID: 2, UUID: "4d5965c8-a60c-452a-a943-af83ec0bb0db"},
	}
	toRemove := []model.UserSpec{allUsers[0]}
	nc := &model.NodeSpec{Protocol: "vless", TLS: 2, ServerPort: 443}
	initialHash := kernel.ComputeHash(nc, allUsers)

	t.Run("benign not-found skips without rebuild", func(t *testing.T) {
		um := &stubUserManager{removeErr: errors.New("User user@1 not found.")}
		rebuildCalled := false
		x := New(config.KernelConfig{Type: "xray"})
		x.instance = new(xrayCore.Instance)
		x.limitDispatcher = newTestDispatcher()
		x.protocol = "vless"
		x.nodeConfig = nc
		x.users = allUsers
		x.lastKernelHash = initialHash
		x.userManagerOverride = um
		x.rebuildFn = func(*model.NodeSpec, []model.UserSpec, kernel.TLSCert) error {
			rebuildCalled = true
			return nil
		}

		removed, err := x.RemoveUsers(toRemove)
		if err != nil {
			t.Fatalf("RemoveUsers() error = %v", err)
		}
		if removed != 0 {
			t.Fatalf("removed = %d, want 0 (already absent)", removed)
		}
		if rebuildCalled {
			t.Fatal("did not expect rebuild on benign not-found error")
		}
		if len(x.users) != 1 || x.users[0].ID != 2 {
			t.Fatalf("expected remaining user 2, got %+v", x.users)
		}
	})

	t.Run("non-not-found error triggers rebuild and preserves state on rebuild failure", func(t *testing.T) {
		um := &stubUserManager{removeErr: errors.New("validator error")}
		rebuildCalled := false
		x := New(config.KernelConfig{Type: "xray"})
		x.instance = new(xrayCore.Instance)
		x.limitDispatcher = newTestDispatcher()
		x.protocol = "vless"
		x.nodeConfig = nc
		x.users = allUsers
		x.lastKernelHash = initialHash
		x.userManagerOverride = um
		x.rebuildFn = func(_ *model.NodeSpec, kept []model.UserSpec, _ kernel.TLSCert) error {
			rebuildCalled = true
			if len(kept) != 1 || kept[0].ID != 2 {
				t.Fatalf("unexpected rebuild kept users: %+v", kept)
			}
			return errors.New("restart failed")
		}

		if _, err := x.RemoveUsers(toRemove); err == nil {
			t.Fatal("expected error when rebuild fails")
		}
		if !rebuildCalled {
			t.Fatal("expected fallback rebuild on non-not-found RemoveUser error")
		}
		if len(x.users) != 2 || x.lastKernelHash != initialHash {
			t.Fatalf("expected x.users and lastKernelHash preserved on rebuild failure")
		}
	})

	t.Run("non-not-found error succeeds via rebuild", func(t *testing.T) {
		um := &stubUserManager{removeErr: errors.New("validator error")}
		rebuildCalled := false
		x := New(config.KernelConfig{Type: "xray"})
		x.instance = new(xrayCore.Instance)
		x.limitDispatcher = newTestDispatcher()
		x.protocol = "vless"
		x.nodeConfig = nc
		x.users = allUsers
		x.lastKernelHash = initialHash
		x.userManagerOverride = um
		x.rebuildFn = func(_ *model.NodeSpec, kept []model.UserSpec, _ kernel.TLSCert) error {
			rebuildCalled = true
			if len(kept) != 1 || kept[0].ID != 2 {
				t.Fatalf("unexpected rebuild kept users: %+v", kept)
			}
			return nil
		}

		removed, err := x.RemoveUsers(toRemove)
		if err != nil {
			t.Fatalf("RemoveUsers() error = %v", err)
		}
		if !rebuildCalled {
			t.Fatal("expected fallback rebuild on non-not-found RemoveUser error")
		}
		if removed != 1 {
			t.Fatalf("removed = %d, want 1", removed)
		}
	})
}
