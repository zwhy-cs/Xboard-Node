package main

import (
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
				LogLevel:       "warn",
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
	for _, cmd := range []string{"list", "bind", "bind-node", "bind-machine", "service", "logs", "start", "stop"} {
		if err := run([]string{cmd}); err == nil {
			t.Errorf("expected removed command %q to return error", cmd)
		}
	}
	if err := run([]string{"help"}); err != nil {
		t.Errorf("help command returned error: %v", err)
	}
	if err := run([]string{"version"}); err != nil {
		t.Errorf("version command returned error: %v", err)
	}
}

func TestMigrateLegacyKernelConfigPreservesCommentsIDsAndModes(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")

	raw := `# Top-level comment should survive migration
health_port: 65530
ws:
  backoff_max: 120
instances:
  - id: custom-node-1
    panel:
      url: https://panel.example.com
      token_env: INSTANCE_NODE_API_KEY
      node_id: 1
    kernel:
      type: singbox # legacy default
      config_dir: /etc/xboard-node/instances/custom-node-1
    log:
      level: info
      output: stdout
  - id: custom-machine-2
    panel:
      url: https://panel.example.com
    machine:
      machine_id: 2
      token_env: INSTANCE_MACHINE_TOKEN
    node:
      track_interval: 15
    kernel:
      type: auto
      config_dir: /etc/xboard-node/instances/custom-machine-2
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	bak, err := migrateLegacyKernelConfig(cfgPath)
	if err != nil {
		t.Fatalf("migrateLegacyKernelConfig() error = %v", err)
	}
	if bak == "" {
		t.Fatal("expected backup file to be created on migration")
	}
	defer os.Remove(bak)

	updatedBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read migrated config: %v", err)
	}
	updated := string(updatedBytes)
	if !strings.Contains(updated, "# Top-level comment should survive migration") {
		t.Errorf("expected top-level comment preserved, got:\n%s", updated)
	}
	if !strings.Contains(updated, "id: custom-node-1") || !strings.Contains(updated, "id: custom-machine-2") {
		t.Errorf("expected instance IDs preserved, got:\n%s", updated)
	}
	if !strings.Contains(updated, "backoff_max: 120") || !strings.Contains(updated, "track_interval: 15") {
		t.Errorf("expected ws and machine node settings preserved, got:\n%s", updated)
	}
	if strings.Contains(updated, "singbox") || strings.Contains(updated, "type: auto") {
		t.Errorf("expected legacy kernel types replaced with xray, got:\n%s", updated)
	}

	// Second call must be a no-op.
	bak2, err := migrateLegacyKernelConfig(cfgPath)
	if err != nil {
		t.Fatalf("second migrateLegacyKernelConfig() error = %v", err)
	}
	if bak2 != "" {
		t.Fatalf("expected second migration to be no-op, got backup %q", bak2)
	}
}

func TestParseEnvLineAndLoadEnvFile(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "credentials.env")
	content := strings.Join([]string{
		"# comment",
		"PLAIN_KEY=abc123",
		`QUOTED_KEY="has$dollar&amp"`,
		`SINGLE_KEY='single$val'`,
		"export EXPORTED_KEY=exported_val\r",
		"",
	}, "\n")
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	env := loadEnvFile(envPath)
	got := make(map[string]string)
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			got[k] = v
		}
	}
	want := map[string]string{
		"PLAIN_KEY":    "abc123",
		"QUOTED_KEY":   "has$dollar&amp",
		"SINGLE_KEY":   "single$val",
		"EXPORTED_KEY": "exported_val",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("env[%q] = %q, want %q", k, got[k], w)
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
	content := `instances:
  - panel:
      url: https://panel.example.com
    nodes:
      - node_id: 1
        kernel:
          config_dir: /opt/xboard-node-n1
          geo_data_dir: /srv/xboard-node-geo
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
	for _, want := range []string{"/opt/xboard-node-n1", "/srv/xboard-node-geo", "/var/xboard-node-certs"} {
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

func TestParseUpgradeArgs(t *testing.T) {
	if v, err := parseUpgradeArgs(nil); err != nil || v != "latest" {
		t.Fatalf("default = (%q, %v), want (latest, nil)", v, err)
	}
	if v, err := parseUpgradeArgs([]string{"--version", "v1.2.3"}); err != nil || v != "v1.2.3" {
		t.Fatalf("--version space = (%q, %v), want (v1.2.3, nil)", v, err)
	}
	if v, err := parseUpgradeArgs([]string{"--version=dev"}); err != nil || v != "dev" {
		t.Fatalf("--version= = (%q, %v), want (dev, nil)", v, err)
	}
	if _, err := parseUpgradeArgs([]string{"--version"}); err == nil {
		t.Fatal("expected error for missing --version value")
	}
	if _, err := parseUpgradeArgs([]string{"--unknown"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}
}

func TestRunConfigInitAvoidsHealthPortConflict(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")
	credPath := filepath.Join(dir, "credentials.env")
	metaPath := filepath.Join(dir, "install-meta.json")

	// First install Node mode with health_port 65530.
	err := runConfigInit([]string{
		"--mode", "node",
		"--panel-url", "https://panel.example.com",
		"--node-id", "1",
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

func TestResolveInstallScriptURLAndPermissionCheck(t *testing.T) {
	if got := resolveInstallScriptURL("latest"); got != installScriptRawBase+"/dev/install.sh" {
		t.Errorf("latest URL = %q", got)
	}
	if got := resolveInstallScriptURL(""); got != installScriptRawBase+"/dev/install.sh" {
		t.Errorf("empty URL = %q", got)
	}
	if got := resolveInstallScriptURL("v1.0.2"); got != installScriptRawBase+"/v1.0.2/install.sh" {
		t.Errorf("tag URL = %q", got)
	}
	if !isPermissionDenied(fmt.Errorf("wrapped: %w", os.ErrPermission)) {
		t.Error("expected wrapped os.ErrPermission to be detected")
	}
	if isPermissionDenied(os.ErrNotExist) || isPermissionDenied(nil) {
		t.Error("non-permission error should not match isPermissionDenied")
	}
}
