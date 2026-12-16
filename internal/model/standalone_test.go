package model

import (
	"testing"

	"github.com/cedar2025/xboard-node/internal/config"
)

func TestNodeSpecFromStandalone(t *testing.T) {
	cfg := &config.Config{
		Kernel: config.KernelConfig{Type: "xray", LogLevel: "info"},
		Standalone: &config.StandaloneConfig{
			Enabled: true,
			Node: config.StandaloneNodeConfig{
				Protocol:            "vless",
				ListenIP:            "::",
				ServerPort:          8443,
				Network:             "xhttp",
				NetworkSettings:     map[string]any{"path": "/xhttp"},
				TLS:                 2,
				Flow:                "xtls-rprx-vision",
				TLSSettings:         map[string]any{"private_key": "pk", "server_name": "www.example.com"},
				AcceptProxyProtocol: true,
				Routes:              []config.StandaloneRouteRule{{ID: 1, Match: []string{"example.com"}, Action: "direct"}},
			},
			Users: []config.StandaloneUser{{ID: 7, UUID: "11111111-1111-1111-1111-111111111111", SpeedLimit: 50, DeviceLimit: 2}},
		},
	}

	nc := NodeSpecFromStandalone(cfg)
	users := UserSpecsFromStandalone(cfg)
	if nc.Protocol != "vless" || nc.ServerPort != 8443 || nc.TLS != 2 || nc.Flow != "xtls-rprx-vision" {
		t.Fatalf("unexpected node spec: %#v", nc)
	}
	if nc.NetworkSettings["path"] != "/xhttp" {
		t.Fatalf("network_settings.path: got %v", nc.NetworkSettings["path"])
	}
	if nc.TLSSettings["server_name"] != "www.example.com" {
		t.Fatalf("tls_settings.server_name: got %v", nc.TLSSettings["server_name"])
	}
	if len(users) != 1 || users[0].DeviceLimit != 2 {
		t.Fatalf("users: %#v", users)
	}

	if _, err := NodeSpecFromStandaloneValidated(cfg); err != nil {
		t.Fatalf("NodeSpecFromStandaloneValidated(valid reality) error = %v", err)
	}
}
