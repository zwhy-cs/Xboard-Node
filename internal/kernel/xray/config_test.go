package xray

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	stdnet "net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/panel"
	appDns "github.com/xtls/xray-core/app/dns"
	appLog "github.com/xtls/xray-core/app/log"
	"github.com/xtls/xray-core/app/proxyman"
	appRouter "github.com/xtls/xray-core/app/router"
	xrayLog "github.com/xtls/xray-core/common/log"
	xrayCore "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"
	"github.com/xtls/xray-core/transport/internet"
)

var testKernelCfg = config.KernelConfig{
	Type:     "xray",
	LogLevel: "warn",
}

var testUsersPanel = []panel.User{
	{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"},
	{ID: 5, UUID: "4d5965c8-a60c-452a-a943-af83ec0bb0db"},
}

var testUsers = model.UserSpecsFromPanel(testUsersPanel)

func testNodeSpec(nc *panel.NodeConfig) *model.NodeSpec { return model.NodeSpecFromPanel(nc) }

func testRouteRules(r []panel.RouteRule) []model.RouteRule {
	if r == nil {
		return nil
	}
	return model.NodeSpecFromPanel(&panel.NodeConfig{Routes: r}).Routes
}

func TestBuildConfig_OutboundPriority(t *testing.T) {
	kcfg := config.KernelConfig{
		LogLevel: "info",
		CustomOutbound: []map[string]any{
			{"tag": "block", "protocol": "dns"}, // Local static override
		},
	}
	nc := &panel.NodeConfig{
		Protocol:   "shadowsocks",
		ServerPort: 111,
		Cipher:     "aes-128-gcm",
		CustomOutbounds: []panel.OutboundConfig{
			{Tag: "direct", Protocol: "socks", Settings: map[string]any{"address": "1.2.3.4"}}, // Panel override
		},
	}

	cfg := buildConfig(kcfg, testNodeSpec(nc), testUsers)
	outbounds := cfg["outbounds"].([]M)

	// Since we overrode both 'direct' and 'block', the result should contain
	// exactly these two custom outbounds, without auto-generated defaults.
	if len(outbounds) != 2 {
		t.Errorf("outbounds: got %d, want 2", len(outbounds))
	}

	foundDirect := false
	foundBlock := false

	for _, o := range outbounds {
		tag := o["tag"].(string)
		if tag == "direct" {
			foundDirect = true
			if o["protocol"] != "socks" {
				t.Errorf("expected 'direct' protocol to be 'socks' (panel priority), got %v", o["protocol"])
			}
		}
		if tag == "block" {
			foundBlock = true
			if o["protocol"] != "dns" {
				t.Errorf("expected 'block' protocol to be 'dns' (static config priority), got %v", o["protocol"])
			}
		}
	}

	if !foundDirect || !foundBlock {
		t.Errorf("missing outbounds: direct=%v, block=%v", foundDirect, foundBlock)
	}
}

func TestBuildConfig_SupportedProtocols_ValidJSON(t *testing.T) {
	protocols := []struct {
		name string
		nc   panel.NodeConfig
	}{
		{
			name: "vless-reality",
			nc: panel.NodeConfig{
				Protocol:   "vless",
				ServerPort: 443,
				Network:    "tcp",
				TLS:        2,
				Flow:       "xtls-rprx-vision",
				TLSSettings: map[string]interface{}{
					"private_key": "test-pk",
					"short_id":    "abcd",
					"server_name": "www.example.com",
					"dest":        "www.example.com:443",
				},
			},
		},
		{
			name: "shadowsocks-aes",
			nc: panel.NodeConfig{
				Protocol:   "shadowsocks",
				ServerPort: 8388,
				Cipher:     "aes-128-gcm",
			},
		},
		{
			name: "shadowsocks-2022",
			nc: panel.NodeConfig{
				Protocol:   "shadowsocks",
				ServerPort: 8388,
				Cipher:     "2022-blake3-aes-128-gcm",
				ServerKey:  "test-server-key",
			},
		},
	}

	for _, tc := range protocols {
		t.Run(tc.name, func(t *testing.T) {
			cfg := buildConfig(testKernelCfg, testNodeSpec(&tc.nc), testUsers)

			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatalf("marshal failed: %v", err)
			}

			var parsed map[string]interface{}
			if err := json.Unmarshal(data, &parsed); err != nil {
				t.Fatalf("invalid JSON: %v", err)
			}

			// Check required top-level fields
			for _, key := range []string{"log", "dns", "stats", "policy", "outbounds", "routing"} {
				if _, ok := parsed[key]; !ok {
					t.Errorf("missing top-level key: %s", key)
				}
			}

			if _, ok := parsed["inbounds"]; !ok {
				t.Error("missing inbounds")
			}

			t.Logf("config size: %d bytes", len(data))
		})
	}
}

func TestBuildConfig_RejectsUnsupportedProtocolsAndNonRealityVLESS(t *testing.T) {
	unsupported := []panel.NodeConfig{
		{Protocol: "vmess", ServerPort: 10086},
		{Protocol: "trojan", ServerPort: 443, TLS: 1},
		{Protocol: "hysteria", ServerPort: 8443},
		{Protocol: "socks", ServerPort: 1080},
		{Protocol: "http", ServerPort: 8080},
		{Protocol: "vless", ServerPort: 443, TLS: 0},
		{Protocol: "vless", ServerPort: 443, TLS: 1},
	}
	for _, nc := range unsupported {
		cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers)
		if _, ok := cfg["inbounds"]; ok {
			t.Errorf("expected no inbound for unsupported protocol=%s tls=%d", nc.Protocol, nc.TLS)
		}
	}
}

func TestBuildConfig_OutboundProxyTagUsesDialerProxy(t *testing.T) {
	nc := panel.NodeConfig{
		Protocol:   "shadowsocks",
		ServerPort: 8388,
		Cipher:     "aes-128-gcm",
		CustomOutbounds: []panel.OutboundConfig{
			{
				Tag:      "relay",
				Protocol: "socks",
				Settings: map[string]any{"servers": []any{map[string]any{"address": "127.0.0.1", "port": 1080}}},
				ProxyTag: "direct",
			},
		},
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers)
	outbounds := cfg["outbounds"].([]M)
	var relay M
	for _, ob := range outbounds {
		if ob["tag"] == "relay" {
			relay = ob
		}
	}
	if relay == nil {
		t.Fatal("missing relay outbound")
	}
	if _, hasRemoved := relay["proxySettings"]; hasRemoved {
		t.Fatalf("proxySettings was removed in xray-core v26.11+, must not be emitted: %v", relay)
	}
	ss, ok := relay["streamSettings"].(M)
	if !ok {
		t.Fatalf("expected streamSettings on chained outbound, got %v", relay)
	}
	sockopt, ok := ss["sockopt"].(M)
	if !ok || sockopt["dialerProxy"] != "direct" {
		t.Fatalf("expected streamSettings.sockopt.dialerProxy=direct, got %v", ss)
	}
}

func TestBuildConfig_VLESS_Flow(t *testing.T) {
	nc := panel.NodeConfig{
		Protocol:   "vless",
		ServerPort: 443,
		Flow:       "xtls-rprx-vision",
		TLS:        2,
		TLSSettings: map[string]interface{}{
			"private_key": "pk",
			"server_name": "example.com",
		},
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers)
	data, _ := json.Marshal(cfg)

	var parsed map[string]interface{}
	json.Unmarshal(data, &parsed)

	inbounds := parsed["inbounds"].([]interface{})
	ib := inbounds[0].(map[string]interface{})
	settings := ib["settings"].(map[string]interface{})
	clients := settings["clients"].([]interface{})
	c1 := clients[0].(map[string]interface{})

	if c1["flow"] != "xtls-rprx-vision" {
		t.Errorf("expected flow xtls-rprx-vision, got %v", c1["flow"])
	}

	ss := ib["streamSettings"].(map[string]interface{})
	if ss["security"] != "reality" {
		t.Errorf("expected security reality, got %v", ss["security"])
	}
}

func TestBuildRouting_Default(t *testing.T) {
	routing := buildRouting(nil, nil, nil)
	if routing["domainStrategy"] != "AsIs" {
		t.Fatalf("domainStrategy = %v, want AsIs", routing["domainStrategy"])
	}
	rules, ok := routing["rules"].([]M)
	if !ok {
		t.Fatalf("expected rules slice, got %T", routing["rules"])
	}
	if len(rules) != 0 {
		t.Fatalf("expected 0 default rules (xray official default), got %d", len(rules))
	}
	data, err := json.Marshal(routing)
	if err != nil {
		t.Fatalf("marshal routing: %v", err)
	}
	if string(data) != `{"domainStrategy":"AsIs","rules":[]}` {
		t.Fatalf("unexpected default routing JSON: %s", string(data))
	}
}

func TestBuildRouting_WithRules(t *testing.T) {
	rules := []panel.RouteRule{
		{
			ID:     1,
			Match:  []string{"*.baidu.com", "*.qq.com", "10.0.0.0/8"},
			Action: "block",
		},
		{
			ID:     2,
			Match:  []string{"*.google.com"},
			Action: "direct",
		},
	}

	routing := buildRouting(testRouteRules(rules), nil, nil)
	xrayRules := routing["rules"].([]M)

	// 2 domain rules + 1 IP rule = 3 (no extra hardcoded default rules)
	if len(xrayRules) != 3 {
		t.Fatalf("expected 3 rules, got %d", len(xrayRules))
	}

	// Rule 0: domains block
	r0 := xrayRules[0]
	domains := r0["domain"].([]string)
	if len(domains) != 2 {
		t.Fatalf("expected 2 domains, got %d", len(domains))
	}
	if domains[0] != "domain:baidu.com" || domains[1] != "domain:qq.com" {
		t.Errorf("unexpected domains: %v", domains)
	}
	if r0["outboundTag"] != "block" {
		t.Errorf("expected block, got %v", r0["outboundTag"])
	}

	// Rule 1: IP block
	r1 := xrayRules[1]
	ips := r1["ip"].([]string)
	if len(ips) != 1 || ips[0] != "10.0.0.0/8" {
		t.Errorf("unexpected IPs: %v", ips)
	}

	// Rule 2: direct
	r2 := xrayRules[2]
	if r2["outboundTag"] != "direct" {
		t.Errorf("expected direct, got %v", r2["outboundTag"])
	}
}

func TestBuildRouting_WithCustomRouteRules(t *testing.T) {
	customRules := []model.CustomRouteRule{
		{
			Name: "proxy-web",
			Match: model.RouteMatch{
				Domains:        []string{"full.example.com"},
				DomainSuffixes: []string{"example.org"},
				Ports:          []string{"80", "443-445"},
				Networks:       []string{"tcp", "udp"},
				SourceCIDRs:    []string{"192.168.1.0/24"},
				SourcePorts:    []string{"1000:1002"},
			},
			Action: model.RouteAction{Type: "route", Target: "warp-jp"},
		},
	}

	routing := buildRouting(nil, customRules, nil)
	xrayRules := routing["rules"].([]M)
	// 1 combined custom rule (AND semantics)
	if len(xrayRules) != 1 {
		t.Fatalf("expected 1 rule, got %d", len(xrayRules))
	}
	r := xrayRules[0]
	if r["outboundTag"] != "warp-jp" {
		t.Fatalf("expected first custom outbound warp-jp, got %v", r["outboundTag"])
	}
	if got := r["domain"].([]string); len(got) != 2 || got[0] != "full.example.com" || got[1] != "domain:example.org" {
		t.Fatalf("unexpected custom domains: %v", got)
	}
	if got := r["port"]; got != "80,443-445" {
		t.Fatalf("unexpected port matcher: %v", got)
	}
	if got := r["network"]; got != "tcp,udp" {
		t.Fatalf("unexpected network matcher: %v", got)
	}
	if got := r["source"].([]string); len(got) != 1 || got[0] != "192.168.1.0/24" {
		t.Fatalf("unexpected source cidr matcher: %v", got)
	}
	if got := r["sourcePort"]; got != "1000-1002" {
		t.Fatalf("unexpected source port matcher: %v", got)
	}
}

func TestBuildRouting_StructuredCustomRulesRemainFirst(t *testing.T) {
	raw := []map[string]any{{"type": "field", "domain": []string{"keyword:raw"}, "outboundTag": "raw-tag"}}
	custom := []model.CustomRouteRule{{
		Match:  model.RouteMatch{DomainSuffixes: []string{"structured.example"}},
		Action: model.RouteAction{Type: "direct"},
	}}
	routing := buildRouting(nil, custom, raw)
	xrayRules := routing["rules"].([]M)
	if xrayRules[0]["outboundTag"] != "direct" {
		t.Fatalf("expected structured rule first, got %v", xrayRules[0]["outboundTag"])
	}
	if xrayRules[1]["outboundTag"] != "raw-tag" {
		t.Fatalf("expected raw custom rule second, got %v", xrayRules[1]["outboundTag"])
	}
}

func TestBuildConfig_LogLevel(t *testing.T) {
	inputs := []string{"debug", "info", "warn", "warning", "error", "none", ""}
	for _, in := range inputs {
		t.Run("input_"+in, func(t *testing.T) {
			if got := xrayLogLevel(in); got != "warning" {
				t.Errorf("xrayLogLevel(%q) = %q, want warning", in, got)
			}
			nc := panel.NodeConfig{
				Protocol:       "shadowsocks",
				ServerPort:     8388,
				Cipher:         "aes-128-gcm",
				KernelLogLevel: in,
			}
			cfg := buildConfig(config.KernelConfig{Type: "xray", LogLevel: in}, testNodeSpec(&nc), testUsers)
			logCfg := cfg["log"].(M)
			if logCfg["loglevel"] != "warning" {
				t.Errorf("buildConfig(LogLevel=%q) log.loglevel = %v, want warning", in, logCfg["loglevel"])
			}
			if logCfg["error"] != "" || logCfg["access"] != "" {
				t.Errorf("buildConfig log console outputs = (error=%v, access=%v), want (\"\", \"\")", logCfg["error"], logCfg["access"])
			}
		})
	}
}

func TestBuildConfig_StatsEnabled(t *testing.T) {
	nc := panel.NodeConfig{
		Protocol:   "shadowsocks",
		ServerPort: 10086,
		Cipher:     "aes-128-gcm",
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers)
	data, _ := json.Marshal(cfg)

	var parsed map[string]interface{}
	json.Unmarshal(data, &parsed)

	// Verify stats is enabled
	if _, ok := parsed["stats"]; !ok {
		t.Error("stats not enabled")
	}

	// Verify policy enables user stats
	policy := parsed["policy"].(map[string]interface{})
	levels := policy["levels"].(map[string]interface{})
	level0 := levels["0"].(map[string]interface{})

	if v, ok := level0["statsUserUplink"]; !ok || v != true {
		t.Error("statsUserUplink not enabled")
	}
	if v, ok := level0["statsUserDownlink"]; !ok || v != true {
		t.Error("statsUserDownlink not enabled")
	}
}

func TestBuildConfig_Shadowsocks_MultiUserTraditional(t *testing.T) {
	nc := panel.NodeConfig{
		Protocol:   "shadowsocks",
		ServerPort: 8388,
		Cipher:     "aes-128-gcm",
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers)
	data, _ := json.Marshal(cfg)

	var parsed map[string]interface{}
	json.Unmarshal(data, &parsed)

	inbounds := parsed["inbounds"].([]interface{})
	ib := inbounds[0].(map[string]interface{})
	settings := ib["settings"].(map[string]interface{})

	if settings["method"] != "aes-128-gcm" {
		t.Errorf("expected method aes-128-gcm, got %v", settings["method"])
	}
	clients := settings["clients"].([]interface{})
	if len(clients) != len(testUsers) {
		t.Fatalf("expected %d clients, got %d", len(testUsers), len(clients))
	}
	c0 := clients[0].(map[string]interface{})
	if c0["method"] != "aes-128-gcm" {
		t.Errorf("expected per-user method aes-128-gcm, got %v", c0["method"])
	}
	if c0["password"] != testUsers[0].UUID {
		t.Errorf("expected password %s, got %v", testUsers[0].UUID, c0["password"])
	}
}

func TestBuildConfig_Shadowsocks_MultiUser(t *testing.T) {
	nc := panel.NodeConfig{
		Protocol:   "shadowsocks",
		ServerPort: 8388,
		Cipher:     "2022-blake3-aes-128-gcm",
		ServerKey:  "server-key",
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers)
	data, _ := json.Marshal(cfg)

	var parsed map[string]interface{}
	json.Unmarshal(data, &parsed)

	inbounds := parsed["inbounds"].([]interface{})
	ib := inbounds[0].(map[string]interface{})
	settings := ib["settings"].(map[string]interface{})

	if settings["password"] != "server-key" {
		t.Errorf("expected server key, got %v", settings["password"])
	}
	clients := settings["clients"].([]interface{})
	if len(clients) != 2 {
		t.Fatalf("expected 2 clients, got %d", len(clients))
	}
}

func TestBuildConfig_RealityServerPort(t *testing.T) {
	nc := panel.NodeConfig{
		Protocol:   "vless",
		ServerPort: 443,
		Network:    "tcp",
		TLS:        2,
		Flow:       "xtls-rprx-vision",
		TLSSettings: map[string]interface{}{
			"private_key": "test-pk",
			"short_id":    "abcd,1234",
			"server_name": "www.example.com",
			"server_port": "8443",
		},
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers)
	inbounds := cfg["inbounds"].([]M)
	ss := inbounds[0]["streamSettings"].(M)
	reality := ss["realitySettings"].(M)

	if reality["dest"] != "www.example.com:8443" {
		t.Fatalf("reality dest = %v, want www.example.com:8443", reality["dest"])
	}
	sids := reality["shortIds"].([]string)
	if len(sids) != 2 || sids[0] != "abcd" || sids[1] != "1234" {
		t.Fatalf("reality shortIds = %v, want [abcd 1234]", sids)
	}
	// Unsupported upstream sockopt.reusePort should not be injected.
	if sockopt, ok := ss["sockopt"].(M); ok {
		if _, exists := sockopt["reusePort"]; exists {
			t.Fatalf("unexpected unsupported sockopt.reusePort in streamSettings: %v", sockopt)
		}
	}
}

func TestBuildRouting_PanelRulePrefixesAndRawIPAndDNS(t *testing.T) {
	nc := panel.NodeConfig{
		Protocol:   "vless",
		ServerPort: 443,
		Routes: []panel.RouteRule{
			{
				ID:     1,
				Match:  []string{"regexp:.*\\.ads\\.com$", "full:exact.example.com", "1.2.3.4", "geoip:cn"},
				Action: "block",
			},
			{
				ID:     2,
				Match:  []string{"*.dns.example"},
				Action: "dns",
			},
		},
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers)
	routing := cfg["routing"].(M)
	rules := routing["rules"].([]M)

	// 1 domain block + 1 ip block + 1 dns rule = 3
	if len(rules) != 3 {
		t.Fatalf("expected 3 rules, got %d", len(rules))
	}
	domains := rules[0]["domain"].([]string)
	if domains[0] != "regexp:.*\\.ads\\.com$" || domains[1] != "full:exact.example.com" {
		t.Fatalf("expected prefixed xray domain matchers preserved, got %v", domains)
	}
	ips := rules[1]["ip"].([]string)
	if ips[0] != "1.2.3.4" || ips[1] != "geoip:cn" {
		t.Fatalf("expected raw IP and geoip in ip matcher, got %v", ips)
	}
	if rules[2]["outboundTag"] != "dns-out" {
		t.Fatalf("expected dns route outboundTag dns-out, got %v", rules[2]["outboundTag"])
	}

	// Verify dns-out outbound was auto-injected
	foundDNSOut := false
	for _, ob := range cfg["outbounds"].([]M) {
		if ob["tag"] == "dns-out" && ob["protocol"] == "dns" {
			foundDNSOut = true
		}
	}
	if !foundDNSOut {
		t.Fatal("expected dns-out outbound to be auto-added when dns route is present")
	}
}

func TestBuildConfig_FixedIPv4OnlyDNSAndFreedom(t *testing.T) {
	dir := t.TempDir()
	customPath := filepath.Join(dir, "custom.json")
	customJSON := `{
		"dns": {"servers": ["1.1.1.1"], "queryStrategy": "UseIP"},
		"outbounds": [
			{"protocol": "freedom", "tag": "extra-direct", "settings": {"domainStrategy": "UseIPv6"}, "streamSettings": {"sockopt": {"domainStrategy": "UseIPv6"}}},
			{"protocol": "freedom", "tag": "extra-direct-2", "settings": {"targetStrategy": "UseIPv6"}}
		]
	}`
	if err := os.WriteFile(customPath, []byte(customJSON), 0o644); err != nil {
		t.Fatalf("write custom config: %v", err)
	}

	kcfg := config.KernelConfig{
		Type:         "xray",
		LogLevel:     "warn",
		CustomConfig: customPath,
	}
	nc := panel.NodeConfig{
		Protocol:   "vless",
		ServerPort: 443,
		TLS:        2,
		TLSSettings: map[string]interface{}{
			"private_key": "test-pk",
			"server_name": "example.com",
		},
	}

	cfg := buildConfig(kcfg, testNodeSpec(&nc), testUsers)

	dnsCfg, ok := cfg["dns"].(M)
	if !ok {
		t.Fatalf("missing dns block in config")
	}
	if dnsCfg["queryStrategy"] != "UseIPv4" {
		t.Fatalf("dns.queryStrategy = %v, want UseIPv4", dnsCfg["queryStrategy"])
	}
	servers, ok := dnsCfg["servers"].([]string)
	if !ok || len(servers) != 2 ||
		servers[0] != "https+local://8.8.8.8/dns-query" ||
		servers[1] != "https+local://8.8.4.4/dns-query" {
		t.Fatalf("dns.servers = %v, want [https+local://8.8.8.8/dns-query https+local://8.8.4.4/dns-query]", dnsCfg["servers"])
	}
	hosts, ok := dnsCfg["hosts"].(M)
	if !ok {
		t.Fatalf("missing dns.hosts in config: %v", dnsCfg)
	}
	googleHosts, ok := hosts["dns.google"].([]string)
	if !ok || len(googleHosts) != 2 || googleHosts[0] != "8.8.8.8" || googleHosts[1] != "8.8.4.4" {
		t.Fatalf("dns.hosts[dns.google] = %v, want [8.8.8.8 8.8.4.4]", hosts["dns.google"])
	}

	outbounds := cfg["outbounds"].([]M)
	checkedFreedom := 0
	for _, ob := range outbounds {
		if ob["protocol"] == "freedom" {
			checkedFreedom++
			if settings, ok := ob["settings"].(M); ok && settings != nil {
				if _, deprecated := settings["domainStrategy"]; deprecated {
					t.Fatalf("freedom outbound %v should not keep deprecated settings.domainStrategy", ob["tag"])
				}
				if _, deprecated := settings["targetStrategy"]; deprecated {
					t.Fatalf("freedom outbound %v should not keep deprecated settings.targetStrategy", ob["tag"])
				}
			}
			ss, ok := ob["streamSettings"].(M)
			if !ok || ss == nil {
				t.Fatalf("freedom outbound %v missing streamSettings", ob["tag"])
			}
			sockopt, ok := ss["sockopt"].(M)
			if !ok || sockopt["domainStrategy"] != "ForceIPv4" {
				t.Fatalf("freedom outbound %v sockopt.domainStrategy = %v, want ForceIPv4", ob["tag"], sockopt)
			}
		}
	}
	if checkedFreedom < 3 {
		t.Fatalf("expected at least 3 freedom outbounds checked, got %d", checkedFreedom)
	}
}

func TestBuildConfig_Shadowsocks2022_CleanDefaultsAndConditionalSniffing(t *testing.T) {
	// Default (no routing rules, no proxy protocol): no sniffing, no empty/reusePort streamSettings.
	nc := panel.NodeConfig{
		Protocol:   "shadowsocks",
		ServerPort: 8388,
		Cipher:     "2022-blake3-aes-128-gcm",
		ServerKey:  base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")),
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers)
	ib := cfg["inbounds"].([]M)[0]

	if _, hasSniffing := ib["sniffing"]; hasSniffing {
		t.Fatalf("expected no sniffing when routing rules are empty, got %v", ib["sniffing"])
	}
	if _, hasSS := ib["streamSettings"]; hasSS {
		t.Fatalf("expected no streamSettings for plain shadowsocks without proxy_protocol, got %v", ib["streamSettings"])
	}

	// Verify upstream xray-core v26.11.9 parses the generated SS2022 + Freedom ForceIPv4 config cleanly.
	rawJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal ss2022 config: %v", err)
	}
	pbCfg, err := serial.LoadJSONConfig(bytes.NewReader(rawJSON))
	if err != nil {
		t.Fatalf("xray serial.LoadJSONConfig(ss2022) failed: %v", err)
	}
	var foundForceIPv4 bool
	for _, ob := range pbCfg.Outbound {
		if ob.Tag == "direct" && ob.SenderSettings != nil {
			inst, err := ob.SenderSettings.GetInstance()
			if err != nil {
				t.Fatalf("decode direct outbound sender settings: %v", err)
			}
			sc, ok := inst.(*proxyman.SenderConfig)
			if !ok {
				t.Fatalf("direct outbound sender settings type = %T, want *proxyman.SenderConfig", inst)
			}
			if sc.StreamSettings == nil || sc.StreamSettings.SocketSettings == nil ||
				sc.StreamSettings.SocketSettings.DomainStrategy != internet.DomainStrategy_FORCE_IP4 {
				t.Fatalf("direct sockopt DomainStrategy = %+v, want FORCE_IP4", sc.StreamSettings)
			}
			foundForceIPv4 = true
		}
	}
	if !foundForceIPv4 {
		t.Fatalf("direct freedom outbound not found in parsed xray config")
	}
	xrayInst, err := xrayCore.New(pbCfg)
	if err != nil {
		t.Fatalf("xrayCore.New(ss2022) failed: %v", err)
	}
	_ = xrayInst.Close()

	// With routing rules and proxy_protocol: sniffing enabled (routeOnly) and acceptProxyProtocol set.
	ncWithRules := nc
	ncWithRules.AcceptProxyProtocol = true
	ncWithRules.Routes = []panel.RouteRule{
		{ID: 1, Match: []string{"*.example.com"}, Action: "block"},
	}
	cfg2 := buildConfig(testKernelCfg, testNodeSpec(&ncWithRules), testUsers)
	ib2 := cfg2["inbounds"].([]M)[0]

	sniff, ok := ib2["sniffing"].(M)
	if !ok || sniff["enabled"] != true || sniff["routeOnly"] != true {
		t.Fatalf("expected routeOnly sniffing when routing rules exist, got %v", ib2["sniffing"])
	}
	ss2, ok := ib2["streamSettings"].(M)
	if !ok {
		t.Fatalf("expected streamSettings when proxy_protocol is enabled")
	}
	sockopt2, ok := ss2["sockopt"].(M)
	if !ok || sockopt2["acceptProxyProtocol"] != true {
		t.Fatalf("expected acceptProxyProtocol=true, got %v", ss2)
	}
	if _, hasReuse := sockopt2["reusePort"]; hasReuse {
		t.Fatalf("unexpected unsupported reusePort in sockopt: %v", sockopt2)
	}
}

func TestBuildConfig_RealityTransportEnforcement(t *testing.T) {
	validPK := base64.RawURLEncoding.EncodeToString(make([]byte, 32))

	for _, allowed := range []string{"", "tcp", "raw", "xhttp", "splithttp", "grpc"} {
		t.Run("allowed_"+allowed, func(t *testing.T) {
			nc := panel.NodeConfig{
				Protocol:   "vless",
				ServerPort: 443,
				Network:    allowed,
				TLS:        2,
				TLSSettings: map[string]interface{}{
					"private_key": validPK,
					"server_name": "www.example.com",
				},
			}
			cfg, err := buildConfigValidated(testKernelCfg, testNodeSpec(&nc), testUsers)
			if err != nil {
				t.Fatalf("expected transport %q to succeed, got error: %v", allowed, err)
			}
			rawJSON, err := json.Marshal(cfg)
			if err != nil {
				t.Fatalf("marshal config: %v", err)
			}
			if _, err := serial.LoadJSONConfig(bytes.NewReader(rawJSON)); err != nil {
				t.Fatalf("xray serial.LoadJSONConfig failed for transport %q: %v", allowed, err)
			}
		})
	}

	for _, rejected := range []string{"ws", "websocket", "httpupgrade", "kcp", "mkcp", "h2", "quic"} {
		t.Run("rejected_"+rejected, func(t *testing.T) {
			nc := panel.NodeConfig{
				Protocol:   "vless",
				ServerPort: 443,
				Network:    rejected,
				TLS:        2,
				TLSSettings: map[string]interface{}{
					"private_key": validPK,
					"server_name": "www.example.com",
				},
			}
			cfg, err := buildConfigValidated(testKernelCfg, testNodeSpec(&nc), testUsers)
			if err == nil {
				t.Fatalf("expected REALITY transport %q to fail buildConfigValidated", rejected)
			}
			if _, hasInbounds := cfg["inbounds"]; hasInbounds {
				t.Fatalf("expected no inbound for unsupported REALITY transport %q", rejected)
			}
		})
	}
}

func TestBuildConfig_RealityShortIDsAndDerivedServerNames(t *testing.T) {
	validPK := base64.RawURLEncoding.EncodeToString(make([]byte, 32))

	t.Run("empty PHP short_id array falls back to empty string and dest derives serverNames", func(t *testing.T) {
		nc := panel.NodeConfig{
			Protocol:   "vless",
			ServerPort: 443,
			Network:    "tcp",
			TLS:        2,
			TLSSettings: map[string]interface{}{
				"private_key": validPK,
				"short_id":    []interface{}{},
				"dest":        "www.microsoft.com:443",
			},
		}
		cfg, err := buildConfigValidated(testKernelCfg, testNodeSpec(&nc), testUsers)
		if err != nil {
			t.Fatalf("buildConfigValidated failed: %v", err)
		}
		reality := cfg["inbounds"].([]M)[0]["streamSettings"].(M)["realitySettings"].(M)
		sids := reality["shortIds"].([]string)
		if len(sids) != 1 || sids[0] != "" {
			t.Fatalf("shortIds = %#v, want [\"\"]", sids)
		}
		sns := reality["serverNames"].([]string)
		if len(sns) != 1 || sns[0] != "www.microsoft.com" {
			t.Fatalf("serverNames = %#v, want [www.microsoft.com]", sns)
		}
		if reality["dest"] != "www.microsoft.com:443" {
			t.Fatalf("dest = %v, want www.microsoft.com:443", reality["dest"])
		}
		rawJSON, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if _, err := serial.LoadJSONConfig(bytes.NewReader(rawJSON)); err != nil {
			t.Fatalf("xray serial.LoadJSONConfig failed: %v", err)
		}
	})

	t.Run("plural short_ids and bare target host", func(t *testing.T) {
		nc := panel.NodeConfig{
			Protocol:   "vless",
			ServerPort: 443,
			Network:    "tcp",
			TLS:        2,
			TLSSettings: map[string]interface{}{
				"private_key": validPK,
				"short_ids":   []string{"a1b2", ""},
				"target":      "www.apple.com",
				"server_port": "8443",
			},
		}
		cfg, err := buildConfigValidated(testKernelCfg, testNodeSpec(&nc), testUsers)
		if err != nil {
			t.Fatalf("buildConfigValidated failed: %v", err)
		}
		reality := cfg["inbounds"].([]M)[0]["streamSettings"].(M)["realitySettings"].(M)
		sids := reality["shortIds"].([]string)
		if len(sids) != 2 || sids[0] != "a1b2" || sids[1] != "" {
			t.Fatalf("shortIds = %#v, want [a1b2 \"\"]", sids)
		}
		sns := reality["serverNames"].([]string)
		if len(sns) != 1 || sns[0] != "www.apple.com" {
			t.Fatalf("serverNames = %#v, want [www.apple.com]", sns)
		}
		if reality["dest"] != "www.apple.com:8443" {
			t.Fatalf("dest = %v, want www.apple.com:8443", reality["dest"])
		}
		rawJSON, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if _, err := serial.LoadJSONConfig(bytes.NewReader(rawJSON)); err != nil {
			t.Fatalf("xray serial.LoadJSONConfig failed: %v", err)
		}
	})
}

func TestBuildConfig_ShadowsocksCipherNormalizationAndValidation(t *testing.T) {
	t.Run("uppercase SS2022 cipher normalized", func(t *testing.T) {
		nc := panel.NodeConfig{
			Protocol:   "shadowsocks",
			ServerPort: 8388,
			Cipher:     " 2022-BLAKE3-AES-128-GCM ",
			ServerKey:  base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")),
		}
		cfg, err := buildConfigValidated(testKernelCfg, testNodeSpec(&nc), testUsers)
		if err != nil {
			t.Fatalf("buildConfigValidated failed: %v", err)
		}
		settings := cfg["inbounds"].([]M)[0]["settings"].(M)
		if settings["method"] != "2022-blake3-aes-128-gcm" {
			t.Fatalf("method = %v, want 2022-blake3-aes-128-gcm", settings["method"])
		}
	})

	t.Run("uppercase traditional AEAD cipher normalized", func(t *testing.T) {
		nc := panel.NodeConfig{
			Protocol:   "shadowsocks",
			ServerPort: 8388,
			Cipher:     " AES-256-GCM ",
		}
		cfg, err := buildConfigValidated(testKernelCfg, testNodeSpec(&nc), testUsers)
		if err != nil {
			t.Fatalf("buildConfigValidated failed: %v", err)
		}
		settings := cfg["inbounds"].([]M)[0]["settings"].(M)
		if settings["method"] != "aes-256-gcm" {
			t.Fatalf("method = %v, want aes-256-gcm", settings["method"])
		}
	})

	t.Run("rejects 2022-blake3-chacha20-poly1305", func(t *testing.T) {
		nc := panel.NodeConfig{
			Protocol:   "shadowsocks",
			ServerPort: 8388,
			Cipher:     "2022-blake3-chacha20-poly1305",
			ServerKey:  base64.StdEncoding.EncodeToString(make([]byte, 32)),
		}
		if _, err := buildConfigValidated(testKernelCfg, testNodeSpec(&nc), testUsers); err == nil {
			t.Fatal("expected 2022-blake3-chacha20-poly1305 to be rejected")
		}
	})

	t.Run("rejects SS2022 without server_key", func(t *testing.T) {
		nc := panel.NodeConfig{
			Protocol:   "shadowsocks",
			ServerPort: 8388,
			Cipher:     "2022-blake3-aes-128-gcm",
		}
		if _, err := buildConfigValidated(testKernelCfg, testNodeSpec(&nc), testUsers); err == nil {
			t.Fatal("expected SS2022 without server_key to be rejected")
		}
	})

	t.Run("rejects unknown cipher", func(t *testing.T) {
		nc := panel.NodeConfig{
			Protocol:   "shadowsocks",
			ServerPort: 8388,
			Cipher:     "aes-128-cfb",
		}
		if _, err := buildConfigValidated(testKernelCfg, testNodeSpec(&nc), testUsers); err == nil {
			t.Fatal("expected unknown cipher aes-128-cfb to be rejected")
		}
	})
}

func TestBuildConfig_DirectAlwaysFirstAndAllDomainOutboundsForceIPv4(t *testing.T) {
	nc := panel.NodeConfig{
		Protocol:   "shadowsocks",
		ServerPort: 8388,
		Cipher:     "aes-128-gcm",
		CustomOutbounds: []panel.OutboundConfig{
			{
				Tag:      "warp",
				Protocol: "socks",
				Settings: map[string]any{"servers": []any{map[string]any{"address": "warp.example.com", "port": 1080}}},
			},
			{
				Tag:      "direct",
				Protocol: "freedom",
				Settings: map[string]any{"domainStrategy": "UseIPv6"},
			},
		},
	}

	cfg, err := buildConfigValidated(testKernelCfg, testNodeSpec(&nc), testUsers)
	if err != nil {
		t.Fatalf("buildConfigValidated: %v", err)
	}
	outbounds := cfg["outbounds"].([]M)
	if len(outbounds) < 3 {
		t.Fatalf("expected at least 3 outbounds, got %d", len(outbounds))
	}
	if outbounds[0]["tag"] != "direct" {
		t.Fatalf("outbounds[0].tag = %v, want direct (must always be first)", outbounds[0]["tag"])
	}

	for _, ob := range outbounds {
		proto, _ := ob["protocol"].(string)
		switch proto {
		case "blackhole", "dns", "loopback":
			if ss, ok := ob["streamSettings"].(M); ok && ss != nil {
				t.Fatalf("non-resolving outbound %v (%s) should not get streamSettings: %v", ob["tag"], proto, ss)
			}
		default:
			ss, ok := ob["streamSettings"].(M)
			if !ok || ss == nil {
				t.Fatalf("outbound %v (%s) missing streamSettings", ob["tag"], proto)
			}
			sockopt, ok := ss["sockopt"].(M)
			if !ok || sockopt["domainStrategy"] != "ForceIPv4" {
				t.Fatalf("outbound %v (%s) sockopt.domainStrategy = %v, want ForceIPv4", ob["tag"], proto, sockopt)
			}
		}
	}

	// Ensure Xray-core v26.11.9 parses the resulting config cleanly.
	rawJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := serial.LoadJSONConfig(bytes.NewReader(rawJSON)); err != nil {
		t.Fatalf("serial.LoadJSONConfig failed: %v", err)
	}
}

func TestBuildConfig_VLESSFlowFilteredByTransport(t *testing.T) {
	validPK := base64.RawURLEncoding.EncodeToString(make([]byte, 32))

	for _, tc := range []struct {
		network  string
		wantFlow string
	}{
		{network: "", wantFlow: "xtls-rprx-vision"},
		{network: "tcp", wantFlow: "xtls-rprx-vision"},
		{network: "raw", wantFlow: "xtls-rprx-vision"},
		{network: "xhttp", wantFlow: ""},
		{network: "splithttp", wantFlow: ""},
		{network: "grpc", wantFlow: ""},
	} {
		t.Run("network_"+tc.network, func(t *testing.T) {
			nc := panel.NodeConfig{
				Protocol:   "vless",
				ServerPort: 443,
				Network:    tc.network,
				TLS:        2,
				Flow:       "xtls-rprx-vision",
				TLSSettings: map[string]interface{}{
					"private_key": validPK,
					"server_name": "www.example.com",
				},
			}
			cfg, err := buildConfigValidated(testKernelCfg, testNodeSpec(&nc), testUsers)
			if err != nil {
				t.Fatalf("buildConfigValidated(%s): %v", tc.network, err)
			}
			ib := cfg["inbounds"].([]M)[0]
			clients := ib["settings"].(M)["clients"].([]M)
			gotFlow, _ := clients[0]["flow"].(string)
			if gotFlow != tc.wantFlow {
				t.Fatalf("network=%q client flow = %q, want %q", tc.network, gotFlow, tc.wantFlow)
			}
		})
	}
}

func TestBuildConfig_DoesNotMutateSharedCustomOutboundMaps(t *testing.T) {
	sharedOutbound := map[string]any{
		"tag":      "extra-direct",
		"protocol": "freedom",
		"settings": map[string]any{
			"domainStrategy": "UseIPv6",
		},
	}
	kcfg := config.KernelConfig{
		Type:           "xray",
		LogLevel:       "info",
		CustomOutbound: []map[string]any{sharedOutbound},
	}
	panelOutboundSettings := map[string]any{
		"domainStrategy": "UseIPv6",
	}
	nc := testNodeSpec(&panel.NodeConfig{
		Protocol:   "shadowsocks",
		ServerPort: 8388,
		Cipher:     "aes-128-gcm",
		CustomOutbounds: []panel.OutboundConfig{
			{Tag: "panel-direct", Protocol: "freedom", Settings: panelOutboundSettings},
		},
	})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := buildConfigValidated(kcfg, nc, testUsers); err != nil {
					t.Errorf("buildConfigValidated error: %v", err)
				}
			}
		}()
	}
	wg.Wait()

	if _, hasSS := sharedOutbound["streamSettings"]; hasSS {
		t.Fatalf("shared CustomOutbound map was mutated in-place: %+v", sharedOutbound)
	}
	if sharedOutbound["settings"].(map[string]any)["domainStrategy"] != "UseIPv6" {
		t.Fatalf("shared CustomOutbound.settings was mutated in-place: %+v", sharedOutbound["settings"])
	}
	if panelOutboundSettings["domainStrategy"] != "UseIPv6" {
		t.Fatalf("panel CustomOutbounds.Settings was mutated in-place: %+v", panelOutboundSettings)
	}
}

func TestBuildConfig_GoogleDoHAndDefaultRoutingBuiltByXrayCore(t *testing.T) {
	validPK := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	nc := panel.NodeConfig{
		Protocol:       "vless",
		ServerPort:     14460,
		Network:        "tcp",
		TLS:            2,
		Flow:           "xtls-rprx-vision",
		KernelLogLevel: "debug", // must be ignored; xray loglevel stays warning
		TLSSettings: map[string]interface{}{
			"private_key": validPK,
			"server_name": "www.example.com",
		},
	}

	cfg, err := buildConfigValidated(config.KernelConfig{Type: "xray", LogLevel: "info"}, testNodeSpec(&nc), testUsers)
	if err != nil {
		t.Fatalf("buildConfigValidated: %v", err)
	}

	rawJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	jsonCfg, err := serial.DecodeJSONConfig(bytes.NewReader(rawJSON))
	if err != nil {
		t.Fatalf("serial.DecodeJSONConfig failed: %v", err)
	}
	pbCfg, err := jsonCfg.Build()
	if err != nil {
		t.Fatalf("conf.Config.Build() failed for Google DoH + UseIPv4 config: %v", err)
	}

	var (
		checkedDNS    bool
		checkedRouter bool
		checkedLog    bool
	)
	for _, app := range pbCfg.App {
		inst, err := app.GetInstance()
		if err != nil {
			t.Fatalf("app.GetInstance(): %v", err)
		}
		switch c := inst.(type) {
		case *appDns.Config:
			checkedDNS = true
			if c.QueryStrategy != appDns.QueryStrategy_USE_IP4 {
				t.Fatalf("dns.QueryStrategy = %v, want USE_IP4", c.QueryStrategy)
			}
			if len(c.NameServer) != 2 ||
				c.NameServer[0].Address.Address.GetDomain() != "https+local://8.8.8.8/dns-query" ||
				c.NameServer[1].Address.Address.GetDomain() != "https+local://8.8.4.4/dns-query" {
				t.Fatalf("unexpected built DNS nameservers: %+v", c.NameServer)
			}
			if len(c.StaticHosts) != 1 || len(c.StaticHosts[0].Ip) != 2 ||
				stdnet.IP(c.StaticHosts[0].Ip[0]).String() != "8.8.8.8" ||
				stdnet.IP(c.StaticHosts[0].Ip[1]).String() != "8.8.4.4" {
				t.Fatalf("unexpected built DNS static hosts: %+v", c.StaticHosts)
			}
		case *appRouter.Config:
			checkedRouter = true
			if c.DomainStrategy != appRouter.Config_AsIs {
				t.Fatalf("router.DomainStrategy = %v, want AsIs", c.DomainStrategy)
			}
			if len(c.Rule) != 0 {
				t.Fatalf("router.Rule len = %d, want 0 (xray official default)", len(c.Rule))
			}
		case *appLog.Config:
			checkedLog = true
			if c.ErrorLogLevel != xrayLog.Severity_Warning {
				t.Fatalf("log.ErrorLogLevel = %v, want Severity_Warning", c.ErrorLogLevel)
			}
			if c.ErrorLogType != appLog.LogType_Console || c.AccessLogType != appLog.LogType_Console {
				t.Fatalf("log types = (err=%v, acc=%v), want Console", c.ErrorLogType, c.AccessLogType)
			}
		}
	}
	if !checkedDNS || !checkedRouter || !checkedLog {
		t.Fatalf("missing built xray apps: dns=%v router=%v log=%v", checkedDNS, checkedRouter, checkedLog)
	}

	xrayInst, err := xrayCore.New(pbCfg)
	if err != nil {
		t.Fatalf("xrayCore.New(Google DoH + UseIPv4) failed: %v", err)
	}
	_ = xrayInst.Close()
}
