package xray

import (
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net"
	"os"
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
// v26 non-deprecated setting) so all direct connections strictly resolve IPv4
// through the fixed Xray DNS (8.8.8.8, 8.8.4.4).
func enforceFreedomIPv4(outbounds []M) {
	for _, ob := range outbounds {
		proto, _ := ob["protocol"].(string)
		if !strings.EqualFold(strings.TrimSpace(proto), "freedom") {
			continue
		}
		if settings, ok := ob["settings"].(M); ok && settings != nil {
			delete(settings, "domainStrategy")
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
			"settings": M{},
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
			"supported", "vmess, vless, trojan, shadowsocks, hysteria, socks, http")
	}

	mergeCustomXray(cfg, kcfg)

	// Re-enforce fixed DNS and IPv4-only freedom strategy after any custom merge.
	cfg["dns"] = fixedDNSConfig()
	if obs, ok := cfg["outbounds"].([]M); ok {
		enforceFreedomIPv4(obs)
	}
	return cfg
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
// specific fields go inside a "settings" key, and chain proxying uses "proxySettings".
func outboundConfigToXray(oc model.OutboundConfig) M {
	m := M{
		"protocol": oc.Protocol,
		"tag":      oc.Tag,
	}
	if len(oc.Settings) > 0 {
		m["settings"] = oc.Settings
	}
	if oc.ProxyTag != "" {
		m["proxySettings"] = M{"tag": oc.ProxyTag}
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

func buildInbound(nc *model.NodeSpec, users []model.UserSpec, tc kernel.TLSCert) M {
	listenAddr := "::"
	if nc.ListenIP != "" {
		listenAddr = nc.ListenIP
	}
	base := M{
		"tag":      nc.Protocol + "-in",
		"listen":   listenAddr,
		"port":     nc.ServerPort,
		"protocol": nc.Protocol,
		"sniffing": M{
			"enabled":      true,
			"destOverride": []string{"http", "tls", "quic"},
			"routeOnly":    true,
		},
		"streamSettings": M{
			"sockopt": M{
				"reusePort": true,
			},
		},
	}

	switch nc.Protocol {
	case "vmess":
		return buildVMess(base, nc, users, tc)
	case "vless":
		return buildVLESS(base, nc, users, tc)
	case "trojan":
		return buildTrojan(base, nc, users, tc)
	case "shadowsocks":
		return buildShadowsocks(base, nc, users)
	case "socks":
		return buildSocks(base, nc, users, tc)
	case "http":
		return buildHTTP(base, nc, users, tc)
	case "hysteria":
		return buildHysteria(base, nc, users, tc)
	default:
		return nil
	}
}

// userEmail returns the stats-tracking email for a user.
// Format: "user@<id>" so we can parse back the user ID from stats counters.
func userEmail(userID int) string {
	return fmt.Sprintf("user@%d", userID)
}

func buildVMess(base M, nc *model.NodeSpec, users []model.UserSpec, tc kernel.TLSCert) M {
	clients := make([]M, 0, len(users))
	for _, u := range users {
		clients = append(clients, M{
			"id":      u.UUID,
			"alterId": 0,
			"email":   userEmail(u.ID),
		})
	}
	base["settings"] = M{"clients": clients}

	applyStreamSettings(base, nc, tc, false)
	return base
}

func buildVLESS(base M, nc *model.NodeSpec, users []model.UserSpec, tc kernel.TLSCert) M {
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

	applyStreamSettings(base, nc, tc, false)
	return base
}

func buildTrojan(base M, nc *model.NodeSpec, users []model.UserSpec, tc kernel.TLSCert) M {
	clients := make([]M, len(users))
	for i := range users {
		u := &users[i]
		clients[i] = M{
			"password": u.UUID,
			"email":    userEmail(u.ID),
		}
	}
	base["settings"] = M{"clients": clients}

	// Trojan requires TLS or Reality. If the panel omitted tls=1/2, force TLS
	// without mutating the caller's NodeSpec.
	forceTLS := nc.TLS != 1 && nc.TLS != 2
	applyStreamSettings(base, nc, tc, forceTLS)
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
		sockopt := ss["sockopt"].(M)
		sockopt["acceptProxyProtocol"] = true
		base["streamSettings"] = ss
	}
	return base
}

func buildSocks(base M, nc *model.NodeSpec, users []model.UserSpec, tc kernel.TLSCert) M {
	base["protocol"] = "socks"
	accounts := make([]M, 0, len(users))
	for _, u := range users {
		accounts = append(accounts, M{
			"user": u.UUID,
			"pass": u.UUID,
		})
	}
	base["settings"] = M{
		"auth":     "password",
		"accounts": accounts,
		"udp":      true,
	}

	if nc.TLS == 1 || nc.GetProxyProtocol() {
		applyStreamSettings(base, nc, tc, false)
	}
	return base
}

func buildHTTP(base M, nc *model.NodeSpec, users []model.UserSpec, tc kernel.TLSCert) M {
	base["protocol"] = "http"
	accounts := make([]M, 0, len(users))
	for _, u := range users {
		accounts = append(accounts, M{
			"user": u.UUID,
			"pass": u.UUID,
		})
	}
	base["settings"] = M{
		"accounts": accounts,
	}

	if nc.TLS == 1 || nc.GetProxyProtocol() {
		applyStreamSettings(base, nc, tc, false)
	}
	return base
}

// buildHysteria creates a Hysteria v2 inbound for upstream xray-core.
func buildHysteria(base M, nc *model.NodeSpec, users []model.UserSpec, tc kernel.TLSCert) M {
	if nc.Version != 2 {
		nlog.Core().Warn("xray: only supports hysteria v2, skipping v1 inbound")
		return nil
	}

	clients := make([]M, 0, len(users))
	for _, u := range users {
		clients = append(clients, M{
			"auth":  u.UUID,
			"email": userEmail(u.ID),
		})
	}
	base["settings"] = M{
		"version": nc.Version,
		"clients": clients,
	}

	ss := preserveSockopt(base)
	ss["network"] = "hysteria"
	ss["hysteriaSettings"] = M{
		"version":        nc.Version,
		"udpIdleTimeout": 60,
	}

	finalMask := M{}
	if strings.EqualFold(strings.TrimSpace(nc.Obfs), "salamander") && nc.ObfsPassword != "" {
		finalMask["udp"] = []M{
			{
				"type": "salamander",
				"settings": M{
					"password": nc.ObfsPassword,
				},
			},
		}
	} else if nc.Obfs != "" && !strings.EqualFold(strings.TrimSpace(nc.Obfs), "salamander") {
		nlog.Core().Warn("xray: unsupported hysteria obfs type, ignoring", "obfs", nc.Obfs)
	}

	if nc.UpMbps > 0 || nc.DownMbps > 0 {
		quicParams := M{}
		if nc.UpMbps > 0 {
			quicParams["brutalUp"] = fmt.Sprintf("%d mbps", nc.UpMbps)
		}
		if nc.DownMbps > 0 {
			quicParams["brutalDown"] = fmt.Sprintf("%d mbps", nc.DownMbps)
		}
		finalMask["quicParams"] = quicParams
	}

	if len(finalMask) > 0 {
		ss["finalmask"] = finalMask
	}

	if tc.HasCert() {
		ss["security"] = "tls"
		ss["tlsSettings"] = buildTLSSettings(nc, tc, []string{"h3"})
	} else {
		nlog.Core().Warn("hysteria requires TLS certificate files; configure cert_mode (self, file, http, dns, or content)")
	}

	if nc.GetProxyProtocol() {
		sockopt := ss["sockopt"].(M)
		sockopt["acceptProxyProtocol"] = true
	}

	base["streamSettings"] = ss
	return base
}

// preserveSockopt extracts existing streamSettings.sockopt (such as reusePort)
// into a fresh streamSettings map so transport builders never drop it.
func preserveSockopt(base M) M {
	ss := M{}
	sockopt := M{"reusePort": true}
	if existingSS, ok := base["streamSettings"].(M); ok {
		if existingSockopt, ok := existingSS["sockopt"].(M); ok {
			sockopt = M{}
			for k, v := range existingSockopt {
				sockopt[k] = v
			}
		}
	}
	ss["sockopt"] = sockopt
	return ss
}

func applyStreamSettings(base M, nc *model.NodeSpec, tc kernel.TLSCert, forceTLS bool) {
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

	// TLS / Reality
	tlsMode := nc.TLS
	if forceTLS && tlsMode != 1 && tlsMode != 2 {
		tlsMode = 1
	}
	if tlsMode == 1 {
		ss["security"] = "tls"
		ss["tlsSettings"] = buildTLSSettings(nc, tc, nil)
	} else if tlsMode == 2 {
		ss["security"] = "reality"
		ss["realitySettings"] = buildRealitySettings(nc)
	}

	// Proxy Protocol
	if nc.GetProxyProtocol() {
		sockopt := ss["sockopt"].(M)
		sockopt["acceptProxyProtocol"] = true
	}

	base["streamSettings"] = ss
}

func buildTLSSettings(nc *model.NodeSpec, tc kernel.TLSCert, defaultALPN []string) M {
	tlsSettings := M{}
	serverName := nc.ServerName
	if serverName == "" && nc.Host != "" {
		serverName = nc.Host
	}
	if serverName != "" {
		tlsSettings["serverName"] = serverName
	}

	alpnSet := false
	if nc.TLSSettings != nil {
		if sn, ok := nc.TLSSettings["server_name"]; ok {
			if snStr := strings.TrimSpace(fmt.Sprintf("%v", sn)); snStr != "" && sn != nil {
				tlsSettings["serverName"] = snStr
			}
		}
		if alpn := parseStringSlice(nc.TLSSettings["alpn"]); len(alpn) > 0 {
			tlsSettings["alpn"] = alpn
			alpnSet = true
		}
		if echKeys := extractECHServerKeys(nc.TLSSettings); echKeys != "" {
			tlsSettings["echServerKeys"] = echKeys
		}
	}
	if !alpnSet && len(defaultALPN) > 0 {
		tlsSettings["alpn"] = defaultALPN
	}
	if tc.HasCert() {
		tlsCert := M{
			"certificate": []string{string(tc.CertPEM)},
			"key":         []string{string(tc.KeyPEM)},
		}
		tlsSettings["certificates"] = []M{tlsCert}
	}
	return tlsSettings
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

// extractECHServerKeys extracts the ECH private key from tls_settings.ech
// and converts it from PEM to base64 for xray-core's echServerKeys field.
func extractECHServerKeys(tlsSettings map[string]interface{}) string {
	echRaw, ok := tlsSettings["ech"]
	if !ok {
		return ""
	}
	echMap, ok := echRaw.(map[string]interface{})
	if !ok {
		return ""
	}
	enabled, _ := echMap["enabled"].(bool)
	if !enabled {
		return ""
	}

	// Try inline key first, then key_path
	var pemData []byte
	if key, _ := echMap["key"].(string); key != "" {
		pemData = []byte(key)
	} else if keyPath, _ := echMap["key_path"].(string); keyPath != "" {
		data, err := os.ReadFile(keyPath)
		if err != nil {
			nlog.Core().Warn("ECH enabled but key_path read failed", "error", err)
			return ""
		}
		pemData = data
	} else {
		nlog.Core().Warn("ECH enabled but no key or key_path provided")
		return ""
	}

	return echPEMToBase64(pemData)
}

// echPEMToBase64 parses an "ECH KEYS" PEM block and returns base64 of the raw bytes.
// If the input is not valid PEM or has the wrong type, it returns empty string.
func echPEMToBase64(data []byte) string {
	trimmed := strings.TrimSpace(string(data))
	if !strings.Contains(trimmed, "-----") {
		// Assume already raw base64
		return trimmed
	}
	block, _ := pem.Decode(data)
	if block == nil {
		nlog.Core().Warn("ECH key: invalid PEM data")
		return ""
	}
	if block.Type != "ECH KEYS" {
		nlog.Core().Warn("ECH key: unexpected PEM type", "expected", "ECH KEYS", "got", block.Type)
		return ""
	}
	return base64.StdEncoding.EncodeToString(block.Bytes)
}
