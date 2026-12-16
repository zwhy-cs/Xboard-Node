package model

import (
	"fmt"
	"net"
	"strings"
)

// ValidateNodeSpec validates that a panel NodeSpec matches the supported
// xray-core protocols (VLESS REALITY and Shadowsocks) and valid custom outbounds.
func ValidateNodeSpec(n *NodeSpec) error {
	if n == nil {
		return nil
	}
	if err := validateCustomOutbounds(n.CustomOutbounds); err != nil {
		return err
	}
	proto := strings.ToLower(strings.TrimSpace(n.Protocol))
	switch proto {
	case "vless":
		if n.TLS != 2 {
			return fmt.Errorf("protocol %q only supports REALITY (tls=2)", n.Protocol)
		}
		if err := validateRealityTransport(n.Network); err != nil {
			return err
		}
		return validateRealitySettings(n)
	case "shadowsocks":
		return validateShadowsocksSpec(n)
	default:
		return fmt.Errorf("protocol %q is not supported (only vless REALITY and shadowsocks)", n.Protocol)
	}
}

var xrayRealitySupportedTransports = map[string]bool{
	"":          true,
	"tcp":       true,
	"raw":       true,
	"xhttp":     true,
	"splithttp": true,
	"grpc":      true,
}

var xrayShadowsocksAEADCiphers = map[string]bool{
	"aes-128-gcm":             true,
	"aead_aes_128_gcm":        true,
	"aes-256-gcm":             true,
	"aead_aes_256_gcm":        true,
	"chacha20-ietf-poly1305":  true,
	"chacha20-poly1305":       true,
	"aead_chacha20_poly1305":  true,
	"xchacha20-ietf-poly1305": true,
	"xchacha20-poly1305":      true,
	"aead_xchacha20_poly1305": true,
}

func validateRealityTransport(network string) error {
	netType := strings.ToLower(strings.TrimSpace(network))
	if !xrayRealitySupportedTransports[netType] {
		return fmt.Errorf("transport %q is not supported by xray-core REALITY; use tcp/raw, xhttp, or grpc", network)
	}
	return nil
}

func validateRealitySettings(n *NodeSpec) error {
	if n.TLSSettings == nil {
		return fmt.Errorf("reality tls requires tls_settings")
	}
	privateKey := strings.TrimSpace(stringField(n.TLSSettings["private_key"]))
	if privateKey == "" {
		return fmt.Errorf("reality tls requires tls_settings.private_key")
	}
	serverName := strings.TrimSpace(stringField(n.TLSSettings["server_name"]))
	dest := strings.TrimSpace(stringField(n.TLSSettings["dest"]))
	target := strings.TrimSpace(stringField(n.TLSSettings["target"]))
	hasServerNames := hasNonEmptyStringValues(n.TLSSettings["server_names"])
	if serverName == "" && !hasServerNames {
		if dest == "" && target == "" {
			return fmt.Errorf("reality tls requires tls_settings.server_name or tls_settings.dest")
		}
		if extractRealityHostName(target) == "" && extractRealityHostName(dest) == "" {
			return fmt.Errorf("reality tls requires tls_settings.server_name or a hostname in tls_settings.dest")
		}
	}
	return nil
}

func validateShadowsocksSpec(n *NodeSpec) error {
	cipher := strings.ToLower(strings.TrimSpace(n.Cipher))
	if cipher == "" {
		return fmt.Errorf("shadowsocks requires cipher")
	}
	switch cipher {
	case "2022-blake3-chacha20-poly1305":
		return fmt.Errorf("shadowsocks cipher %q does not support multi-user mode in xray-core; use 2022-blake3-aes-128-gcm or 2022-blake3-aes-256-gcm", n.Cipher)
	case "2022-blake3-aes-128-gcm", "2022-blake3-aes-256-gcm":
		if strings.TrimSpace(n.ServerKey) == "" {
			return fmt.Errorf("shadowsocks 2022 cipher %q requires non-empty server_key", cipher)
		}
		return nil
	default:
		if !xrayShadowsocksAEADCiphers[cipher] {
			return fmt.Errorf("unsupported shadowsocks cipher %q", n.Cipher)
		}
		return nil
	}
}

func validateCustomOutbounds(outbounds []OutboundConfig) error {
	if len(outbounds) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(outbounds))
	available := map[string]struct{}{"direct": {}, "block": {}}
	for i, ob := range outbounds {
		tag := strings.TrimSpace(ob.Tag)
		proto := strings.TrimSpace(ob.Protocol)
		if tag == "" {
			return fmt.Errorf("custom_outbounds[%d].tag is required", i)
		}
		if proto == "" {
			return fmt.Errorf("custom_outbounds[%d].protocol is required", i)
		}
		key := strings.ToLower(tag)
		if _, dup := seen[key]; dup {
			return fmt.Errorf("custom_outbounds[%d].tag duplicates %q", i, tag)
		}
		seen[key] = struct{}{}
		available[key] = struct{}{}
	}
	for i, ob := range outbounds {
		if ob.ProxyTag == "" {
			continue
		}
		pt := strings.ToLower(strings.TrimSpace(ob.ProxyTag))
		if pt == "" {
			return fmt.Errorf("custom_outbounds[%d].proxy_tag must not be blank", i)
		}
		if pt == strings.ToLower(strings.TrimSpace(ob.Tag)) {
			return fmt.Errorf("custom_outbounds[%d].proxy_tag must not reference itself", i)
		}
		if _, ok := available[pt]; !ok {
			return fmt.Errorf("custom_outbounds[%d].proxy_tag references unknown outbound %q", i, ob.ProxyTag)
		}
	}
	return nil
}

func stringField(v any) string {
	s, _ := v.(string)
	return s
}

func hasNonEmptyStringValues(v any) bool {
	switch items := v.(type) {
	case string:
		return strings.TrimSpace(items) != ""
	case []string:
		for _, item := range items {
			if strings.TrimSpace(item) != "" {
				return true
			}
		}
	case []any:
		for _, item := range items {
			if item != nil && strings.TrimSpace(fmt.Sprintf("%v", item)) != "" {
				return true
			}
		}
	}
	return false
}

func extractRealityHostName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "@") {
		return ""
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = strings.TrimSpace(host)
	}
	s = strings.Trim(s, "[]")
	if s == "" {
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return s
		}
	}
	return ""
}
