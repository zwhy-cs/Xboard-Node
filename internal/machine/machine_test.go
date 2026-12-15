package machine

import (
	"testing"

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
