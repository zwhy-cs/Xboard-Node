package controlplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cedar2025/xboard-node/internal/config"
	panelapi "github.com/cedar2025/xboard-node/internal/panel"
)

func TestPanelControlPlaneInitialRejectsInvalidCustomOutbounds(t *testing.T) {
	server := newPanelTestServer(`{"protocol":"shadowsocks","server_port":8388,"custom_outbounds":[{"tag":"proxy","protocol":"socks","proxy_tag":"missing","settings":{"server":"2.2.2.2","server_port":1080}}]}`)
	defer server.Close()

	cp := NewPanelControlPlane(config.PanelConfig{URL: server.URL, Token: "token", NodeID: 1}, config.WSConfig{}, config.KernelConfig{Type: "xray"})
	_, err := cp.Initial(context.Background(), nil, nil, nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), `initial config normalize: validate custom outbounds: custom_outbounds[0].proxy_tag references unknown outbound "missing"`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPanelControlPlanePollRejectsInvalidCustomOutbounds(t *testing.T) {
	server := newPanelTestServer(`{"protocol":"shadowsocks","server_port":8388,"custom_outbounds":[{"tag":"proxy","protocol":"socks","proxy_tag":"missing","settings":{"server":"2.2.2.2","server_port":1080}}]}`)
	defer server.Close()

	cp := NewPanelControlPlane(config.PanelConfig{URL: server.URL, Token: "token", NodeID: 1}, config.WSConfig{}, config.KernelConfig{Type: "xray"})
	_, err := cp.Poll(context.Background())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), `poll config normalize: validate custom outbounds: custom_outbounds[0].proxy_tag references unknown outbound "missing"`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestTranslateWSEventRejectsInvalidCustomOutbounds(t *testing.T) {
	_, err := TranslateWSEvent(panelapi.WSEvent{
		Type: panelapi.WSEventSyncConfig,
		Config: &panelapi.NodeConfig{
			Protocol:   "shadowsocks",
			ServerPort: 8388,
			CustomOutbounds: []panelapi.OutboundConfig{
				{Tag: "proxy", Protocol: "socks", ProxyTag: "missing", Settings: map[string]any{"server": "2.2.2.2", "server_port": 1080}},
			},
		},
	}, config.KernelConfig{Type: "xray"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), `translate node config: validate custom outbounds: custom_outbounds[0].proxy_tag references unknown outbound "missing"`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func newPanelTestServer(configBody string) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/server/handshake", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"websocket":{"enabled":false},"settings":{"push_interval":60,"pull_interval":60}}`))
	})
	mux.HandleFunc("/api/v2/server/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(configBody))
	})
	mux.HandleFunc("/api/v2/server/user", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"users":[{"id":1,"uuid":"11111111-1111-1111-1111-111111111111"}]}`))
	})
	return httptest.NewServer(mux)
}

func TestTranslateWSEventRejectsUnsupportedProtocolForKernel(t *testing.T) {
	_, err := TranslateWSEvent(panelapi.WSEvent{
		Type: panelapi.WSEventSyncConfig,
		Config: &panelapi.NodeConfig{
			Protocol:   "shadowsocks",
			ServerPort: 8388,
			CustomOutbounds: []panelapi.OutboundConfig{
				{Tag: "hy2", Protocol: "hysteria2", Settings: map[string]any{"server": "2.2.2.2", "server_port": 8443}},
			},
		},
	}, config.KernelConfig{Type: "xray"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), `translate node config: validate custom outbounds: custom_outbounds[0].protocol "hysteria2" is not supported by kernel "xray"`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPanelControlPlanePollReturnsBaseConfigIntervals(t *testing.T) {
	server := newPanelTestServer(`{"protocol":"shadowsocks","server_port":8388,"cipher":"aes-128-gcm","base_config":{"push_interval":30,"pull_interval":15}}`)
	defer server.Close()

	cp := NewPanelControlPlane(config.PanelConfig{URL: server.URL, Token: "token", NodeID: 1}, config.WSConfig{}, config.KernelConfig{Type: "xray"})
	snap, err := cp.Poll(context.Background())
	if err != nil {
		t.Fatalf("Poll() error = %v", err)
	}
	if snap.PushInterval != 30 || snap.PullInterval != 15 {
		t.Fatalf("intervals = (%d, %d), want (30, 15)", snap.PushInterval, snap.PullInterval)
	}
}

func TestPollPartialFailureResetsConfigETag_NodeAndMachine(t *testing.T) {
	newCases := func(serverURL string) []struct {
		name string
		poll func(context.Context) (Snapshot, error)
	} {
		nodeCP := NewPanelControlPlane(
			config.PanelConfig{URL: serverURL, Token: "token", NodeID: 1},
			config.WSConfig{},
			config.KernelConfig{Type: "xray"},
		)
		machineClient := panelapi.NewClient(config.PanelConfig{URL: serverURL, Token: "mtok", MachineID: 1}).ForNode(1)
		machineCP := NewMachinePanelControlPlane(machineClient, config.KernelConfig{Type: "xray"}, nil, nil)
		return []struct {
			name string
			poll func(context.Context) (Snapshot, error)
		}{
			{name: "node", poll: nodeCP.Poll},
			{name: "machine", poll: machineCP.Poll},
		}
	}

	t.Run("GetUsers failure resets configETag so next poll does not get 304", func(t *testing.T) {
		var failUsers atomic.Bool
		var secondConfigINM atomic.Value
		var configCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v2/server/config":
				n := configCalls.Add(1)
				if n%2 == 0 {
					secondConfigINM.Store(r.Header.Get("If-None-Match"))
				}
				if r.Header.Get("If-None-Match") == `"cfg-v2"` {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("ETag", `"cfg-v2"`)
				_, _ = w.Write([]byte(`{"protocol":"shadowsocks","server_port":8388,"cipher":"aes-128-gcm"}`))
			case "/api/v2/server/user":
				if failUsers.Load() {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("ETag", `"usr-v1"`)
				_, _ = w.Write([]byte(`{"users":[{"id":1,"uuid":"11111111-1111-1111-1111-111111111111"}]}`))
			}
		}))
		defer srv.Close()

		for _, tc := range newCases(srv.URL) {
			t.Run(tc.name, func(t *testing.T) {
				configCalls.Store(0)
				secondConfigINM.Store("sentinel")
				failUsers.Store(true)

				if _, err := tc.poll(context.Background()); err == nil {
					t.Fatal("expected Poll error when /user returns 500")
				}

				failUsers.Store(false)
				snap, err := tc.poll(context.Background())
				if err != nil {
					t.Fatalf("second Poll() error = %v", err)
				}
				if got, _ := secondConfigINM.Load().(string); got != "" {
					t.Fatalf("second /config If-None-Match = %q, want empty (configETag must be reset)", got)
				}
				if snap.Config == nil || snap.Config.ServerPort != 8388 {
					t.Fatalf("second Poll() lost config update due to 304: %+v", snap.Config)
				}
			})
		}
	})

	t.Run("invalid config resets configETag and still returns fresh users", func(t *testing.T) {
		var configValid atomic.Bool
		var secondConfigINM atomic.Value
		var configCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v2/server/config":
				n := configCalls.Add(1)
				if n%2 == 0 {
					secondConfigINM.Store(r.Header.Get("If-None-Match"))
				}
				if !configValid.Load() {
					if r.Header.Get("If-None-Match") == `"cfg-bad"` {
						w.WriteHeader(http.StatusNotModified)
						return
					}
					w.Header().Set("ETag", `"cfg-bad"`)
					// Invalid: vless with tls=0 (non-REALITY)
					_, _ = w.Write([]byte(`{"protocol":"vless","server_port":443,"tls":0}`))
					return
				}
				w.Header().Set("ETag", `"cfg-good"`)
				_, _ = w.Write([]byte(`{"protocol":"shadowsocks","server_port":8388,"cipher":"aes-128-gcm"}`))
			case "/api/v2/server/user":
				if r.Header.Get("If-None-Match") == `"usr-reset"` {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("ETag", `"usr-reset"`)
				_, _ = w.Write([]byte(`{"users":[{"id":1,"uuid":"22222222-2222-2222-2222-222222222222"}]}`))
			}
		}))
		defer srv.Close()

		for _, tc := range newCases(srv.URL) {
			t.Run(tc.name, func(t *testing.T) {
				configCalls.Store(0)
				secondConfigINM.Store("sentinel")
				configValid.Store(false)

				snap, err := tc.poll(context.Background())
				if err == nil {
					t.Fatal("expected validation error for invalid config")
				}
				if snap.Config != nil {
					t.Fatalf("expected nil Config on validation error, got %+v", snap.Config)
				}
				if len(snap.Users) != 1 || snap.Users[0].UUID != "22222222-2222-2222-2222-222222222222" {
					t.Fatalf("expected fresh users returned despite config validation error, got %+v", snap.Users)
				}

				// Second poll with fixed config must NOT send stale "cfg-bad" ETag.
				configValid.Store(true)
				snap2, err := tc.poll(context.Background())
				if err != nil {
					t.Fatalf("second Poll() error = %v", err)
				}
				if got, _ := secondConfigINM.Load().(string); got != "" {
					t.Fatalf("second /config If-None-Match = %q, want empty (invalid config ETag must be reset)", got)
				}
				if snap2.Config == nil || snap2.Config.ServerPort != 8388 {
					t.Fatalf("second Poll() config = %+v, want port 8388", snap2.Config)
				}
			})
		}
	})

	t.Run("cancelled context resets both ETags", func(t *testing.T) {
		var secondConfigINM, secondUserINM atomic.Value
		var calls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v2/server/config":
				if calls.Add(1) > 2 {
					secondConfigINM.Store(r.Header.Get("If-None-Match"))
				}
				w.Header().Set("ETag", `"cfg-v1"`)
				_, _ = w.Write([]byte(`{"protocol":"shadowsocks","server_port":8388,"cipher":"aes-128-gcm"}`))
			case "/api/v2/server/user":
				if calls.Add(1) > 2 {
					secondUserINM.Store(r.Header.Get("If-None-Match"))
				}
				w.Header().Set("ETag", `"usr-v1"`)
				_, _ = w.Write([]byte(`{"users":[{"id":1,"uuid":"11111111-1111-1111-1111-111111111111"}]}`))
			}
		}))
		defer srv.Close()

		for _, tc := range newCases(srv.URL) {
			t.Run(tc.name, func(t *testing.T) {
				calls.Store(0)
				secondConfigINM.Store("sentinel")
				secondUserINM.Store("sentinel")

				cancelledCtx, cancel := context.WithCancel(context.Background())
				cancel()
				if _, err := tc.poll(cancelledCtx); err == nil {
					t.Fatal("expected context.Canceled error")
				}

				if _, err := tc.poll(context.Background()); err != nil {
					t.Fatalf("subsequent Poll() error = %v", err)
				}
				if got, _ := secondConfigINM.Load().(string); got != "" {
					t.Fatalf("subsequent /config If-None-Match = %q, want empty", got)
				}
				if got, _ := secondUserINM.Load().(string); got != "" {
					t.Fatalf("subsequent /user If-None-Match = %q, want empty", got)
				}
			})
		}
	})
}

func TestInitialConfigValidationFailureResetsBothETags_NodeAndMachine(t *testing.T) {
	var configValid atomic.Bool
	var secondConfigINM, secondUserINM atomic.Value
	var configCalls, userCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/server/handshake":
			_, _ = w.Write([]byte(`{"websocket":{"enabled":false},"settings":{"push_interval":60,"pull_interval":60}}`))
		case "/api/v2/server/config":
			if configCalls.Add(1) == 2 {
				secondConfigINM.Store(r.Header.Get("If-None-Match"))
			}
			if !configValid.Load() {
				if r.Header.Get("If-None-Match") == `"cfg-bad"` {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("ETag", `"cfg-bad"`)
				_, _ = w.Write([]byte(`{"protocol":"vless","server_port":443,"tls":0}`))
				return
			}
			w.Header().Set("ETag", `"cfg-good"`)
			_, _ = w.Write([]byte(`{"protocol":"shadowsocks","server_port":8388,"cipher":"aes-128-gcm"}`))
		case "/api/v2/server/user":
			if userCalls.Add(1) == 2 {
				secondUserINM.Store(r.Header.Get("If-None-Match"))
			}
			if r.Header.Get("If-None-Match") == `"usr-v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"usr-v1"`)
			_, _ = w.Write([]byte(`{"users":[{"id":1,"uuid":"11111111-1111-1111-1111-111111111111"}]}`))
		}
	}))
	defer srv.Close()

	nodeCP := NewPanelControlPlane(
		config.PanelConfig{URL: srv.URL, Token: "token", NodeID: 1},
		config.WSConfig{},
		config.KernelConfig{Type: "xray"},
	)
	machineClient := panelapi.NewClient(config.PanelConfig{URL: srv.URL, Token: "mtok", MachineID: 1}).ForNode(1)
	machineCP := NewMachinePanelControlPlane(machineClient, config.KernelConfig{Type: "xray"}, nil, nil)

	cases := []struct {
		name    string
		initial func(context.Context) (Bootstrap, error)
	}{
		{
			name: "node",
			initial: func(ctx context.Context) (Bootstrap, error) {
				return nodeCP.Initial(ctx, nil, nil, nil)
			},
		},
		{
			name: "machine",
			initial: func(ctx context.Context) (Bootstrap, error) {
				return machineCP.Initial(ctx, nil, nil, nil)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			configValid.Store(false)
			configCalls.Store(0)
			userCalls.Store(0)
			secondConfigINM.Store("sentinel")
			secondUserINM.Store("sentinel")

			if _, err := tc.initial(context.Background()); err == nil {
				t.Fatal("expected Initial error on invalid config")
			}

			configValid.Store(true)
			bootstrap, err := tc.initial(context.Background())
			if err != nil {
				t.Fatalf("retry Initial() error = %v", err)
			}
			if got, _ := secondConfigINM.Load().(string); got != "" {
				t.Fatalf("retry /config If-None-Match = %q, want empty", got)
			}
			if got, _ := secondUserINM.Load().(string); got != "" {
				t.Fatalf("retry /user If-None-Match = %q, want empty (userETag must be reset on Initial validation failure)", got)
			}
			if len(bootstrap.Users) != 1 || bootstrap.Users[0].UUID != "11111111-1111-1111-1111-111111111111" {
				t.Fatalf("retry Initial() users = %+v, want 1 user (must not be dropped by 304)", bootstrap.Users)
			}
		})
	}
}
