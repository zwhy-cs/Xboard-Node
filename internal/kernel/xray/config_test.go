package xray

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/panel"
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

	cfg := buildConfig(kcfg, testNodeSpec(nc), testUsers, kernel.TLSCert{})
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

func TestBuildConfig_AllProtocols_ValidJSON(t *testing.T) {
	protocols := []struct {
		name string
		nc   panel.NodeConfig
	}{
		{
			name: "vmess",
			nc: panel.NodeConfig{
				Protocol:   "vmess",
				ServerPort: 10086,
				Network:    "ws",
				TLS:        1,
				NetworkSettings: map[string]interface{}{
					"path": "/vmess",
					"host": "example.com",
				},
			},
		},
		{
			name: "vless",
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
			name: "trojan",
			nc: panel.NodeConfig{
				Protocol:   "trojan",
				ServerPort: 443,
				Network:    "grpc",
				TLS:        1,
				ServerName: "example.com",
				NetworkSettings: map[string]interface{}{
					"service_name": "trojan-grpc",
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
		{
			name: "socks",
			nc: panel.NodeConfig{
				Protocol:   "socks",
				ServerPort: 1080,
			},
		},
		{
			name: "http",
			nc: panel.NodeConfig{
				Protocol:   "http",
				ServerPort: 8080,
			},
		},
	}

	for _, tc := range protocols {
		t.Run(tc.name, func(t *testing.T) {
			cfg := buildConfig(testKernelCfg, testNodeSpec(&tc.nc), testUsers, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})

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

func TestBuildConfig_VMess_Users(t *testing.T) {
	nc := panel.NodeConfig{
		Protocol:   "vmess",
		ServerPort: 10086,
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers, kernel.TLSCert{})
	data, _ := json.Marshal(cfg)

	var parsed map[string]interface{}
	json.Unmarshal(data, &parsed)

	inbounds := parsed["inbounds"].([]interface{})
	ib := inbounds[0].(map[string]interface{})

	if ib["protocol"] != "vmess" {
		t.Errorf("expected protocol vmess, got %v", ib["protocol"])
	}

	settings := ib["settings"].(map[string]interface{})
	clients := settings["clients"].([]interface{})

	if len(clients) != 2 {
		t.Fatalf("expected 2 clients, got %d", len(clients))
	}

	c1 := clients[0].(map[string]interface{})
	if c1["email"] != "user@1" {
		t.Errorf("expected email user@1, got %v", c1["email"])
	}
	if c1["id"] != "279d4f89-3a2c-488d-a67c-2d39a72acdde" {
		t.Errorf("unexpected UUID: %v", c1["id"])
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
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers, kernel.TLSCert{})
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
	tests := []struct {
		input    string
		expected string
	}{
		{"debug", "debug"},
		{"info", "info"},
		{"warn", "warning"},
		{"error", "error"},
		{"", "warning"},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			result := xrayLogLevel(tc.input)
			if result != tc.expected {
				t.Errorf("xrayLogLevel(%q) = %q, want %q", tc.input, result, tc.expected)
			}
		})
	}
}

func TestBuildConfig_StatsEnabled(t *testing.T) {
	nc := panel.NodeConfig{
		Protocol:   "vmess",
		ServerPort: 10086,
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers, kernel.TLSCert{})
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
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers, kernel.TLSCert{})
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
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers, kernel.TLSCert{})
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

func TestBuildConfig_SocksAccountsAndTLS(t *testing.T) {
	nc := panel.NodeConfig{
		Protocol:   "socks",
		ServerPort: 1080,
		TLS:        1,
		ServerName: "socks.example.com",
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
	data, _ := json.Marshal(cfg)

	var parsed map[string]interface{}
	json.Unmarshal(data, &parsed)

	inbounds := parsed["inbounds"].([]interface{})
	ib := inbounds[0].(map[string]interface{})
	settings := ib["settings"].(map[string]interface{})
	accounts := settings["accounts"].([]interface{})

	if len(accounts) == 0 {
		t.Fatal("no accounts in socks config")
	}

	a1 := accounts[0].(map[string]interface{})
	if a1["user"] != testUsers[0].UUID || a1["pass"] != testUsers[0].UUID {
		t.Errorf("expected user/pass %s for socks account, got %v", testUsers[0].UUID, a1)
	}
	ss := ib["streamSettings"].(map[string]interface{})
	if ss["security"] != "tls" {
		t.Errorf("expected tls security for socks when TLS=1, got %v", ss["security"])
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
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers, kernel.TLSCert{})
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
	// Verify sockopt.reusePort was preserved
	sockopt := ss["sockopt"].(M)
	if sockopt["reusePort"] != true {
		t.Fatalf("expected sockopt.reusePort=true to be preserved, got %v", sockopt)
	}
}

func TestBuildConfig_Hysteria2SalamanderAndECH(t *testing.T) {
	rawECH := []byte{0x01, 0x02, 0x03, 0x04}
	echPEM := string(pem.EncodeToMemory(&pem.Block{Type: "ECH KEYS", Bytes: rawECH}))

	nc := panel.NodeConfig{
		Protocol:     "hysteria",
		Version:      2,
		ServerPort:   8443,
		UpMbps:       100,
		DownMbps:     200,
		Obfs:         "salamander",
		ObfsPassword: "secret-obfs-password",
		ServerName:   "hy2.example.com",
		TLSSettings: map[string]interface{}{
			"server_name": "hy2.example.com",
			"ech": map[string]interface{}{
				"enabled": true,
				"key":     echPEM,
			},
		},
	}
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
	inbounds := cfg["inbounds"].([]M)
	ib := inbounds[0]
	settings := ib["settings"].(M)
	if settings["version"] != 2 {
		t.Fatalf("hysteria settings.version = %v, want 2", settings["version"])
	}
	ss := ib["streamSettings"].(M)
	fm, ok := ss["finalmask"].(M)
	if !ok {
		t.Fatalf("expected lowercase finalmask key in streamSettings, got keys: %v", ss)
	}
	udpMasks := fm["udp"].([]M)
	if len(udpMasks) != 1 || udpMasks[0]["type"] != "salamander" {
		t.Fatalf("unexpected finalmask.udp: %v", udpMasks)
	}
	maskSettings := udpMasks[0]["settings"].(M)
	if maskSettings["password"] != "secret-obfs-password" {
		t.Fatalf("unexpected salamander password: %v", maskSettings["password"])
	}
	qp := fm["quicParams"].(M)
	if qp["brutalUp"] != "100 mbps" || qp["brutalDown"] != "200 mbps" {
		t.Fatalf("unexpected quicParams: %v", qp)
	}
	tlsSettings := ss["tlsSettings"].(M)
	if tlsSettings["serverName"] != "hy2.example.com" {
		t.Fatalf("hysteria tls serverName = %v, want hy2.example.com", tlsSettings["serverName"])
	}
	if tlsSettings["echServerKeys"] != base64.StdEncoding.EncodeToString(rawECH) {
		t.Fatalf("hysteria tls echServerKeys = %v", tlsSettings["echServerKeys"])
	}
	sockopt := ss["sockopt"].(M)
	if sockopt["reusePort"] != true {
		t.Fatalf("expected hysteria sockopt.reusePort=true, got %v", sockopt)
	}
}

func TestBuildConfig_TrojanDoesNotMutateNodeSpec(t *testing.T) {
	spec := testNodeSpec(&panel.NodeConfig{
		Protocol:   "trojan",
		ServerPort: 443,
		TLS:        0,
	})
	_ = buildConfig(testKernelCfg, spec, testUsers, kernel.TLSCert{CertPEM: []byte("CERT"), KeyPEM: []byte("KEY")})
	if spec.TLS != 0 {
		t.Fatalf("buildTrojan mutated input NodeSpec.TLS from 0 to %d", spec.TLS)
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
	cfg := buildConfig(testKernelCfg, testNodeSpec(&nc), testUsers, kernel.TLSCert{})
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

func TestEchPEMToBase64(t *testing.T) {
	// Valid ECH KEYS PEM
	rawBytes := []byte{0x00, 0x04, 0xDE, 0xAD, 0xBE, 0xEF, 0x00, 0x03, 0xCA, 0xFE, 0x00}
	pemBlock := &pem.Block{Type: "ECH KEYS", Bytes: rawBytes}
	pemStr := string(pem.EncodeToMemory(pemBlock))

	result := echPEMToBase64([]byte(pemStr))
	expected := base64.StdEncoding.EncodeToString(rawBytes)
	if result != expected {
		t.Errorf("echPEMToBase64 got %q, want %q", result, expected)
	}

	// Wrong PEM type should return empty
	wrongBlock := &pem.Block{Type: "ECH CONFIGS", Bytes: rawBytes}
	wrongPEM := string(pem.EncodeToMemory(wrongBlock))
	if got := echPEMToBase64([]byte(wrongPEM)); got != "" {
		t.Errorf("echPEMToBase64 should reject ECH CONFIGS, got %q", got)
	}

	// Invalid PEM should return empty
	if got := echPEMToBase64([]byte("-----BEGIN GARBAGE-----\nwhat\n-----END GARBAGE-----")); got != "" {
		t.Errorf("echPEMToBase64 should reject invalid PEM, got %q", got)
	}

	// Raw base64 passthrough
	raw := "AAQDQKDIAAMD"
	if got := echPEMToBase64([]byte(raw)); got != raw {
		t.Errorf("echPEMToBase64 raw passthrough: got %q, want %q", got, raw)
	}
}

func TestExtractECHServerKeys(t *testing.T) {
	rawBytes := []byte{0x00, 0x04, 0xDE, 0xAD, 0xBE, 0xEF, 0x00, 0x03, 0xCA, 0xFE, 0x00}
	pemBlock := &pem.Block{Type: "ECH KEYS", Bytes: rawBytes}
	pemStr := string(pem.EncodeToMemory(pemBlock))

	tests := []struct {
		name   string
		tls    map[string]interface{}
		expect string
	}{
		{"no ech", map[string]interface{}{}, ""},
		{"disabled", map[string]interface{}{"ech": map[string]interface{}{"enabled": false, "key": pemStr}}, ""},
		{"enabled with key", map[string]interface{}{"ech": map[string]interface{}{"enabled": true, "key": pemStr}}, base64.StdEncoding.EncodeToString(rawBytes)},
		{"enabled no key", map[string]interface{}{"ech": map[string]interface{}{"enabled": true}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractECHServerKeys(tt.tls)
			if got != tt.expect {
				t.Errorf("got %q, want %q", got, tt.expect)
			}
		})
	}
}

func TestBuildConfig_FixedIPv4OnlyDNSAndFreedom(t *testing.T) {
	dir := t.TempDir()
	customPath := filepath.Join(dir, "custom.json")
	customJSON := `{
		"dns": {"servers": ["1.1.1.1"], "queryStrategy": "UseIP"},
		"outbounds": [{"protocol": "freedom", "tag": "extra-direct", "settings": {"domainStrategy": "UseIPv6"}}]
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
	}

	cfg := buildConfig(kcfg, testNodeSpec(&nc), testUsers, kernel.TLSCert{})

	dnsCfg, ok := cfg["dns"].(M)
	if !ok {
		t.Fatalf("missing dns block in config")
	}
	if dnsCfg["queryStrategy"] != "UseIPv4" {
		t.Fatalf("dns.queryStrategy = %v, want UseIPv4", dnsCfg["queryStrategy"])
	}
	servers, ok := dnsCfg["servers"].([]string)
	if !ok || len(servers) != 2 || servers[0] != "8.8.8.8" || servers[1] != "8.8.4.4" {
		t.Fatalf("dns.servers = %v, want [8.8.8.8 8.8.4.4]", dnsCfg["servers"])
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
			}
			ss, ok := ob["streamSettings"].(M)
			if !ok {
				t.Fatalf("freedom outbound %v missing streamSettings", ob["tag"])
			}
			sockopt, ok := ss["sockopt"].(M)
			if !ok || sockopt["domainStrategy"] != "ForceIPv4" {
				t.Fatalf("freedom outbound %v sockopt.domainStrategy = %v, want ForceIPv4", ob["tag"], sockopt)
			}
		}
	}
	if checkedFreedom < 2 {
		t.Fatalf("expected at least 2 freedom outbounds checked, got %d", checkedFreedom)
	}
}
