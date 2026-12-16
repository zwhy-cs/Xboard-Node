package controlplane

import (
	"testing"

	"github.com/cedar2025/xboard-node/internal/model"
)

func TestNodeMailboxLatestStateAndNotifyCollapse(t *testing.T) {
	mb := NewNodeMailbox()
	cfg1 := &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 10010}
	cfg2 := &model.NodeSpec{Protocol: "vless", ServerPort: 10020}

	mb.Apply(Event{Type: EventSyncConfig, Config: cfg1})
	mb.Apply(Event{Type: EventSyncConfig, Config: cfg2})

	select {
	case <-mb.NotifyCh():
	default:
		t.Fatal("expected collapsed notify signal")
	}

	mb.MarkReady()
	state := mb.DrainIfReady()
	if !state.HasConfig || state.Config == nil {
		t.Fatal("expected config state")
	}
	if state.Config.Protocol != "vless" || state.Config.ServerPort != 10020 {
		t.Fatalf("unexpected config: %+v", state.Config)
	}
}

func TestNodeMailboxFullUsersOverwriteAndDeltaBeforeBaseline(t *testing.T) {
	mb := NewNodeMailbox()
	mb.Apply(Event{
		Type:        EventSyncUserDelta,
		DeltaAction: "add",
		DeltaUsers:  []model.UserSpec{{ID: 1, UUID: "u1"}},
	})
	mb.MarkReady()
	state := mb.DrainIfReady()
	if !state.NeedsReconcile {
		t.Fatal("expected reconcile when delta arrives before baseline")
	}

	mb.Apply(Event{Type: EventSyncUsers, Users: []model.UserSpec{{ID: 1, UUID: "u1"}}})
	mb.Apply(Event{Type: EventSyncUsers, Users: []model.UserSpec{{ID: 2, UUID: "u2"}}})
	state = mb.DrainIfReady()
	if !state.HasUsers {
		t.Fatal("expected users snapshot")
	}
	if len(state.Users) != 1 || state.Users[0].ID != 2 {
		t.Fatalf("unexpected users: %+v", state.Users)
	}
}

func TestNodeMailboxDevicesLatestWins(t *testing.T) {
	mb := NewNodeMailbox()
	mb.Apply(Event{Type: EventSyncDevices, DeviceUsers: map[int][]string{1: {"1.1.1.1"}}})
	mb.Apply(Event{Type: EventSyncDevices, DeviceUsers: map[int][]string{1: {"2.2.2.2"}}})
	mb.MarkReady()
	state := mb.DrainIfReady()
	if !state.HasDevices {
		t.Fatal("expected devices state")
	}
	if got := state.DeviceUsers[1][0]; got != "2.2.2.2" {
		t.Fatalf("unexpected device state: %v", state.DeviceUsers)
	}
}

func TestNodeMailboxReconcileNotifies(t *testing.T) {
	mb := NewNodeMailbox()
	mb.MarkReady()

	// Drain the MarkReady notification
	select {
	case <-mb.NotifyCh():
	default:
	}

	// Delta without baseline should trigger reconcile AND notify
	mb.Apply(Event{
		Type:        EventSyncUserDelta,
		DeltaAction: "add",
		DeltaUsers:  []model.UserSpec{{ID: 1, UUID: "u1"}},
	})

	select {
	case <-mb.NotifyCh():
	default:
		t.Fatal("expected notify on reconcile path")
	}

	state := mb.DrainIfReady()
	if !state.NeedsReconcile {
		t.Fatal("expected NeedsReconcile")
	}
}

func TestNodeMailboxSeedBaselineEnablesDelta(t *testing.T) {
	mb := NewNodeMailbox()
	mb.SeedBaseline([]model.UserSpec{{ID: 1, UUID: "u1"}, {ID: 2, UUID: "u2"}}, nil)
	mb.MarkReady()

	// Drain MarkReady notify
	select {
	case <-mb.NotifyCh():
	default:
	}

	// Delta should now apply incrementally, not trigger reconcile
	mb.Apply(Event{
		Type:        EventSyncUserDelta,
		DeltaAction: "add",
		DeltaUsers:  []model.UserSpec{{ID: 3, UUID: "u3"}},
	})

	select {
	case <-mb.NotifyCh():
	default:
		t.Fatal("expected notify after delta")
	}

	state := mb.DrainIfReady()
	if state.NeedsReconcile {
		t.Fatal("should not need reconcile after seeded baseline")
	}
	if !state.HasUsers {
		t.Fatal("expected users")
	}
	if len(state.Users) != 3 {
		t.Fatalf("expected 3 users, got %d: %+v", len(state.Users), state.Users)
	}
}

func TestNodeMailboxDeltaFailedApplyNotifies(t *testing.T) {
	mb := NewNodeMailbox()
	mb.SeedBaseline([]model.UserSpec{{ID: 1, UUID: "u1"}}, nil)
	mb.MarkReady()

	// Drain MarkReady notify
	select {
	case <-mb.NotifyCh():
	default:
	}

	// Invalid action should trigger reconcile and still notify
	mb.Apply(Event{
		Type:        EventSyncUserDelta,
		DeltaAction: "invalid_action",
		DeltaUsers:  []model.UserSpec{{ID: 2, UUID: "u2"}},
	})

	select {
	case <-mb.NotifyCh():
	default:
		t.Fatal("expected notify on failed delta apply")
	}

	state := mb.DrainIfReady()
	if !state.NeedsReconcile {
		t.Fatal("expected NeedsReconcile for invalid delta action")
	}
}

func TestNodeMailboxSyncUsersBaselinePreventsStaleUUIDResurrection(t *testing.T) {
	mb := NewNodeMailbox()
	mb.SeedBaseline([]model.UserSpec{
		{ID: 1, UUID: "old-uuid-1"},
		{ID: 2, UUID: "uuid-2"},
	}, nil)
	mb.MarkReady()

	// Drain MarkReady notify
	select {
	case <-mb.NotifyCh():
	default:
	}

	// Simulate REST poll observing subscription reset for user 1 (old-uuid-1 -> new-uuid-1).
	mb.SyncUsersBaseline([]model.UserSpec{
		{ID: 1, UUID: "new-uuid-1"},
		{ID: 2, UUID: "uuid-2"},
	})

	// Subsequent WS delta for an unrelated user must apply on top of the synced baseline,
	// never resurrecting old-uuid-1.
	mb.Apply(Event{
		Type:        EventSyncUserDelta,
		DeltaAction: "add",
		DeltaUsers:  []model.UserSpec{{ID: 3, UUID: "uuid-3"}},
	})

	state := mb.DrainIfReady()
	if state.NeedsReconcile {
		t.Fatal("expected incremental apply after SyncUsersBaseline")
	}
	if !state.HasUsers || len(state.Users) != 3 {
		t.Fatalf("expected 3 users, got %+v", state.Users)
	}
	byID := make(map[int]string, len(state.Users))
	for _, u := range state.Users {
		byID[u.ID] = u.UUID
	}
	if byID[1] != "new-uuid-1" {
		t.Fatalf("user 1 UUID = %q, want new-uuid-1 (old UUID must not be resurrected)", byID[1])
	}
	if byID[3] != "uuid-3" {
		t.Fatalf("user 3 UUID = %q, want uuid-3", byID[3])
	}
}

func TestNodeMailboxSyncUsersBaselineIfUnchangedProtectsConcurrentWSDelta(t *testing.T) {
	mb := NewNodeMailbox()
	mb.SeedBaseline([]model.UserSpec{
		{ID: 1, UUID: "old-uuid-1"},
	}, nil)
	mb.MarkReady()
	select {
	case <-mb.NotifyCh():
	default:
	}

	// Capture version before an async REST poll starts.
	verBeforePoll := mb.UsersVersion()

	// While REST poll is in-flight, WS delivers a subscription reset for user 1.
	mb.Apply(Event{
		Type:        EventSyncUserDelta,
		DeltaAction: "add",
		DeltaUsers:  []model.UserSpec{{ID: 1, UUID: "reset-uuid-1"}},
	})
	if mb.UsersVersion() == verBeforePoll {
		t.Fatal("expected UsersVersion to increment on WS user delta")
	}

	// Stale REST poll finishes with old-uuid-1 and attempts to sync baseline.
	if ok := mb.SyncUsersBaselineIfUnchanged([]model.UserSpec{{ID: 1, UUID: "old-uuid-1"}}, verBeforePoll); ok {
		t.Fatal("SyncUsersBaselineIfUnchanged must reject stale REST snapshot when WS updated users")
	}

	// Draining mailbox must still yield the newer WS reset-uuid-1!
	state := mb.DrainIfReady()
	if !state.HasUsers || len(state.Users) != 1 || state.Users[0].UUID != "reset-uuid-1" {
		t.Fatalf("expected mailbox to preserve WS reset-uuid-1, got %+v", state)
	}
}

func TestNodeMailboxConfigVersionIncrementsOnSyncConfig(t *testing.T) {
	mb := NewNodeMailbox()
	if got := mb.ConfigVersion(); got != 0 {
		t.Fatalf("initial ConfigVersion = %d, want 0", got)
	}

	mb.SeedBaseline(nil, &model.NodeSpec{Protocol: "shadowsocks", ServerPort: 8388})
	mb.Apply(Event{Type: EventSyncUsers, Users: []model.UserSpec{{ID: 1, UUID: "u1"}}})
	if got := mb.ConfigVersion(); got != 0 {
		t.Fatalf("ConfigVersion after baseline/users = %d, want 0", got)
	}

	mb.Apply(Event{Type: EventSyncConfig, Config: &model.NodeSpec{Protocol: "vless", ServerPort: 443, TLS: 2}})
	if got := mb.ConfigVersion(); got != 1 {
		t.Fatalf("ConfigVersion after first EventSyncConfig = %d, want 1", got)
	}

	mb.Apply(Event{Type: EventSyncConfig, Config: &model.NodeSpec{Protocol: "vless", ServerPort: 8443, TLS: 2}})
	if got := mb.ConfigVersion(); got != 2 {
		t.Fatalf("ConfigVersion after second EventSyncConfig = %d, want 2", got)
	}
}
