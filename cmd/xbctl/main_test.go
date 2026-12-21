package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cedar2025/xboard-node/internal/config"
)

func TestRunConfigInit_NodeAndMachineMerge(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")
	credPath := filepath.Join(dir, "credentials.env")

	// 1. Initialize Node mode
	if err := runConfigInit([]string{
		"--mode", "node",
		"--panel-url", "https://panel.example.com",
		"--node-id", "1",
		"--token", "node-tok",
		"--health-port", "65530",
		"--output", cfgPath,
		"--credentials-out", credPath,
		"--install-root", dir,
	}); err != nil {
		t.Fatalf("runConfigInit(node): %v", err)
	}

	// 2. Merge Machine mode into the same config without health_port conflict
	if err := runConfigInit([]string{
		"--mode", "machine",
		"--panel-url", "https://panel.example.com",
		"--machine-id", "2",
		"--token", "machine-tok",
		"--health-port", "65530",
		"--config", cfgPath,
		"--credentials-in", credPath,
		"--output", cfgPath,
		"--credentials-out", credPath,
		"--install-root", dir,
	}); err != nil {
		t.Fatalf("runConfigInit(machine): %v", err)
	}

	// Parse credentials into env so config.LoadRoot validates cleanly
	credBytes, err := os.ReadFile(credPath)
	if err != nil {
		t.Fatalf("read credentials: %v", err)
	}
	for _, line := range strings.Split(string(credBytes), "\n") {
		if k, v, ok := parseEnvLine(line); ok {
			t.Setenv(k, v)
		}
	}

	root, err := config.LoadRoot(cfgPath)
	if err != nil {
		t.Fatalf("LoadRoot: %v", err)
	}
	instances, err := root.NormalizeInstances()
	if err != nil {
		t.Fatalf("NormalizeInstances: %v", err)
	}
	if err := config.ValidateStartupLayout(instances); err != nil {
		t.Fatalf("ValidateStartupLayout: %v", err)
	}
	if len(instances) != 2 {
		t.Fatalf("instances count = %d, want 2", len(instances))
	}
	if instances[0].HealthPort != 65530 || instances[1].HealthPort != 0 {
		t.Fatalf("health ports = (%d, %d), want (65530, 0)", instances[0].HealthPort, instances[1].HealthPort)
	}
	port, err := resolveHealthPort(cfgPath)
	if err != nil || port != 65530 {
		t.Fatalf("resolveHealthPort = (%d, %v), want (65530, nil)", port, err)
	}
}

func TestRunConfigInit_RejectsUnsupportedNodeType(t *testing.T) {
	dir := t.TempDir()
	err := runConfigInit([]string{
		"--mode", "node",
		"--panel-url", "https://panel.example.com",
		"--node-id", "1",
		"--node-type", "vmess",
		"--output", filepath.Join(dir, "config.yml"),
	})
	if err == nil {
		t.Fatal("expected error for unsupported --node-type vmess")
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
	if _, err := parseStatusArgs([]string{"-n", "0"}); err == nil {
		t.Fatal("expected error for -n 0")
	}
	if _, err := parseStatusArgs([]string{"--bad"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}
}

func TestExtractXrayLogLines(t *testing.T) {
	raw := strings.Join([]string{
		"12:00:01.100 INFO [core] starting node",
		"2026/12/16 12:00:02.123456 [Warning] xray warning 1",
		"2026/12/16 12:00:03.654321 [Warning] xray warning 2",
		"2026/12/16 12:00:04.000000 [Warning] xray warning 3",
	}, "\n")
	lines := extractXrayLogLines(raw, 2)
	if len(lines) != 2 || !strings.Contains(lines[0], "warning 2") || !strings.Contains(lines[1], "warning 3") {
		t.Fatalf("unexpected xray log lines: %#v", lines)
	}
}

func TestMenuDispatch(t *testing.T) {
	var called string
	for choice, want := range map[string]string{"1": "status", "2": "uninstall", "3": "restart", "0": ""} {
		called = ""
		err := dispatchMenuChoice(choice,
			func() error { called = "status"; return nil },
			func() error { called = "uninstall"; return nil },
			func() error { called = "restart"; return nil },
		)
		if err != nil || called != want {
			t.Fatalf("choice %q => (%q, %v), want (%q, nil)", choice, called, err, want)
		}
	}
	if err := dispatchMenuChoice("9", nil, nil, nil); err == nil {
		t.Fatal("expected error for invalid menu choice")
	}
}

func TestReadUninstallConfirmation(t *testing.T) {
	var out bytes.Buffer
	ok, err := readUninstallConfirmation(strings.NewReader("y\n"), &out)
	if err != nil || !ok {
		t.Fatalf("y => (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = readUninstallConfirmation(strings.NewReader("n\n"), &out)
	if err != nil || ok {
		t.Fatalf("n => (%v, %v), want (false, nil)", ok, err)
	}
}

func TestCollectSystemdCleanupTargets(t *testing.T) {
	base := t.TempDir()
	wants := filepath.Join(base, "multi-user.target.wants")
	dropIn := filepath.Join(base, "xboard-node.service.d")
	if err := os.MkdirAll(wants, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dropIn, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		filepath.Join(base, "xboard-node.service"),
		filepath.Join(base, "xboard-node@.service"),
		filepath.Join(base, "xboard-node@1.service"),
		filepath.Join(base, ".xboard-node.service.tmp-123"),
		filepath.Join(wants, "xboard-node.service"),
		filepath.Join(base, "unrelated.service"),
	} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	files, dirs := collectSystemdCleanupTargets([]string{base})
	if len(files) != 5 {
		t.Fatalf("files = %v, want 5 xboard-node unit files", files)
	}
	if len(dirs) != 1 || dirs[0] != dropIn {
		t.Fatalf("dirs = %v, want [%s]", dirs, dropIn)
	}
	for _, f := range files {
		if strings.Contains(f, "unrelated.service") {
			t.Fatalf("unrelated unit must never be included: %s", f)
		}
	}
}

func TestVerifyUninstallCleanReportsBackupsAndTempFiles(t *testing.T) {
	base := t.TempDir()
	var paths, want []string
	for _, name := range []string{
		"xboard-node.service.bak", "xboard-node@1.service.new", ".xboard-node.service.tmp-123",
		"xboard-node.bak", "xbctl.new", ".xbctl.new",
	} {
		p := filepath.Join(base, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(name, ".service") {
			want = append(want, "systemd file: "+p)
		} else {
			paths = append(paths, p)
			want = append(want, "path: "+p)
		}
	}
	got := verifyUninstallClean([]string{base}, paths)
	for _, item := range want {
		if !slices.Contains(got, item) {
			t.Errorf("missing %q in residuals %v", item, got)
		}
	}
}

func TestIsXboardNodeProcess(t *testing.T) {
	if !isXboardNodeProcess("xboard-node\n", "") {
		t.Fatal("expected xboard-node comm to match")
	}
	if !isXboardNodeProcess("other", "/usr/local/bin/xboard-node (deleted)") {
		t.Fatal("expected deleted xboard-node exe to match")
	}
	if isXboardNodeProcess("xbctl", "/usr/local/bin/xbctl") {
		t.Fatal("xbctl must not match xboard-node process")
	}
}
