package xray

import (
	"encoding/base64"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/nlog"
)

// M is a shorthand for building JSON-like maps
type M = map[string]interface{}

const fixedXrayLogLevel = "warning"

const (
	primaryDNS   = "https+local://8.8.8.8/dns-query"
	secondaryDNS = "https+local://8.8.4.4/dns-query"

	primaryDoHURL   = "https://8.8.8.8/dns-query"
	secondaryDoHURL = "https://8.8.4.4/dns-query"
)

// fixedDNSConfig returns the enforced IPv4-only DNS configuration using
// Google DoH (https+local://8.8.8.8/dns-query and https+local://8.8.4.4/dns-query).
func fixedDNSConfig() M {
	return M{
		"servers":       []string{primaryDNS, secondaryDNS},
		"queryStrategy": "UseIPv4",
	}
}

// enforceOutboundsIPv4 ensures every domain-resolving outbound (all protocols
// except blackhole, dns, and loopback) sets streamSettings.sockopt.domainStrategy
// = "ForceIPv4" (the upstream xray-core v26.11+ canonical setting, which also
// drives freedom's FullCone UDP PacketWriter via resolveStrategy) and strips
// deprecated freedom settings-level domainStrategy/targetStrategy so all
// outbound traffic strictly resolves IPv4 through the fixed Google DoH servers
// (https+local://8.8.8.8/dns-query and https+local://8.8.4.4/dns-query).
func enforceOutboundsIPv4(outbounds []M) {
	for _, ob := range outbounds {
		proto := strings.ToLower(strings.TrimSpace(fmt.Sprint(ob["protocol"])))
		switch proto {
		case "", "blackhole", "dns", "loopback":
			continue
		case "freedom":
			if settings, ok := ob["settings"].(M); ok && settings != nil {
				delete(settings, "domainStrategy")
				delete(settings, "targetStrategy")
				if len(settings) == 0 {
					delete(ob, "settings")
				}
			}
			delete(ob, "targetStrategy")
		}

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

// ensureDirectOutboundFirst guarantees that the "direct" outbound is always
// positioned at outbounds[0], so Xray's official default routing
// (domainStrategy: "AsIs", rules: []) always routes unmatched traffic to
// "direct" even when custom outbounds also define a "direct" entry.
func ensureDirectOutboundFirst(outbounds []M) []M {
	directIdx := -1
	for i, ob := range outbounds {
		if tag, _ := ob["tag"].(string); strings.EqualFold(strings.TrimSpace(tag), "direct") {
			directIdx = i
			break
		}
	}
	if directIdx == 0 {
		return outbounds
	}
	if directIdx > 0 {
		direct := outbounds[directIdx]
		reordered := make([]M, 0, len(outbounds))
		reordered = append(reordered, direct)
		reordered = append(reordered, outbounds[:directIdx]...)
		reordered = append(reordered, outbounds[directIdx+1:]...)
		return reordered
	}
	return append([]M{{
		"protocol": "freedom",
		"tag":      "direct",
		"streamSettings": M{
			"sockopt": M{
				"domainStrategy": "ForceIPv4",
			},
		},
	}}, outbounds...)
}

func buildConfig(nc *model.NodeSpec, users []model.UserSpec) M {
	cfg, _ := buildConfigValidated(nc, users)
	return cfg
}

func buildConfigValidated(nc *model.NodeSpec, users []model.UserSpec) (M, error) {
	var outbounds []M
	tags := make(map[string]bool)

	for _, co := range nc.CustomOutbounds {
		outbounds = append(outbounds, outboundConfigToXray(co))
		tags[strings.ToLower(strings.TrimSpace(co.Tag))] = true
	}

	// Ensure "direct" always exists and sits at outbounds[0] (default fallback).
	outbounds = ensureDirectOutboundFirst(outbounds)
	tags["direct"] = true

	if !tags["block"] {
		outbounds = append(outbounds, M{
			"protocol": "freedom",
			"tag":      "block",
			"settings": M{
				"firewall": []M{{
					"action":   "block",
					"logLevel": "none",
				}},
			},
		})
	}

	routingCfg := buildRouting(nc.Routes, nc.CustomRoutes)

	// Auto-add default "dns-out" outbound if any panel route targets it and it wasn't defined.
	if !tags["dns-out"] && routingUsesOutbound(routingCfg, "dns-out") {
		outbounds = append(outbounds, M{"protocol": "dns", "tag": "dns-out"})
	}

	enforceOutboundsIPv4(outbounds)

	cfg := M{
		"log": M{
			"loglevel": fixedXrayLogLevel,
			"error":    "",
			"access":   "none",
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

	inbound, inboundErr := buildInbound(nc, users)
	if inbound != nil {
		// Enable route-only sniffing only when routing rules exist so domain-based
		// rules match IP-addressed client traffic without adding sniffing overhead
		// on default direct-only nodes.
		if routingHasRules(cfg["routing"]) {
			inbound["sniffing"] = M{
				"enabled":      true,
				"destOverride": []string{"http", "tls", "quic"},
				"routeOnly":    true,
			}
		}
		cfg["inbounds"] = []M{inbound}
	} else {
		nlog.Core().Warn("xray: unsupported or invalid inbound configuration — node will not accept connections",
			"protocol", nc.Protocol,
			"tls", nc.TLS,
			"error", inboundErr,
			"supported", "vless (reality), shadowsocks")
	}

	return cfg, inboundErr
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
		m["settings"] = deepCloneMap(oc.Settings)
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

// xrayLogLevel always returns "warning" for xray-core runtime logging.
func xrayLogLevel(_ string) string {
	return fixedXrayLogLevel
}

func buildInbound(nc *model.NodeSpec, users []model.UserSpec) (M, error) {
	if nc == nil {
		return nil, fmt.Errorf("xray: node config is nil")
	}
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

	switch strings.ToLower(strings.TrimSpace(nc.Protocol)) {
	case "vless":
		if nc.TLS != 2 {
			nlog.Core().Warn("xray: vless inbound only supports REALITY (tls=2)", "tls", nc.TLS)
			return nil, fmt.Errorf("xray: vless inbound only supports REALITY (tls=2), got tls=%d", nc.TLS)
		}
		return buildVLESSReality(base, nc, users)
	case "shadowsocks":
		return buildShadowsocks(base, nc, users)
	default:
		return nil, fmt.Errorf("xray: unsupported protocol %q (only vless REALITY and shadowsocks)", nc.Protocol)
	}
}

// userEmail returns the stats-tracking email for a user.
// Format: "user@<id>" so we can parse back the user ID from stats counters.
func userEmail(userID int) string {
	return fmt.Sprintf("user@%d", userID)
}

// effectiveVLESSFlow returns the VLESS flow only for raw/TCP transports where
// XTLS Vision is supported. Non-raw transports (xhttp, grpc) reject or fail on
// xtls-rprx-vision in xray-core and must leave flow empty.
func effectiveVLESSFlow(nc *model.NodeSpec) string {
	if nc == nil {
		return ""
	}
	flow := strings.TrimSpace(nc.Flow)
	if flow == "" {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(nc.Network)) {
	case "", "tcp", "raw":
		return flow
	default:
		return ""
	}
}

func buildVLESSReality(base M, nc *model.NodeSpec, users []model.UserSpec) (M, error) {
	flow := effectiveVLESSFlow(nc)
	clients := make([]M, 0, len(users))
	for _, u := range users {
		client := M{
			"id":    u.UUID,
			"email": userEmail(u.ID),
		}
		if flow != "" {
			client["flow"] = flow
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

	if err := applyRealityStreamSettings(base, nc); err != nil {
		return nil, err
	}
	return base, nil
}

type ss2022Config struct {
	method string
	size   int
}

// ss2022Methods lists Shadowsocks 2022 ciphers that support multi-user mode in
// upstream xray-core v26.11+. Note: 2022-blake3-chacha20-poly1305 does NOT
// support multi-user mode in xray-core and is explicitly rejected.
var ss2022Methods = map[string]ss2022Config{
	"2022-blake3-aes-128-gcm": {"2022-blake3-aes-128-gcm", 16},
	"2022-blake3-aes-256-gcm": {"2022-blake3-aes-256-gcm", 32},
}

func normalizeShadowsocksCipher(cipher string) string {
	return strings.ToLower(strings.TrimSpace(cipher))
}

// ss2022UserKey derives the fixed-length base64 user key matching Xboard's
// Helper::uuidToBase64($uuid, $size). Used by both initial config generation
// and hitless UserManager additions.
func ss2022UserKey(cipher, userUUID string) (string, bool) {
	cfg, ok := ss2022Methods[normalizeShadowsocksCipher(cipher)]
	if !ok {
		return "", false
	}
	rawBuf := make([]byte, cfg.size)
	copy(rawBuf, userUUID)
	return base64.StdEncoding.EncodeToString(rawBuf), true
}

func buildShadowsocks(base M, nc *model.NodeSpec, users []model.UserSpec) (M, error) {
	if nc.Plugin != "" {
		nlog.Core().Warn("xray: shadowsocks inbound does not support external plugin, ignoring", "plugin", nc.Plugin)
	}

	cipher := normalizeShadowsocksCipher(nc.Cipher)
	if cipher == "" {
		return nil, fmt.Errorf("xray: shadowsocks cipher is required")
	}
	if cipher == "2022-blake3-chacha20-poly1305" {
		return nil, fmt.Errorf("xray: shadowsocks cipher %q does not support multi-user mode in xray-core; use 2022-blake3-aes-128-gcm or 2022-blake3-aes-256-gcm", nc.Cipher)
	}

	_, isSS2022 := ss2022Methods[cipher]
	clients := make([]M, 0, len(users))

	if isSS2022 {
		serverKey := strings.TrimSpace(nc.ServerKey)
		if serverKey == "" {
			return nil, fmt.Errorf("xray: shadowsocks 2022 cipher %q requires non-empty server_key", cipher)
		}
		// SS2022: server key at top level, per-user key must be Base64 of fixed-length raw bytes.
		for i := range users {
			u := &users[i]
			key, _ := ss2022UserKey(cipher, u.UUID)
			clients = append(clients, M{
				"password": key,
				"email":    userEmail(u.ID),
			})
		}
		base["settings"] = M{
			"method":   cipher,
			"password": serverKey,
			"clients":  clients,
			"network":  "tcp,udp",
		}
	} else {
		if _, err := parseCipherType(cipher); err != nil {
			return nil, fmt.Errorf("xray: %w", err)
		}
		// Traditional AEAD ciphers: multi-user via clients array.
		// Each entry must carry its own "method" field for Xray to parse correctly.
		for i := range users {
			u := &users[i]
			clients = append(clients, M{
				"method":   cipher,
				"password": u.UUID,
				"email":    userEmail(u.ID),
			})
		}
		base["settings"] = M{
			"method":  cipher,
			"clients": clients,
			"network": "tcp,udp",
		}
	}

	if nc.GetProxyProtocol() {
		ss := preserveSockopt(base)
		setAcceptProxyProtocol(ss)
		base["streamSettings"] = ss
	}
	return base, nil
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

func applyRealityStreamSettings(base M, nc *model.NodeSpec) error {
	ss := preserveSockopt(base)

	// Network / transport: upstream xray-core v26.11+ REALITY only supports
	// RAW/TCP, XHTTP (splithttp), and gRPC.
	network := strings.ToLower(strings.TrimSpace(nc.Network))
	if network == "" || network == "raw" {
		network = "tcp"
	}

	switch network {
	case "tcp":
		ss["network"] = "tcp"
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

	case "grpc":
		ss["network"] = "grpc"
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

	default:
		nlog.Core().Warn("xray: transport unsupported by REALITY; use tcp/raw, xhttp, or grpc", "network", network)
		return fmt.Errorf("xray: REALITY transport %q is not supported (only tcp/raw, xhttp, grpc)", network)
	}

	// REALITY security
	ss["security"] = "reality"
	ss["realitySettings"] = buildRealitySettings(nc)

	// Proxy Protocol
	if nc.GetProxyProtocol() {
		setAcceptProxyProtocol(ss)
	}

	base["streamSettings"] = ss
	return nil
}

func buildRealitySettings(nc *model.NodeSpec) M {
	reality := M{"show": false}

	if nc.TLSSettings == nil {
		reality["shortIds"] = []string{""}
		return reality
	}

	if pk, ok := nc.TLSSettings["private_key"]; ok && pk != nil {
		if pkStr := strings.TrimSpace(fmt.Sprintf("%v", pk)); pkStr != "" {
			reality["privateKey"] = pkStr
		}
	}

	// Short IDs: support both short_ids (plural) and short_id (singular) across
	// string, comma-separated string, []string, and []any. Empty [] (e.g. PHP [])
	// falls back to []string{""} because xray-core rejects empty shortIds.
	var shortIDs []string
	if sid, ok := nc.TLSSettings["short_ids"]; ok && sid != nil {
		shortIDs = parseShortIDs(sid)
	}
	if len(shortIDs) == 0 {
		if sid, ok := nc.TLSSettings["short_id"]; ok && sid != nil {
			shortIDs = parseShortIDs(sid)
		}
	}
	if len(shortIDs) == 0 {
		shortIDs = []string{""}
	}
	reality["shortIds"] = shortIDs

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
	// If dest/target is set without explicit server_name/server_names, derive
	// serverNames from the host part so xray-core never fails with empty serverNames.
	if len(serverNames) == 0 && dest != "" {
		if derived := extractHostForServerName(dest); derived != "" {
			serverNames = []string{derived}
		}
	}
	if len(serverNames) > 0 {
		reality["serverNames"] = serverNames
	}
	if dest != "" {
		if !strings.HasPrefix(dest, "/") && !strings.HasPrefix(dest, "@") {
			if _, _, err := net.SplitHostPort(dest); err != nil {
				dest = net.JoinHostPort(dest, serverPort)
			}
		}
		reality["dest"] = dest
	}

	if xverRaw, ok := nc.TLSSettings["xver"]; ok && xverRaw != nil {
		if xver, err := strconv.Atoi(strings.TrimSpace(fmt.Sprintf("%v", xverRaw))); err == nil && xver > 0 && xver <= 2 {
			reality["xver"] = xver
		}
	}

	return reality
}

// parseShortIDs parses REALITY short IDs, preserving empty string "" as a valid
// shortId while returning nil for empty slices (e.g. PHP []) so callers fall back
// to []string{""}.
func parseShortIDs(v any) []string {
	switch val := v.(type) {
	case string:
		if strings.Contains(val, ",") {
			parts := strings.Split(val, ",")
			ids := make([]string, 0, len(parts))
			for _, p := range parts {
				ids = append(ids, strings.TrimSpace(p))
			}
			return ids
		}
		return []string{strings.TrimSpace(val)}
	case []string:
		if len(val) == 0 {
			return nil
		}
		ids := make([]string, 0, len(val))
		for _, item := range val {
			ids = append(ids, strings.TrimSpace(item))
		}
		return ids
	case []interface{}:
		if len(val) == 0 {
			return nil
		}
		ids := make([]string, 0, len(val))
		for _, item := range val {
			if item == nil {
				ids = append(ids, "")
				continue
			}
			ids = append(ids, strings.TrimSpace(fmt.Sprintf("%v", item)))
		}
		return ids
	default:
		return nil
	}
}

// extractHostForServerName extracts the host portion from a REALITY dest/target
// value (handling host:port, [ipv6]:port, and bare host, while ignoring unix
// sockets and bare port numbers).
func extractHostForServerName(dest string) string {
	dest = strings.TrimSpace(dest)
	if dest == "" || strings.HasPrefix(dest, "/") || strings.HasPrefix(dest, "@") {
		return ""
	}
	host := dest
	if h, _, err := net.SplitHostPort(dest); err == nil {
		host = h
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return ""
	}
	if _, err := strconv.Atoi(host); err == nil {
		return ""
	}
	return host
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
// through to the first outbound). Panel rules are appended only when configured.
func buildRouting(rules []model.RouteRule, customRules []map[string]any) M {
	xrayRules := make([]M, 0, len(customRules)+len(rules))

	for _, cr := range customRules {
		xrayRules = append(xrayRules, deepCloneMap(cr))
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

func copyStrings(src []string) []string {
	if len(src) == 0 {
		return nil
	}
	out := make([]string, len(src))
	copy(out, src)
	return out
}

func deepCloneMap(src map[string]interface{}) map[string]interface{} {
	if src == nil {
		return nil
	}
	dst := make(map[string]interface{}, len(src))
	for k, v := range src {
		dst[k] = deepCloneValue(v)
	}
	return dst
}

func deepCloneValue(v interface{}) interface{} {
	switch val := v.(type) {
	case map[string]interface{}:
		return deepCloneMap(val)
	case map[interface{}]interface{}:
		dst := make(map[string]interface{}, len(val))
		for k, item := range val {
			dst[fmt.Sprint(k)] = deepCloneValue(item)
		}
		return dst
	case []interface{}:
		dst := make([]interface{}, len(val))
		for i, item := range val {
			dst[i] = deepCloneValue(item)
		}
		return dst
	case []map[string]interface{}:
		dst := make([]map[string]interface{}, len(val))
		for i, item := range val {
			dst[i] = deepCloneMap(item)
		}
		return dst
	case []string:
		return copyStrings(val)
	default:
		return v
	}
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
