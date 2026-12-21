package panel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/nlog"
	"github.com/go-viper/mapstructure/v2"
)

var (
	ErrAccessRevoked = errors.New("panel revoked access")

	trafficMapPool = sync.Pool{New: func() interface{} { return make(map[string][2]int64) }}
	aliveMapPool   = sync.Pool{New: func() interface{} { return make(map[string][]string) }}
	onlineMapPool  = sync.Pool{New: func() interface{} { return make(map[string]int) }}
)

// Client communicates with the Xboard v2 server API.
type Client struct {
	baseURL    string
	token      string
	nodeID     int
	machineID  int
	httpClient *http.Client
	revoked    chan error

	mu            sync.Mutex
	configETag    string
	configETagGen uint64
	userETag      string
	userETagGen   uint64

	apiSuccess atomic.Uint64
	apiFailure atomic.Uint64
}

// NewClient creates a new panel API client.
func NewClient(cfg config.PanelConfig) *Client {
	return &Client{
		baseURL:   strings.TrimRight(cfg.URL, "/"),
		token:     cfg.Token,
		nodeID:    cfg.NodeID,
		machineID: cfg.MachineID,
		revoked:   make(chan error, 1),
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        10,
				MaxIdleConnsPerHost: 10,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

// ForNode returns a new client bound to a specific node_id, sharing the
// same base URL, auth and HTTP transport.
func (c *Client) ForNode(nodeID int) *Client {
	return &Client{
		baseURL:    c.baseURL,
		token:      c.token,
		nodeID:     nodeID,
		machineID:  c.machineID,
		httpClient: c.httpClient,
		revoked:    make(chan error, 1),
	}
}

// Revoked is scoped to one client lifetime. A late response from an old
// session must never revoke a replacement node or its sibling nodes.
func (c *Client) Revoked() <-chan error { return c.revoked }

func (c *Client) Revoke(reason string) error {
	err := fmt.Errorf("%w: %s", ErrAccessRevoked, reason)
	select {
	case c.revoked <- err:
	default:
	}
	return err
}

func (c *Client) ResetConfigETag() {
	c.mu.Lock()
	c.configETag = ""
	c.configETagGen++
	c.mu.Unlock()
}

func (c *Client) ResetUserETag() {
	c.mu.Lock()
	c.userETag = ""
	c.userETagGen++
	c.mu.Unlock()
}

func (c *Client) ResetETags() {
	c.mu.Lock()
	c.configETag = ""
	c.configETagGen++
	c.userETag = ""
	c.userETagGen++
	c.mu.Unlock()
}

// Handshake calls POST /api/v2/server/handshake.
func (c *Client) Handshake() (*HandshakeResponse, error) {
	resp, err := c.doRequest("POST", "/api/v2/server/handshake", nil, "")
	if err != nil {
		return nil, fmt.Errorf("handshake: %w", err)
	}
	defer drainAndClose(resp.Body)

	var hs HandshakeResponse
	if err := json.NewDecoder(resp.Body).Decode(&hs); err != nil {
		return nil, fmt.Errorf("decode handshake: %w", err)
	}
	return &hs, nil
}

// Report sends consolidated traffic, alive IPs, online count, status and metrics.
func (c *Client) Report(traffic map[int][2]int64, alive map[int][]string, online map[int]int,
	cpu float64, mem, swap, disk [2]uint64,
	metrics map[string]interface{},
) error {
	payload := make(map[string]interface{})

	if len(traffic) > 0 {
		t := trafficMapPool.Get().(map[string][2]int64)
		for uid, d := range traffic {
			t[strconv.Itoa(uid)] = d
		}
		payload["traffic"] = t
		defer func() {
			for k := range t {
				delete(t, k)
			}
			trafficMapPool.Put(t)
		}()
	}

	if len(alive) > 0 {
		a := aliveMapPool.Get().(map[string][]string)
		for uid, ips := range alive {
			a[strconv.Itoa(uid)] = ips
		}
		payload["alive"] = a
		defer func() {
			for k := range a {
				delete(a, k)
			}
			aliveMapPool.Put(a)
		}()
	}

	if len(online) > 0 {
		o := onlineMapPool.Get().(map[string]int)
		for uid, count := range online {
			o[strconv.Itoa(uid)] = count
		}
		payload["online"] = o
		defer func() {
			for k := range o {
				delete(o, k)
			}
			onlineMapPool.Put(o)
		}()
	}

	payload["status"] = map[string]interface{}{
		"cpu":  cpu,
		"mem":  map[string]interface{}{"total": mem[0], "used": mem[1]},
		"swap": map[string]interface{}{"total": swap[0], "used": swap[1]},
		"disk": map[string]interface{}{"total": disk[0], "used": disk[1]},
	}

	if len(metrics) > 0 {
		payload["metrics"] = metrics
	}

	return c.postJSON("/api/v2/server/report", payload)
}

// decodeWeakRaw decodes a JSON map into a struct using weak type conversion.
func decodeWeakRaw(input map[string]interface{}, output interface{}) error {
	cfg := &mapstructure.DecoderConfig{
		Result:           output,
		WeaklyTypedInput: true,
		TagName:          "json",
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			func(f, t reflect.Type, v interface{}) (interface{}, error) {
				// PHP encodes empty objects as [].
				if f.Kind() == reflect.Slice && reflect.ValueOf(v).Len() == 0 {
					if t.Kind() == reflect.Ptr && t.Elem().Kind() == reflect.Struct {
						return (map[string]interface{})(nil), nil
					}
					if t.Kind() == reflect.Struct {
						return map[string]interface{}{}, nil
					}
				}
				// PHP array_filter object maps (e.g. {"0":"a","2":"b"}) -> []string.
				if t == reflect.TypeOf([]string{}) && f.Kind() == reflect.Map {
					if m, ok := v.(map[string]interface{}); ok {
						keys := make([]string, 0, len(m))
						for k := range m {
							keys = append(keys, k)
						}
						sort.Strings(keys)
						out := make([]string, 0, len(keys))
						for _, k := range keys {
							if s, ok := m[k].(string); ok {
								out = append(out, s)
							} else if m[k] != nil {
								out = append(out, fmt.Sprintf("%v", m[k]))
							}
						}
						return out, nil
					}
				}
				return v, nil
			},
			mapstructure.StringToSliceHookFunc(","),
		),
	}
	decoder, _ := mapstructure.NewDecoder(cfg)
	return decoder.Decode(input)
}

// GetConfig fetches node configuration from /api/v2/server/config. Returns nil on 304.
func (c *Client) GetConfig() (*NodeConfig, error) {
	c.mu.Lock()
	etag := c.configETag
	etagGen := c.configETagGen
	c.mu.Unlock()

	resp, err := c.doRequest("GET", "/api/v2/server/config", nil, etag)
	if err != nil {
		return nil, fmt.Errorf("get config: %w", err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode == http.StatusNotModified {
		return nil, nil
	}
	var raw map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode raw config: %w", err)
	}

	var cfg NodeConfig
	if err := decodeWeakRaw(raw, &cfg); err != nil {
		return nil, fmt.Errorf("weak decode config: %w", err)
	}
	if cfg.Disabled() {
		return nil, c.Revoke("node disabled")
	}
	if cfg.Protocol == "" {
		return nil, fmt.Errorf("invalid config: missing protocol")
	}

	if newETag := resp.Header.Get("ETag"); newETag != "" {
		c.mu.Lock()
		if c.configETagGen == etagGen {
			c.configETag = newETag
		}
		c.mu.Unlock()
	}
	return &cfg, nil
}

// GetUsers fetches available users from /api/v2/server/user. Returns nil on 304.
func (c *Client) GetUsers() ([]User, error) {
	c.mu.Lock()
	etag := c.userETag
	etagGen := c.userETagGen
	c.mu.Unlock()

	resp, err := c.doRequest("GET", "/api/v2/server/user", nil, etag)
	if err != nil {
		return nil, fmt.Errorf("get users: %w", err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode == http.StatusNotModified {
		return nil, nil
	}
	var usersResp UsersResponse
	if err := json.NewDecoder(resp.Body).Decode(&usersResp); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	if newETag := resp.Header.Get("ETag"); newETag != "" {
		c.mu.Lock()
		if c.userETagGen == etagGen {
			c.userETag = newETag
		}
		c.mu.Unlock()
	}
	return usersResp.Users, nil
}

// GetMachineNodes fetches the list of active nodes bound to this machine.
func (c *Client) GetMachineNodes() (*MachineNodesResponse, error) {
	resp, err := c.doRequest("POST", "/api/v2/server/machine/nodes", nil, "")
	if err != nil {
		return nil, fmt.Errorf("get machine nodes: %w", err)
	}
	defer drainAndClose(resp.Body)

	var out MachineNodesResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode machine nodes: %w", err)
	}
	if out.Nodes == nil {
		return nil, fmt.Errorf("missing machine node list")
	}
	return &out, nil
}

// ReportMachineStatus sends machine-level load metrics to the panel.
func (c *Client) ReportMachineStatus(cpu float64, mem, swap, disk [2]uint64, netIn, netOut float64) error {
	payload := map[string]interface{}{
		"cpu":  cpu,
		"mem":  map[string]interface{}{"total": mem[0], "used": mem[1]},
		"swap": map[string]interface{}{"total": swap[0], "used": swap[1]},
		"disk": map[string]interface{}{"total": disk[0], "used": disk[1]},
	}
	if netIn >= 0 && netOut >= 0 {
		payload["net"] = map[string]interface{}{"in_speed": netIn, "out_speed": netOut}
	}
	return c.postJSON("/api/v2/server/machine/status", payload)
}

func (c *Client) injectAuth(m map[string]interface{}) {
	m["token"] = c.token
	if c.machineID > 0 {
		m["machine_id"] = c.machineID
		if c.nodeID > 0 {
			m["node_id"] = c.nodeID
		}
	} else {
		m["node_id"] = c.nodeID
	}
}

func (c *Client) authQuery() url.Values {
	q := url.Values{}
	q.Set("token", c.token)
	if c.machineID > 0 {
		q.Set("machine_id", strconv.Itoa(c.machineID))
		if c.nodeID > 0 {
			q.Set("node_id", strconv.Itoa(c.nodeID))
		}
	} else {
		q.Set("node_id", strconv.Itoa(c.nodeID))
	}
	return q
}

func (c *Client) postJSON(path string, payload map[string]interface{}) error {
	c.injectAuth(payload)

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	resp, err := c.doRequest("POST", path, body, "")
	if err != nil {
		return fmt.Errorf("post %s: %w", path, err)
	}
	defer drainAndClose(resp.Body)

	return nil
}

func (c *Client) doRequest(method, path string, body []byte, ifNoneMatch string) (*http.Response, error) {
	fullURL := c.baseURL + path

	var bodyReader io.Reader
	if method == "GET" {
		fullURL += "?" + c.authQuery().Encode()
	} else if body != nil {
		bodyReader = bytes.NewReader(body)
	} else {
		authOnly := make(map[string]interface{})
		c.injectAuth(authOnly)
		merged, _ := json.Marshal(authOnly)
		bodyReader = bytes.NewReader(merged)
	}

	req, err := http.NewRequest(method, fullURL, bodyReader)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}

	nlog.Core().Debug("panel request", "method", method, "path", path)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.apiFailure.Add(1)
		return nil, err
	}

	if resp.StatusCode != http.StatusOK && !(method == http.MethodGet && resp.StatusCode == http.StatusNotModified) {
		c.apiFailure.Add(1)
		defer drainAndClose(resp.Body)
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if c.accessRevoked(resp.StatusCode, body) {
			return nil, c.Revoke(fmt.Sprintf("%s status %d", path, resp.StatusCode))
		}
		return nil, fmt.Errorf("%s status %d: %s", path, resp.StatusCode, body)
	}

	c.apiSuccess.Add(1)
	nlog.Core().Debug("panel response", "method", method, "path", path, "status", resp.StatusCode)
	return resp, nil
}

// Match Xboard's ServerV2 ApiException and MachineController abort() responses.
// A generic 403 from a proxy, a timeout or a server error is not a revocation.
func (c *Client) accessRevoked(code int, body []byte) bool {
	var failure struct{ Status, Message string }
	if json.Unmarshal(body, &failure) != nil {
		return false
	}
	if c.machineID == 0 {
		return code == http.StatusBadRequest && failure.Status == "fail" && failure.Message == "Server does not exist"
	}
	if code == http.StatusForbidden && failure.Status == "" && failure.Message == "Machine not found or disabled" {
		return true
	}
	return failure.Status == "fail" && ((c.nodeID > 0 && code == http.StatusBadRequest && failure.Message == "Node not found on this machine") ||
		(code == http.StatusUnauthorized && failure.Message == "Machine not found or invalid token") ||
		(code == http.StatusForbidden && failure.Message == "Machine is disabled"))
}

func drainAndClose(body io.ReadCloser) {
	io.CopyN(io.Discard, body, 512)
	body.Close()
}

type APIMetrics struct {
	Success uint64
	Failure uint64
}

func (c *Client) SnapshotMetrics() APIMetrics {
	return APIMetrics{
		Success: c.apiSuccess.Load(),
		Failure: c.apiFailure.Load(),
	}
}
