package xray

import (
	"encoding/base64"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/nlog"
)

// M is a shorthand for building JSON-like maps
type M = map[string]interface{}

// fixedDNSConfig returns the enforced IPv4-only DNS configuration using
// Google Public DNS (8.8.8.8, 8.8.4.4).
func fixedDNSConfig() M {
	return M{
		"servers":       []string{"8.8.8.8", "8.8.4.4"},
		"queryStrategy": "UseIPv4",
	}
}

// enforceFreedomIPv4 ensures every freedom outbound uses
// streamSettings.sockopt.domainStrategy = "ForceIPv4" (the upstream xray-core
// v26.11+ canonical setting, which also drives freedom's FullCone UDP
// PacketWriter via resolveStrategy) and strips deprecated settings-level
// domainStrategy/targetStrategy so all direct TCP/UDP traffic strictly
// resolves IPv4 through the fixed Xray DNS (8.8.8.8, 8.8.4.4).
func enforceFreedomIPv4(outbounds []M) {
	for _, ob := range outbounds {
		proto, _ := ob["protocol"].(string)
		if !strings.EqualFold(strings.TrimSpace(proto), "freedom") {
			continue
		}
		if settings, ok := ob["settings"].(M); ok && settings != nil {
			delete(settings, "domainStrategy")
			delete(settings, "targetStrategy")
			if len(settings) == 0 {
				delete(ob, "settings")
			}
		}
		delete(ob, "targetStrategy")

		ss, ok := ob["streamSettings"].(M)
		if !ok || ss == nil {
			ss = M{}
			ob["streamSettings"] = ss
		}
		sockopt, ok := ss["sockopt"].(M)
		if !ok || sockopt == nil {
			sockopt = M{}
			ss["sockopt"] = sockopt
		}
		sockopt["domainStrategy"] = "ForceIPv4"
	}
}

func buildConfig(kcfg config.KernelConfig, nc *model.NodeSpec, users []model.UserSpec, tc kernel.TLSCert) M {
	var outbounds []M
	tags := make(map[string]bool)

	// Panel-defined custom outbounds (structured, converted to Xray native)
	for _, co := range nc.CustomOutbounds {
		outbounds = append(outbounds, outboundConfigToXray(co))
		tags[strings.ToLower(co.Tag)] = true
	}

	// Static outbounds from local config file
	for _, co := range kcfg.CustomOutbound {
		tag, _ := co["tag"].(string)
		if tag != "" {
			tags[strings.ToLower(tag)] = true
		}
		outbounds = append(outbounds, M(co))
	}

	// Add default outbounds only if not already defined (Panel priority)
	if !tags["direct"] {
		outbounds = append([]M{{
			"protocol": "freedom",
			"tag":      "direct",
			"streamSettings": M{
				"sockopt": M{
					"domainStrategy": "ForceIPv4",
				},
			},
		}}, outbounds...)
	}
	if !tags["block"] {
		outbounds = append(outbounds, M{"protocol": "blackhole", "tag": "block"})
	}

	routingCfg := buildRouting(nc.Routes, nc.CustomRouteRules, mergeRouteList(nc.CustomRoutes, kcfg.CustomRoute))

	// Auto-add default "dns-out" outbound if any panel route targets it and it wasn't defined.
	if !tags["dns-out"] && routingUsesOutbound(routingCfg, "dns-out") {
		outbounds = append(outbounds, M{"protocol": "dns", "tag": "dns-out"})
	}

	enforceFreedomIPv4(outbounds)

	cfg := M{
		"log": M{
			"loglevel": xrayLogLevel(kcfg.LogLevel),
			"error":    "",
			"access":   "",
		},
		"dns":   fixedDNSConfig(),
		"stats": M{},
		"policy": M{
			"levels": M{
				"0": M{
					"statsUserUplink":   true,
					"statsUserDownlink": true,
				},
			},
			"system": M{
				"statsInboundUplink":    true,
				"statsInboundDownlink":  true,
				"statsOutboundUplink":   true,
				"statsOutboundDownlink": true,
			},
		},
		"outbounds": outbounds,
		"routing":   routingCfg,
	}

	inbound := buildInbound(nc, users, tc)
	if inbound != nil {
		cfg["inbounds"] = []M{inbound}
	} else {
		nlog.Core().Warn("xray: unsupported protocol, no inbound configured — node will not accept connections",
			"protocol", nc.Protocol,
			"tls", nc.TLS,
			"supported", "vless (reality), shadowsocks")
	}

	mergeCustomXray(cfg, kcfg)

	// Enable route-only sniffing only when routing rules exist so domain-based
	// rules match IP-addressed client traffic without adding sniffing overhead
	// or server-first protocol delays on default direct-only nodes.
	if inbound != nil && routingHasRules(cfg["routing"]) {
		inbound["sniffing"] = M{
			"enabled":      true,
			"destOverride": []string{"http", "tls", "quic"},
			"routeOnly":    true,
		}
	}

	// Re-enforce fixed DNS and IPv4-only freedom strategy after any custom merge.
	cfg["dns"] = fixedDNSConfig()
	if obs, ok := cfg["outbounds"].([]M); ok {
		enforceFreedomIPv4(obs)
	}
	return cfg
}

func routingHasRules(routingRaw interface{}) bool {
	routing, ok := routingRaw.(M)
	if !ok || routing == nil {
		return false
	}
	switch rules := routing["rules"].(type) {
	case []M:
		return len(rules) > 0
	case []interface{}:
		return len(rules) > 0
	default:
		return false
	}
}

func routingUsesOutbound(routingCfg M, tag string) bool {
	rules, ok := routingCfg["rules"].([]M)
	if !ok {
		return false
	}
	for _, r := range rules {
		if ot, _ := r["outboundTag"].(string); strings.EqualFold(ot, tag) {
			return true
		}
	}
	return false
}

// outboundConfigToXray converts a structured OutboundConfig (from the panel)
// into an Xray outbound object. Xray uses a nested layout where protocol-
// specific fields go inside a "settings" key, and chain proxying uses
// streamSettings.sockopt.dialerProxy (proxySettings was removed in xray-core).
func outboundConfigToXray(oc model.OutboundConfig) M {
	m := M{
		"protocol": oc.Protocol,
		"tag":      oc.Tag,
	}
	if len(oc.Settings) > 0 {
		m["settings"] = oc.Settings
	}
	if oc.ProxyTag != "" {
		m["streamSettings"] = M{
			"sockopt": M{
				"dialerProxy": oc.ProxyTag,
			},
		}
	}
	return m
}

func mergeRouteList(a, b []map[string]any) []map[string]any {
	res := make([]map[string]any, 0, len(a)+len(b))
	res = append(res, a...)
	res = append(res, b...)
	return res
}

// mergeCustomXray deep-merges a custom Xray config file into the generated config.
// Merge strategy:
//   - dns: ignored (fixed globally to IPv4-only 8.8.8.8 / 8.8.4.4)
//   - outbounds: custom entries appended
//   - routing.rules: custom rules prepended (matched first)
//   - other top-level keys (api, transport, etc.): custom overrides
//   - inbounds, log, stats, policy: protected (panel-managed, authoritative)
func mergeCustomXray(cfg M, kcfg config.KernelConfig) {
	custom, err := kernel.LoadCustomConfig(kcfg.CustomConfig)
	if err != nil {
		nlog.Core().Error("failed to load custom xray config", "error", err)
		return
	}
	if custom == nil {
		return
	}

	// dns is enforced globally (IPv4-only, 8.8.8.8 / 8.8.4.4); ignore overrides.
	if _, ok := custom["dns"]; ok {
		nlog.Core().Warn("custom xray config dns block ignored: DNS is fixed to IPv4-only (8.8.8.8, 8.8.4.4)")
	}

	// outbounds — append custom entries
	if v, ok := custom["outbounds"]; ok {
		if existing, ok := cfg["outbounds"].([]M); ok {
			cfg["outbounds"] = kernel.MergeAppendList(existing, v)
		}
	}

	// routing — merge sub-fields
	if customRouting, ok := custom["routing"]; ok {
		if customRoutingMap, ok := customRouting.(map[string]any); ok {
			mergeCustomXrayRouting(cfg, customRoutingMap)
		}
	}

	// other top-level keys — custom overrides, protecting panel-managed sections
	protected := map[string]bool{
		"inbounds": true, "outbounds": true, "routing": true,
		"dns": true, "log": true, "stats": true, "policy": true,
	}
	for k, v := range custom {
		if !protected[k] {
			cfg[k] = v
		}
	}
}

func mergeCustomXrayRouting(cfg M, customRouting map[string]any) {
	routing, ok := cfg["routing"].(M)
	if !ok {
		routing = M{}
		cfg["routing"] = routing
	}

	// rules — custom rules prepended (so they match before panel rules)
	if v, ok := customRouting["rules"]; ok {
		if existing, ok := routing["rules"].([]M); ok {
			routing["rules"] = kernel.MergePrependList(existing, v)
		}
	}

	// domainStrategy, balancers, etc. — custom overrides
	for k, v := range customRouting {
		if k == "rules" {
			continue
		}
		routing[k] = v
	}
}

func xrayLogLevel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "trace", "debug":
		return "debug"
	case "info":
		return "info"
	case "warn", "warning":
		return "warning"
	case "error", "fatal", "panic":
		return "error"
	case "none":
		return "none"
	default:
		return "warning"
	}
}

func buildInbound(nc *model.NodeSpec, users []model.UserSpec, _ kernel.TLSCert) M {
	listenAddr := "::"
	if nc.ListenIP != "" {
		listenAddr = nc.ListenIP
	}
	base := M{
		"tag":      nc.Protocol + "-in",
		"listen":   listenAddr,
		"port":     nc.ServerPort,
		"protocol": nc.Protocol,
	}

	switch nc.Protocol {
	case "vless":
		if nc.TLS != 2 {
			nlog.Core().Warn("xray: vless inbound only supports REALITY (tls=2)", "tls", nc.TLS)
			return nil
		}
		return buildVLESSReality(base, nc, users)
	case "shadowsocks":
		return buildShadowsocks(base, nc, users)
	default:
		return nil
	}
}

// userEmail returns the stats-tracking email for a user.
// Format: "user@<id>" so we can parse back the user ID from stats counters.
func userEmail(userID int) string {
	return fmt.Sprintf("user@%d", userID)
}

func buildVLESSReality(base M, nc *model.NodeSpec, users []model.UserSpec) M {
	clients := make([]M, 0, len(users))
	for _, u := range users {
		client := M{
			"id":    u.UUID,
			"email": userEmail(u.ID),
		}
		if nc.Flow != "" {
			client["flow"] = nc.Flow
		}
		clients = append(clients, client)
	}
	decryption := "none"
	if nc.Decryption != "" {
		decryption = nc.Decryption
	}
	base["settings"] = M{
		"clients":    clients,
		"decryption": decryption,
	}

	applyRealityStreamSettings(base, nc)
	return base
}

type ss2022Config struct {
	method string
	size   int
}

var ss2022Methods = map[string]ss2022Config{
	"2022-blake3-aes-128-gcm":       {"2022-blake3-aes-128-gcm", 16},
	"2022-blake3-aes-256-gcm":       {"2022-blake3-aes-256-gcm", 32},
	"2022-blake3-chacha20-poly1305": {"2022-blake3-chacha20-poly1305", 32},
}

// ss2022UserKey derives the fixed-length base64 user key matching Xboard's
// Helper::uuidToBase64($uuid, $size). Used by both initial config generation
// and hitless UserManager additions.
func ss2022UserKey(cipher, userUUID string) (string, bool) {
	cfg, ok := ss2022Methods[cipher]
	if !ok {
		return "", false
	}
	rawBuf := make([]byte, cfg.size)
	copy(rawBuf, userUUID)
	return base64.StdEncoding.EncodeToString(rawBuf), true
}

func buildShadowsocks(base M, nc *model.NodeSpec, users []model.UserSpec) M {
	if nc.Plugin != "" {
		nlog.Core().Warn("xray: shadowsocks inbound does not support external plugin, ignoring", "plugin", nc.Plugin)
	}

	_, isSS2022 := ss2022Methods[nc.Cipher]
	clients := make([]M, 0, len(users))

	if isSS2022 {
		if nc.Cipher == "2022-blake3-chacha20-poly1305" {
			nlog.Core().Warn("xray: 2022-blake3-chacha20-poly1305 does not support multi-user mode in xray-core; use 2022-blake3-aes-128-gcm or 2022-blake3-aes-256-gcm")
		}
		// SS2022: server key at top level, per-user key must be Base64 of fixed-length raw bytes.
		for i := range users {
			u := &users[i]
			key, _ := ss2022UserKey(nc.Cipher, u.UUID)
			clients = append(clients, M{
				"password": key,
				"email":    userEmail(u.ID),
			})
		}
		base["settings"] = M{
			"method":   nc.Cipher,
			"password": nc.ServerKey,
			"clients":  clients,
			"network":  "tcp,udp",
		}
	} else {
		// Traditional ciphers: multi-user via clients array.
		// Each entry must carry its own "method" field for Xray to parse correctly.
		for i := range users {
			u := &users[i]
			clients = append(clients, M{
				"method":   nc.Cipher,
				"password": u.UUID,
				"email":    userEmail(u.ID),
			})
		}
		base["settings"] = M{
			"method":  nc.Cipher,
			"clients": clients,
			"network": "tcp,udp",
		}
	}

	if nc.GetProxyProtocol() {
		ss := preserveSockopt(base)
		setAcceptProxyProtocol(ss)
		base["streamSettings"] = ss
	}
	return base
}

// preserveSockopt clones any existing streamSettings.sockopt entries into a
// fresh streamSettings map without injecting unsupported fields.
func preserveSockopt(base M) M {
	ss := M{}
	if existingSS, ok := base["streamSettings"].(M); ok {
		if existingSockopt, ok := existingSS["sockopt"].(M); ok && len(existingSockopt) > 0 {
			sockopt := M{}
			for k, v := range existingSockopt {
				sockopt[k] = v
			}
			ss["sockopt"] = sockopt
		}
	}
	return ss
}

func setAcceptProxyProtocol(ss M) {
	sockopt, ok := ss["sockopt"].(M)
	if !ok || sockopt == nil {
		sockopt = M{}
		ss["sockopt"] = sockopt
	}
	sockopt["acceptProxyProtocol"] = true
}

func applyRealityStreamSettings(base M, nc *model.NodeSpec) {
	ss := preserveSockopt(base)

	// Network / transport
	network := strings.ToLower(strings.TrimSpace(nc.Network))
	if network == "" || network == "raw" {
		network = "tcp"
	}
	ss["network"] = network

	switch network {
	case "ws", "websocket":
		ss["network"] = "ws"
		wsSettings := M{}
		if nc.NetworkSettings != nil {
			if v, ok := nc.NetworkSettings["path"]; ok && v != "" {
				wsSettings["path"] = v
			}
			headers := M{}
			if v, ok := nc.NetworkSettings["headers"]; ok {
				if headersMap, ok := v.(map[string]interface{}); ok {
					for k, val := range headersMap {
						headers[k] = val
					}
				}
			}
			if v, ok := nc.NetworkSettings["host"]; ok {
				if hostStr, ok := v.(string); ok && hostStr != "" {
					wsSettings["host"] = hostStr
					headers["Host"] = hostStr
				}
			}
			if len(headers) > 0 {
				wsSettings["headers"] = headers
			}
		}
		ss["wsSettings"] = wsSettings

	case "grpc":
		grpcSettings := M{}
		if nc.NetworkSettings != nil {
			if v, ok := nc.NetworkSettings["serviceName"]; ok && v != "" {
				grpcSettings["serviceName"] = v
			} else if v, ok := nc.NetworkSettings["service_name"]; ok && v != "" {
				grpcSettings["serviceName"] = v
			}
			if v, ok := nc.NetworkSettings["authority"]; ok && v != "" {
				grpcSettings["authority"] = v
			}
			if v, ok := nc.NetworkSettings["multiMode"]; ok {
				grpcSettings["multiMode"] = v
			}
			if v, ok := nc.NetworkSettings["idle_timeout"]; ok {
				grpcSettings["idle_timeout"] = v
			}
			if v, ok := nc.NetworkSettings["health_check_timeout"]; ok {
				grpcSettings["health_check_timeout"] = v
			}
		}
		ss["grpcSettings"] = grpcSettings

	case "httpupgrade":
		huSettings := M{}
		if nc.NetworkSettings != nil {
			if v, ok := nc.NetworkSettings["path"]; ok && v != "" {
				huSettings["path"] = v
			}
			if v, ok := nc.NetworkSettings["host"]; ok && v != "" {
				huSettings["host"] = v
			}
			if v, ok := nc.NetworkSettings["headers"]; ok {
				if headersMap, ok := v.(map[string]interface{}); ok && len(headersMap) > 0 {
					huSettings["headers"] = headersMap
				}
			}
		}
		ss["httpupgradeSettings"] = huSettings

	case "xhttp", "splithttp":
		ss["network"] = "xhttp"
		xhttpSettings := M{}
		if nc.NetworkSettings != nil {
			if v, ok := nc.NetworkSettings["path"]; ok && v != "" {
				xhttpSettings["path"] = v
			}
			if v, ok := nc.NetworkSettings["host"]; ok && v != "" {
				xhttpSettings["host"] = v
			}
			if v, ok := nc.NetworkSettings["mode"]; ok && v != "" {
				xhttpSettings["mode"] = v
			}
			if v, ok := nc.NetworkSettings["extra"]; ok {
				// PHP sends empty arrays [] instead of {} for empty objects;
				// xray rejects [] for fields that expect objects (e.g. sockopt, tlsSettings).
				// Recursively strip empty arrays from the extra map before passing to xray.
				if m, ok := v.(map[string]interface{}); ok && len(m) > 0 {
					cloned := deepCloneMap(m)
					sanitizeEmptyArrays(cloned)
					if len(cloned) > 0 {
						xhttpSettings["extra"] = cloned
					}
				}
			}
		}
		ss["xhttpSettings"] = xhttpSettings

	case "kcp", "mkcp":
		ss["network"] = "kcp"
		kcpSettings := M{}
		if nc.NetworkSettings != nil {
			for _, key := range []string{"mtu", "tti", "uplinkCapacity", "downlinkCapacity", "congestion", "readBufferSize", "writeBufferSize"} {
				if v, ok := nc.NetworkSettings[key]; ok {
					kcpSettings[key] = v
				}
			}
		}
		ss["kcpSettings"] = kcpSettings

	case "h2", "h3", "http", "quic":
		nlog.Core().Warn("xray: transport removed in upstream xray-core; migrate node to xhttp/ws/grpc/httpupgrade", "network", network)

	case "tcp":
		if nc.NetworkSettings != nil {
			if hdr, ok := nc.NetworkSettings["header"]; ok {
				if hdrMap, ok := hdr.(map[string]interface{}); ok && len(hdrMap) > 0 {
					cloned := deepCloneMap(hdrMap)
					sanitizeEmptyArrays(cloned)
					if len(cloned) > 0 {
						ss["tcpSettings"] = M{"header": cloned}
					}
				}
			}
		}
	}

	// REALITY security
	ss["security"] = "reality"
	ss["realitySettings"] = buildRealitySettings(nc)

	// Proxy Protocol
	if nc.GetProxyProtocol() {
		setAcceptProxyProtocol(ss)
	}

	base["streamSettings"] = ss
}

func buildRealitySettings(nc *model.NodeSpec) M {
	reality := M{"show": false}

	if nc.TLSSettings == nil {
		return reality
	}

	if pk, ok := nc.TLSSettings["private_key"]; ok && pk != nil {
		if pkStr := strings.TrimSpace(fmt.Sprintf("%v", pk)); pkStr != "" {
			reality["privateKey"] = pkStr
		}
	}

	// Short IDs: support string, comma-separated string, []string, []any.
	// Empty string "" is a valid shortId in Xray (allows clients without shortId).
	if sid, ok := nc.TLSSettings["short_id"]; ok && sid != nil {
		switch v := sid.(type) {
		case string:
			if strings.Contains(v, ",") {
				parts := strings.Split(v, ",")
				ids := make([]string, 0, len(parts))
				for _, p := range parts {
					ids = append(ids, strings.TrimSpace(p))
				}
				reality["shortIds"] = ids
			} else {
				reality["shortIds"] = []string{strings.TrimSpace(v)}
			}
		case []string:
			reality["shortIds"] = copyStrings(v)
		case []interface{}:
			ids := make([]string, 0, len(v))
			for _, item := range v {
				ids = append(ids, strings.TrimSpace(fmt.Sprintf("%v", item)))
			}
			reality["shortIds"] = ids
		}
	}
	if _, ok := reality["shortIds"]; !ok {
		reality["shortIds"] = []string{""}
	}

	serverPort := parsePortString(nc.TLSSettings["server_port"])
	if serverPort == "" {
		serverPort = "443"
	}

	var serverNames []string
	if sn, ok := nc.TLSSettings["server_names"]; ok && sn != nil {
		serverNames = parseStringSlice(sn)
	}
	if len(serverNames) == 0 {
		if sn, ok := nc.TLSSettings["server_name"]; ok && sn != nil {
			serverNames = parseStringSlice(sn)
		}
	}
	if len(serverNames) > 0 {
		reality["serverNames"] = serverNames
	}

	// Target / Dest: prefer explicit target or dest; otherwise combine server_name + server_port.
	dest := ""
	if rawTarget, ok := nc.TLSSettings["target"]; ok && rawTarget != nil {
		dest = strings.TrimSpace(fmt.Sprintf("%v", rawTarget))
	}
	if dest == "" {
		if rawDest, ok := nc.TLSSettings["dest"]; ok && rawDest != nil {
			dest = strings.TrimSpace(fmt.Sprintf("%v", rawDest))
		}
	}
	if dest == "" && len(serverNames) > 0 {
		dest = serverNames[0]
	}
	if dest != "" {
		if _, _, err := net.SplitHostPort(dest); err != nil {
			dest = net.JoinHostPort(dest, serverPort)
		}
		reality["dest"] = dest
	}

	if xverRaw, ok := nc.TLSSettings["xver"]; ok && xverRaw != nil {
		if xver, err := strconv.Atoi(strings.TrimSpace(fmt.Sprintf("%v", xverRaw))); err == nil && xver > 0 {
			reality["xver"] = xver
		}
	}

	return reality
}

func parsePortString(v any) string {
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case int:
		if val > 0 {
			return strconv.Itoa(val)
		}
	case int64:
		if val > 0 {
			return strconv.FormatInt(val, 10)
		}
	case float64:
		if int(val) > 0 {
			return strconv.Itoa(int(val))
		}
	case string:
		trimmed := strings.TrimSpace(val)
		if p, err := strconv.Atoi(trimmed); err == nil && p > 0 {
			return strconv.Itoa(p)
		}
	}
	return ""
}

func parseStringSlice(v any) []string {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case string:
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return nil
		}
		if strings.Contains(trimmed, ",") {
			parts := strings.Split(trimmed, ",")
			out := make([]string, 0, len(parts))
			for _, p := range parts {
				if s := strings.TrimSpace(p); s != "" {
					out = append(out, s)
				}
			}
			return out
		}
		return []string{trimmed}
	case []string:
		out := make([]string, 0, len(val))
		for _, item := range val {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []interface{}:
		out := make([]string, 0, len(val))
		for _, item := range val {
			if item == nil {
				continue
			}
			if s := strings.TrimSpace(fmt.Sprintf("%v", item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// buildRouting produces Xray's routing object using Xray's official default
// configuration (domainStrategy: "AsIs", rules: [], unmatched traffic falls
// through to the first outbound). Panel and custom rules are appended only
// when explicitly configured.
func buildRouting(rules []model.RouteRule, customRouteRules []model.CustomRouteRule, customRules []map[string]any) M {
	xrayRules := make([]M, 0, len(customRouteRules)+len(customRules)+len(rules))

	// Structured custom routes take the highest priority for panel-managed overrides.
	for _, rule := range customRouteRules {
		if rule.Disabled {
			continue
		}
		xrayRules = append(xrayRules, compileCustomRouteRule(rule)...)
	}

	// Raw custom routes remain the escape hatch, below structured rules.
	for _, cr := range customRules {
		xrayRules = append(xrayRules, M(cr))
	}

	for _, rule := range rules {
		xrayRules = append(xrayRules, compilePanelRouteRule(rule)...)
	}

	return M{
		"domainStrategy": "AsIs",
		"rules":          xrayRules,
	}
}

// compilePanelRouteRule compiles an Xboard ServerRoute rule.
// Panel route `match` entries have OR semantics across mixed domains and IPs,
// so domain and IP matchers are emitted as separate Xray field rules.
func compilePanelRouteRule(rule model.RouteRule) []M {
	if len(rule.Match) == 0 {
		return nil
	}

	var domains []string
	var ips []string
	for _, item := range rule.Match {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if strings.HasPrefix(item, "geoip:") || strings.Contains(item, "/") || net.ParseIP(item) != nil {
			ips = append(ips, item)
			continue
		}
		if hasXrayDomainPrefix(item) {
			domains = append(domains, item)
			continue
		}
		domains = append(domains, "domain:"+strings.TrimPrefix(item, "*."))
	}

	outbound := "block"
	switch strings.ToLower(strings.TrimSpace(rule.Action)) {
	case "direct":
		outbound = "direct"
	case "proxy":
		if target := strings.TrimSpace(rule.ActionValue); target != "" {
			outbound = target
		}
	case "dns":
		if target := strings.TrimSpace(rule.ActionValue); target != "" {
			outbound = target
		} else {
			outbound = "dns-out"
		}
	}

	var compiled []M
	if len(domains) > 0 {
		compiled = append(compiled, M{
			"type":        "field",
			"domain":      domains,
			"outboundTag": outbound,
		})
	}
	if len(ips) > 0 {
		compiled = append(compiled, M{
			"type":        "field",
			"ip":          ips,
			"outboundTag": outbound,
		})
	}
	return compiled
}

func hasXrayDomainPrefix(s string) bool {
	for _, prefix := range []string{"geosite:", "domain:", "full:", "regexp:", "keyword:"} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// compileCustomRouteRule compiles a structured CustomRouteRule into a single
// Xray field rule so that multiple match conditions (e.g. ip_cidrs + ports)
// combine with AND semantics as expected.
func compileCustomRouteRule(rule model.CustomRouteRule) []M {
	outbound := xrayOutboundForAction(rule.Action)
	entry := M{
		"type":        "field",
		"outboundTag": outbound,
	}
	matched := false

	if len(rule.Match.Domains) > 0 || len(rule.Match.DomainSuffixes) > 0 {
		domains := make([]string, 0, len(rule.Match.Domains)+len(rule.Match.DomainSuffixes))
		for _, value := range rule.Match.Domains {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			domains = append(domains, value)
		}
		for _, value := range rule.Match.DomainSuffixes {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if hasXrayDomainPrefix(value) {
				domains = append(domains, value)
			} else {
				domains = append(domains, "domain:"+strings.TrimPrefix(value, "*."))
			}
		}
		if len(domains) > 0 {
			entry["domain"] = domains
			matched = true
		}
	}
	if len(rule.Match.IPCIDRs) > 0 {
		entry["ip"] = copyStrings(rule.Match.IPCIDRs)
		matched = true
	}
	if len(rule.Match.Ports) > 0 {
		entry["port"] = normalizeXrayPorts(rule.Match.Ports)
		matched = true
	}
	if len(rule.Match.Networks) > 0 {
		entry["network"] = strings.Join(rule.Match.Networks, ",")
		matched = true
	}
	if len(rule.Match.SourceCIDRs) > 0 {
		entry["source"] = copyStrings(rule.Match.SourceCIDRs)
		matched = true
	}
	if len(rule.Match.SourcePorts) > 0 {
		entry["sourcePort"] = normalizeXrayPorts(rule.Match.SourcePorts)
		matched = true
	}
	if !matched {
		return nil
	}
	return []M{entry}
}

// normalizeXrayPorts converts port specs (allowing ":" or "-" range delimiters)
// to Xray's comma-separated "port,start-end" syntax.
func normalizeXrayPorts(ports []string) string {
	normalized := make([]string, 0, len(ports))
	for _, p := range ports {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		normalized = append(normalized, strings.ReplaceAll(p, ":", "-"))
	}
	return strings.Join(normalized, ",")
}

func xrayOutboundForAction(action model.RouteAction) string {
	switch action.Type {
	case "direct":
		return "direct"
	case "route":
		if action.Target != "" {
			return action.Target
		}
		return "block"
	default:
		return "block"
	}
}

func copyStrings(src []string) []string {
	if len(src) == 0 {
		return nil
	}
	out := make([]string, len(src))
	copy(out, src)
	return out
}

func deepCloneMap(src map[string]interface{}) map[string]interface{} {
	dst := make(map[string]interface{}, len(src))
	for k, v := range src {
		if sub, ok := v.(map[string]interface{}); ok {
			dst[k] = deepCloneMap(sub)
		} else {
			dst[k] = v
		}
	}
	return dst
}

// sanitizeEmptyArrays recursively removes empty slices from a map.
// PHP encodes empty objects as [] instead of {}; xray-core rejects []
// for fields that expect struct types (e.g. sockopt, tlsSettings).
func sanitizeEmptyArrays(m map[string]interface{}) {
	for k, v := range m {
		switch val := v.(type) {
		case []interface{}:
			if len(val) == 0 {
				delete(m, k)
			}
		case map[string]interface{}:
			sanitizeEmptyArrays(val)
		}
	}
}
