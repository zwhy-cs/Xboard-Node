// Package machine implements the machine-mode orchestrator that dynamically
// discovers nodes from the panel's machine API and manages their lifecycles.
package machine

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/controlplane"
	"github.com/cedar2025/xboard-node/internal/monitor"
	"github.com/cedar2025/xboard-node/internal/nlog"
	"github.com/cedar2025/xboard-node/internal/panel"
	"github.com/cedar2025/xboard-node/internal/service"
)

const defaultWSRediscoverAfter = 10 * time.Minute

// nodeHandle tracks a running node service.
type nodeHandle struct {
	cancel  context.CancelCauseFunc
	done    chan struct{}
	mailbox *controlplane.NodeMailbox
}

// Orchestrator manages all nodes bound to a panel machine. It:
//   - discovers nodes via GET /machine/nodes
//   - starts / stops Service instances as nodes are added / removed
//   - maintains a shared WS connection that demuxes events by node_id
//   - reports machine-level load via POST /machine/status
type Orchestrator struct {
	cfg    *config.Config
	client *panel.Client // machine-level client (no node_id)

	mu    sync.Mutex
	nodes map[int]*nodeHandle // node_id → handle

	// Per-node mailbox keyed by node_id. Shared WS events are aggregated here
	// and each node service drains the latest state when ready.
	eventsMu  sync.RWMutex
	mailboxes map[int]*controlplane.NodeMailbox
	statuses  map[int]chan<- controlplane.StatusChange

	// Shared WS client (nil when WS is disabled).
	wsMu              sync.RWMutex
	ws                *panel.WSClient
	wsCancel          context.CancelFunc
	wsURL             string
	wsDisconnectAt    time.Time
	wsRediscoverAfter time.Duration

	// Serialized node reconciliation: sync.nodes bursts coalesce into
	// pendingNodes (latest-wins) and execute strictly in order on Run()'s loop.
	reconcileMu     sync.Mutex
	syncNodesMu     sync.Mutex
	pendingNodes    []panel.MachineNode
	hasPendingNodes bool
	syncNodesCh     chan struct{}
	rediscoverCh    chan struct{}

	pullInterval    time.Duration
	pushInterval    time.Duration
	discoveryTicker *time.Ticker
	statusTicker    *time.Ticker
}

// New creates a machine orchestrator from the given config.
func New(cfg *config.Config) *Orchestrator {
	panelCfg := config.PanelConfig{
		URL:       cfg.Panel.URL,
		Token:     cfg.Machine.Token,
		MachineID: cfg.Machine.MachineID,
	}
	return &Orchestrator{
		cfg:          cfg,
		client:       panel.NewClient(panelCfg),
		nodes:        make(map[int]*nodeHandle),
		mailboxes:    make(map[int]*controlplane.NodeMailbox),
		statuses:     make(map[int]chan<- controlplane.StatusChange),
		syncNodesCh:  make(chan struct{}, 1),
		rediscoverCh: make(chan struct{}, 1),
	}
}

// Run is the main loop. It blocks until ctx is cancelled.
func (o *Orchestrator) Run(ctx context.Context) error {
	err := o.run(ctx)
	return controlplane.RetryRevoked(ctx, err, o.pullInterval, func() error {
		return New(o.cfg).run(ctx)
	})
}

func (o *Orchestrator) run(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	nodesResp, err := o.client.GetMachineNodes()
	if err != nil {
		return fmt.Errorf("initial node discovery: %w", err)
	}

	o.applyIntervals(nodesResp.BaseConfig)
	nlog.Core().Info(fmt.Sprintf("machine %d: discovered %d nodes",
		o.cfg.Machine.MachineID, len(nodesResp.Nodes)))

	// Start initial nodes first so per-node mailboxes are registered before
	// the shared machine WS connects and receives the initial full-sync burst.
	for _, n := range nodesResp.Nodes {
		o.startNode(ctx, n)
	}

	// Start machine-level WS (even when the machine currently has 0 nodes so
	// sync.nodes can immediately attach the first node).
	o.tryStartWS(ctx)

	discoveryTicker := time.NewTicker(o.pullInterval)
	statusTicker := time.NewTicker(o.pushInterval)
	o.discoveryTicker = discoveryTicker
	o.statusTicker = statusTicker
	wsDiscoveryInterval := time.Duration(o.cfg.WS.DiscoveryInterval) * time.Second
	if wsDiscoveryInterval < 30*time.Second {
		wsDiscoveryInterval = 60 * time.Second
	}
	wsDiscoveryTicker := time.NewTicker(wsDiscoveryInterval)
	defer func() {
		discoveryTicker.Stop()
		statusTicker.Stop()
		o.discoveryTicker = nil
		o.statusTicker = nil
	}()
	defer wsDiscoveryTicker.Stop()

	for {
		select {
		case err := <-o.client.Revoked():
			cancel(err)
			o.stopAll()
			return err
		case <-ctx.Done():
			o.stopAll()
			return nil

		case <-o.syncNodesCh:
			if nodes, ok := o.drainPendingNodes(); ok {
				o.reconcileNodes(ctx, nodes)
			}

		case <-o.rediscoverCh:
			o.rediscover(ctx)

		case <-discoveryTicker.C:
			o.rediscover(ctx)

		case <-statusTicker.C:
			o.reportMachineStatus()

		case <-wsDiscoveryTicker.C:
			o.wsDiscovery(ctx)
		}
	}
}

// ─── Node lifecycle ──────────────────────────────────────────────────────

func (o *Orchestrator) startNode(ctx context.Context, mn panel.MachineNode) bool {
	o.mu.Lock()
	if _, exists := o.nodes[mn.ID]; exists {
		o.mu.Unlock()
		return false
	}

	nodeCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	mb := controlplane.NewNodeMailbox()
	handle := &nodeHandle{cancel: cancel, done: done, mailbox: mb}
	o.nodes[mn.ID] = handle
	o.mu.Unlock()

	o.eventsMu.Lock()
	o.mailboxes[mn.ID] = mb
	o.eventsMu.Unlock()

	nodeCfg := o.cfg.ExpandMachineNode(mn.ID, mn.Type)

	perNodeClient := o.client.ForNode(mn.ID)

	// Always wire machineNodePush so that if WS connects later via discovery,
	// already-running nodes immediately receive real-time WS events via mailbox.
	push := &machineNodePush{
		nodeID: mn.ID,
		getWS:  o.getWS,
	}

	// The registerFn is called by MachinePanelControlPlane.Initial() to expose
	// the node mailbox + status channel to the Service.
	nodeID := mn.ID
	registerFn := func(st chan<- controlplane.StatusChange) *controlplane.NodeMailbox {
		o.registerNodeForMailbox(nodeID, mb, st)
		return mb
	}

	cp := controlplane.NewMachinePanelControlPlane(perNodeClient, push, registerFn)
	svc := service.NewWithControlPlane(nodeCfg, cp)

	nlog.Core().Info(fmt.Sprintf("machine: starting node %d (%s/%s)",
		mn.ID, mn.Type, mn.Name))

	go func() {
		defer close(done)
		defer cancel(nil)
		defer o.cleanupExitedNode(mn.ID, handle)
		if err := svc.Run(nodeCtx); err != nil {
			nlog.Core().Error("machine node exited with error",
				"node_id", mn.ID, "error", err)
		}
	}()
	return true
}

func (o *Orchestrator) stopNode(nodeID int) {
	o.stopNodes([]int{nodeID})
}

// stopNodes removes and cancels the specified nodes, cleaning up their mailbox
// and status registrations immediately, then waits in parallel for all of them
// to stop so removed ports are freed before any newly added nodes start.
func (o *Orchestrator) stopNodes(nodeIDs []int) {
	if len(nodeIDs) == 0 {
		return
	}

	var handles []*nodeHandle
	var stoppedIDs []int
	o.mu.Lock()
	for _, nodeID := range nodeIDs {
		if h, ok := o.nodes[nodeID]; ok {
			delete(o.nodes, nodeID)
			handles = append(handles, h)
			stoppedIDs = append(stoppedIDs, nodeID)
		}
	}
	o.mu.Unlock()

	if len(handles) == 0 {
		return
	}

	o.eventsMu.Lock()
	for _, nodeID := range stoppedIDs {
		delete(o.mailboxes, nodeID)
		delete(o.statuses, nodeID)
	}
	o.eventsMu.Unlock()

	for _, nodeID := range stoppedIDs {
		nlog.Core().Info(fmt.Sprintf("machine: stopping node %d", nodeID))
	}
	for _, h := range handles {
		h.cancel(panel.ErrAccessRevoked)
	}

	for _, h := range handles {
		<-h.done
	}
}

func (o *Orchestrator) stopAll() {
	o.mu.Lock()
	handles := make(map[int]*nodeHandle, len(o.nodes))
	for id, h := range o.nodes {
		handles[id] = h
	}
	o.mu.Unlock()

	for id, h := range handles {
		nlog.Core().Info(fmt.Sprintf("machine: stopping node %d", id))
		h.cancel(nil)
	}
	for _, h := range handles {
		<-h.done
	}

	o.stopWS()
}

// ─── Node discovery ──────────────────────────────────────────────────────

func (o *Orchestrator) rediscover(ctx context.Context) {
	nodesResp, err := o.client.GetMachineNodes()
	if err != nil {
		nlog.Core().Warn("machine node discovery failed", "error", err)
		return
	}
	o.applyIntervals(nodesResp.BaseConfig)
	o.reconcileNodes(ctx, nodesResp.Nodes)
}

func (o *Orchestrator) enqueueSyncNodes(nodes []panel.MachineNode) {
	copied := make([]panel.MachineNode, len(nodes))
	copy(copied, nodes)

	o.syncNodesMu.Lock()
	o.pendingNodes = copied
	o.hasPendingNodes = true
	o.syncNodesMu.Unlock()

	select {
	case o.syncNodesCh <- struct{}{}:
	default:
	}
}

func (o *Orchestrator) drainPendingNodes() ([]panel.MachineNode, bool) {
	o.syncNodesMu.Lock()
	defer o.syncNodesMu.Unlock()
	if !o.hasPendingNodes {
		return nil, false
	}
	nodes := o.pendingNodes
	o.pendingNodes = nil
	o.hasPendingNodes = false
	return nodes, true
}

func (o *Orchestrator) requestRediscover() {
	select {
	case o.rediscoverCh <- struct{}{}:
	default:
	}
}

func (o *Orchestrator) reconcileNodes(ctx context.Context, nodes []panel.MachineNode) {
	o.reconcileMu.Lock()
	defer o.reconcileMu.Unlock()

	wanted := make(map[int]panel.MachineNode, len(nodes))
	for _, n := range nodes {
		wanted[n.ID] = n
	}

	o.mu.Lock()
	var toRemove []int
	for id := range o.nodes {
		if _, ok := wanted[id]; !ok {
			toRemove = append(toRemove, id)
		}
	}
	o.mu.Unlock()

	if len(toRemove) > 0 {
		o.stopNodes(toRemove)
	}

	added := 0
	for _, n := range nodes {
		if o.startNode(ctx, n) {
			added++
		}
	}
	if added > 0 {
		// Proactively send a WS pong so Xboard refreshes node_ws_alive for the
		// newly added machineNodeIds immediately instead of waiting up to 55s
		// for the next server ping cycle.
		if ws := o.getWS(); ws != nil && ws.IsConnected() {
			ws.SendPong()
		}
	}
}

// ─── Machine status reporting ────────────────────────────────────────────

func (o *Orchestrator) reportMachineStatus() {
	s := monitor.Collect()
	if err := o.client.ReportMachineStatus(
		s.CPU,
		[2]uint64{s.MemTotal, s.MemUsed},
		[2]uint64{s.SwapTotal, s.SwapUsed},
		[2]uint64{s.DiskTotal, s.DiskUsed},
		s.NetInSpeed, s.NetOutSpeed,
	); err != nil {
		nlog.Core().Warn("machine status report failed", "error", err)
	}
}

// ─── WS mux ─────────────────────────────────────────────────────────────

func (o *Orchestrator) getWS() *panel.WSClient {
	o.wsMu.RLock()
	defer o.wsMu.RUnlock()
	return o.ws
}

func (o *Orchestrator) stopWS() {
	o.wsMu.Lock()
	wsCancel := o.wsCancel
	o.wsCancel = nil
	o.ws = nil
	o.wsURL = ""
	o.wsDisconnectAt = time.Time{}
	o.wsMu.Unlock()
	if wsCancel != nil {
		wsCancel()
	}
}

func (o *Orchestrator) replaceWS(ctx context.Context, wsURL string) {
	wsCfg := panel.WSClientConfig{
		StatusInterval:   time.Duration(o.cfg.WS.StatusInterval) * time.Second,
		HandshakeTimeout: time.Duration(o.cfg.WS.HandshakeTimeout) * time.Second,
		BackoffInitial:   time.Duration(o.cfg.WS.BackoffInitial) * time.Second,
		BackoffMax:       time.Duration(o.cfg.WS.BackoffMax) * time.Second,
		MachineID:        o.cfg.Machine.MachineID,
	}

	var wsClient *panel.WSClient
	wsClient = panel.NewWSClient(
		wsURL,
		o.cfg.Machine.Token,
		0, // no single node_id
		wsCfg,
		func(ev panel.WSEvent) {
			if o.getWS() != wsClient {
				return
			}
			o.onWSEvent(ev)
		},
		func(st panel.WSStatusChange) {
			o.onWSStatusFor(wsClient, st)
		},
		nil, // per-node status is sent via machineNodePush
	)

	wsCtx, wsCancel := context.WithCancel(ctx)
	o.wsMu.Lock()
	oldCancel := o.wsCancel
	o.ws = wsClient
	o.wsCancel = wsCancel
	o.wsURL = wsURL
	o.wsDisconnectAt = time.Time{}
	o.wsMu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	go wsClient.Run(wsCtx)
}

func (o *Orchestrator) tryStartWS(ctx context.Context) bool {
	hs, err := o.client.Handshake()
	if err != nil {
		nlog.Core().Warn("machine ws handshake failed, REST only", "error", err)
		return false
	}
	if !hs.WebSocket.Enabled || hs.WebSocket.WSURL == "" {
		nlog.Core().Info("machine: ws disabled by panel, REST only")
		return false
	}

	o.replaceWS(ctx, hs.WebSocket.WSURL)
	nlog.Core().Info("machine: ws mux started")
	return true
}

// wsDiscovery mirrors Node mode's WS rediscovery logic:
//  1. When REST-only (ws == nil), periodically re-handshake to detect newly enabled WS.
//  2. When WS has been disconnected longer than wsRediscoverAfter (default 10m),
//     re-handshake to pick up a new ws_url, restart the WS mux, or fall back to
//     REST-only if WS was disabled on the panel.
func (o *Orchestrator) wsDiscovery(ctx context.Context) {
	o.wsMu.RLock()
	ws := o.ws
	disconnectedAt := o.wsDisconnectAt
	threshold := o.wsRediscoverAfter
	o.wsMu.RUnlock()

	if threshold <= 0 {
		threshold = defaultWSRediscoverAfter
	}

	if ws == nil {
		if o.tryStartWS(ctx) {
			o.rediscover(ctx)
		}
		return
	}

	if ws.IsConnected() || disconnectedAt.IsZero() || time.Since(disconnectedAt) <= threshold {
		return
	}

	nlog.Core().Info("machine: ws disconnected for too long, re-handshaking",
		"disconnected_for", time.Since(disconnectedAt).Round(time.Second))
	hs, err := o.client.Handshake()
	if err != nil {
		nlog.Core().Warn("machine: ws rediscovery handshake failed", "error", err)
		return
	}

	if !hs.WebSocket.Enabled || hs.WebSocket.WSURL == "" {
		nlog.Core().Info("machine: ws disabled by panel, switching to REST only")
		o.stopWS()
		o.rediscover(ctx)
		return
	}

	nlog.Core().Info("machine: restarting ws mux after rediscovery", "url", hs.WebSocket.WSURL)
	o.replaceWS(ctx, hs.WebSocket.WSURL)
	o.rediscover(ctx)
}

// onWSEvent routes a WS event to the correct node's channel.
// sync.nodes is a machine-level event that reconciles the node set immediately.
func (o *Orchestrator) onWSEvent(event panel.WSEvent) {
	// sync.nodes is a machine-level event, not per-node
	if event.Type == panel.WSEventSyncNodes {
		nlog.Core().Info("machine received sync.nodes, reconciling nodes immediately", "count", len(event.Nodes))
		if event.Nodes != nil {
			o.enqueueSyncNodes(event.Nodes)
		} else {
			o.requestRediscover()
		}
		return
	}

	nodeID := event.NodeID
	if nodeID == 0 {
		nlog.Core().Debug("machine ws event missing node_id, dropping", "type", event.Type)
		return
	}
	if event.Type == panel.WSEventSyncConfig && event.Config.Disabled() {
		nlog.Core().Info("machine ws event reported disabled node, triggering rediscovery", "node_id", nodeID)
		o.requestRediscover()
		return
	}

	translated, err := controlplane.TranslateWSEvent(event)
	if err != nil {
		nlog.Core().Warn("machine ws event translation failed",
			"type", event.Type, "node_id", nodeID, "error", err)
		return
	}

	o.eventsMu.RLock()
	mailbox, ok := o.mailboxes[nodeID]
	o.eventsMu.RUnlock()
	if !ok {
		nlog.Core().Debug("machine ws event for unknown node, triggering rediscovery", "node_id", nodeID, "type", event.Type)
		o.requestRediscover()
		return
	}
	mailbox.Apply(translated)
}

// onWSStatus broadcasts WS connectivity changes to all registered nodes.
// On reconnect, also trigger machine-level rediscovery so nodes removed or
// disabled while the WS connection was down are reconciled immediately.
func (o *Orchestrator) onWSStatus(status panel.WSStatusChange) {
	o.onWSStatusFor(nil, status)
}

// onWSStatusFor atomically verifies that client is still the active WS client
// under wsMu before updating wsDisconnectAt and broadcasting connectivity state.
func (o *Orchestrator) onWSStatusFor(client *panel.WSClient, status panel.WSStatusChange) {
	o.wsMu.Lock()
	if client != nil && o.ws != client {
		o.wsMu.Unlock()
		return
	}
	if status.Connected {
		o.wsDisconnectAt = time.Time{}
	} else if o.wsDisconnectAt.IsZero() {
		o.wsDisconnectAt = time.Now()
	}
	o.wsMu.Unlock()

	change := controlplane.StatusChange{Connected: status.Connected}
	o.eventsMu.RLock()
	for _, ch := range o.statuses {
		select {
		case ch <- change:
		default:
		}
	}
	o.eventsMu.RUnlock()

	if status.Connected {
		o.requestRediscover()
	}
}

// registerNodeForMailbox registers the status channel only if the node's
// mailbox is still active, preventing a leaked status entry if stopNode raced
// ahead of Initial().
func (o *Orchestrator) registerNodeForMailbox(nodeID int, mb *controlplane.NodeMailbox, st chan<- controlplane.StatusChange) {
	o.eventsMu.Lock()
	if o.mailboxes[nodeID] == mb {
		o.statuses[nodeID] = st
	}
	o.eventsMu.Unlock()
}

// cleanupExitedNode removes a node's handle and mailbox when its Service.Run
// exits (for instance due to an error), allowing subsequent rediscovery or
// sync.config events to restart the node once the panel config is fixed.
func (o *Orchestrator) cleanupExitedNode(nodeID int, handle *nodeHandle) {
	o.mu.Lock()
	if o.nodes[nodeID] == handle {
		delete(o.nodes, nodeID)
	}
	o.mu.Unlock()

	o.eventsMu.Lock()
	if o.mailboxes[nodeID] == handle.mailbox {
		delete(o.mailboxes, nodeID)
		delete(o.statuses, nodeID)
	}
	o.eventsMu.Unlock()
}

func (o *Orchestrator) applyIntervals(bc panel.MachineBaseConfig) {
	newPull := 60 * time.Second
	if bc.PullInterval > 0 {
		newPull = time.Duration(bc.PullInterval) * time.Second
		if newPull < 5*time.Second {
			newPull = 5 * time.Second
		}
	}
	if newPull != o.pullInterval {
		prev := o.pullInterval
		o.pullInterval = newPull
		if o.discoveryTicker != nil {
			o.discoveryTicker.Reset(newPull)
			nlog.Core().Info("machine: discovery interval updated", "old", prev, "new", newPull)
		}
	}

	newPush := 60 * time.Second
	if bc.PushInterval > 0 {
		newPush = time.Duration(bc.PushInterval) * time.Second
		if newPush < 5*time.Second {
			newPush = 5 * time.Second
		}
	}
	if newPush != o.pushInterval {
		prev := o.pushInterval
		o.pushInterval = newPush
		if o.statusTicker != nil {
			o.statusTicker.Reset(newPush)
			nlog.Core().Info("machine: status interval updated", "old", prev, "new", newPush)
		}
	}
}

// ─── Virtual PushClient ─────────────────────────────────────────────────

// machineNodePush implements controlplane.PushClient for a single node
// backed by the shared machine WS connection. Events are routed by the
// WS mux directly to the Service's channels; this adapter only provides
// connectivity status and send capabilities.
type machineNodePush struct {
	nodeID int
	getWS  func() *panel.WSClient
}

func (p *machineNodePush) Run(ctx context.Context) {
	// The shared WS mux pushes events into our channels; we just wait.
	<-ctx.Done()
}

func (p *machineNodePush) IsConnected() bool {
	if p.getWS == nil {
		return false
	}
	ws := p.getWS()
	return ws != nil && ws.IsConnected()
}

func (p *machineNodePush) SendDeviceReport(devices map[int][]string) {
	if p.getWS == nil {
		return
	}
	ws := p.getWS()
	if ws == nil {
		return
	}
	payload := map[string]interface{}{
		"node_id": p.nodeID,
	}
	// Flatten into the standard format with node_id wrapper.
	strDevices := make(map[string][]string, len(devices))
	for uid, ips := range devices {
		strDevices[fmt.Sprintf("%d", uid)] = ips
	}
	payload["devices"] = strDevices
	data, _ := json.Marshal(payload)
	ws.SendRaw(panel.WSEventReportDevices, data)
}
