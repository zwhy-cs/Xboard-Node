package machine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/controlplane"
	"github.com/cedar2025/xboard-node/internal/panel"
	"github.com/gorilla/websocket"
)

func TestDisabledMachineStopsAllNodes(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/server/machine/nodes":
			if calls.Add(1) > 1 {
				w.WriteHeader(403)
				_, _ = w.Write([]byte(`{"message":"Machine not found or disabled"}`))
				return
			}
			_, _ = w.Write([]byte(`{"nodes":[{"id":1,"type":"shadowsocks"},{"id":2,"type":"shadowsocks"}]}`))
		case "/api/v2/server/handshake":
			_, _ = w.Write([]byte(`{"websocket":{"enabled":false}}`))
		case "/api/v2/server/config":
			_, _ = w.Write([]byte(`{"protocol":"shadowsocks","server_port":8388,"cipher":"aes-128-gcm"}`))
		case "/api/v2/server/user":
			_, _ = w.Write([]byte(`{"users":[]}`))
		}
	}))
	defer ts.Close()
	o := New(&config.Config{
		Panel:   config.PanelConfig{URL: ts.URL},
		Machine: &config.MachineConfig{MachineID: 1, Token: "token"},
		Node:    config.NodeConfig{TrackInterval: 10, DeviceReportInterval: 30},
		WS:      config.WSConfig{DiscoveryInterval: 60},
	})
	o.requestRediscover()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := o.run(ctx); !errors.Is(err, panel.ErrAccessRevoked) {
		t.Fatalf("expected machine revocation, got %v", err)
	}
	if len(o.nodes) != 0 || len(o.mailboxes) != 0 || len(o.statuses) != 0 || o.getWS() != nil {
		t.Fatal("disabled machine retained node registrations")
	}
}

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
	o.eventsMu.Lock()
	o.statuses[5] = statusCh
	o.eventsMu.Unlock()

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
		cancel: func(cause error) {
			cancelled = errors.Is(cause, panel.ErrAccessRevoked)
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

func TestReconcileNodesSendsPongOnNewNode(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	pongCh := make(chan struct{}, 4)

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteJSON(map[string]any{"event": "auth.success"})
		for {
			var msg struct {
				Event string `json:"event"`
			}
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			if msg.Event == "pong" {
				select {
				case pongCh <- struct{}{}:
				default:
				}
			}
		}
	}))
	defer wsSrv.Close()

	releasePanel := make(chan struct{})
	panelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-releasePanel
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer panelSrv.Close()
	panelReleased := false
	release := func() {
		if !panelReleased {
			panelReleased = true
			close(releasePanel)
		}
	}
	defer release()

	o := New(&config.Config{
		Panel:   config.PanelConfig{URL: panelSrv.URL},
		Machine: &config.MachineConfig{MachineID: 1, Token: "tok"},
		Kernel:  config.KernelConfig{Type: "xray"},
	})
	wsHost := strings.TrimPrefix(wsSrv.URL, "http://")
	wsClient := panel.NewWSClient("ws://"+wsHost, "tok", 0, panel.WSClientConfig{MachineID: 1}, func(panel.WSEvent) {}, nil, nil)

	wsCtx, wsCancel := context.WithCancel(context.Background())
	defer wsCancel()
	o.wsMu.Lock()
	o.ws = wsClient
	o.wsCancel = wsCancel
	o.wsMu.Unlock()
	go wsClient.Run(wsCtx)

	deadline := time.After(2 * time.Second)
	for !wsClient.IsConnected() {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for machine ws connection")
		case <-time.After(20 * time.Millisecond):
		}
	}

	nodeCtx, nodeCancel := context.WithCancel(context.Background())
	defer nodeCancel()

	// Adding a new node must trigger an immediate WS pong so Xboard refreshes node_ws_alive.
	o.reconcileNodes(nodeCtx, []panel.MachineNode{{ID: 10, Type: "vless", Name: "n10"}})
	select {
	case <-pongCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected immediate WS pong after adding new machine node")
	}

	// Reconciling the exact same node set again (no new nodes) must not emit extra pong.
	o.reconcileNodes(nodeCtx, []panel.MachineNode{{ID: 10, Type: "vless", Name: "n10"}})
	select {
	case <-pongCh:
		t.Fatal("did not expect WS pong when no new nodes were added")
	case <-time.After(150 * time.Millisecond):
	}

	release()
	nodeCancel()
	o.stopAll()
}

func TestWSDiscoveryRediscoversAfterLongDisconnect(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}

	ws2Connected := make(chan struct{}, 2)
	ws2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteJSON(map[string]any{"event": "auth.success"})
		select {
		case ws2Connected <- struct{}{}:
		default:
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer ws2Srv.Close()
	ws2URL := "ws://" + strings.TrimPrefix(ws2Srv.URL, "http://")

	var handshakeCalls atomic.Int32
	var wsEnabled atomic.Bool
	wsEnabled.Store(true)
	var currentWSURL atomic.Value
	currentWSURL.Store(ws2URL)

	panelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/server/handshake":
			handshakeCalls.Add(1)
			urlStr, _ := currentWSURL.Load().(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"websocket": map[string]any{
					"enabled": wsEnabled.Load(),
					"ws_url":  urlStr,
				},
			})
		case "/api/v2/server/machine/nodes":
			_, _ = w.Write([]byte(`{"nodes":[],"base_config":{"push_interval":60,"pull_interval":60}}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer panelSrv.Close()

	o := New(&config.Config{
		Panel:   config.PanelConfig{URL: panelSrv.URL},
		Machine: &config.MachineConfig{MachineID: 1, Token: "tok"},
		Kernel:  config.KernelConfig{Type: "xray"},
	})
	o.wsRediscoverAfter = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		o.stopAll()
	}()

	// Attach a disconnected stale WS client pointing to an unreachable URL.
	o.replaceWS(ctx, "ws://127.0.0.1:1")
	o.wsMu.Lock()
	o.wsDisconnectAt = time.Now()
	o.wsMu.Unlock()

	// Before threshold: must NOT re-handshake.
	o.wsDiscovery(ctx)
	if got := handshakeCalls.Load(); got != 0 {
		t.Fatalf("handshakeCalls before threshold = %d, want 0", got)
	}

	// After threshold: must re-handshake and switch to the new ws2URL.
	o.wsMu.Lock()
	o.wsDisconnectAt = time.Now().Add(-time.Second)
	o.wsMu.Unlock()

	o.wsDiscovery(ctx)
	if got := handshakeCalls.Load(); got != 1 {
		t.Fatalf("handshakeCalls after long disconnect = %d, want 1", got)
	}
	select {
	case <-ws2Connected:
	case <-time.After(2 * time.Second):
		t.Fatal("expected machine orchestrator to reconnect to rediscovered ws_url")
	}

	// Simulate long disconnect again while panel disables WS -> switch to REST-only.
	wsEnabled.Store(false)
	o.stopWS()
	o.replaceWS(ctx, "ws://127.0.0.1:1")
	o.wsMu.Lock()
	o.wsDisconnectAt = time.Now().Add(-time.Second)
	o.wsMu.Unlock()

	o.wsDiscovery(ctx)
	if got := handshakeCalls.Load(); got != 2 {
		t.Fatalf("handshakeCalls when disabling ws = %d, want 2", got)
	}
	if o.getWS() != nil {
		t.Fatal("expected ws client to be cleared after panel disabled WS")
	}
}

func TestOnWSStatusForIgnoresStaleClient(t *testing.T) {
	o := newTestOrchestrator()
	statusCh := make(chan controlplane.StatusChange, 4)
	o.eventsMu.Lock()
	o.statuses[1] = statusCh
	o.eventsMu.Unlock()

	staleWS := panel.NewWSClient("ws://127.0.0.1:1", "tok", 0, panel.WSClientConfig{MachineID: 1}, nil, nil, nil)
	activeWS := panel.NewWSClient("ws://127.0.0.1:2", "tok", 0, panel.WSClientConfig{MachineID: 1}, nil, nil, nil)

	o.wsMu.Lock()
	o.ws = activeWS
	o.wsDisconnectAt = time.Time{}
	o.wsMu.Unlock()

	// Stale disconnect must not dirty activeWS's wsDisconnectAt or broadcast.
	o.onWSStatusFor(staleWS, panel.WSStatusChange{Connected: false})
	o.wsMu.RLock()
	discAt := o.wsDisconnectAt
	o.wsMu.RUnlock()
	if !discAt.IsZero() {
		t.Fatalf("stale disconnect polluted wsDisconnectAt: %v", discAt)
	}
	select {
	case st := <-statusCh:
		t.Fatalf("unexpected status broadcast from stale WS client: %+v", st)
	default:
	}

	// Stale reconnect must not broadcast or trigger rediscovery.
	o.onWSStatusFor(staleWS, panel.WSStatusChange{Connected: true})
	select {
	case <-o.rediscoverCh:
		t.Fatal("unexpected rediscover trigger from stale WS client")
	default:
	}

	// Active disconnect updates wsDisconnectAt and broadcasts.
	o.onWSStatusFor(activeWS, panel.WSStatusChange{Connected: false})
	o.wsMu.RLock()
	discAt = o.wsDisconnectAt
	o.wsMu.RUnlock()
	if discAt.IsZero() {
		t.Fatal("expected active WS disconnect to record wsDisconnectAt")
	}
	select {
	case st := <-statusCh:
		if st.Connected {
			t.Fatal("expected Connected=false broadcast for active WS client")
		}
	default:
		t.Fatal("expected status broadcast for active WS client")
	}

	// After stopWS() clears o.ws to nil, callbacks from former activeWS must be ignored.
	o.stopWS()
	o.onWSStatusFor(activeWS, panel.WSStatusChange{Connected: false})
	o.wsMu.RLock()
	discAt = o.wsDisconnectAt
	o.wsMu.RUnlock()
	if !discAt.IsZero() {
		t.Fatalf("callback after stopWS polluted wsDisconnectAt: %v", discAt)
	}
}

func TestOnWSEventDisabledNodeTriggersRediscoverWithoutDisruptingSibling(t *testing.T) {
	o := newTestOrchestrator()
	mbSibling := controlplane.NewNodeMailbox()
	mbSibling.MarkReady()
	mbDisabled := controlplane.NewNodeMailbox()
	mbDisabled.MarkReady()

	o.eventsMu.Lock()
	o.mailboxes[1] = mbSibling
	o.mailboxes[2] = mbDisabled
	o.eventsMu.Unlock()

	disabled := false
	o.onWSEvent(panel.WSEvent{
		Type:   panel.WSEventSyncConfig,
		NodeID: 2,
		Config: &panel.NodeConfig{Enabled: &disabled},
	})

	select {
	case <-o.rediscoverCh:
	default:
		t.Fatal("expected disabled sync.config to trigger machine rediscovery")
	}

	if st := mbSibling.DrainIfReady(); st.HasConfig || st.HasUsers || st.NeedsReconcile {
		t.Fatalf("disabled node event unexpectedly dirtied sibling mailbox: %+v", st)
	}
	if st := mbDisabled.DrainIfReady(); st.HasConfig || st.HasUsers || st.NeedsReconcile {
		t.Fatalf("disabled node event should not enqueue invalid config into mailbox: %+v", st)
	}
}
