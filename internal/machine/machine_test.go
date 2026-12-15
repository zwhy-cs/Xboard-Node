package machine

import (
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/controlplane"
	"github.com/cedar2025/xboard-node/internal/panel"
)

func newTestOrchestrator() *Orchestrator {
	cfg := &config.Config{
		Panel:   config.PanelConfig{URL: "http://127.0.0.1:1"},
		Machine: &config.MachineConfig{MachineID: 1, Token: "tok"},
		Kernel:  config.KernelConfig{Type: "xray"},
	}
	return New(cfg)
}

func TestCleanupExitedNodeRemovesStaleHandleOnly(t *testing.T) {
	o := newTestOrchestrator()
	oldMB := controlplane.NewNodeMailbox()
	oldHandle := &nodeHandle{mailbox: oldMB}
	o.nodes[7] = oldHandle
	o.mailboxes[7] = oldMB
	o.statuses[7] = make(chan controlplane.StatusChange, 1)

	o.cleanupExitedNode(7, oldHandle)

	if _, ok := o.nodes[7]; ok {
		t.Fatal("expected exited node handle to be removed from o.nodes")
	}
	if _, ok := o.mailboxes[7]; ok {
		t.Fatal("expected exited node mailbox to be removed")
	}
	if _, ok := o.statuses[7]; ok {
		t.Fatal("expected exited node status channel to be removed")
	}

	// Stale cleanup must not remove a newer replacement handle.
	newMB := controlplane.NewNodeMailbox()
	newHandle := &nodeHandle{mailbox: newMB}
	o.nodes[7] = newHandle
	o.mailboxes[7] = newMB

	o.cleanupExitedNode(7, oldHandle)

	if o.nodes[7] != newHandle {
		t.Fatal("stale cleanup must not delete newer handle")
	}
	if o.mailboxes[7] != newMB {
		t.Fatal("stale cleanup must not delete newer mailbox")
	}
}

func TestEnqueueSyncNodesCoalescesToLatestOrder(t *testing.T) {
	o := newTestOrchestrator()

	o.onWSEvent(panel.WSEvent{
		Type:  panel.WSEventSyncNodes,
		Nodes: []panel.MachineNode{{ID: 1, Type: "vless"}},
	})
	o.onWSEvent(panel.WSEvent{
		Type:  panel.WSEventSyncNodes,
		Nodes: []panel.MachineNode{},
	})

	select {
	case <-o.syncNodesCh:
	default:
		t.Fatal("expected syncNodesCh notification")
	}

	nodes, ok := o.drainPendingNodes()
	if !ok {
		t.Fatal("expected pending nodes snapshot")
	}
	if len(nodes) != 0 {
		t.Fatalf("expected latest empty node list after coalescing, got %+v", nodes)
	}
}

func TestOnWSStatusReconnectRequestsRediscover(t *testing.T) {
	o := newTestOrchestrator()
	statusCh := make(chan controlplane.StatusChange, 1)
	o.registerNode(5, statusCh)

	o.onWSStatus(panel.WSStatusChange{Connected: true})

	select {
	case st := <-statusCh:
		if !st.Connected {
			t.Fatal("expected Connected=true status broadcast")
		}
	default:
		t.Fatal("expected status broadcast to registered node")
	}

	select {
	case <-o.rediscoverCh:
	default:
		t.Fatal("expected WS reconnect to trigger machine rediscovery")
	}
}

func TestStopNodeCleansUpStatusChannelAndPreventsStaleRegistration(t *testing.T) {
	o := newTestOrchestrator()
	mb := controlplane.NewNodeMailbox()
	done := make(chan struct{})
	cancelled := false
	h := &nodeHandle{
		cancel: func() {
			cancelled = true
			close(done)
		},
		done:    done,
		mailbox: mb,
	}
	o.nodes[9] = h
	o.mailboxes[9] = mb
	o.registerNodeForMailbox(9, mb, make(chan controlplane.StatusChange, 1))

	if _, ok := o.statuses[9]; !ok {
		t.Fatal("expected status channel to be registered for active mailbox")
	}

	o.stopNode(9)

	if !cancelled {
		t.Fatal("expected stopNode to cancel node handle")
	}
	if _, ok := o.nodes[9]; ok {
		t.Fatal("expected node handle removed")
	}
	if _, ok := o.mailboxes[9]; ok {
		t.Fatal("expected mailbox removed")
	}
	if _, ok := o.statuses[9]; ok {
		t.Fatal("expected status channel removed (must not leak on stopNode)")
	}

	// Late registration for the stopped mailbox must be ignored.
	o.registerNodeForMailbox(9, mb, make(chan controlplane.StatusChange, 1))
	if _, ok := o.statuses[9]; ok {
		t.Fatal("late registerNodeForMailbox for stopped node must not leak status channel")
	}
}

func TestApplyIntervalsHotUpdatesTickers(t *testing.T) {
	o := newTestOrchestrator()
	o.applyIntervals(panel.MachineBaseConfig{PullInterval: 60, PushInterval: 60})
	o.discoveryTicker = time.NewTicker(o.pullInterval)
	o.statusTicker = time.NewTicker(o.pushInterval)
	defer o.discoveryTicker.Stop()
	defer o.statusTicker.Stop()

	o.applyIntervals(panel.MachineBaseConfig{PullInterval: 10, PushInterval: 15})
	if o.pullInterval != 10*time.Second || o.pushInterval != 15*time.Second {
		t.Fatalf("intervals = (%v, %v), want (10s, 15s)", o.pullInterval, o.pushInterval)
	}

	// Minimum clamping to 5s
	o.applyIntervals(panel.MachineBaseConfig{PullInterval: 1, PushInterval: 2})
	if o.pullInterval != 5*time.Second || o.pushInterval != 5*time.Second {
		t.Fatalf("clamped intervals = (%v, %v), want (5s, 5s)", o.pullInterval, o.pushInterval)
	}
}
