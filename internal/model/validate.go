package model

import (
	"fmt"
	"net"
	"strings"

	"github.com/cedar2025/xboard-node/internal/config"
)

func ValidateNodeSpec(n *NodeSpec, kcfg config.KernelConfig) error {
	if n == nil {
		return nil
	}

	effectiveKernelType := strings.TrimSpace(kcfg.Type)
	if effectiveKernelType == "" {
		effectiveKernelType = strings.TrimSpace(n.KernelType)
	}
	kernelType, err := normalizeKernelType(effectiveKernelType)
	if err != nil {
		return fmt.Errorf("normalize kernel type: %w", err)
	}

	additionalOutboundSources, err := collectAdditionalOutboundTagSources(kcfg.CustomConfig, kcfg.CustomOutbound)
	if err != nil {
		return fmt.Errorf("collect additional outbound tags: %w", err)
	}
	if err := validateOutboundTagCollisions(n.CustomOutbounds, additionalOutboundSources); err != nil {
		return fmt.Errorf("validate outbound tags: %w", err)
	}
	additionalTags := additionalTagNames(additionalOutboundSources)
	availableTags := buildAvailableOutboundTags(n.CustomOutbounds, additionalTags)
	if err := ValidateCustomOutboundsForKernel(n.CustomOutbounds, kernelType, additionalTags); err != nil {
		return fmt.Errorf("validate custom outbounds: %w", err)
	}
	if err := ValidateCustomRouteRules(n.CustomRouteRules, kernelType, availableTags); err != nil {
		return fmt.Errorf("validate custom route rules: %w", err)
	}
	if err := validateProtocolSpec(n, kernelType); err != nil {
		return err
	}
	if err := validateTransportKernel(n, kernelType); err != nil {
		return err
	}
	if err := validateShadowsocksSpec(n, kernelType); err != nil {
		return err
	}
	return nil
}

// xrayRealitySupportedTransports lists transport types supported by upstream
// xray-core v26.11+ with REALITY security (RAW/TCP, XHTTP, and gRPC).
var xrayRealitySupportedTransports = map[string]bool{
	"":          true,
	"tcp":       true,
	"raw":       true,
	"xhttp":     true,
	"splithttp": true,
	"grpc":      true,
}

// xrayShadowsocksAEADCiphers lists legacy Shadowsocks AEAD ciphers accepted by
// upstream xray-core.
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

func validateProtocolSpec(n *NodeSpec, kernelType string) error {
	if n == nil || kernelType != "xray" {
		return nil
	}
	proto := strings.ToLower(strings.TrimSpace(n.Protocol))
	switch proto {
	case "vless":
		if n.TLS != 2 {
			return fmt.Errorf("protocol %q only supports REALITY (tls=2)", n.Protocol)
		}
		return validateRealitySettingsSpec(n)
	case "shadowsocks":
		return nil
	default:
		return fmt.Errorf("protocol %q is not supported (only vless REALITY and shadowsocks)", n.Protocol)
	}
}

func validateRealitySettingsSpec(n *NodeSpec) error {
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
	allDigits := true
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return ""
	}
	return s
}

func validateTransportKernel(n *NodeSpec, kernelType string) error {
	if n == nil || kernelType != "xray" {
		return nil
	}
	proto := strings.ToLower(strings.TrimSpace(n.Protocol))
	if proto != "vless" {
		return nil
	}
	network := strings.ToLower(strings.TrimSpace(n.Network))
	if !xrayRealitySupportedTransports[network] {
		return fmt.Errorf("transport %q is not supported by xray-core REALITY; use tcp/raw, xhttp, or grpc", network)
	}
	return nil
}

func validateShadowsocksSpec(n *NodeSpec, kernelType string) error {
	if n == nil || kernelType != "xray" {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(n.Protocol), "shadowsocks") {
		return nil
	}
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

func normalizeKernelType(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "xray", "xray-core":
		return "xray", nil
	default:
		return "", fmt.Errorf("unsupported kernel type %q (only xray is supported)", value)
	}
}

func buildAvailableOutboundTags(structured []OutboundConfig, rawTags []string) map[string]struct{} {
	available := map[string]struct{}{
		"direct": {},
		"block":  {},
	}
	for _, outbound := range structured {
		tag := strings.ToLower(strings.TrimSpace(outbound.Tag))
		if tag != "" {
			available[tag] = struct{}{}
		}
	}
	for _, tag := range rawTags {
		tag = strings.ToLower(strings.TrimSpace(tag))
		if tag != "" {
			available[tag] = struct{}{}
		}
	}
	return available
}
