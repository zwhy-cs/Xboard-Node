package xray

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xtls/xray-core/app/dispatcher"
	appDNS "github.com/xtls/xray-core/app/dns"
	"github.com/xtls/xray-core/app/dns/localdns"
	dnstypes "github.com/xtls/xray-core/app/dns/types"
	appLog "github.com/xtls/xray-core/app/log"
	appOutbound "github.com/xtls/xray-core/app/outbound"
	"github.com/xtls/xray-core/app/policy"
	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/app/proxyman/inbound"
	"github.com/xtls/xray-core/app/proxyman/outbound"
	"github.com/xtls/xray-core/app/router"
	"github.com/xtls/xray-core/app/stats"
	"github.com/xtls/xray-core/common"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/platform"
	commonSerial "github.com/xtls/xray-core/common/serial"
	xrayCore "github.com/xtls/xray-core/core"
	xruntime "github.com/xtls/xray-core/core/runtime"
	"github.com/xtls/xray-core/transport/internet"
	"google.golang.org/protobuf/proto"
)

const dialerProxyScopePrefix = "__xbn_inst_"

type managedDialerEntry struct {
	id   uint64
	inst *xrayCore.Instance
	dns  dnstypes.Client
	obm  appOutbound.Manager
}

// managedSystemDialer multiplexes xray-core's process-global internet.dnsClient
// and internet.obm across all live instances in the process.
//
// Upstream xray-core stores dnsClient and obm as unsynchronized package-level
// globals in transport/internet/dialer.go and overwrites them on every
// core.New() call via internet.InitSystemDialer(s.DNS, s.Outbound). In
// multi-node / Machine mode, that causes:
//   - a data race whenever one instance starts/reloads while another dials,
//   - total DNS failure for all live nodes whenever the last-created instance
//     closes (canceling its DNS context), and
//   - dialerProxy cross-talk or failure when multiple nodes define custom
//     outbounds with proxy_tag.
//
// Installing managedSystemDialer ONCE in init() guarantees internet.dnsClient
// and internet.obm are never mutated after package init, while routing every
// LookupIP and scoped dialerProxy lookup to the owning live instance.
type managedSystemDialer struct {
	mu        sync.RWMutex
	instances map[uint64]*managedDialerEntry
	order     []uint64
	nextID    atomic.Uint64
}

func newManagedSystemDialer() *managedSystemDialer {
	return &managedSystemDialer{
		instances: make(map[uint64]*managedDialerEntry),
	}
}

var (
	processSystemDialer = newManagedSystemDialer()
	xrayEnvReloadOnce   sync.Once
	xrayEnvReloadErr    error
)

func init() {
	internet.InitSystemDialer(processSystemDialer, processSystemDialer)
}

func ensureXrayEnvLoaded() error {
	xrayEnvReloadOnce.Do(func() {
		xrayEnvReloadErr = platform.ReloadEnvSettings()
	})
	return xrayEnvReloadErr
}

func scopedDialerProxyTag(instID uint64, tag string) string {
	if strings.HasPrefix(tag, dialerProxyScopePrefix) {
		return tag
	}
	return fmt.Sprintf("%s%d__%s", dialerProxyScopePrefix, instID, tag)
}

func parseScopedDialerProxyTag(tag string) (uint64, string, bool) {
	if !strings.HasPrefix(tag, dialerProxyScopePrefix) {
		return 0, "", false
	}
	rest := strings.TrimPrefix(tag, dialerProxyScopePrefix)
	idStr, origTag, ok := strings.Cut(rest, "__")
	if !ok || idStr == "" || origTag == "" {
		return 0, "", false
	}
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return 0, "", false
	}
	return id, origTag, true
}

func (m *managedSystemDialer) allocID() uint64 {
	return m.nextID.Add(1)
}

func (m *managedSystemDialer) register(entry *managedDialerEntry) {
	m.mu.Lock()
	if _, exists := m.instances[entry.id]; !exists {
		m.order = append(m.order, entry.id)
	}
	m.instances[entry.id] = entry
	m.mu.Unlock()
}

func (m *managedSystemDialer) unregister(id uint64) {
	m.mu.Lock()
	if _, exists := m.instances[id]; exists {
		delete(m.instances, id)
		for i, cur := range m.order {
			if cur == id {
				m.order = append(m.order[:i], m.order[i+1:]...)
				break
			}
		}
	}
	m.mu.Unlock()
}

func (m *managedSystemDialer) liveCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.instances)
}

// LookupIP implements dnstypes.Client.
func (m *managedSystemDialer) LookupIP(ctx context.Context, domain string, option dnstypes.IPOption) ([]xnet.IP, uint32, error) {
	if inst := xruntime.FromContext(ctx); inst != nil && inst.DNS != nil {
		return inst.DNS.LookupIP(ctx, domain, option)
	}

	var fallback dnstypes.Client
	m.mu.RLock()
	for i := len(m.order) - 1; i >= 0; i-- {
		entry := m.instances[m.order[i]]
		if entry != nil && entry.dns != nil && (entry.inst == nil || entry.inst.Ctx.Err() == nil) {
			fallback = entry.dns
			break
		}
	}
	m.mu.RUnlock()

	if fallback == nil {
		return nil, 0, errors.New("DNS client not initialized")
	}
	return fallback.LookupIP(ctx, domain, option)
}

// GetHandler implements appOutbound.Manager.
func (m *managedSystemDialer) GetHandler(tag string) appOutbound.Handler {
	if instID, origTag, scoped := parseScopedDialerProxyTag(tag); scoped {
		m.mu.RLock()
		entry := m.instances[instID]
		m.mu.RUnlock()
		if entry == nil || entry.obm == nil || (entry.inst != nil && entry.inst.Ctx.Err() != nil) {
			return nil
		}
		return entry.obm.GetHandler(origTag)
	}

	m.mu.RLock()
	candidates := make([]appOutbound.Manager, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		entry := m.instances[m.order[i]]
		if entry != nil && entry.obm != nil && (entry.inst == nil || entry.inst.Ctx.Err() == nil) {
			candidates = append(candidates, entry.obm)
		}
	}
	m.mu.RUnlock()

	for _, obm := range candidates {
		if h := obm.GetHandler(tag); h != nil {
			return h
		}
	}
	return nil
}

// GetDefaultHandler implements appOutbound.Manager.
func (m *managedSystemDialer) GetDefaultHandler() appOutbound.Handler {
	m.mu.RLock()
	var obm appOutbound.Manager
	for i := len(m.order) - 1; i >= 0; i-- {
		entry := m.instances[m.order[i]]
		if entry != nil && entry.obm != nil && (entry.inst == nil || entry.inst.Ctx.Err() == nil) {
			obm = entry.obm
			break
		}
	}
	m.mu.RUnlock()
	if obm == nil {
		return nil
	}
	return obm.GetDefaultHandler()
}

// Select implements appOutbound.Manager.
func (m *managedSystemDialer) Select(selectors []string) []string {
	m.mu.RLock()
	candidates := make([]appOutbound.Manager, 0, len(m.order))
	for _, id := range m.order {
		if entry := m.instances[id]; entry != nil && entry.obm != nil && (entry.inst == nil || entry.inst.Ctx.Err() == nil) {
			candidates = append(candidates, entry.obm)
		}
	}
	m.mu.RUnlock()

	seen := make(map[string]struct{})
	var out []string
	for _, obm := range candidates {
		for _, tag := range obm.Select(selectors) {
			if _, ok := seen[tag]; !ok {
				seen[tag] = struct{}{}
				out = append(out, tag)
			}
		}
	}
	return out
}

// ListHandlers implements appOutbound.Manager.
func (m *managedSystemDialer) ListHandlers(ctx context.Context) []appOutbound.Handler {
	if inst := xruntime.FromContext(ctx); inst != nil && inst.Outbound != nil {
		return inst.Outbound.ListHandlers(ctx)
	}
	m.mu.RLock()
	candidates := make([]appOutbound.Manager, 0, len(m.order))
	for _, id := range m.order {
		if entry := m.instances[id]; entry != nil && entry.obm != nil && (entry.inst == nil || entry.inst.Ctx.Err() == nil) {
			candidates = append(candidates, entry.obm)
		}
	}
	m.mu.RUnlock()

	var out []appOutbound.Handler
	for _, obm := range candidates {
		out = append(out, obm.ListHandlers(ctx)...)
	}
	return out
}

// AddHandler implements appOutbound.Manager.
func (m *managedSystemDialer) AddHandler(ctx context.Context, h appOutbound.Handler) error {
	if inst := xruntime.FromContext(ctx); inst != nil && inst.Outbound != nil {
		return inst.Outbound.AddHandler(ctx, h)
	}
	return errors.New("outbound handler addition requires an instance context")
}

// RemoveHandler implements appOutbound.Manager.
func (m *managedSystemDialer) RemoveHandler(ctx context.Context, tag string) error {
	if inst := xruntime.FromContext(ctx); inst != nil && inst.Outbound != nil {
		return inst.Outbound.RemoveHandler(ctx, tag)
	}
	return errors.New("outbound handler removal requires an instance context")
}

var (
	_ dnstypes.Client     = (*managedSystemDialer)(nil)
	_ appOutbound.Manager = (*managedSystemDialer)(nil)
)

// managedDialerFeature tracks a single xrayCore.Instance's registration inside
// processSystemDialer so closing an instance unregisters only itself.
type managedDialerFeature struct {
	entry   *managedDialerEntry
	manager *managedSystemDialer
}

var _ common.Runnable = (*managedDialerFeature)(nil)

func (f *managedDialerFeature) Start() error {
	f.manager.register(f.entry)
	return nil
}

func (f *managedDialerFeature) Close() error {
	f.manager.unregister(f.entry.id)
	return nil
}

// scopeOutboundDialerProxy rewrites streamSettings.sockopt.dialerProxy on a
// cloned OutboundHandlerConfig so dialerProxy lookups through xray's global
// outbound manager always resolve against the owning instance.
func scopeOutboundDialerProxy(instID uint64, cfg *xrayCore.OutboundHandlerConfig) *xrayCore.OutboundHandlerConfig {
	if cfg == nil || cfg.SenderSettings == nil {
		return cfg
	}
	raw, err := cfg.SenderSettings.GetInstance()
	if err != nil {
		return cfg
	}
	sender, ok := raw.(*proxyman.SenderConfig)
	if !ok || sender == nil || sender.StreamSettings == nil || sender.StreamSettings.SocketSettings == nil {
		return cfg
	}
	dp := sender.StreamSettings.SocketSettings.DialerProxy
	if dp == "" {
		return cfg
	}
	cloned := proto.Clone(cfg).(*xrayCore.OutboundHandlerConfig)
	sender.StreamSettings.SocketSettings.DialerProxy = scopedDialerProxyTag(instID, dp)
	cloned.SenderSettings = commonSerial.ToTypedMessage(sender)
	return cloned
}

// withAssetDir serializes XRAY_LOCATION_ASSET updates around xray-core phases
// that parse or load geoip.dat / geosite.dat assets.
func withAssetDir(assetDir string, fn func() error) error {
	xrayAssetEnvMu.Lock()
	defer xrayAssetEnvMu.Unlock()
	if assetDir != "" && os.Getenv("XRAY_LOCATION_ASSET") != assetDir {
		_ = os.Setenv("XRAY_LOCATION_ASSET", assetDir)
	}
	return fn()
}

type decodedApps struct {
	log        *appLog.Config
	policy     *policy.Config
	stats      *stats.Config
	inbound    *proxyman.InboundConfig
	outbound   *proxyman.OutboundConfig
	dispatcher *dispatcher.Config
	dns        *appDNS.Config
	router     *router.Config
}

func decodeInstanceApps(cfg *xrayCore.Config) (decodedApps, error) {
	var apps decodedApps
	seen := make(map[string]bool, len(cfg.App))
	for _, msg := range cfg.App {
		if msg == nil {
			continue
		}
		if seen[msg.Type] {
			return apps, fmt.Errorf("duplicate xray app configuration: %s", msg.Type)
		}
		seen[msg.Type] = true
		raw, err := msg.GetInstance()
		if err != nil {
			return apps, err
		}
		switch c := raw.(type) {
		case *appLog.Config:
			apps.log = c
		case *policy.Config:
			apps.policy = c
		case *stats.Config:
			apps.stats = c
		case *proxyman.InboundConfig:
			apps.inbound = c
		case *proxyman.OutboundConfig:
			apps.outbound = c
		case *dispatcher.Config:
			apps.dispatcher = c
		case *appDNS.Config:
			apps.dns = c
		case *router.Config:
			apps.router = c
		default:
			return apps, fmt.Errorf("unsupported xray app configuration: %s", msg.Type)
		}
	}
	return apps, nil
}

// newXrayInstance builds an isolated xray-core v26.12+ Instance without
// mutating upstream process-wide logger or system dialer globals.
func newXrayInstance(pbConfig *xrayCore.Config) (*xrayCore.Instance, *LimitDispatcher, error) {
	return newXrayInstanceWithAssetDir(pbConfig, "")
}

func newXrayInstanceWithAssetDir(pbConfig *xrayCore.Config, assetDir string) (*xrayCore.Instance, *LimitDispatcher, error) {
	if pbConfig == nil {
		return nil, nil, errors.New("xray config is nil")
	}
	if err := ensureXrayEnvLoaded(); err != nil {
		return nil, nil, fmt.Errorf("reload xray env settings: %w", err)
	}
	apps, err := decodeInstanceApps(pbConfig)
	if err != nil {
		return nil, nil, err
	}

	inst := xruntime.NewInstance(context.Background())
	ctx := inst.Ctx
	instID := processSystemDialer.allocID()

	inst.AddInbound = func(c *xrayCore.InboundHandlerConfig) error {
		return xrayCore.AddInboundHandler(inst, c)
	}
	inst.AddOutbound = func(c *xrayCore.OutboundHandlerConfig) error {
		return xrayCore.AddOutboundHandler(inst, scopeOutboundDialerProxy(instID, c))
	}

	fail := func(cause error) (*xrayCore.Instance, *LimitDispatcher, error) {
		_ = inst.Close()
		return nil, nil, cause
	}

	managedLog := newManagedXrayLogComponent(apps.log)
	inst.AddComponents(managedLog)

	inst.Policy = new(policy.Instance)
	if apps.policy != nil {
		inst.Policy, err = policy.New(ctx, apps.policy)
		if err != nil {
			return fail(err)
		}
	}
	inst.Stats = new(stats.Instance)
	if apps.stats != nil {
		inst.Stats, err = stats.NewManager(ctx, apps.stats)
		if err != nil {
			return fail(err)
		}
	}
	inst.AddComponents(inst.Policy, inst.Stats)

	inst.Inbound, err = inbound.New(ctx, apps.inbound)
	if err != nil {
		return fail(err)
	}
	inst.Outbound, err = outbound.New(ctx, apps.outbound)
	if err != nil {
		return fail(err)
	}

	var innerDisp *dispatcher.DefaultDispatcher
	if apps.dispatcher != nil {
		innerDisp = new(dispatcher.DefaultDispatcher)
		inst.Dispatcher = innerDisp
	}
	if innerDisp == nil && apps.router != nil {
		return fail(errors.New("routing configuration requires a dispatcher"))
	}

	// Serialize XRAY_LOCATION_ASSET across DNS, Router, and Outbound init where
	// geoip.dat / geosite.dat files are opened.
	if err := withAssetDir(assetDir, func() error {
		if apps.dns != nil {
			client, err := appDNS.New(ctx, apps.dns, inst.Dispatcher, inst.FakeDNS)
			if err != nil {
				return err
			}
			inst.DNS = client
			inst.AddComponents(client)
		} else {
			inst.DNS = localdns.New()
		}

		inst.Router = new(router.Router)
		inst.AddComponents(inst.Router)
		if apps.router != nil {
			if err := inst.Router.Init(ctx, apps.router, inst.DNS, inst.Outbound, inst.Observatory); err != nil {
				return err
			}
		}

		if innerDisp != nil {
			innerDisp.Init(inst.Outbound, inst.Router, inst.Policy, inst.Stats, inst.FakeDNS)
			inst.AddComponents(innerDisp)
		}

		inst.AddComponents(inst.Outbound)

		dialerEntry := &managedDialerEntry{
			id:   instID,
			inst: inst,
			dns:  inst.DNS,
			obm:  inst.Outbound,
		}
		processSystemDialer.register(dialerEntry)
		// Add dialerFeature right before Inbound so Close() unregisters this
		// instance right after Inbound stops and before Outbound/DNS tear down.
		inst.AddComponents(&managedDialerFeature{
			entry:   dialerEntry,
			manager: processSystemDialer,
		})
		inst.AddComponents(inst.Inbound)

		for _, outCfg := range pbConfig.Outbound {
			if err := xrayCore.AddOutboundHandler(inst, scopeOutboundDialerProxy(instID, outCfg)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fail(err)
	}

	var ld *LimitDispatcher
	if inst.Dispatcher != nil {
		ld = newLimitDispatcher(inst.Dispatcher)
		inst.Dispatcher = ld
	}

	for _, inCfg := range pbConfig.Inbound {
		if err := xrayCore.AddInboundHandler(inst, inCfg); err != nil {
			return fail(err)
		}
	}

	context.AfterFunc(inst.Ctx, func() { _ = inst.Close() })
	return inst, ld, nil
}
