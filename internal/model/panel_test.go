package model

import (
	"strings"
	"testing"

	"github.com/cedar2025/xboard-node/internal/panel"
)

func TestNodeSpecFromPanelValidated(t *testing.T) {
	t.Run("valid custom outbounds", func(t *testing.T) {
		node, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
			Protocol:   "shadowsocks",
			ServerPort: 8388,
			Cipher:     "aes-128-gcm",
			CustomOutbounds: []panel.OutboundConfig{
				{Tag: "warp", Protocol: "wireguard", Settings: map[string]any{"server": "1.1.1.1"}},
				{Tag: "proxy", Protocol: "socks", ProxyTag: "warp", Settings: map[string]any{"server": "2.2.2.2"}},
			},
		})
		if err != nil {
			t.Fatalf("NodeSpecFromPanelValidated: %v", err)
		}
		if node == nil || len(node.CustomOutbounds) != 2 {
			t.Fatalf("unexpected node spec: %#v", node)
		}
	})

	t.Run("invalid custom outbounds proxy_tag", func(t *testing.T) {
		_, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
			Protocol:   "shadowsocks",
			ServerPort: 8388,
			Cipher:     "aes-128-gcm",
			CustomOutbounds: []panel.OutboundConfig{{
				Tag: "proxy", Protocol: "socks", ProxyTag: "missing",
			}},
		})
		if err == nil || !strings.Contains(err.Error(), `custom_outbounds[0].proxy_tag references unknown outbound "missing"`) {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("reality transport enforcement", func(t *testing.T) {
		validReality := map[string]any{
			"private_key": "pk",
			"server_name": "www.example.com",
		}
		for _, allowed := range []string{"", "tcp", "raw", "xhttp", "splithttp", "grpc"} {
			if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
				Protocol: "vless", ServerPort: 443, TLS: 2, Network: allowed, TLSSettings: validReality,
			}); err != nil {
				t.Fatalf("expected REALITY transport %q to be allowed, got: %v", allowed, err)
			}
		}
		for _, rejected := range []string{"ws", "websocket", "httpupgrade", "kcp", "mkcp", "h2", "http", "quic"} {
			if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
				Protocol: "vless", ServerPort: 443, TLS: 2, Network: rejected, TLSSettings: validReality,
			}); err == nil {
				t.Fatalf("expected REALITY transport %q to be rejected", rejected)
			}
		}
	})

	t.Run("strict inbound protocol and reality settings enforcement", func(t *testing.T) {
		for _, proto := range []string{"", "vmess", "trojan", "hysteria", "tuic", "anytls"} {
			if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{Protocol: proto, ServerPort: 443}); err == nil {
				t.Fatalf("expected unsupported inbound protocol %q to be rejected", proto)
			}
		}
		if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{Protocol: "vless", ServerPort: 443, TLS: 1}); err == nil {
			t.Fatal("expected non-REALITY vless (tls=1) to be rejected")
		}
		if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{Protocol: "vless", ServerPort: 443, TLS: 2}); err == nil {
			t.Fatal("expected REALITY without tls_settings to be rejected")
		}
		if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
			Protocol: "vless", ServerPort: 443, TLS: 2, TLSSettings: map[string]any{"server_name": "www.example.com"},
		}); err == nil {
			t.Fatal("expected REALITY without private_key to be rejected")
		}
		if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
			Protocol: "vless", ServerPort: 443, TLS: 2, TLSSettings: map[string]any{"private_key": "pk", "dest": "443"},
		}); err == nil {
			t.Fatal("expected REALITY without server_name or dest hostname to be rejected")
		}
		if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
			Protocol: "vless", ServerPort: 443, TLS: 2, TLSSettings: map[string]any{"private_key": "pk", "dest": "www.microsoft.com:443"},
		}); err != nil {
			t.Fatalf("expected REALITY with private_key + dest hostname to pass, got: %v", err)
		}
		if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{Protocol: "shadowsocks", ServerPort: 8388}); err == nil {
			t.Fatal("expected shadowsocks without cipher to be rejected")
		}
	})

	t.Run("shadowsocks cipher validation and normalization", func(t *testing.T) {
		if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
			Protocol: "shadowsocks", ServerPort: 8388, Cipher: " 2022-BLAKE3-AES-128-GCM ", ServerKey: "MDEyMzQ1Njc4OWFiY2RlZg==",
		}); err != nil {
			t.Fatalf("expected normalized SS2022 cipher to pass, got: %v", err)
		}
		if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
			Protocol: "shadowsocks", ServerPort: 8388, Cipher: "AES-256-GCM",
		}); err != nil {
			t.Fatalf("expected normalized AEAD cipher to pass, got: %v", err)
		}
		if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
			Protocol: "shadowsocks", ServerPort: 8388, Cipher: "2022-blake3-chacha20-poly1305", ServerKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		}); err == nil {
			t.Fatal("expected 2022-blake3-chacha20-poly1305 to be rejected")
		}
		if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
			Protocol: "shadowsocks", ServerPort: 8388, Cipher: "2022-blake3-aes-128-gcm",
		}); err == nil {
			t.Fatal("expected SS2022 without server_key to be rejected")
		}
		if _, err := NodeSpecFromPanelValidated(&panel.NodeConfig{
			Protocol: "shadowsocks", ServerPort: 8388, Cipher: "aes-128-cfb",
		}); err == nil {
			t.Fatal("expected unsupported cipher aes-128-cfb to be rejected")
		}
	})
}
