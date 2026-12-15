package model

import (
	"fmt"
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
	if err := validateTransportKernel(n, kernelType); err != nil {
		return err
	}
	if err := validateShadowsocksSpec(n, kernelType); err != nil {
		return err
	}
	return nil
}

// xrayUnsupportedTransports lists transport types removed or unsupported by xray-core.
var xrayUnsupportedTransports = map[string]bool{
	"h2":   true,
	"h3":   true,
	"http": true,
	"quic": true,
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

func validateTransportKernel(n *NodeSpec, kernelType string) error {
	if n == nil || kernelType != "xray" {
		return nil
	}
	net := strings.ToLower(strings.TrimSpace(n.Network))
	proto := strings.ToLower(strings.TrimSpace(n.Protocol))
	if proto == "vless" || n.TLS == 2 {
		if !xrayRealitySupportedTransports[net] {
			return fmt.Errorf("transport %q is not supported by xray-core REALITY; use tcp/raw, xhttp, or grpc", net)
		}
		return nil
	}
	if xrayUnsupportedTransports[net] {
		return fmt.Errorf("transport %q is not supported by xray-core; use xhttp, grpc, or tcp instead", net)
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
		return nil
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
