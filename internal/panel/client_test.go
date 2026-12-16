package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cedar2025/xboard-node/internal/config"
)

func newTestServer(handler http.HandlerFunc) (*httptest.Server, *Client) {
	ts := httptest.NewServer(handler)
	client := NewClient(config.PanelConfig{
		URL:    ts.URL,
		Token:  "test-token",
		NodeID: 1,
	})
	return ts, client
}

func TestGetConfig_Success(t *testing.T) {
	ts, client := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/server/config" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.URL.Query().Get("token") != "test-token" {
			t.Errorf("missing token in query")
		}
		if r.URL.Query().Get("node_id") != "1" {
			t.Errorf("missing node_id in query")
		}
		w.Header().Set("ETag", `"etag-1"`)
		json.NewEncoder(w).Encode(NodeConfig{
			Protocol:   "shadowsocks",
			ServerPort: 111,
			Cipher:     "aes-128-gcm",
		})
	})
	defer ts.Close()

	cfg, err := client.GetConfig()
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}
	if cfg.Protocol != "shadowsocks" {
		t.Errorf("protocol: got %q", cfg.Protocol)
	}
	if cfg.ServerPort != 111 {
		t.Errorf("server_port: got %d", cfg.ServerPort)
	}
}

func TestGetConfig_NotModified(t *testing.T) {
	callCount := 0
	ts, client := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if callCount == 1 {
			w.Header().Set("ETag", `"etag-1"`)
			json.NewEncoder(w).Encode(NodeConfig{Protocol: "shadowsocks"})
			return
		}
		if r.Header.Get("If-None-Match") != `"etag-1"` {
			t.Errorf("expected If-None-Match header, got %q", r.Header.Get("If-None-Match"))
		}
		w.WriteHeader(http.StatusNotModified)
	})
	defer ts.Close()

	// First call — get config
	cfg, err := client.GetConfig()
	if err != nil || cfg == nil {
		t.Fatalf("first GetConfig: err=%v cfg=%v", err, cfg)
	}

	// Second call — should be 304
	cfg, err = client.GetConfig()
	if err != nil {
		t.Fatalf("second GetConfig: %v", err)
	}
	if cfg != nil {
		t.Error("expected nil config for 304")
	}
}

func TestGetConfig_ServerError(t *testing.T) {
	ts, client := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("internal error"))
	})
	defer ts.Close()

	_, err := client.GetConfig()
	if err == nil {
		t.Fatal("expected error for 500 response")
	}
}

func TestGetUsers_Success(t *testing.T) {
	ts, client := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/server/user" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("ETag", `"users-etag-1"`)
		json.NewEncoder(w).Encode(UsersResponse{
			Users: []User{
				{ID: 1, UUID: "uuid-1", SpeedLimit: 3, DeviceLimit: 2},
				{ID: 2, UUID: "uuid-2", SpeedLimit: 0, DeviceLimit: 0},
			},
		})
	})
	defer ts.Close()

	users, err := client.GetUsers()
	if err != nil {
		t.Fatalf("GetUsers: %v", err)
	}
	if len(users) != 2 {
		t.Fatalf("users count: got %d", len(users))
	}
	if users[0].UUID != "uuid-1" {
		t.Errorf("user[0].uuid: got %q", users[0].UUID)
	}
}

func TestGetUsers_NotModified(t *testing.T) {
	callCount := 0
	ts, client := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if callCount == 1 {
			w.Header().Set("ETag", `"u-etag"`)
			json.NewEncoder(w).Encode(UsersResponse{Users: []User{{ID: 1, UUID: "u1"}}})
			return
		}
		w.WriteHeader(http.StatusNotModified)
	})
	defer ts.Close()

	users, _ := client.GetUsers()
	if len(users) != 1 {
		t.Fatalf("first call: got %d users", len(users))
	}
	users, err := client.GetUsers()
	if err != nil {
		t.Fatalf("second GetUsers: %v", err)
	}
	if users != nil {
		t.Error("expected nil for 304")
	}
}

func TestResetETags(t *testing.T) {
	callCount := 0
	ts, client := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if callCount <= 2 {
			w.Header().Set("ETag", `"e1"`)
			json.NewEncoder(w).Encode(NodeConfig{Protocol: "ss"})
			return
		}
		// After reset, should NOT send If-None-Match
		if r.Header.Get("If-None-Match") != "" {
			t.Errorf("expected no If-None-Match after reset, got %q", r.Header.Get("If-None-Match"))
		}
		json.NewEncoder(w).Encode(NodeConfig{Protocol: "ss"})
	})
	defer ts.Close()

	client.GetConfig()
	client.ResetETags()
	client.GetConfig()
}

func TestDecodeWeakRaw_PHPEmptyArrayAndUnknownFields(t *testing.T) {
	rawJSON := `{
		"protocol": "vless",
		"server_port": 443,
		"tls": 2,
		"tls_settings": [],
		"networkSettings": [],
		"multiplex": [],
		"cert_config": [],
		"base_config": []
	}`
	var raw map[string]interface{}
	if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	var cfg NodeConfig
	if err := decodeWeakRaw(raw, &cfg); err != nil {
		t.Fatalf("decodeWeakRaw failed on PHP empty arrays: %v", err)
	}
	if cfg.Protocol != "vless" || cfg.ServerPort != 443 || cfg.TLS != 2 {
		t.Fatalf("unexpected decoded config: %+v", cfg)
	}
}

func TestClient_ETagGenerationPreventsStaleOverwriteOnReset(t *testing.T) {
	t.Run("config", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		call := 0
		ts, client := newTestServer(func(w http.ResponseWriter, r *http.Request) {
			call++
			if call == 1 {
				close(entered)
				<-release
				w.Header().Set("ETag", `"stale-config-etag"`)
				json.NewEncoder(w).Encode(NodeConfig{Protocol: "shadowsocks", ServerPort: 8388})
				return
			}
			if got := r.Header.Get("If-None-Match"); got != "" {
				t.Errorf("second GetConfig sent stale If-None-Match %q after concurrent ResetETags", got)
			}
			w.Header().Set("ETag", `"fresh-config-etag"`)
			json.NewEncoder(w).Encode(NodeConfig{Protocol: "shadowsocks", ServerPort: 8388})
		})
		defer ts.Close()

		done := make(chan error, 1)
		go func() {
			_, err := client.GetConfig()
			done <- err
		}()

		<-entered
		client.ResetETags()
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("first GetConfig: %v", err)
		}

		if _, err := client.GetConfig(); err != nil {
			t.Fatalf("second GetConfig: %v", err)
		}
	})

	t.Run("users", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		call := 0
		ts, client := newTestServer(func(w http.ResponseWriter, r *http.Request) {
			call++
			if call == 1 {
				close(entered)
				<-release
				w.Header().Set("ETag", `"stale-user-etag"`)
				json.NewEncoder(w).Encode(UsersResponse{Users: []User{{ID: 1, UUID: "old"}}})
				return
			}
			if got := r.Header.Get("If-None-Match"); got != "" {
				t.Errorf("second GetUsers sent stale If-None-Match %q after concurrent ResetETags", got)
			}
			w.Header().Set("ETag", `"fresh-user-etag"`)
			json.NewEncoder(w).Encode(UsersResponse{Users: []User{{ID: 1, UUID: "new"}}})
		})
		defer ts.Close()

		done := make(chan error, 1)
		go func() {
			_, err := client.GetUsers()
			done <- err
		}()

		<-entered
		client.ResetETags()
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("first GetUsers: %v", err)
		}

		if _, err := client.GetUsers(); err != nil {
			t.Fatalf("second GetUsers: %v", err)
		}
	})
}

func TestResetConfigETagAndResetUserETagIndependent(t *testing.T) {
	var configIfNoneMatch, userIfNoneMatch string
	ts, client := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/server/config":
			configIfNoneMatch = r.Header.Get("If-None-Match")
			w.Header().Set("ETag", `"cfg-v1"`)
			_ = json.NewEncoder(w).Encode(NodeConfig{Protocol: "shadowsocks", ServerPort: 8388})
		case "/api/v2/server/user":
			userIfNoneMatch = r.Header.Get("If-None-Match")
			w.Header().Set("ETag", `"usr-v1"`)
			_ = json.NewEncoder(w).Encode(UsersResponse{Users: []User{{ID: 1, UUID: "u1"}}})
		}
	})
	defer ts.Close()

	if _, err := client.GetConfig(); err != nil {
		t.Fatalf("initial GetConfig: %v", err)
	}
	if _, err := client.GetUsers(); err != nil {
		t.Fatalf("initial GetUsers: %v", err)
	}

	client.ResetConfigETag()
	if _, err := client.GetConfig(); err != nil {
		t.Fatalf("GetConfig after ResetConfigETag: %v", err)
	}
	if _, err := client.GetUsers(); err != nil {
		t.Fatalf("GetUsers after ResetConfigETag: %v", err)
	}
	if configIfNoneMatch != "" {
		t.Fatalf("config If-None-Match = %q, want empty after ResetConfigETag", configIfNoneMatch)
	}
	if userIfNoneMatch != `"usr-v1"` {
		t.Fatalf("user If-None-Match = %q, want \"usr-v1\"", userIfNoneMatch)
	}

	client.ResetUserETag()
	if _, err := client.GetConfig(); err != nil {
		t.Fatalf("GetConfig after ResetUserETag: %v", err)
	}
	if _, err := client.GetUsers(); err != nil {
		t.Fatalf("GetUsers after ResetUserETag: %v", err)
	}
	if configIfNoneMatch != `"cfg-v1"` {
		t.Fatalf("config If-None-Match = %q, want \"cfg-v1\"", configIfNoneMatch)
	}
	if userIfNoneMatch != "" {
		t.Fatalf("user If-None-Match = %q, want empty after ResetUserETag", userIfNoneMatch)
	}
}
