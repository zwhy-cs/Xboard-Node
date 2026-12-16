package xray

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/model"
	xrayLog "github.com/xtls/xray-core/common/log"
	xrayCore "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"
)

func mustBuildXrayInstance(t *testing.T, logLevel string, port int) *xrayCore.Instance {
	t.Helper()
	validPK := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	nc := &model.NodeSpec{
		Protocol:   "vless",
		ServerPort: port,
		Network:    "tcp",
		TLS:        2,
		TLSSettings: map[string]any{
			"private_key": validPK,
			"server_name": "www.example.com",
		},
	}
	users := []model.UserSpec{
		{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"},
	}
	cfg, err := buildConfigValidated(config.KernelConfig{Type: "xray", LogLevel: logLevel}, nc, users)
	if err != nil {
		t.Fatalf("buildConfigValidated: %v", err)
	}
	rawJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	pbCfg, err := serial.LoadJSONConfig(bytes.NewReader(rawJSON))
	if err != nil {
		t.Fatalf("serial.LoadJSONConfig: %v", err)
	}
	inst, err := xrayCore.New(pbCfg)
	if err != nil {
		t.Fatalf("xrayCore.New: %v", err)
	}
	return inst
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestManagedXrayLogger_SurvivesMultiInstanceCloseAndFailedReload(t *testing.T) {
	var buf lockedBuffer
	processXrayLogger.setOutput(&buf)
	defer processXrayLogger.setOutput(os.Stdout)

	instA := mustBuildXrayInstance(t, "info", 14443)
	defer instA.Close()
	instB := mustBuildXrayInstance(t, "debug", 14444)

	if got := xrayLog.GetSeverity(); got != xrayLog.Severity_Warning {
		t.Fatalf("severity with fixed warning loglevel = %v, want Warning", got)
	}

	// Simulate Machine mode stopping node B or closing a failed reload candidate.
	// Remaining live instance A must NOT be silenced.
	if err := instB.Close(); err != nil {
		t.Fatalf("instB.Close() error = %v", err)
	}

	if got := xrayLog.GetSeverity(); got != xrayLog.Severity_Warning {
		t.Fatalf("severity after closing second instance = %v, want Warning", got)
	}

	buf.Reset()
	xrayLog.Record(&xrayLog.GeneralMessage{
		Severity: xrayLog.Severity_Warning,
		Content:  "node-a-still-logging",
	})
	xrayLog.Record(&xrayLog.GeneralMessage{
		Severity: xrayLog.Severity_Info,
		Content:  "should-be-filtered-at-warning",
	})
	xrayLog.Record(&xrayLog.AccessMessage{
		From:   "1.2.3.4:1234",
		To:     "example.com:443",
		Status: xrayLog.AccessAccepted,
		Email:  "user@1",
	})

	out := buf.String()
	if !strings.Contains(out, "node-a-still-logging") {
		t.Fatalf("expected Warning log to remain active after closing another instance, got %q", out)
	}
	if strings.Contains(out, "should-be-filtered-at-warning") {
		t.Fatalf("expected Info log to be filtered when xray loglevel is fixed to warning, got %q", out)
	}
	if !strings.Contains(out, "example.com:443") {
		t.Fatalf("expected AccessMessage to remain active, got %q", out)
	}

	// Verify native xray timestamp format matched by xbctl status journalctl regex.
	tsRe := regexp.MustCompile(`(?m)^[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6} `)
	if !tsRe.MatchString(out) {
		t.Fatalf("expected xray native timestamp prefix YYYY/MM/DD HH:MM:SS.uuuuuu, got %q", out)
	}
}
