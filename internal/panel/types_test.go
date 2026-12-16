package panel

import (
	"encoding/json"
	"testing"
)

func TestNodeConfig_UnmarshalIgnoresUnsupportedProtocolFields(t *testing.T) {
	input := `{
		"protocol": "vless",
		"server_port": 443,
		"tls": 2,
		"flow": "xtls-rprx-vision",
		"tls_settings": {"private_key": "pk", "server_name": "www.example.com"},
		"cert_config": {"mode": "self", "domain": "example.com"},
		"multiplex": {"enabled": true, "protocol": "smux"},
		"padding_scheme": ["stop=8", "0=30-30"],
		"congestion_control": "bbr"
	}`
	var nc NodeConfig
	if err := json.Unmarshal([]byte(input), &nc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if nc.Protocol != "vless" || nc.ServerPort != 443 || nc.TLS != 2 || nc.Flow != "xtls-rprx-vision" {
		t.Fatalf("unexpected decoded config: %+v", nc)
	}
}

func TestNodeConfig_UnmarshalFullPanelResponse(t *testing.T) {
	input := `{
		"protocol": "shadowsocks",
		"listen_ip": "0.0.0.0",
		"server_port": 111,
		"cipher": "aes-128-gcm",
		"network": null,
		"networkSettings": null,
		"server_name": "",
		"base_config": {
			"push_interval": 60,
			"pull_interval": 60
		}
	}`
	var nc NodeConfig
	if err := json.Unmarshal([]byte(input), &nc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if nc.Protocol != "shadowsocks" {
		t.Errorf("protocol: got %q", nc.Protocol)
	}
	if nc.ServerPort != 111 {
		t.Errorf("server_port: got %d", nc.ServerPort)
	}
	if nc.Cipher != "aes-128-gcm" {
		t.Errorf("cipher: got %q", nc.Cipher)
	}
	if nc.BaseConfig.PushInterval != 60 {
		t.Errorf("push_interval: got %d", nc.BaseConfig.PushInterval)
	}
}

func TestUsersResponse_Unmarshal(t *testing.T) {
	input := `{
		"users": [
			{"id": 1, "uuid": "abc-123", "speed_limit": 3, "device_limit": 2},
			{"id": 2, "uuid": "def-456", "speed_limit": 0, "device_limit": 0}
		]
	}`
	var resp UsersResponse
	if err := json.Unmarshal([]byte(input), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Users) != 2 {
		t.Fatalf("users count: got %d, want 2", len(resp.Users))
	}
	if resp.Users[0].SpeedLimit != 3 {
		t.Errorf("user[0].speed_limit: got %d", resp.Users[0].SpeedLimit)
	}
	if resp.Users[1].DeviceLimit != 0 {
		t.Errorf("user[1].device_limit: got %d", resp.Users[1].DeviceLimit)
	}
}
