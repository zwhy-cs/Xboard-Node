package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cedar2025/xboard-node/internal/config"
)

func TestIsXrayLogLine(t *testing.T) {
	valid := []string{
		"2026/12/15 22:00:00.123456 [Warning] core: Xray 26.11.9 started",
		"2026/12/15 22:00:01 from 1.2.3.4:12345 accepted tcp:example.com:443 [direct]",
		"2026/01/01 00:00:00 [Error] something failed",
	}
	for _, line := range valid {
		if !isXrayLogLine(line) {
			t.Errorf("isXrayLogLine(%q) = false, want true", line)
		}
	}

	invalid := []string{
		"",
		"22:00:00.123 INFO [core] xray started",
		"22:00:00.123 INFO [vless:443] users updated: +1 -0",
		"Dec 15 22:00:00 host xboard-node[123]: hello",
	}
	for _, line := range invalid {
		if isXrayLogLine(line) {
			t.Errorf("isXrayLogLine(%q) = true, want false", line)
		}
	}
}

func TestWriteRootConfigPreservesTopLevelSharedSettings(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")

	root := &config.RootConfig{
		Config: config.Config{
			HealthPort: 65530,
			Kernel: config.KernelConfig{
				Type:           "xray",
				LogLevel:       "warning",
				GeoDataDir:     "/var/lib/xboard-node/geo",
				CustomConfig:   "/etc/xboard-node/custom.json",
				CustomRoute:    []map[string]any{{"type": "field", "outboundTag": "block"}},
				CustomOutbound: []map[string]any{{"tag": "extra", "protocol": "blackhole"}},
			},
		},
		Instances: []config.Config{
			{
				InstanceID: "panel-machine-1-abc123",
				Panel:      config.PanelConfig{URL: "https://panel.example.com"},
				Machine:    &config.MachineConfig{MachineID: 1, TokenEnv: "MACHINE_TOKEN"},
				Kernel:     config.KernelConfig{Type: "xray", ConfigDir: "/etc/xboard-node/instances/1"},
			},
		},
	}

	if err := writeRootConfig(cfgPath, root); err != nil {
		t.Fatalf("writeRootConfig() error = %v", err)
	}

	loaded, err := loadWritableRootConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadWritableRootConfig() error = %v", err)
	}
	if loaded.Config.HealthPort != 65530 {
		t.Fatalf("HealthPort = %d, want 65530", loaded.Config.HealthPort)
	}
	if loaded.Config.Kernel.GeoDataDir != "/var/lib/xboard-node/geo" {
		t.Fatalf("GeoDataDir = %q, want /var/lib/xboard-node/geo", loaded.Config.Kernel.GeoDataDir)
	}
	if loaded.Config.Kernel.CustomConfig != "/etc/xboard-node/custom.json" {
		t.Fatalf("CustomConfig = %q, want /etc/xboard-node/custom.json", loaded.Config.Kernel.CustomConfig)
	}
	if len(loaded.Config.Kernel.CustomRoute) != 1 || len(loaded.Config.Kernel.CustomOutbound) != 1 {
		t.Fatalf("expected custom_route and custom_outbound preserved, got route=%v out=%v",
			loaded.Config.Kernel.CustomRoute, loaded.Config.Kernel.CustomOutbound)
	}
}

func TestIsSafeCustomCleanupPath(t *testing.T) {
	if isSafeCustomCleanupPath("/") || isSafeCustomCleanupPath("/var/log") || isSafeCustomCleanupPath("/etc/xboard-node/sub") {
		t.Fatal("unsafe or default root path should be rejected")
	}
	if !isSafeCustomCleanupPath("/opt/xboard-node-data") {
		t.Fatal("expected /opt/xboard-node-data to be accepted")
	}
	if isSafeCustomCleanupPath("/opt/other-app") {
		t.Fatal("expected path without xboard-node marker to be rejected")
	}
}

func TestRunRejectsRemovedCommands(t *testing.T) {
	for _, cmd := range []string{"upgrade", "update", "list", "bind", "bind-node", "bind-machine", "service", "logs", "start", "stop"} {
		if err := run([]string{cmd}); err == nil {
			t.Errorf("expected removed command %q to return error", cmd)
		}
	}
	for _, sub := range []string{"migrate-kernel", "validate", "sync-meta"} {
		if err := runConfig([]string{sub}); err == nil {
			t.Errorf("expected removed config subcommand %q to return error", sub)
		}
	}
	if err := run([]string{"help"}); err != nil {
		t.Errorf("help command returned error: %v", err)
	}
	if err := run([]string{"version"}); err != nil {
		t.Errorf("version command returned error: %v", err)
	}
}

func TestDispatchMenuChoiceThreeCommands(t *testing.T) {
	called := ""
	onStatus := func() error { called = "status"; return nil }
	onUninstall := func() error { called = "uninstall"; return nil }
	onRestart := func() error { called = "restart"; return nil }

	cases := []struct {
		choice  string
		want    string
		wantErr bool
	}{
		{choice: "1\n", want: "status"},
		{choice: "2\n", want: "uninstall"},
		{choice: "3\n", want: "restart"},
		{choice: "0\n", want: ""},
		{choice: "\n", want: ""},
		{choice: "4\n", wantErr: true},
		{choice: "upgrade\n", wantErr: true},
	}

	for _, tc := range cases {
		called = ""
		err := dispatchMenuChoice(tc.choice, onStatus, onUninstall, onRestart)
		if tc.wantErr {
			if err == nil {
				t.Errorf("dispatchMenuChoice(%q) expected error, got nil", tc.choice)
			}
			if called != "" {
				t.Errorf("dispatchMenuChoice(%q) unexpectedly called %q", tc.choice, called)
			}
			continue
		}
		if err != nil {
			t.Errorf("dispatchMenuChoice(%q) unexpected error: %v", tc.choice, err)
		}
		if called != tc.want {
			t.Errorf("dispatchMenuChoice(%q) called = %q, want %q", tc.choice, called, tc.want)
		}
	}
}

func TestFinalizeUninstallResultReturnsErrorOnResiduals(t *testing.T) {
	if err := finalizeUninstallResult(nil); err != nil {
		t.Fatalf("finalizeUninstallResult(nil) = %v, want nil", err)
	}
	err := finalizeUninstallResult([]string{"residual: path: /etc/xboard-node"})
	if err == nil {
		t.Fatal("finalizeUninstallResult(warnings) = nil, want non-nil error")
	}
	if !strings.Contains(err.Error(), "1 warning(s)/residual(s)") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestFormatUninstallPreviewLinesShowsStandardAndLegacyTogether(t *testing.T) {
	rows := []instanceRow{
		{ID: "node-1", Mode: "node", Panel: "https://panel.example.com", Target: "node_id=1"},
		{ID: "machine-2", Mode: "machine", Panel: "https://panel.example.com", Target: "machine_id=2"},
	}
	legacyConfigs := []string{"/etc/xboard-node/5/config.yml"}
	units := []string{"xboard-node.service", "xboard-node@.service", "xboard-node@5.service"}

	lines := formatUninstallPreviewLines(
		"active",
		units,
		func(u string) string { return "active" },
		rows,
		legacyConfigs,
	)
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"service: active",
		"legacy:  xboard-node@5.service (active)",
		"instance: node-1 (mode=node, panel=https://panel.example.com, node_id=1)",
		"instance: machine-2 (mode=machine, panel=https://panel.example.com, machine_id=2)",
		"legacy-config: /etc/xboard-node/5/config.yml",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("preview missing %q:\n%s", want, joined)
		}
	}
}

func TestParseEnvLine(t *testing.T) {
	cases := []struct {
		raw  string
		k, v string
		ok   bool
	}{
		{raw: "# comment", ok: false},
		{raw: "PLAIN_KEY=abc123", k: "PLAIN_KEY", v: "abc123", ok: true},
		{raw: `QUOTED_KEY="has$dollar&amp"`, k: "QUOTED_KEY", v: "has$dollar&amp", ok: true},
		{raw: `SINGLE_KEY='single$val'`, k: "SINGLE_KEY", v: "single$val", ok: true},
		{raw: "export EXPORTED_KEY=exported_val\r", k: "EXPORTED_KEY", v: "exported_val", ok: true},
		{raw: "", ok: false},
	}
	for _, tc := range cases {
		k, v, ok := parseEnvLine(tc.raw)
		if ok != tc.ok || k != tc.k || v != tc.v {
			t.Errorf("parseEnvLine(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.raw, k, v, ok, tc.k, tc.v, tc.ok)
		}
	}
}

func TestResolveHealthPortFromConfig(t *testing.T) {
	dir := t.TempDir()

	// Top-level health_port when instances don't specify one.
	topPath := filepath.Join(dir, "top.yml")
	if err := os.WriteFile(topPath, []byte("health_port: 65531\ninstances:\n  - panel:\n      url: https://p.example.com\n      node_id: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if port, ok := resolveHealthPortFromConfig(topPath); !ok || port != 65531 {
		t.Fatalf("resolveHealthPortFromConfig(top) = (%d, %v), want (65531, true)", port, ok)
	}

	// Instance-level overrides top-level.
	instPath := filepath.Join(dir, "inst.yml")
	if err := os.WriteFile(instPath, []byte("health_port: 65531\ninstances:\n  - health_port: 65532\n    panel:\n      url: https://p.example.com\n      node_id: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if port, ok := resolveHealthPortFromConfig(instPath); !ok || port != 65532 {
		t.Fatalf("resolveHealthPortFromConfig(inst) = (%d, %v), want (65532, true)", port, ok)
	}

	// Explicitly disabled (0).
	disabledPath := filepath.Join(dir, "disabled.yml")
	if err := os.WriteFile(disabledPath, []byte("health_port: 0\npanel:\n  url: https://p.example.com\n  node_id: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if port, ok := resolveHealthPortFromConfig(disabledPath); !ok || port != 0 {
		t.Fatalf("resolveHealthPortFromConfig(disabled) = (%d, %v), want (0, true)", port, ok)
	}
}

func TestCollectRowsFromConfigPathWithoutTokenEnv(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")
	content := `instances:
  - id: node-inst
    panel:
      url: https://panel.example.com
      token_env: UNSET_NODE_TOKEN_FOR_TEST
      node_id: 7
    kernel:
      type: xray
  - id: machine-inst
    panel:
      url: https://panel.example.com
    machine:
      machine_id: 3
      token_env: UNSET_MACHINE_TOKEN_FOR_TEST
    kernel:
      type: xray
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	rows, err := collectRowsFromConfigPath(cfgPath)
	if err != nil {
		t.Fatalf("collectRowsFromConfigPath() error = %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("len(rows) = %d, want 2", len(rows))
	}
	if rows[0].ID != "machine-inst" || rows[0].Mode != "machine" || rows[0].Target != "machine_id=3" {
		t.Errorf("unexpected machine row: %+v", rows[0])
	}
	if rows[1].ID != "node-inst" || rows[1].Mode != "node" || rows[1].Target != "node_id=7" {
		t.Errorf("unexpected node row: %+v", rows[1])
	}
}

func TestCollectCustomCleanupPathsIncludesMultiNodeOverrides(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")
	content := `kernel:
  custom_config: /opt/xboard-node-custom.json
instances:
  - panel:
      url: https://panel.example.com
    nodes:
      - node_id: 1
        kernel:
          config_dir: /opt/xboard-node-n1
          geo_data_dir: /srv/xboard-node-geo
          custom_config: /opt/xboard-node-node1.json
        cert:
          cert_dir: /var/xboard-node-certs
      - node_id: 2
        kernel:
          config_dir: /opt/unrelated-dir
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	paths := collectCustomCleanupPaths(cfgPath)
	joined := strings.Join(paths, ",")
	for _, want := range []string{
		"/opt/xboard-node-custom.json",
		"/opt/xboard-node-n1",
		"/srv/xboard-node-geo",
		"/opt/xboard-node-node1.json",
		"/var/xboard-node-certs",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in custom cleanup paths, got %v", want, paths)
		}
	}
	if strings.Contains(joined, "/opt/unrelated-dir") {
		t.Errorf("did not expect unrelated dir in cleanup paths, got %v", paths)
	}
}

func TestDiscoverLegacyNodeConfigs(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"1/config.yml",
		"2/config.yml",
		"backups/20260101/config.yml",
		"instances/abc/config.yml",
	} {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("panel:\n  url: https://p.example.com\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	got := discoverLegacyNodeConfigs(root)
	if len(got) != 2 {
		t.Fatalf("discoverLegacyNodeConfigs() = %v, want 2 legacy configs", got)
	}
}

func TestRunConfigInitAvoidsHealthPortConflictAndDefaultsWarning(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")
	credPath := filepath.Join(dir, "credentials.env")
	metaPath := filepath.Join(dir, "install-meta.json")

	// First install Node mode with health_port 65530.
	err := runConfigInit([]string{
		"--mode", "node",
		"--panel-url", "https://panel.example.com",
		"--node-id", "1",
		"--node-type", "VLESS",
		"--token", "tok1",
		"--health-port", "65530",
		"--output", cfgPath,
		"--credentials-out", credPath,
		"--meta", metaPath,
		"--install-root", dir,
	})
	if err != nil {
		t.Fatalf("first runConfigInit(node) error = %v", err)
	}

	// Append Machine mode with same default health_port 65530.
	err = runConfigInit([]string{
		"--config", cfgPath,
		"--credentials-in", credPath,
		"--mode", "machine",
		"--panel-url", "https://panel.example.com",
		"--machine-id", "1",
		"--token", "tok2",
		"--health-port", "65530",
		"--output", cfgPath,
		"--credentials-out", credPath,
		"--meta", metaPath,
		"--install-root", dir,
	})
	if err != nil {
		t.Fatalf("second runConfigInit(machine) error = %v", err)
	}

	root, err := loadWritableRootConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadWritableRootConfig() error = %v", err)
	}
	if len(root.Instances) != 2 {
		t.Fatalf("len(Instances) = %d, want 2", len(root.Instances))
	}
	if root.Instances[0].HealthPort != 65530 || root.Instances[1].HealthPort != 0 {
		t.Fatalf("HealthPorts = (%d, %d), want (65530, 0)", root.Instances[0].HealthPort, root.Instances[1].HealthPort)
	}
	if root.Instances[0].Panel.NodeType != "vless" {
		t.Fatalf("NodeType = %q, want vless", root.Instances[0].Panel.NodeType)
	}
	if root.Instances[0].Kernel.LogLevel != "warning" || root.Instances[1].Kernel.LogLevel != "warning" {
		t.Fatalf("Kernel.LogLevel = (%q, %q), want (warning, warning)", root.Instances[0].Kernel.LogLevel, root.Instances[1].Kernel.LogLevel)
	}
}

func TestRunConfigInitRejectsUnsupportedNodeTypeAndKernel(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")

	if err := runConfigInit([]string{
		"--mode", "node",
		"--panel-url", "https://panel.example.com",
		"--node-id", "1",
		"--node-type", "vmess",
		"--output", cfgPath,
	}); err == nil {
		t.Fatal("expected error for unsupported --node-type vmess")
	}

	if err := runConfigInit([]string{
		"--mode", "node",
		"--panel-url", "https://panel.example.com",
		"--node-id", "1",
		"--kernel", "singbox",
		"--output", cfgPath,
	}); err == nil {
		t.Fatal("expected error for unsupported --kernel singbox")
	}
}

func TestBuildJournalctlXrayArgsAndExtractXrayLogLines(t *testing.T) {
	grepArgs := buildJournalctlXrayArgs([]string{"xboard-node.service", "xboard-node@1.service"}, 20, true)
	joinedGrep := strings.Join(grepArgs, " ")
	for _, want := range []string{"-u xboard-node.service", "-u xboard-node@1.service", "-o cat", "-g " + xrayLogLinePattern, "-n 20"} {
		if !strings.Contains(joinedGrep, want) {
			t.Errorf("grep args %q missing %q", joinedGrep, want)
		}
	}

	fbArgs := buildJournalctlXrayArgs([]string{"xboard-node@1.service"}, fallbackJournalLines, false)
	joinedFB := strings.Join(fbArgs, " ")
	if strings.Contains(joinedFB, "-g ") {
		t.Errorf("fallback args %q should not contain -g", joinedFB)
	}
	if !strings.Contains(joinedFB, "-u xboard-node@1.service") || !strings.Contains(joinedFB, "-n 5000") {
		t.Errorf("unexpected fallback args: %q", joinedFB)
	}

	raw := strings.Join([]string{
		"-- Boot abcdef --",
		"22:00:00.100 INFO [core] report pushed",
		"2026/12/15 22:00:01 [Warning] core: Xray 26.11.9 started",
		"2026/12/15 22:00:02 from 1.2.3.4:1000 accepted tcp:example.com:443 [direct]",
		"2026/12/15 22:00:03 from 1.2.3.4:1001 accepted tcp:example.org:443 [direct]",
		"-- No entries --",
	}, "\n")
	got := extractXrayLogLines(raw, 2)
	if len(got) != 2 {
		t.Fatalf("extractXrayLogLines() len = %d, want 2 (%v)", len(got), got)
	}
	if !strings.Contains(got[0], "22:00:02") || !strings.Contains(got[1], "22:00:03") {
		t.Errorf("expected latest 2 xray lines, got %v", got)
	}
}

func TestCollectStatusJournalUnits(t *testing.T) {
	if got := collectStatusJournalUnits(true, nil); len(got) != 1 || got[0] != serviceName {
		t.Errorf("standard only = %v, want [%s]", got, serviceName)
	}
	if got := collectStatusJournalUnits(false, []string{"xboard-node@1.service", "xboard-node@2.service"}); len(got) != 2 || got[0] != "xboard-node@1.service" || got[1] != "xboard-node@2.service" {
		t.Errorf("legacy only = %v, want [xboard-node@1.service xboard-node@2.service]", got)
	}
	if got := collectStatusJournalUnits(true, []string{"xboard-node@1.service"}); len(got) != 2 || got[0] != serviceName || got[1] != "xboard-node@1.service" {
		t.Errorf("mixed = %v, want [%s xboard-node@1.service]", got, serviceName)
	}
	if got := collectStatusJournalUnits(false, nil); len(got) != 1 || got[0] != serviceName {
		t.Errorf("empty fallback = %v, want [%s]", got, serviceName)
	}
}

func TestWriteInstallMetaVersionedMultiNode(t *testing.T) {
	dir := t.TempDir()
	metaPath := filepath.Join(dir, "install-meta.json")
	root := &config.RootConfig{
		Instances: []config.Config{
			{
				InstanceID: "multi-node-1",
				Panel:      config.PanelConfig{URL: "https://panel.example.com"},
				Nodes: []config.NodeEntry{
					{NodeID: 10},
					{NodeID: 20},
				},
				HealthPort: 65530,
			},
			{
				InstanceID: "machine-3",
				Panel:      config.PanelConfig{URL: "https://panel.example.com"},
				Machine:    &config.MachineConfig{MachineID: 3},
			},
		},
	}

	if err := writeInstallMetaVersioned(metaPath, root, "v1.0.2", "multi-node-1"); err != nil {
		t.Fatalf("writeInstallMetaVersioned() error = %v", err)
	}
	meta, err := loadInstallMeta(metaPath)
	if err != nil {
		t.Fatalf("loadInstallMeta() error = %v", err)
	}
	if len(meta.Instances) != 2 {
		t.Fatalf("len(meta.Instances) = %d, want 2", len(meta.Instances))
	}
	multi := meta.Instances[0]
	if len(multi.NodeIDs) != 2 || multi.NodeIDs[0] != 10 || multi.NodeIDs[1] != 20 {
		t.Fatalf("multi.NodeIDs = %v, want [10 20]", multi.NodeIDs)
	}
	if got := formatTargetWithNodes(multi.NodeID, multi.NodeIDs, multi.MachineID); got != "node_ids=10,20" {
		t.Errorf("formatTargetWithNodes(multi) = %q, want node_ids=10,20", got)
	}
	mach := meta.Instances[1]
	if mach.MachineID == nil || *mach.MachineID != 3 || len(mach.NodeIDs) != 0 {
		t.Fatalf("unexpected machine summary: %+v", mach)
	}
	if got := formatTargetWithNodes(mach.NodeID, mach.NodeIDs, mach.MachineID); got != "machine_id=3" {
		t.Errorf("formatTargetWithNodes(machine) = %q, want machine_id=3", got)
	}
}

func TestPermissionCheck(t *testing.T) {
	if !isPermissionDenied(fmt.Errorf("wrapped: %w", os.ErrPermission)) {
		t.Error("expected wrapped os.ErrPermission to be detected")
	}
	if isPermissionDenied(os.ErrNotExist) || isPermissionDenied(nil) {
		t.Error("non-permission error should not match isPermissionDenied")
	}
}

func TestParseStatusArgs(t *testing.T) {
	if n, err := parseStatusArgs(nil); err != nil || n != defaultXrayLogLines {
		t.Fatalf("default = (%d, %v), want (%d, nil)", n, err, defaultXrayLogLines)
	}
	if n, err := parseStatusArgs([]string{"-n", "50"}); err != nil || n != 50 {
		t.Fatalf("-n 50 = (%d, %v), want (50, nil)", n, err)
	}
	if n, err := parseStatusArgs([]string{"--lines=100"}); err != nil || n != 100 {
		t.Fatalf("--lines=100 = (%d, %v), want (100, nil)", n, err)
	}
	for _, bad := range [][]string{{"-n"}, {"-n", "0"}, {"-n", "-5"}, {"-n", "abc"}, {"--unknown"}} {
		if _, err := parseStatusArgs(bad); err == nil {
			t.Errorf("parseStatusArgs(%v) expected error", bad)
		}
	}
}

func TestStatusFallbackServiceLogsLogic(t *testing.T) {
	if !shouldShowFallbackServiceLogs(nil, false) {
		t.Error("expected fallback logs when xray logs are empty")
	}
	if shouldShowFallbackServiceLogs([]string{"2026/12/15 22:00:00 ok"}, false) {
		t.Error("did not expect fallback logs when xray logs exist and service is healthy")
	}
	if !shouldShowFallbackServiceLogs([]string{"2026/12/15 22:00:00 ok"}, true) {
		t.Error("expected fallback logs when service is unhealthy")
	}

	raw := strings.Join([]string{
		"-- Boot 1234 --",
		"Hint: You are currently not seeing messages from other users and the system.",
		"22:00:00.100 INFO [core] starting node instance",
		"22:00:01.200 ERROR [core] panel auth failed (HTTP 401)",
		"-- No entries --",
	}, "\n")
	lines := extractRecentServiceLogLines(raw, 5)
	if len(lines) != 2 || !strings.Contains(lines[1], "panel auth failed") {
		t.Fatalf("unexpected fallback lines: %v", lines)
	}
}

func TestNormalizeVersionString(t *testing.T) {
	verCases := map[string]string{
		"xboard-node v1.0.3 (built 2026-12-15T00:00:00Z)": "v1.0.3",
		"xbctl dev (built unknown)":                       "dev",
		"v1.0.2":                                          "v1.0.2",
		"":                                                "unknown",
	}
	for in, want := range verCases {
		if got := normalizeVersionString(in); got != want {
			t.Errorf("normalizeVersionString(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCollectSystemdCleanupTargetsInExpandsWantsNewTmpAndDropInSymlink(t *testing.T) {
	root := t.TempDir()
	etcDir := filepath.Join(root, "etc")
	runDir := filepath.Join(root, "run")
	externalDir := filepath.Join(root, "external-target")
	for _, d := range []string{
		filepath.Join(etcDir, "multi-user.target.wants"),
		filepath.Join(etcDir, "network-online.target.wants"),
		filepath.Join(etcDir, "custom.target.requires"),
		filepath.Join(etcDir, "xboard-node.service.d"),
		filepath.Join(etcDir, "xboard-node@1.service.d"),
		runDir,
		externalDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		filepath.Join(etcDir, "xboard-node.service"),
		filepath.Join(etcDir, "xboard-node.service.bak"),
		filepath.Join(etcDir, "xboard-node.service.new"),
		filepath.Join(etcDir, ".xboard-node.service.tmp-12345"),
		filepath.Join(etcDir, "multi-user.target.wants", "xboard-node.service"),
		filepath.Join(etcDir, "network-online.target.wants", "xboard-node@1.service"),
		filepath.Join(etcDir, "custom.target.requires", "xboard-node.service"),
		filepath.Join(runDir, "xboard-node@2.service"),
		filepath.Join(etcDir, "nginx.service"),
	} {
		if err := os.WriteFile(f, []byte("unit"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	dropInSymlink := filepath.Join(etcDir, "xboard-node@2.service.d")
	symlinkCreated := os.Symlink(externalDir, dropInSymlink) == nil

	files, dirs := collectSystemdCleanupTargetsIn([]string{etcDir, runDir})
	joinedFiles := strings.Join(files, "\n")
	joinedDirs := strings.Join(dirs, "\n")

	wantFileCount := 8
	if symlinkCreated {
		wantFileCount++
	}
	if len(files) != wantFileCount {
		t.Fatalf("len(files) = %d, want %d:\n%s", len(files), wantFileCount, joinedFiles)
	}
	for _, want := range []string{
		"xboard-node.service.new",
		".xboard-node.service.tmp-12345",
	} {
		if !strings.Contains(joinedFiles, want) {
			t.Errorf("expected %q in cleanup files:\n%s", want, joinedFiles)
		}
	}
	if symlinkCreated {
		if !strings.Contains(joinedFiles, "xboard-node@2.service.d") {
			t.Errorf("expected drop-in symlink in cleanup files:\n%s", joinedFiles)
		}
		if strings.Contains(joinedDirs, "xboard-node@2.service.d") {
			t.Errorf("drop-in symlink should not be placed in recursive dirs:\n%s", joinedDirs)
		}
	}
	if strings.Contains(joinedFiles, "nginx.service") {
		t.Errorf("unexpected unrelated unit in cleanup targets:\n%s", joinedFiles)
	}
	if len(dirs) != 2 || !strings.Contains(joinedDirs, "xboard-node.service.d") || !strings.Contains(joinedDirs, "xboard-node@1.service.d") {
		t.Fatalf("unexpected drop-in dirs: %v", dirs)
	}
}

func TestIsSafeSelfExecutablePath(t *testing.T) {
	if !isSafeSelfExecutablePath(filepath.Join(t.TempDir(), "xbctl")) {
		t.Error("expected absolute xbctl path to be accepted")
	}
	if isSafeSelfExecutablePath(filepath.Join(t.TempDir(), "other")) {
		t.Error("expected non-xbctl basename to be rejected")
	}
	if isSafeSelfExecutablePath("xbctl") {
		t.Error("expected relative path to be rejected")
	}
}

func TestIsXboardNodeProcess(t *testing.T) {
	matchedCases := []struct {
		comm string
		exe  string
	}{
		{comm: "xboard-node\n", exe: ""},
		{comm: "xboard-node-lin\n", exe: ""},
		{comm: "other", exe: "/usr/local/bin/xboard-node"},
		{comm: "other", exe: "/usr/local/bin/xboard-node (deleted)"},
		{comm: "other", exe: "/tmp/xboard-node-linux-amd64"},
		{comm: "other", exe: "/opt/xboard-node-linux-arm64 (deleted)"},
	}
	for _, tc := range matchedCases {
		if !isXboardNodeProcess(tc.comm, tc.exe) {
			t.Errorf("isXboardNodeProcess(%q, %q) = false, want true", tc.comm, tc.exe)
		}
	}

	unmatchedCases := []struct {
		comm string
		exe  string
	}{
		{comm: "", exe: ""},
		{comm: "xbctl", exe: "/usr/local/bin/xbctl"},
		{comm: "nginx", exe: "/usr/sbin/nginx"},
		{comm: "xboard", exe: "/usr/local/bin/xboard"},
	}
	for _, tc := range unmatchedCases {
		if isXboardNodeProcess(tc.comm, tc.exe) {
			t.Errorf("isXboardNodeProcess(%q, %q) = true, want false", tc.comm, tc.exe)
		}
	}
}

func TestPromptUninstallConfirmation_NonTTYFallbackAndError(t *testing.T) {
	dir := t.TempDir()

	// Non-TTY stdin without /dev/tty must return an explicit error instead of
	// silently treating EOF as user cancellation.
	emptyPipe, err := os.CreateTemp(dir, "empty-stdin-*")
	if err != nil {
		t.Fatal(err)
	}
	defer emptyPipe.Close()

	var out bytes.Buffer
	confirmed, err := promptUninstallConfirmation(emptyPipe, func() (*os.File, error) {
		return nil, os.ErrNotExist
	}, &out)
	if !errors.Is(err, errNoInteractiveTTY) {
		t.Fatalf("expected errNoInteractiveTTY when no TTY available, got confirmed=%v err=%v", confirmed, err)
	}
	if confirmed {
		t.Fatal("expected confirmed=false on errNoInteractiveTTY")
	}

	// Non-TTY stdin WITH /dev/tty fallback returning "y\n" must confirm.
	ttyYesPath := filepath.Join(dir, "tty-yes")
	if err := os.WriteFile(ttyYesPath, []byte("y\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	confirmed, err = promptUninstallConfirmation(emptyPipe, func() (*os.File, error) {
		return os.Open(ttyYesPath)
	}, &out)
	if err != nil {
		t.Fatalf("unexpected error with tty fallback (yes): %v", err)
	}
	if !confirmed {
		t.Fatal("expected confirmed=true when fallback tty returns 'y'")
	}

	// Non-TTY stdin WITH /dev/tty fallback returning "n\n" must cleanly cancel.
	ttyNoPath := filepath.Join(dir, "tty-no")
	if err := os.WriteFile(ttyNoPath, []byte("n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	confirmed, err = promptUninstallConfirmation(emptyPipe, func() (*os.File, error) {
		return os.Open(ttyNoPath)
	}, &out)
	if err != nil {
		t.Fatalf("unexpected error with tty fallback (no): %v", err)
	}
	if confirmed {
		t.Fatal("expected confirmed=false when fallback tty returns 'n'")
	}
}

func TestRunMenuFrom_ReadsExitCleanly(t *testing.T) {
	var out bytes.Buffer
	if err := runMenuFrom(strings.NewReader("0\n"), &out); err != nil {
		t.Fatalf("runMenuFrom(0) error = %v", err)
	}
	menuText := out.String()
	for _, want := range []string{
		"1. 查看当前 Xboard-Node 状态及最新 xray 日志",
		"2. 彻底完全删除 Xboard-Node",
		"3. 重启 Xboard-Node",
		"0. 退出",
	} {
		if !strings.Contains(menuText, want) {
			t.Errorf("menu output missing %q:\n%s", want, menuText)
		}
	}
}
