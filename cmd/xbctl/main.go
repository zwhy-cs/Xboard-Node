package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"golang.org/x/term"
	"gopkg.in/yaml.v3"
)

const (
	defaultConfigPath      = "/etc/xboard-node/config.yml"
	defaultMetaPath        = "/etc/xboard-node/install-meta.json"
	defaultCredentialsPath = "/etc/xboard-node/credentials.env"
	defaultBinaryPath      = "/usr/local/bin/xboard-node"
	defaultCLIPath         = "/usr/local/bin/xbctl"
	serviceName             = "xboard-node.service"
	serviceFilePath         = "/etc/systemd/system/xboard-node.service"
	serviceDropInDir        = "/etc/systemd/system/xboard-node.service.d"
	templateServiceName     = "xboard-node@.service"
	templateServiceFilePath = "/etc/systemd/system/xboard-node@.service"
	defaultInstallRoot       = "/etc/xboard-node"
	defaultInstallerCopyPath = "/etc/xboard-node/install.sh"
	downloadBase             = "https://github.com/zwhy-cs/Xboard-Node/releases"
	installScriptRawBase     = "https://raw.githubusercontent.com/zwhy-cs/Xboard-Node"
	defaultXrayLogLines      = 20
	fallbackJournalLines     = 5000
	xrayLogLinePattern       = `^[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}`
)

var (
	errHTTPNotFound = errors.New("HTTP 404 not found")
)

var (
	version   = "dev"
	buildTime = "unknown"
)

type instanceRow struct {
	ID      string `json:"id"`
	Mode    string `json:"mode"`
	Panel   string `json:"panel"`
	Target  string `json:"target"`
	Service string `json:"service"`
	Health  string `json:"health"`
}

type fileRootConfig struct {
	Log        *fileLogConfig     `yaml:"log,omitempty"`
	Kernel     *fileKernelConfig  `yaml:"kernel,omitempty"`
	Node       *fileNodeConfig    `yaml:"node,omitempty"`
	WS         *config.WSConfig   `yaml:"ws,omitempty"`
	Runtime    *fileRuntimeConfig `yaml:"runtime,omitempty"`
	Cert       *config.CertConfig `yaml:"cert,omitempty"`
	HealthPort int                `yaml:"health_port,omitempty"`
	Instances  []fileInstance     `yaml:"instances,omitempty"`
}

type fileInstance struct {
	ID         string             `yaml:"id,omitempty"`
	Panel      filePanelConfig    `yaml:"panel"`
	Node       *fileNodeConfig    `yaml:"node,omitempty"`
	Kernel     fileKernelConfig   `yaml:"kernel"`
	Log        fileLogConfig      `yaml:"log"`
	Runtime    *fileRuntimeConfig `yaml:"runtime,omitempty"`
	HealthPort int                `yaml:"health_port,omitempty"`
	Machine    *fileMachineConfig `yaml:"machine,omitempty"`
	Standalone map[string]any     `yaml:"standalone,omitempty"`
	Cert       *config.CertConfig `yaml:"cert,omitempty"`
	WS         *config.WSConfig   `yaml:"ws,omitempty"`
	Nodes      []config.NodeEntry `yaml:"nodes,omitempty"`
}

type filePanelConfig struct {
	URL      string `yaml:"url"`
	Token    string `yaml:"token,omitempty"`
	TokenEnv string `yaml:"token_env,omitempty"`
	NodeID   int    `yaml:"node_id,omitempty"`
	NodeType string `yaml:"node_type,omitempty"`
}

type fileMachineConfig struct {
	MachineID int    `yaml:"machine_id"`
	Token     string `yaml:"token,omitempty"`
	TokenEnv  string `yaml:"token_env,omitempty"`
}

type fileNodeConfig struct {
	PushInterval         int `yaml:"push_interval,omitempty"`
	PullInterval         int `yaml:"pull_interval,omitempty"`
	TrackInterval        int `yaml:"track_interval,omitempty"`
	DeviceReportInterval int `yaml:"device_report_interval,omitempty"`
}

type fileKernelConfig struct {
	Type         string           `yaml:"type,omitempty"`
	ConfigDir    string           `yaml:"config_dir,omitempty"`
	LogLevel     string           `yaml:"log_level,omitempty"`
	GeoDataDir   string           `yaml:"geo_data_dir,omitempty"`
	CustomConfig string           `yaml:"custom_config,omitempty"`
	CustomRoute  []map[string]any `yaml:"custom_route,omitempty"`
	CustomOut    []map[string]any `yaml:"custom_outbound,omitempty"`
}

type fileLogConfig struct {
	Level  string `yaml:"level,omitempty"`
	Output string `yaml:"output,omitempty"`
}

type fileRuntimeConfig struct {
	GoMemLimit  string `yaml:"gomemlimit,omitempty"`
	GoGCPercent int    `yaml:"gogc,omitempty"`
}

type instanceSummary struct {
	ID         string `json:"id"`
	PanelURL   string `json:"panel_url"`
	Mode       string `json:"mode"`
	NodeID     *int   `json:"node_id"`
	NodeIDs    []int  `json:"node_ids,omitempty"`
	MachineID  *int   `json:"machine_id"`
	HealthPort int    `json:"health_port"`
}

type installMeta struct {
	ConfigMode       string            `json:"config_mode"`
	Version          string            `json:"version"`
	LatestInstanceID string            `json:"latest_instance_id"`
	InstanceCount    int               `json:"instance_count"`
	Instances        []instanceSummary `json:"instances"`
	UpdatedAt        string            `json:"updated_at"`
}

func loadInstallMeta(path string) (*installMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	meta := &installMeta{}
	if err := json.Unmarshal(data, meta); err != nil {
		return nil, fmt.Errorf("parse install meta: %w", err)
	}
	return meta, nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		if term.IsTerminal(int(os.Stdin.Fd())) {
			return runMenu()
		}
		printUsage()
		return nil
	}
	switch args[0] {
	case "status":
		return runStatus()
	case "uninstall":
		return runUninstall(args[1:])
	case "upgrade", "update":
		return runUpgrade(args[1:])
	case "restart":
		return runRestart()
	case "version", "-v", "--version":
		fmt.Printf("xbctl %s (built %s)\n", version, buildTime)
		return nil
	case "config":
		// Internal helper used by install.sh
		return runConfig(args[1:])
	case "help", "-h", "--help":
		printUsage()
		return nil
	default:
		printUsage()
		return fmt.Errorf("unknown command: %s", args[0])
	}
}

func printUsage() {
	fmt.Println(`xbctl — Xboard-Node 管理工具 (无参数运行进入交互菜单)

可用命令:
  sudo xbctl status                       查看当前 Xboard-Node 状态并显示最新 20 条 xray 日志
  sudo xbctl uninstall [--yes]            彻底完全删除 Xboard-Node（含服务、程序、配置与数据）
  sudo xbctl upgrade [--version VERSION]  更新 Xboard-Node（保留现有 Node/Machine 配置）
  sudo xbctl restart                      重启 Xboard-Node 服务`)
}

func runMenu() error {
	reader := bufio.NewReader(os.Stdin)
	fmt.Println("Xboard-Node 管理菜单:")
	fmt.Println("  1. 查看当前 Xboard-Node 状态及最新 20 条 xray 日志")
	fmt.Println("  2. 彻底完全删除 Xboard-Node")
	fmt.Println("  3. 更新 Xboard-Node")
	fmt.Println("  4. 重启 Xboard-Node")
	fmt.Println("  0. 退出")
	fmt.Print("请选择 [0-4]: ")

	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	switch strings.TrimSpace(line) {
	case "1":
		return runStatus()
	case "2":
		return runUninstall(nil)
	case "3":
		return runUpgrade(nil)
	case "4":
		return runRestart()
	case "0", "":
		return nil
	default:
		return fmt.Errorf("无效选项: %s", strings.TrimSpace(line))
	}
}

// ── 1. status (+ latest 20 xray logs) ─────────────────────────────────

func runStatus() error {
	fmt.Println("Xboard-Node 状态")
	fmt.Println()

	permDenied := false
	if os.Geteuid() != 0 {
		if _, err := os.ReadDir(defaultInstallRoot); isPermissionDenied(err) {
			permDenied = true
		}
	}

	ver := "unknown"
	if meta, err := loadInstallMeta(defaultMetaPath); err == nil && strings.TrimSpace(meta.Version) != "" {
		ver = meta.Version
	} else {
		if isPermissionDenied(err) {
			permDenied = true
		}
		if fileExists(defaultBinaryPath) {
			if out, err := exec.Command(defaultBinaryPath, "-v").CombinedOutput(); err == nil {
				ver = strings.TrimSpace(string(out))
			}
		}
	}

	hasStandardService := fileExists(serviceFilePath) || systemctlUnitInstalled(serviceName)
	legacyUnits := discoverLegacyInstanceUnits()
	legacyConfigs := discoverLegacyNodeConfigs(defaultInstallRoot)

	health := instanceAwareHealth()
	if strings.HasPrefix(health, "unknown (") {
		permDenied = true
	} else if !hasStandardService && len(legacyUnits) > 0 && !fileExists(defaultConfigPath) {
		health = "n/a (legacy template mode)"
	}

	fmt.Printf("  version:  %s\n", ver)
	if hasStandardService || len(legacyUnits) == 0 {
		fmt.Printf("  service:  %s\n", systemctlState())
	}
	for _, unit := range legacyUnits {
		fmt.Printf("  legacy:   %s (%s)\n", unit, systemctlUnitState(unit))
	}
	fmt.Printf("  health:   %s\n", health)
	fmt.Println()

	stdRows, stdErr := collectInstanceRows()
	if isPermissionDenied(stdErr) {
		permDenied = true
	}
	legacyRows := collectRowsFromLegacyConfigs(legacyConfigs)

	var allRows []instanceRow
	if stdErr == nil {
		allRows = append(allRows, stdRows...)
	}
	if len(legacyRows) > 0 {
		allRows = append(allRows, legacyRows...)
	}

	if len(allRows) > 0 {
		_ = printRows(allRows)
	} else if permDenied {
		fmt.Println("  (无权读取实例配置，请使用 sudo xbctl status)")
	} else {
		fmt.Printf("  (未检测到实例配置: %v)\n", stdErr)
	}

	if permDenied {
		fmt.Println()
		fmt.Println("提示: 当前非 root 用户无权读取 /etc/xboard-node 配置或完整系统日志，请使用 sudo xbctl status")
	}

	fmt.Println()
	fmt.Printf("最新 %d 条 xray 日志:\n", defaultXrayLogLines)
	units := collectStatusJournalUnits(hasStandardService, legacyUnits)
	lines, logErr := fetchLatestXrayLogsForUnits(units, defaultXrayLogLines)
	if logErr != nil {
		fmt.Printf("  (获取日志失败: %v)\n", logErr)
		return nil
	}
	if len(lines) == 0 {
		if permDenied {
			fmt.Println("  (暂无可见 xray 日志，请使用 sudo xbctl status 查看完整系统日志)")
		} else {
			fmt.Println("  (暂无 xray 日志)")
		}
		return nil
	}
	for _, l := range lines {
		fmt.Println(l)
	}
	return nil
}

func collectStatusJournalUnits(hasStandardService bool, legacyUnits []string) []string {
	var units []string
	if hasStandardService || len(legacyUnits) == 0 {
		units = append(units, serviceName)
	}
	for _, u := range legacyUnits {
		if u != "" && u != serviceName && u != templateServiceName {
			units = append(units, u)
		}
	}
	return units
}

func buildJournalctlXrayArgs(units []string, limit int, useGrep bool) []string {
	if len(units) == 0 {
		units = []string{serviceName}
	}
	args := make([]string, 0, len(units)*2+7)
	for _, u := range units {
		args = append(args, "-u", u)
	}
	args = append(args, "--no-pager", "-o", "cat")
	if useGrep {
		args = append(args, "-g", xrayLogLinePattern, "-n", strconv.Itoa(limit))
	} else {
		args = append(args, "-n", strconv.Itoa(limit))
	}
	return args
}

func runJournalctl(args []string) ([]byte, error) {
	out, err := exec.Command("journalctl", args...).CombinedOutput()
	if os.Geteuid() != 0 && (err != nil || strings.Contains(string(out), "not seeing messages")) {
		if _, sudoErr := exec.LookPath("sudo"); sudoErr == nil {
			sudoArgs := append([]string{"-n", "journalctl"}, args...)
			if out2, err2 := exec.Command("sudo", sudoArgs...).CombinedOutput(); err2 == nil {
				return out2, nil
			}
		}
	}
	return out, err
}

func extractXrayLogLines(raw string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	rawLines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	xrayLines := make([]string, 0, limit)
	for _, r := range rawLines {
		line := strings.TrimSpace(r)
		if line == "" {
			continue
		}
		if isXrayLogLine(line) {
			xrayLines = append(xrayLines, line)
		}
	}
	if len(xrayLines) > limit {
		xrayLines = xrayLines[len(xrayLines)-limit:]
	}
	return xrayLines
}

func fetchLatestXrayLogs(limit int) ([]string, error) {
	return fetchLatestXrayLogsForUnits([]string{serviceName}, limit)
}

func fetchLatestXrayLogsForUnits(units []string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	if _, err := exec.LookPath("journalctl"); err != nil {
		return nil, fmt.Errorf("journalctl unavailable: %w", err)
	}

	// Prefer journalctl -g so nlog traffic cannot drown out older xray log entries.
	grepArgs := buildJournalctlXrayArgs(units, limit, true)
	out, err := runJournalctl(grepArgs)
	if err == nil {
		return extractXrayLogLines(string(out), limit), nil
	}

	// Fallback for older journalctl builds without PCRE2 (-g) support.
	fbArgs := buildJournalctlXrayArgs(units, fallbackJournalLines, false)
	out, err = runJournalctl(fbArgs)
	if err != nil {
		return nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return extractXrayLogLines(string(out), limit), nil
}

// isXrayLogLine detects standard xray-core console log lines formatted with
// leading timestamp "YYYY/MM/DD HH:MM:SS" (error and access logs).
func isXrayLogLine(line string) bool {
	if len(line) < 19 {
		return false
	}
	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	return isDigit(line[0]) && isDigit(line[1]) && isDigit(line[2]) && isDigit(line[3]) &&
		line[4] == '/' &&
		isDigit(line[5]) && isDigit(line[6]) &&
		line[7] == '/' &&
		isDigit(line[8]) && isDigit(line[9]) &&
		line[10] == ' ' &&
		isDigit(line[11]) && isDigit(line[12]) &&
		line[13] == ':' &&
		isDigit(line[14]) && isDigit(line[15]) &&
		line[16] == ':' &&
		isDigit(line[17]) && isDigit(line[18])
}

// ── 2. uninstall (complete purge) ─────────────────────────────────────

func runUninstall(args []string) error {
	if err := ensureRoot("uninstall"); err != nil {
		return err
	}

	yes := false
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "--purge":
			// Always performs a complete purge; accepted for compatibility.
		default:
			return fmt.Errorf("unknown uninstall flag: %s", a)
		}
	}

	legacyConfigs := discoverLegacyNodeConfigs(defaultInstallRoot)
	systemdUnits := discoverXboardSystemdUnits()

	fmt.Println("检测到当前 Xboard-Node 安装:")
	fmt.Printf("  service: %s\n", systemctlState())
	for _, unit := range systemdUnits {
		if unit == serviceName || unit == templateServiceName {
			continue
		}
		fmt.Printf("  legacy:  %s (%s)\n", unit, systemctlUnitState(unit))
	}
	if rows, err := collectInstanceRows(); err == nil && len(rows) > 0 {
		for _, r := range rows {
			fmt.Printf("  instance: %s (mode=%s, panel=%s, %s)\n", r.ID, r.Mode, r.Panel, r.Target)
		}
	} else if len(legacyConfigs) > 0 {
		for _, cfg := range legacyConfigs {
			fmt.Printf("  legacy-config: %s\n", cfg)
		}
	}

	if !yes {
		fmt.Print("确认彻底完全删除 Xboard-Node（包含服务、程序、配置、凭据、证书及运行数据）? [y/N]: ")
		reader := bufio.NewReader(os.Stdin)
		answer, _ := reader.ReadString('\n')
		answer = strings.TrimSpace(answer)
		if answer != "y" && answer != "Y" {
			fmt.Println("已取消删除")
			return nil
		}
	}

	var warnings []string

	// Inspect config.yml (and any legacy per-node configs) BEFORE removing
	// /etc/xboard-node so we also remove any safe custom directories or log files.
	var customPurgePaths []string
	if fileExists(defaultConfigPath) {
		customPurgePaths = append(customPurgePaths, collectCustomCleanupPaths(defaultConfigPath)...)
	}
	for _, cfg := range legacyConfigs {
		customPurgePaths = append(customPurgePaths, collectCustomCleanupPaths(cfg)...)
	}

	// Clean up legacy docker-compose deployment containers if present.
	cleanupLegacyDockerContainers(defaultInstallRoot, legacyConfigs)

	// Stop and disable main service plus all legacy template/instantiated units.
	if _, err := exec.LookPath("systemctl"); err == nil {
		unitsToStop := append([]string{serviceName}, systemdUnits...)
		seenUnit := make(map[string]bool, len(unitsToStop))
		for _, unit := range unitsToStop {
			if unit == "" || seenUnit[unit] {
				continue
			}
			seenUnit[unit] = true
			if unit != templateServiceName {
				_ = exec.Command("systemctl", "stop", unit).Run()
			}
			_ = exec.Command("systemctl", "disable", unit).Run()
		}
	}

	// Ensure no lingering xboard-node process remains alive holding ports.
	terminateLingeringProcesses()

	// Remove all systemd unit files, template units, drop-ins, backups, and wants symlinks.
	unitFiles, unitDirs := collectSystemdCleanupTargets()
	for _, p := range unitFiles {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			warnings = append(warnings, fmt.Sprintf("remove %s: %v", p, err))
		}
	}
	for _, d := range unitDirs {
		if err := os.RemoveAll(d); err != nil && !os.IsNotExist(err) {
			warnings = append(warnings, fmt.Sprintf("remove %s: %v", d, err))
		}
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		_ = exec.Command("systemctl", "daemon-reload").Run()
		for _, unit := range append([]string{serviceName}, systemdUnits...) {
			if unit != "" && unit != templateServiceName {
				_ = exec.Command("systemctl", "reset-failed", unit).Run()
			}
		}
		_ = exec.Command("systemctl", "reset-failed").Run()
	}

	// Remove binaries, symlinks, and any leftover upgrade temp/backup files
	// (remove defaultCLIPath last after all cleanup completes).
	binaryArtifacts := []string{
		defaultBinaryPath,
		defaultBinaryPath + ".bak",
		defaultBinaryPath + ".new",
		filepath.Join(filepath.Dir(defaultBinaryPath), ".xboard-node.new"),
		"/usr/bin/xboard-node",
		defaultCLIPath + ".bak",
		defaultCLIPath + ".new",
		filepath.Join(filepath.Dir(defaultCLIPath), ".xbctl.new"),
		"/usr/bin/xbctl",
	}
	for _, p := range binaryArtifacts {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			warnings = append(warnings, fmt.Sprintf("remove %s: %v", p, err))
		}
	}

	// Completely purge config, credentials, certs, backups, runtime dirs, and custom dirs.
	purgeDirs := []string{
		defaultInstallRoot,
		"/var/log/xboard-node",
		"/var/lib/xboard-node",
		"/var/cache/xboard-node",
		"/run/xboard-node",
	}
	purgeDirs = append(purgeDirs, customPurgePaths...)
	seen := make(map[string]bool, len(purgeDirs))
	for _, p := range purgeDirs {
		clean := filepath.Clean(p)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		if !pathExists(clean) {
			continue
		}
		if err := os.RemoveAll(clean); err != nil {
			warnings = append(warnings, fmt.Sprintf("remove %s: %v", clean, err))
		} else {
			fmt.Printf("Removed %s\n", clean)
		}
	}

	// Remove xbctl itself last.
	if err := os.Remove(defaultCLIPath); err != nil && !os.IsNotExist(err) {
		warnings = append(warnings, fmt.Sprintf("remove %s: %v", defaultCLIPath, err))
	}

	if len(warnings) > 0 {
		fmt.Println("删除完成，但有以下警告:")
		for _, w := range warnings {
			fmt.Printf("  - %s\n", w)
		}
		return nil
	}

	fmt.Println("Xboard-Node 已彻底完全删除")
	return nil
}

// ── 3. upgrade ────────────────────────────────────────────────────────

func parseUpgradeArgs(args []string) (string, error) {
	targetVersion := "latest"
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--version":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return "", errors.New("--version requires a value")
			}
			i++
			targetVersion = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "--version="):
			val := strings.TrimSpace(strings.TrimPrefix(arg, "--version="))
			if val == "" {
				return "", errors.New("--version requires a value")
			}
			targetVersion = val
		default:
			return "", fmt.Errorf("unknown upgrade flag: %s", arg)
		}
	}
	return targetVersion, nil
}

func runUpgrade(args []string) error {
	if err := ensureRoot("upgrade"); err != nil {
		return err
	}

	targetVersion, err := parseUpgradeArgs(args)
	if err != nil {
		return err
	}

	arch := runtime.GOARCH
	if arch != "amd64" && arch != "arm64" {
		return fmt.Errorf("unsupported architecture: %s", arch)
	}

	hasStandardConfig := fileExists(defaultConfigPath)
	legacyConfigs := discoverLegacyNodeConfigs(defaultInstallRoot)
	if !hasStandardConfig && len(legacyConfigs) == 0 {
		return fmt.Errorf("config not found at %s (and no legacy node configs found); please install xboard-node first", defaultConfigPath)
	}

	oldVer := "unknown"
	if fileExists(defaultBinaryPath) {
		if out, err := exec.Command(defaultBinaryPath, "-v").CombinedOutput(); err == nil {
			oldVer = strings.TrimSpace(string(out))
		}
	}

	fmt.Printf("开始更新 Xboard-Node (当前版本: %s)...\n", oldVer)
	if !hasStandardConfig {
		return runLegacyTemplateUpgrade(targetVersion, arch, oldVer, legacyConfigs)
	}

	if rows, err := collectInstanceRows(); err == nil && len(rows) > 0 {
		fmt.Printf("检测到 %d 个已配置实例（保留现有 Node/Machine 模式配置与凭据）:\n", len(rows))
		for _, r := range rows {
			fmt.Printf("  - %s (mode=%s, panel=%s, %s)\n", r.ID, r.Mode, r.Panel, r.Target)
		}
	}
	if len(legacyConfigs) > 0 {
		fmt.Printf("同时检测到 %d 个旧版模板节点配置（混合部署），将一并校验并重启对应 xboard-node@* 服务:\n", len(legacyConfigs))
		for _, cfg := range legacyConfigs {
			fmt.Printf("  - %s\n", cfg)
		}
	}

	binaryDir := filepath.Dir(defaultBinaryPath)
	cliDir := filepath.Dir(defaultCLIPath)
	newBinary := filepath.Join(binaryDir, ".xboard-node.new")
	newCLI := filepath.Join(cliDir, ".xbctl.new")

	resolvedVer, err := downloadReleaseArtifact(fmt.Sprintf("xboard-node-linux-%s", arch), targetVersion, newBinary)
	if err != nil {
		return fmt.Errorf("download binary: %w", err)
	}
	if _, err := downloadReleaseArtifact(fmt.Sprintf("xbctl-linux-%s", arch), resolvedVer, newCLI); err != nil {
		_ = os.Remove(newBinary)
		return fmt.Errorf("download xbctl: %w", err)
	}

	if err := os.Chmod(newBinary, 0o755); err != nil {
		return cleanupFiles(newBinary, newCLI, fmt.Errorf("chmod binary: %w", err))
	}
	if err := os.Chmod(newCLI, 0o755); err != nil {
		return cleanupFiles(newBinary, newCLI, fmt.Errorf("chmod xbctl: %w", err))
	}

	// Validate downloaded binaries.
	if out, err := exec.Command(newBinary, "-v").CombinedOutput(); err != nil {
		return cleanupFiles(newBinary, newCLI, fmt.Errorf("binary version check failed: %s", string(out)))
	}
	if out, err := exec.Command(newCLI, "version").CombinedOutput(); err != nil {
		return cleanupFiles(newBinary, newCLI, fmt.Errorf("xbctl version check failed: %s", string(out)))
	}

	// Losslessly migrate legacy kernel.type (auto/singbox/sing-box/xray-core)
	// and pre-validate existing configs (standard + any coexisting legacy configs)
	// with the new binary BEFORE touching running binaries.
	backupConfig, migErr := migrateLegacyKernelConfig(defaultConfigPath)
	if migErr != nil {
		return cleanupFiles(newBinary, newCLI, fmt.Errorf("migrate config: %w", migErr))
	}
	if err := validateConfigWithBinary(newBinary, defaultConfigPath, defaultCredentialsPath); err != nil {
		if backupConfig != "" {
			_ = os.Rename(backupConfig, defaultConfigPath)
		}
		return cleanupFiles(newBinary, newCLI, fmt.Errorf("new binary config check failed: %w", err))
	}

	legacyConfigBackups := make(map[string]string, len(legacyConfigs))
	restoreLegacyConfigs := func() bool {
		ok := true
		for cfg, bak := range legacyConfigBackups {
			if bak != "" && fileExists(bak) {
				if e := os.Rename(bak, cfg); e != nil {
					fmt.Printf("Warning: rollback legacy config %s failed: %v\n", cfg, e)
					ok = false
				}
			}
		}
		return ok
	}
	cleanupLegacyConfigBackups := func() {
		for _, bak := range legacyConfigBackups {
			if bak != "" {
				_ = os.Remove(bak)
			}
		}
	}
	for _, cfg := range legacyConfigs {
		bak, lMigErr := migrateLegacyKernelConfig(cfg)
		if lMigErr != nil {
			if backupConfig != "" {
				_ = os.Rename(backupConfig, defaultConfigPath)
			}
			restoreLegacyConfigs()
			return cleanupFiles(newBinary, newCLI, fmt.Errorf("migrate legacy config %s: %w", cfg, lMigErr))
		}
		if bak != "" {
			legacyConfigBackups[cfg] = bak
		}
		if valErr := validateConfigWithBinary(newBinary, cfg, defaultCredentialsPath); valErr != nil {
			if backupConfig != "" {
				_ = os.Rename(backupConfig, defaultConfigPath)
			}
			restoreLegacyConfigs()
			return cleanupFiles(newBinary, newCLI, fmt.Errorf("validate legacy config %s: %w", cfg, valErr))
		}
	}

	// Backup existing binaries and service unit.
	hadBinary := fileExists(defaultBinaryPath)
	hadCLI := fileExists(defaultCLIPath)
	hadService := fileExists(serviceFilePath)
	backupBinary := defaultBinaryPath + ".bak"
	backupCLI := defaultCLIPath + ".bak"
	backupService := serviceFilePath + ".bak"

	cleanupBackups := func() {
		_ = os.Remove(backupBinary)
		_ = os.Remove(backupCLI)
		_ = os.Remove(backupService)
		if backupConfig != "" {
			_ = os.Remove(backupConfig)
		}
		cleanupLegacyConfigBackups()
	}

	rollbackFiles := func() bool {
		ok := true
		if hadBinary && fileExists(backupBinary) {
			if e := os.Rename(backupBinary, defaultBinaryPath); e != nil {
				fmt.Printf("Warning: rollback binary failed: %v\n", e)
				ok = false
			}
		} else if !hadBinary {
			_ = os.Remove(defaultBinaryPath)
		}
		if hadCLI && fileExists(backupCLI) {
			if e := os.Rename(backupCLI, defaultCLIPath); e != nil {
				fmt.Printf("Warning: rollback xbctl failed: %v\n", e)
				ok = false
			}
		} else if !hadCLI {
			_ = os.Remove(defaultCLIPath)
		}
		if hadService && fileExists(backupService) {
			if e := os.Rename(backupService, serviceFilePath); e != nil {
				fmt.Printf("Warning: rollback service file failed: %v\n", e)
				ok = false
			}
		} else if !hadService {
			_ = os.Remove(serviceFilePath)
		}
		if backupConfig != "" && fileExists(backupConfig) {
			if e := os.Rename(backupConfig, defaultConfigPath); e != nil {
				fmt.Printf("Warning: rollback config failed: %v\n", e)
				ok = false
			}
		}
		if !restoreLegacyConfigs() {
			ok = false
		}
		_ = os.Remove(newBinary)
		_ = os.Remove(newCLI)
		cleanupBackups()
		return ok
	}

	if hadBinary {
		if err := copyFile(defaultBinaryPath, backupBinary, 0o755); err != nil {
			rollbackFiles()
			return fmt.Errorf("backup binary: %w", err)
		}
	}
	if hadCLI {
		if err := copyFile(defaultCLIPath, backupCLI, 0o755); err != nil {
			rollbackFiles()
			return fmt.Errorf("backup xbctl: %w", err)
		}
	}
	if hadService {
		if err := copyFile(serviceFilePath, backupService, 0o644); err != nil {
			rollbackFiles()
			return fmt.Errorf("backup service file: %w", err)
		}
	}

	// Atomic rename of binaries.
	if err := os.Rename(newBinary, defaultBinaryPath); err != nil {
		rollbackFiles()
		return fmt.Errorf("replace binary: %w", err)
	}
	if err := os.Rename(newCLI, defaultCLIPath); err != nil {
		rollbackFiles()
		return fmt.Errorf("replace xbctl: %w", err)
	}

	// Recreate /usr/bin/xbctl symlink.
	_ = os.Remove("/usr/bin/xbctl")
	_ = os.Symlink(defaultCLIPath, "/usr/bin/xbctl")

	// Refresh systemd unit file to keep service definitions up to date.
	if err := regenerateServiceFile(); err != nil {
		fmt.Printf("Warning: failed to refresh service file: %v\n", err)
	}

	legacyUnitsToRestart := collectLegacyUnitsToRestart(legacyConfigs)

	// Reload unit, ensure enabled, restart service (and any legacy template units) and verify health.
	fmt.Println("正在重启服务并验证健康状态...")
	_ = runCommand("systemctl", "daemon-reload")
	_ = exec.Command("systemctl", "enable", serviceName).Run()
	restartErr := runCommand("systemctl", "restart", serviceName)
	if restartErr == nil {
		restartErr = waitForServiceHealthy(30 * time.Second)
	}
	if restartErr == nil && len(legacyUnitsToRestart) > 0 {
		for _, unit := range legacyUnitsToRestart {
			fmt.Printf("正在重启 %s...\n", unit)
			if err := runCommand("systemctl", "restart", unit); err != nil {
				restartErr = fmt.Errorf("restart %s: %w", unit, err)
				break
			}
			if err := waitForUnitActive(unit, 15*time.Second); err != nil {
				printRecentServiceLogs(unit, 20)
				restartErr = fmt.Errorf("%s failed after restart: %w", unit, err)
				break
			}
		}
	}
	if restartErr != nil {
		fmt.Printf("更新健康检查失败 (%v)，最近服务日志:\n", restartErr)
		printRecentServiceLogs(serviceName, 20)
		fmt.Println("正在回滚...")
		rollbackOK := rollbackFiles()
		_ = runCommand("systemctl", "daemon-reload")
		var rollbackStdErr error
		if hadService {
			if e := runCommand("systemctl", "restart", serviceName); e != nil {
				rollbackStdErr = fmt.Errorf("upgrade and rollback restart both failed: %w", e)
			} else if e := waitForServiceHealthy(20 * time.Second); e != nil {
				rollbackStdErr = fmt.Errorf("upgrade failed (%v), rolled back but restored service health check failed: %w", restartErr, e)
			}
		}
		for _, unit := range legacyUnitsToRestart {
			_ = runCommand("systemctl", "restart", unit)
		}
		if rollbackStdErr != nil {
			return rollbackStdErr
		}
		if rollbackOK {
			return fmt.Errorf("upgrade failed (%v), rolled back successfully", restartErr)
		}
		return fmt.Errorf("upgrade failed (%v): partial rollback, check binary state manually", restartErr)
	}

	// Clean up backups.
	cleanupBackups()

	// Refresh local install.sh copy best-effort so stale upstream scripts do not remain.
	refreshLocalInstallScript(resolvedVer)

	// Update install-meta.json.
	newVer := "unknown"
	if out, err := exec.Command(defaultBinaryPath, "-v").CombinedOutput(); err == nil {
		newVer = strings.TrimSpace(string(out))
	}
	if root, err := loadWritableRootConfig(defaultConfigPath); err == nil {
		instances, _ := root.NormalizeInstances()
		_ = writeInstallMetaVersioned(defaultMetaPath, root, newVer, latestInstanceID(instances))
	}

	fmt.Printf("更新完成 (%s -> %s)\n", oldVer, newVer)
	return nil
}

func runLegacyTemplateUpgrade(targetVersion, arch, oldVer string, legacyConfigs []string) error {
	fmt.Printf("检测到旧版模板部署 (%d 个节点配置)，将原地升级二进制并重启对应 xboard-node@* 服务\n", len(legacyConfigs))

	binaryDir := filepath.Dir(defaultBinaryPath)
	cliDir := filepath.Dir(defaultCLIPath)
	newBinary := filepath.Join(binaryDir, ".xboard-node.new")
	newCLI := filepath.Join(cliDir, ".xbctl.new")

	resolvedVer, err := downloadReleaseArtifact(fmt.Sprintf("xboard-node-linux-%s", arch), targetVersion, newBinary)
	if err != nil {
		return fmt.Errorf("download binary: %w", err)
	}
	if _, err := downloadReleaseArtifact(fmt.Sprintf("xbctl-linux-%s", arch), resolvedVer, newCLI); err != nil {
		_ = os.Remove(newBinary)
		return fmt.Errorf("download xbctl: %w", err)
	}
	if err := os.Chmod(newBinary, 0o755); err != nil {
		return cleanupFiles(newBinary, newCLI, fmt.Errorf("chmod binary: %w", err))
	}
	if err := os.Chmod(newCLI, 0o755); err != nil {
		return cleanupFiles(newBinary, newCLI, fmt.Errorf("chmod xbctl: %w", err))
	}
	if out, err := exec.Command(newBinary, "-v").CombinedOutput(); err != nil {
		return cleanupFiles(newBinary, newCLI, fmt.Errorf("binary version check failed: %s", string(out)))
	}
	if out, err := exec.Command(newCLI, "version").CombinedOutput(); err != nil {
		return cleanupFiles(newBinary, newCLI, fmt.Errorf("xbctl version check failed: %s", string(out)))
	}

	// Migrate and pre-validate every legacy node config before replacing binaries.
	configBackups := make(map[string]string)
	restoreConfigs := func() {
		for cfg, bak := range configBackups {
			if bak != "" && fileExists(bak) {
				_ = os.Rename(bak, cfg)
			}
		}
	}
	cleanupConfigBackups := func() {
		for _, bak := range configBackups {
			if bak != "" {
				_ = os.Remove(bak)
			}
		}
	}
	for _, cfg := range legacyConfigs {
		bak, migErr := migrateLegacyKernelConfig(cfg)
		if migErr != nil {
			restoreConfigs()
			return cleanupFiles(newBinary, newCLI, fmt.Errorf("migrate %s: %w", cfg, migErr))
		}
		if bak != "" {
			configBackups[cfg] = bak
		}
		if valErr := validateConfigWithBinary(newBinary, cfg, defaultCredentialsPath); valErr != nil {
			restoreConfigs()
			return cleanupFiles(newBinary, newCLI, fmt.Errorf("validate %s: %w", cfg, valErr))
		}
	}

	hadBinary := fileExists(defaultBinaryPath)
	hadCLI := fileExists(defaultCLIPath)
	backupBinary := defaultBinaryPath + ".bak"
	backupCLI := defaultCLIPath + ".bak"

	rollback := func() {
		if hadBinary && fileExists(backupBinary) {
			_ = os.Rename(backupBinary, defaultBinaryPath)
		} else if !hadBinary {
			_ = os.Remove(defaultBinaryPath)
		}
		if hadCLI && fileExists(backupCLI) {
			_ = os.Rename(backupCLI, defaultCLIPath)
		} else if !hadCLI {
			_ = os.Remove(defaultCLIPath)
		}
		restoreConfigs()
		_ = os.Remove(newBinary)
		_ = os.Remove(newCLI)
		_ = os.Remove(backupBinary)
		_ = os.Remove(backupCLI)
	}

	if hadBinary {
		if err := copyFile(defaultBinaryPath, backupBinary, 0o755); err != nil {
			rollback()
			return fmt.Errorf("backup binary: %w", err)
		}
	}
	if hadCLI {
		if err := copyFile(defaultCLIPath, backupCLI, 0o755); err != nil {
			rollback()
			return fmt.Errorf("backup xbctl: %w", err)
		}
	}
	if err := os.Rename(newBinary, defaultBinaryPath); err != nil {
		rollback()
		return fmt.Errorf("replace binary: %w", err)
	}
	if err := os.Rename(newCLI, defaultCLIPath); err != nil {
		rollback()
		return fmt.Errorf("replace xbctl: %w", err)
	}
	_ = os.Remove("/usr/bin/xbctl")
	_ = os.Symlink(defaultCLIPath, "/usr/bin/xbctl")

	// Restart all active or enabled legacy xboard-node@<id> services.
	unitsToRestart := collectLegacyUnitsToRestart(legacyConfigs)

	var restartErr error
	for _, unit := range unitsToRestart {
		fmt.Printf("正在重启 %s...\n", unit)
		if err := runCommand("systemctl", "restart", unit); err != nil {
			restartErr = fmt.Errorf("restart %s: %w", unit, err)
			break
		}
		if err := waitForUnitActive(unit, 15*time.Second); err != nil {
			printRecentServiceLogs(unit, 20)
			restartErr = fmt.Errorf("%s failed after restart: %w", unit, err)
			break
		}
	}

	if restartErr != nil {
		fmt.Printf("旧版模板服务升级失败 (%v)，正在回滚...\n", restartErr)
		rollback()
		for _, unit := range unitsToRestart {
			_ = runCommand("systemctl", "restart", unit)
		}
		return fmt.Errorf("upgrade failed (%v), rolled back", restartErr)
	}

	_ = os.Remove(backupBinary)
	_ = os.Remove(backupCLI)
	cleanupConfigBackups()

	refreshLocalInstallScript(resolvedVer)

	newVer := "unknown"
	if out, err := exec.Command(defaultBinaryPath, "-v").CombinedOutput(); err == nil {
		newVer = strings.TrimSpace(string(out))
	}
	fmt.Printf("更新完成 (%s -> %s)\n", oldVer, newVer)
	return nil
}

// ── 4. restart ────────────────────────────────────────────────────────

func runRestart() error {
	if err := ensureRoot("restart"); err != nil {
		return err
	}
	hasStandardService := fileExists(serviceFilePath) || systemctlUnitInstalled(serviceName)
	legacyConfigs := discoverLegacyNodeConfigs(defaultInstallRoot)
	legacyUnits := collectLegacyUnitsToRestart(legacyConfigs)
	if !hasStandardService && len(legacyUnits) == 0 {
		return fmt.Errorf("未检测到已安装的 Xboard-Node 服务 (%s 或 xboard-node@*.service)", serviceName)
	}

	if hasStandardService {
		fmt.Println("正在重启 Xboard-Node...")
		if err := runCommand("systemctl", "restart", serviceName); err != nil {
			return fmt.Errorf("restart service: %w", err)
		}
		if err := waitForServiceHealthy(30 * time.Second); err != nil {
			return fmt.Errorf("service restarted but health check failed: %w", err)
		}
		fmt.Printf("重启成功 (service=%s, health=%s)\n", systemctlState(), instanceAwareHealth())
	}

	for _, unit := range legacyUnits {
		fmt.Printf("正在重启 %s...\n", unit)
		if err := runCommand("systemctl", "restart", unit); err != nil {
			return fmt.Errorf("restart %s: %w", unit, err)
		}
		if err := waitForUnitActive(unit, 15*time.Second); err != nil {
			printRecentServiceLogs(unit, 20)
			return fmt.Errorf("%s restarted but did not become active: %w", unit, err)
		}
		fmt.Printf("重启成功 (%s=%s)\n", unit, systemctlUnitState(unit))
	}
	return nil
}

// ── Helpers ───────────────────────────────────────────────────────────

func ensureRoot(cmd string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("%s requires root privileges; run with sudo", cmd)
	}
	return nil
}

func resolveDownloadURL(artifact, ver string) string {
	if ver == "latest" {
		return downloadBase + "/latest/download/" + artifact
	}
	return downloadBase + "/download/" + ver + "/" + artifact
}

func downloadReleaseArtifact(artifact, targetVersion, dest string) (string, error) {
	url := resolveDownloadURL(artifact, targetVersion)
	fmt.Printf("Downloading %s...\n", url)
	err := downloadFileWithRetry(url, dest, 3)
	if err == nil {
		return targetVersion, nil
	}
	if targetVersion == "latest" && errors.Is(err, errHTTPNotFound) {
		fmt.Println("No 'latest' release found, falling back to 'dev' release...")
		fallbackURL := resolveDownloadURL(artifact, "dev")
		fmt.Printf("Downloading %s...\n", fallbackURL)
		if fbErr := downloadFileWithRetry(fallbackURL, dest, 3); fbErr != nil {
			return "", fbErr
		}
		return "dev", nil
	}
	return "", err
}

func downloadFileWithRetry(url, dest string, attempts int) error {
	var lastErr error
	for i := 1; i <= attempts; i++ {
		lastErr = downloadFile(url, dest)
		if lastErr == nil || errors.Is(lastErr, errHTTPNotFound) {
			return lastErr
		}
		if i < attempts {
			fmt.Printf("Download failed (%v), retrying (%d/%d)...\n", lastErr, i+1, attempts)
			time.Sleep(2 * time.Second)
		}
	}
	return lastErr
}

func downloadFile(url, dest string) error {
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %s", errHTTPNotFound, url)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(dest)
		return err
	}
	if closeErr != nil {
		_ = os.Remove(dest)
		return closeErr
	}
	if n == 0 {
		_ = os.Remove(dest)
		return fmt.Errorf("empty response from %s", url)
	}
	return nil
}

func parseEnvLine(raw string) (string, string, bool) {
	line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	if strings.HasPrefix(line, "export ") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
	}
	k, v, ok := strings.Cut(line, "=")
	if !ok {
		return "", "", false
	}
	k = strings.TrimSpace(k)
	if k == "" {
		return "", "", false
	}
	v = strings.TrimSpace(v)
	if len(v) >= 2 {
		if (v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
	}
	return k, v, true
}

func loadEnvFile(path string) []string {
	envMap := make(map[string]string)
	var order []string
	addEntry := func(k, v string) {
		if _, exists := envMap[k]; !exists {
			order = append(order, k)
		}
		envMap[k] = v
	}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			addEntry(k, v)
		}
	}
	if data, err := os.ReadFile(path); err == nil {
		for _, raw := range strings.Split(string(data), "\n") {
			if k, v, ok := parseEnvLine(raw); ok {
				addEntry(k, v)
			}
		}
	}
	env := make([]string, 0, len(order))
	for _, k := range order {
		env = append(env, k+"="+envMap[k])
	}
	return env
}

func validateConfigWithBinary(binaryPath, configPath, credPath string) error {
	cmd := exec.Command(binaryPath, "-c", configPath, "-t")
	cmd.Env = loadEnvFile(credPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func isLegacyKernelType(kt string) bool {
	switch strings.ToLower(strings.TrimSpace(kt)) {
	case "auto", "singbox", "sing-box", "xray-core":
		return true
	default:
		return false
	}
}

func yamlMappingLookup(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func migrateKernelNode(mapping *yaml.Node) bool {
	kernelNode := yamlMappingLookup(mapping, "kernel")
	if kernelNode == nil || kernelNode.Kind != yaml.MappingNode {
		return false
	}
	typeNode := yamlMappingLookup(kernelNode, "type")
	if typeNode == nil || typeNode.Kind != yaml.ScalarNode {
		return false
	}
	if !isLegacyKernelType(typeNode.Value) {
		return false
	}
	typeNode.Value = "xray"
	return true
}

// migrateLegacyKernelConfig losslessly updates legacy kernel.type values
// (auto, singbox, sing-box, xray-core) to "xray" in place using yaml.Node so
// comments, instance IDs, formatting, and all Node/Machine fields are preserved.
func migrateLegacyKernelConfig(configPath string) (string, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return "", nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return "", nil // let newBinary -t surface parse errors directly
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return "", nil
	}
	rootMap := doc.Content[0]
	changed := migrateKernelNode(rootMap)
	if instSeq := yamlMappingLookup(rootMap, "instances"); instSeq != nil && instSeq.Kind == yaml.SequenceNode {
		for _, item := range instSeq.Content {
			if migrateKernelNode(item) {
				changed = true
			}
		}
	}
	if !changed {
		return "", nil
	}
	backupPath := configPath + ".bak"
	if err := copyFile(configPath, backupPath, 0o600); err != nil {
		return "", fmt.Errorf("backup config: %w", err)
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		_ = enc.Close()
		_ = os.Remove(backupPath)
		return "", fmt.Errorf("encode migrated config: %w", err)
	}
	if err := enc.Close(); err != nil {
		_ = os.Remove(backupPath)
		return "", fmt.Errorf("close yaml encoder: %w", err)
	}
	if err := os.WriteFile(configPath, buf.Bytes(), 0o600); err != nil {
		_ = os.Remove(backupPath)
		return "", fmt.Errorf("write migrated config: %w", err)
	}
	fmt.Printf("Migrated legacy kernel.type to 'xray' in %s\n", configPath)
	return backupPath, nil
}

func waitForServiceHealthy(timeout time.Duration) error {
	if instanceAwareHealth() == "disabled" {
		time.Sleep(2 * time.Second)
		if st := systemctlState(); st != "active" {
			return fmt.Errorf("service state is %q (expected active)", st)
		}
		return nil
	}
	deadline := time.Now().Add(timeout)
	graceUntil := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := systemctlState()
		if st == "active" && instanceAwareHealth() == "ok" {
			return nil
		}
		if time.Now().After(graceUntil) && (st == "failed" || st == "inactive") {
			return fmt.Errorf("service exited prematurely (state=%s)", st)
		}
		time.Sleep(1 * time.Second)
	}
	return fmt.Errorf("health check timed out after %v (service=%s)", timeout, systemctlState())
}

func waitForUnitActive(unit string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	graceUntil := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := systemctlUnitState(unit)
		if st == "active" {
			// Ensure process doesn't immediately crash-loop.
			if time.Now().After(graceUntil) {
				return nil
			}
		} else if time.Now().After(graceUntil) && (st == "failed" || st == "inactive") {
			return fmt.Errorf("unit state is %q", st)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if st := systemctlUnitState(unit); st == "active" {
		return nil
	}
	return fmt.Errorf("timed out waiting for %s to become active (state=%s)", unit, systemctlUnitState(unit))
}

func printRecentServiceLogs(unit string, lines int) {
	if _, err := exec.LookPath("journalctl"); err != nil {
		return
	}
	out, err := exec.Command("journalctl", "-u", unit, "-n", strconv.Itoa(lines), "--no-pager").CombinedOutput()
	if err != nil {
		return
	}
	text := strings.TrimSpace(string(out))
	if text != "" {
		fmt.Println(text)
	}
}

func findXboardNodePIDs() ([]int, bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, false
	}
	selfPID := os.Getpid()
	var pids []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == selfPID {
			continue
		}
		matched := false
		if commBytes, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "comm")); err == nil {
			if strings.TrimSpace(string(commBytes)) == "xboard-node" {
				matched = true
			}
		}
		if !matched {
			if exe, err := os.Readlink(filepath.Join("/proc", entry.Name(), "exe")); err == nil {
				base := filepath.Base(strings.TrimSuffix(exe, " (deleted)"))
				if base == "xboard-node" {
					matched = true
				}
			}
		}
		if matched {
			pids = append(pids, pid)
		}
	}
	return pids, true
}

func terminateLingeringProcesses() {
	if pids, ok := findXboardNodePIDs(); ok {
		if len(pids) == 0 {
			return
		}
		for _, pid := range pids {
			if proc, err := os.FindProcess(pid); err == nil {
				_ = proc.Signal(syscall.SIGTERM)
			}
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			remaining, _ := findXboardNodePIDs()
			if len(remaining) == 0 {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		remaining, _ := findXboardNodePIDs()
		for _, pid := range remaining {
			if proc, err := os.FindProcess(pid); err == nil {
				_ = proc.Kill()
			}
		}
		return
	}

	if _, err := exec.LookPath("pkill"); err != nil {
		return
	}
	if err := exec.Command("pkill", "-TERM", "-x", "xboard-node").Run(); err != nil {
		return // no matching processes
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := exec.Command("pgrep", "-x", "xboard-node").Run(); err != nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	_ = exec.Command("pkill", "-KILL", "-x", "xboard-node").Run()
}

func isPermissionDenied(err error) bool {
	return err != nil && errors.Is(err, os.ErrPermission)
}

func resolveInstallScriptURL(ver string) string {
	ref := strings.TrimSpace(ver)
	if ref == "" || ref == "latest" {
		ref = "dev"
	}
	return installScriptRawBase + "/" + ref + "/install.sh"
}

func refreshLocalInstallScript(resolvedVersion string) {
	if !pathExists(defaultInstallRoot) {
		return
	}
	tmpPath := filepath.Join(defaultInstallRoot, ".install.sh.new")
	urls := []string{resolveInstallScriptURL(resolvedVersion)}
	if devURL := resolveInstallScriptURL("dev"); urls[0] != devURL {
		urls = append(urls, devURL)
	}

	var lastErr error
	downloaded := false
	for _, u := range urls {
		err := downloadFileWithRetry(u, tmpPath, 2)
		if err == nil {
			downloaded = true
			break
		}
		lastErr = err
		if !errors.Is(err, errHTTPNotFound) {
			break
		}
	}
	if !downloaded {
		_ = os.Remove(tmpPath)
		fmt.Printf("Warning: failed to refresh %s: %v\n", defaultInstallerCopyPath, lastErr)
		return
	}
	data, err := os.ReadFile(tmpPath)
	if err != nil || !bytes.HasPrefix(data, []byte("#!")) {
		_ = os.Remove(tmpPath)
		fmt.Printf("Warning: downloaded install.sh failed validation, keeping existing copy\n")
		return
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		_ = os.Remove(tmpPath)
		fmt.Printf("Warning: chmod %s failed: %v\n", defaultInstallerCopyPath, err)
		return
	}
	if err := os.Rename(tmpPath, defaultInstallerCopyPath); err != nil {
		_ = os.Remove(tmpPath)
		fmt.Printf("Warning: update %s failed: %v\n", defaultInstallerCopyPath, err)
	}
}

func discoverLegacyInstanceUnits() []string {
	var out []string
	for _, u := range discoverXboardSystemdUnits() {
		if u == "" || u == serviceName || u == templateServiceName {
			continue
		}
		out = append(out, u)
	}
	return out
}

func collectLegacyUnitsToRestart(legacyConfigs []string) []string {
	seen := make(map[string]bool)
	addIfRelevant := func(unit string) {
		if unit == "" || unit == serviceName || unit == templateServiceName || seen[unit] {
			return
		}
		st := systemctlUnitState(unit)
		enabled := exec.Command("systemctl", "is-enabled", unit).Run() == nil
		if st == "active" || st == "activating" || st == "failed" || enabled {
			seen[unit] = true
		}
	}
	for _, cfg := range legacyConfigs {
		nid := filepath.Base(filepath.Dir(cfg))
		if nid != "" {
			addIfRelevant(fmt.Sprintf("xboard-node@%s.service", nid))
		}
	}
	for _, unit := range discoverLegacyInstanceUnits() {
		addIfRelevant(unit)
	}
	units := make([]string, 0, len(seen))
	for u := range seen {
		units = append(units, u)
	}
	sort.Strings(units)
	return units
}

func discoverXboardSystemdUnits() []string {
	seen := make(map[string]bool)
	addUnit := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" || !strings.HasPrefix(u, "xboard-node") || !strings.HasSuffix(u, ".service") {
			return
		}
		seen[u] = true
	}

	if _, err := exec.LookPath("systemctl"); err == nil {
		for _, args := range [][]string{
			{"list-units", "--all", "--no-legend", "--plain", "xboard-node*"},
			{"list-unit-files", "--no-legend", "--plain", "xboard-node*"},
		} {
			if out, err := exec.Command("systemctl", args...).Output(); err == nil {
				for _, line := range strings.Split(string(out), "\n") {
					fields := strings.Fields(line)
					if len(fields) > 0 {
						addUnit(fields[0])
					}
				}
			}
		}
	}

	for _, dir := range []string{
		"/etc/systemd/system",
		"/etc/systemd/system/multi-user.target.wants",
		"/lib/systemd/system",
		"/usr/lib/systemd/system",
	} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			addUnit(e.Name())
		}
	}

	units := make([]string, 0, len(seen))
	for u := range seen {
		units = append(units, u)
	}
	sort.Strings(units)
	return units
}

func collectSystemdCleanupTargets() (files []string, dirs []string) {
	fileSet := make(map[string]bool)
	dirSet := make(map[string]bool)
	addFile := func(p string) {
		if p != "" {
			fileSet[p] = true
		}
	}
	addDir := func(p string) {
		if p != "" {
			dirSet[p] = true
		}
	}

	for _, p := range []string{
		serviceFilePath,
		serviceFilePath + ".bak",
		templateServiceFilePath,
		templateServiceFilePath + ".bak",
		"/lib/systemd/system/" + serviceName,
		"/lib/systemd/system/" + templateServiceName,
		"/usr/lib/systemd/system/" + serviceName,
		"/usr/lib/systemd/system/" + templateServiceName,
		"/etc/systemd/system/multi-user.target.wants/" + serviceName,
	} {
		addFile(p)
	}
	addDir(serviceDropInDir)
	addDir(templateServiceFilePath + ".d")

	scanDirs := []string{
		"/etc/systemd/system",
		"/etc/systemd/system/multi-user.target.wants",
		"/lib/systemd/system",
		"/usr/lib/systemd/system",
	}
	for _, dir := range scanDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, "xboard-node") {
				continue
			}
			full := filepath.Join(dir, name)
			if e.IsDir() && strings.HasSuffix(name, ".service.d") {
				addDir(full)
			} else if strings.HasSuffix(name, ".service") || strings.HasSuffix(name, ".service.bak") {
				addFile(full)
			}
		}
	}

	for f := range fileSet {
		files = append(files, f)
	}
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(files)
	sort.Strings(dirs)
	return files, dirs
}

func discoverLegacyNodeConfigs(installRoot string) []string {
	entries, err := os.ReadDir(installRoot)
	if err != nil {
		return nil
	}
	var configs []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "backups" || name == "instances" || strings.HasPrefix(name, ".") {
			continue
		}
		cfg := filepath.Join(installRoot, name, "config.yml")
		if fileExists(cfg) {
			configs = append(configs, cfg)
		}
	}
	sort.Strings(configs)
	return configs
}

func cleanupLegacyDockerContainers(installRoot string, legacyConfigs []string) {
	composeFile := filepath.Join(installRoot, "docker-compose.yml")
	if !fileExists(composeFile) {
		return
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return
	}
	for _, cfg := range legacyConfigs {
		nid := filepath.Base(filepath.Dir(cfg))
		if nid != "" {
			_ = exec.Command("docker", "rm", "-f", "xboard-node-"+nid).Run()
		}
	}
}

func collectCustomCleanupPaths(configPath string) []string {
	root, err := loadWritableRootConfig(configPath)
	if err != nil {
		return nil
	}
	var candidates []string
	addIfSafe := func(p string) {
		if isSafeCustomCleanupPath(p) {
			candidates = append(candidates, filepath.Clean(p))
		}
	}
	collectFrom := func(c config.Config) {
		addIfSafe(c.Kernel.ConfigDir)
		addIfSafe(c.Kernel.GeoDataDir)
		addIfSafe(c.Cert.CertDir)
		out := strings.TrimSpace(c.Log.Output)
		if out != "" && out != "stdout" && out != "stderr" {
			addIfSafe(out)
		}
		for _, n := range c.Nodes {
			if n.Kernel != nil {
				addIfSafe(n.Kernel.ConfigDir)
				addIfSafe(n.Kernel.GeoDataDir)
			}
			if n.Cert != nil {
				addIfSafe(n.Cert.CertDir)
			}
		}
	}
	collectFrom(root.Config)
	for _, inst := range root.Instances {
		collectFrom(inst)
	}
	return candidates
}

// isSafeCustomCleanupPath guards against ever deleting system directories when
// purging custom paths parsed from config.yml. Only paths explicitly scoped to
// xboard-node (outside /etc/xboard-node which is already purged) are allowed.
func isSafeCustomCleanupPath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	clean := filepath.Clean(p)
	if clean == defaultInstallRoot || strings.HasPrefix(clean, defaultInstallRoot+"/") {
		return false
	}
	lower := strings.ToLower(clean)
	if !strings.Contains(lower, "xboard-node") {
		return false
	}
	switch clean {
	case "/", "/etc", "/usr", "/var", "/var/log", "/var/lib", "/var/cache", "/run", "/tmp", "/home", "/root", "/opt":
		return false
	}
	return true
}

func cleanupFiles(a, b string, err error) error {
	_ = os.Remove(a)
	_ = os.Remove(b)
	return err
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, mode)
}

func runCommand(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

func loadWritableRootConfig(path string) (*config.RootConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}
	rc := &config.RootConfig{}
	if err := yaml.Unmarshal(data, rc); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if len(rc.Instances) == 0 {
		legacy := &config.Config{}
		if err := yaml.Unmarshal(data, legacy); err != nil {
			return nil, fmt.Errorf("parse legacy config: %w", err)
		}
		rc.Config = *legacy
	} else {
		// config.Config.InstanceID has yaml:"-", so restore explicit instance IDs.
		var raw struct {
			Instances []struct {
				ID string `yaml:"id"`
			} `yaml:"instances"`
		}
		if err := yaml.Unmarshal(data, &raw); err == nil {
			for i := 0; i < len(rc.Instances) && i < len(raw.Instances); i++ {
				if raw.Instances[i].ID != "" {
					rc.Instances[i].InstanceID = raw.Instances[i].ID
				}
			}
		}
	}
	return rc, nil
}

func normalizeRootInstances(root *config.RootConfig) []config.Config {
	if len(root.Instances) > 0 {
		return append([]config.Config(nil), root.Instances...)
	}
	if root.Config.Panel.URL != "" || root.Config.IsStandalone() {
		return []config.Config{root.Config}
	}
	return nil
}

func hasNonZeroWS(ws config.WSConfig) bool {
	return ws.StatusInterval != 0 || ws.HandshakeTimeout != 0 ||
		ws.BackoffInitial != 0 || ws.BackoffMax != 0 || ws.DiscoveryInterval != 0
}

func hasNonZeroCert(c config.CertConfig) bool {
	return c.CertMode != "" || c.Domain != "" || c.Email != "" ||
		c.CertFile != "" || c.KeyFile != "" || c.CertDir != "" ||
		c.HTTPPort != 0 || c.AutoTLS || c.DNSProvider != "" ||
		len(c.DNSEnv) > 0 || c.CertContent != "" || c.KeyContent != ""
}

func hasNonZeroNode(n config.NodeConfig) bool {
	return n.PushInterval != 0 || n.PullInterval != 0 ||
		n.TrackInterval != 0 || n.DeviceReportInterval != 0
}

func writeRootConfig(path string, root *config.RootConfig) error {
	fromLegacyFlat := len(root.Instances) == 0 && (root.Config.Panel.URL != "" || root.Config.IsStandalone())
	instances := root.Instances
	if fromLegacyFlat {
		instances = []config.Config{root.Config}
	}
	out := fileRootConfig{
		Instances: make([]fileInstance, 0, len(instances)),
	}

	// Preserve top-level shared settings only when instances[] was already used
	// (avoid duplicating single-instance legacy fields at both root and instances[0]).
	if !fromLegacyFlat {
		p := &root.Config
		out.HealthPort = p.HealthPort
		if p.Log.Level != "" || p.Log.Output != "" {
			out.Log = &fileLogConfig{Level: p.Log.Level, Output: p.Log.Output}
		}
		if p.Kernel.Type != "" || p.Kernel.LogLevel != "" || p.Kernel.GeoDataDir != "" ||
			p.Kernel.CustomConfig != "" || len(p.Kernel.CustomRoute) > 0 || len(p.Kernel.CustomOutbound) > 0 {
			out.Kernel = &fileKernelConfig{
				Type:         p.Kernel.Type,
				LogLevel:     p.Kernel.LogLevel,
				GeoDataDir:   p.Kernel.GeoDataDir,
				CustomConfig: p.Kernel.CustomConfig,
				CustomRoute:  p.Kernel.CustomRoute,
				CustomOut:    p.Kernel.CustomOutbound,
			}
		}
		if hasNonZeroNode(p.Node) {
			out.Node = &fileNodeConfig{
				PushInterval:         p.Node.PushInterval,
				PullInterval:         p.Node.PullInterval,
				TrackInterval:        p.Node.TrackInterval,
				DeviceReportInterval: p.Node.DeviceReportInterval,
			}
		}
		if p.Runtime.GoMemLimit != "" || p.Runtime.GoGCPercent != 0 {
			out.Runtime = &fileRuntimeConfig{GoMemLimit: p.Runtime.GoMemLimit, GoGCPercent: p.Runtime.GoGCPercent}
		}
		if hasNonZeroWS(p.WS) {
			wsCopy := p.WS
			out.WS = &wsCopy
		}
		if hasNonZeroCert(p.Cert) {
			certCopy := p.Cert
			out.Cert = &certCopy
		}
	}

	for _, inst := range instances {
		fi := fileInstance{
			ID: inst.InstanceID,
			Panel: filePanelConfig{
				URL:      inst.Panel.URL,
				TokenEnv: inst.Panel.TokenEnv,
				NodeID:   inst.Panel.NodeID,
				NodeType: inst.Panel.NodeType,
			},
			Kernel: fileKernelConfig{
				Type:         inst.Kernel.Type,
				ConfigDir:    inst.Kernel.ConfigDir,
				LogLevel:     inst.Kernel.LogLevel,
				GeoDataDir:   inst.Kernel.GeoDataDir,
				CustomConfig: inst.Kernel.CustomConfig,
				CustomRoute:  inst.Kernel.CustomRoute,
				CustomOut:    inst.Kernel.CustomOutbound,
			},
			Log: fileLogConfig{
				Level:  inst.Log.Level,
				Output: inst.Log.Output,
			},
			HealthPort: inst.HealthPort,
		}
		if hasNonZeroNode(inst.Node) {
			fi.Node = &fileNodeConfig{
				PushInterval:         inst.Node.PushInterval,
				PullInterval:         inst.Node.PullInterval,
				TrackInterval:        inst.Node.TrackInterval,
				DeviceReportInterval: inst.Node.DeviceReportInterval,
			}
		}
		if inst.Runtime.GoMemLimit != "" || inst.Runtime.GoGCPercent != 0 {
			fi.Runtime = &fileRuntimeConfig{
				GoMemLimit:  inst.Runtime.GoMemLimit,
				GoGCPercent: inst.Runtime.GoGCPercent,
			}
		}
		if inst.Panel.TokenEnv == "" && inst.Panel.Token != "" {
			fi.Panel.Token = inst.Panel.Token
		}
		if inst.IsMachineMode() && inst.Machine != nil {
			fi.Machine = &fileMachineConfig{
				MachineID: inst.Machine.MachineID,
				TokenEnv:  inst.Machine.TokenEnv,
			}
			if inst.Machine.TokenEnv == "" && inst.Machine.Token != "" {
				fi.Machine.Token = inst.Machine.Token
			}
			fi.Panel.NodeID = 0
			fi.Panel.NodeType = ""
		}
		if hasNonZeroCert(inst.Cert) {
			certCopy := inst.Cert
			fi.Cert = &certCopy
		}
		if hasNonZeroWS(inst.WS) {
			wsCopy := inst.WS
			fi.WS = &wsCopy
		}
		if len(inst.Nodes) > 0 {
			fi.Nodes = inst.Nodes
		}
		out.Instances = append(out.Instances, fi)
	}
	data, err := yaml.Marshal(&out)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	return os.WriteFile(path, data, 0o600)
}

func instanceMode(inst config.Config) string {
	if inst.IsMachineMode() {
		return "machine"
	}
	return "node"
}

func collectInstanceRows() ([]instanceRow, error) {
	rows, err := collectRowsFromConfig()
	if err == nil && len(rows) > 0 {
		return rows, nil
	}
	metaRows, metaErr := collectRowsFromMeta()
	if metaErr == nil {
		return metaRows, nil
	}
	if isPermissionDenied(err) {
		return nil, err
	}
	return nil, metaErr
}

func collectRowsFromMeta() ([]instanceRow, error) {
	meta, err := loadInstallMeta(defaultMetaPath)
	if err != nil {
		return nil, err
	}
	serviceStatus := systemctlState()
	health := instanceAwareHealth()
	rows := make([]instanceRow, 0, len(meta.Instances))
	for _, inst := range meta.Instances {
		rows = append(rows, instanceRow{
			ID:      inst.ID,
			Mode:    inst.Mode,
			Panel:   inst.PanelURL,
			Target:  formatTargetWithNodes(inst.NodeID, inst.NodeIDs, inst.MachineID),
			Service: serviceStatus,
			Health:  health,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows, nil
}

func collectRowsFromLegacyConfigs(legacyConfigs []string) []instanceRow {
	var rows []instanceRow
	for _, cfg := range legacyConfigs {
		nid := filepath.Base(filepath.Dir(cfg))
		unit := fmt.Sprintf("xboard-node@%s.service", nid)
		unitState := systemctlUnitState(unit)
		subRows, err := collectRowsFromConfigPath(cfg)
		if err != nil || len(subRows) == 0 {
			rows = append(rows, instanceRow{
				ID:      "legacy-" + nid,
				Mode:    "node",
				Panel:   "-",
				Target:  "node_id=" + nid,
				Service: fmt.Sprintf("%s (%s)", unit, unitState),
				Health:  "n/a",
			})
			continue
		}
		for _, r := range subRows {
			r.Service = fmt.Sprintf("%s (%s)", unit, unitState)
			r.Health = "n/a"
			rows = append(rows, r)
		}
	}
	return rows
}

func collectRowsFromConfig() ([]instanceRow, error) {
	return collectRowsFromConfigPath(defaultConfigPath)
}

func collectRowsFromConfigPath(cfgPath string) ([]instanceRow, error) {
	root, err := loadWritableRootConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	instances := normalizeRootInstances(root)
	if len(instances) == 0 {
		return nil, fmt.Errorf("no instances configured in %s", cfgPath)
	}
	serviceStatus := systemctlState()
	health := instanceAwareHealth()
	rows := make([]instanceRow, 0, len(instances))
	for _, inst := range instances {
		id := inst.InstanceID
		if id == "" {
			if autoID, err := inst.AutoInstanceID(); err == nil {
				id = autoID
			}
		}
		mode := instanceMode(inst)
		var target string
		if mode == "machine" {
			target = formatTarget(nil, machineIDPtr(&inst))
		} else if len(inst.Nodes) > 0 {
			ids := make([]string, 0, len(inst.Nodes))
			for _, n := range inst.Nodes {
				ids = append(ids, strconv.Itoa(n.NodeID))
			}
			target = "node_ids=" + strings.Join(ids, ",")
		} else {
			target = formatTarget(intPtr(inst.Panel.NodeID), nil)
		}
		rows = append(rows, instanceRow{
			ID:      id,
			Mode:    mode,
			Panel:   inst.Panel.URL,
			Target:  target,
			Service: serviceStatus,
			Health:  health,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows, nil
}

func printRows(rows []instanceRow) error {
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tMODE\tPANEL\tTARGET\tSERVICE\tHEALTH")
	for _, row := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", row.ID, row.Mode, row.Panel, row.Target, row.Service, row.Health)
	}
	tw.Flush()
	_, err := fmt.Print(buf.String())
	return err
}

func systemctlState() string {
	return systemctlUnitState(serviceName)
}

func systemctlUnitState(unit string) string {
	cmd := exec.Command("systemctl", "is-active", unit)
	out, err := cmd.CombinedOutput()
	state := strings.TrimSpace(string(out))
	if state != "" {
		return state
	}
	if err != nil {
		return "unknown"
	}
	return state
}

func systemctlUnitInstalled(unit string) bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	out, err := exec.Command("systemctl", "list-unit-files", "--no-legend", "--plain", unit).Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == unit {
			return true
		}
	}
	return false
}

// resolveHealthPortFromConfigErr resolves the active health check port from
// config.yml using the exact same precedence as xboard-node: first non-zero
// instance health_port, falling back to the top-level health_port.
func resolveHealthPortFromConfigErr(cfgPath string) (int, error) {
	root, err := loadWritableRootConfig(cfgPath)
	if err != nil {
		return 0, err
	}
	for _, inst := range root.Instances {
		if inst.HealthPort > 0 {
			return inst.HealthPort, nil
		}
	}
	if root.Config.HealthPort > 0 {
		return root.Config.HealthPort, nil
	}
	return 0, nil
}

// resolveHealthPortFromConfig resolves the active health check port from
// config.yml using the exact same precedence as xboard-node: first non-zero
// instance health_port, falling back to the top-level health_port.
func resolveHealthPortFromConfig(cfgPath string) (int, bool) {
	port, err := resolveHealthPortFromConfigErr(cfgPath)
	if err != nil {
		return 0, false
	}
	return port, true
}

func instanceAwareHealth() string {
	port, cfgErr := resolveHealthPortFromConfigErr(defaultConfigPath)
	if cfgErr != nil {
		meta, metaErr := loadInstallMeta(defaultMetaPath)
		if metaErr == nil {
			for _, inst := range meta.Instances {
				if inst.HealthPort > 0 {
					port = inst.HealthPort
					break
				}
			}
		} else if isPermissionDenied(cfgErr) || isPermissionDenied(metaErr) {
			return "unknown (requires root)"
		}
	}
	if port == 0 {
		return "disabled"
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/healthz", port)
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "down"
	}
	resp.Body.Close()
	if resp.StatusCode == 200 {
		return "ok"
	}
	return "down"
}

func formatTarget(nodeID *int, machineID *int) string {
	return formatTargetWithNodes(nodeID, nil, machineID)
}

func formatTargetWithNodes(nodeID *int, nodeIDs []int, machineID *int) string {
	if machineID != nil && *machineID > 0 {
		return fmt.Sprintf("machine_id=%d", *machineID)
	}
	if len(nodeIDs) > 0 {
		parts := make([]string, 0, len(nodeIDs))
		for _, id := range nodeIDs {
			parts = append(parts, strconv.Itoa(id))
		}
		if len(parts) == 1 {
			return "node_id=" + parts[0]
		}
		return "node_ids=" + strings.Join(parts, ",")
	}
	if nodeID != nil && *nodeID > 0 {
		return fmt.Sprintf("node_id=%d", *nodeID)
	}
	return ""
}

func intPtr(v int) *int {
	if v <= 0 {
		return nil
	}
	vv := v
	return &vv
}

func latestInstanceID(instances []*config.Config) string {
	if len(instances) > 0 {
		id, _ := instances[len(instances)-1].AutoInstanceID()
		return id
	}
	return ""
}

func regenerateServiceFile() error {
	unit := fmt.Sprintf(`[Unit]
Description=Xboard Node Backend
Documentation=https://github.com/zwhy-cs/Xboard-Node
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=%s
EnvironmentFile=-%s
ExecStart=%s -c %s
Restart=always
RestartSec=5
LimitNOFILE=1048576
NoNewPrivileges=true
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
`, defaultInstallRoot, defaultCredentialsPath, defaultBinaryPath, defaultConfigPath)
	return os.WriteFile(serviceFilePath, []byte(unit), 0o644)
}

func machineIDPtr(cfg *config.Config) *int {
	if cfg.Machine == nil || cfg.Machine.MachineID <= 0 {
		return nil
	}
	vv := cfg.Machine.MachineID
	return &vv
}

// ── Internal config subcommands (used by install.sh) ──────────────────

func runConfig(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: xbctl config <init|health-port|cleanup-paths|migrate-kernel|validate|sync-meta>")
	}
	switch args[0] {
	case "init":
		return runConfigInit(args[1:])
	case "health-port":
		return runConfigHealthPort(args[1:])
	case "cleanup-paths":
		return runConfigCleanupPaths(args[1:])
	case "migrate-kernel":
		return runConfigMigrateKernel(args[1:])
	case "validate":
		return runConfigValidate(args[1:])
	case "sync-meta":
		return runConfigSyncMeta(args[1:])
	default:
		return fmt.Errorf("unknown config command: %s", args[0])
	}
}

func runConfigCleanupPaths(args []string) error {
	cfgPath := defaultConfigPath
	for i := 0; i < len(args); i++ {
		if args[i] == "--config" && i+1 < len(args) {
			i++
			cfgPath = args[i]
		}
	}
	for _, p := range collectCustomCleanupPaths(cfgPath) {
		fmt.Println(p)
	}
	return nil
}

func runConfigMigrateKernel(args []string) error {
	cfgPath := defaultConfigPath
	keepBackup := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--config":
			if i+1 < len(args) {
				i++
				cfgPath = args[i]
			}
		case "--keep-backup":
			keepBackup = true
		}
	}
	bak, err := migrateLegacyKernelConfig(cfgPath)
	if err != nil {
		return err
	}
	if bak != "" && !keepBackup {
		_ = os.Remove(bak)
	}
	return nil
}

func runConfigValidate(args []string) error {
	binaryPath := defaultBinaryPath
	cfgPath := defaultConfigPath
	credPath := defaultCredentialsPath
	for i := 0; i < len(args); i++ {
		if i+1 >= len(args) {
			break
		}
		switch args[i] {
		case "--binary":
			i++
			binaryPath = args[i]
		case "--config":
			i++
			cfgPath = args[i]
		case "--credentials":
			i++
			credPath = args[i]
		}
	}
	return validateConfigWithBinary(binaryPath, cfgPath, credPath)
}

func runConfigSyncMeta(args []string) error {
	cfgPath := defaultConfigPath
	metaPath := defaultMetaPath
	ver := "unknown"
	for i := 0; i < len(args); i++ {
		if i+1 >= len(args) {
			break
		}
		switch args[i] {
		case "--config":
			i++
			cfgPath = args[i]
		case "--meta":
			i++
			metaPath = args[i]
		case "--version":
			i++
			ver = args[i]
		}
	}
	root, err := loadWritableRootConfig(cfgPath)
	if err != nil {
		return err
	}
	instances, err := root.NormalizeInstances()
	if err != nil {
		return err
	}
	return writeInstallMetaVersioned(metaPath, root, ver, latestInstanceID(instances))
}

func runConfigInit(args []string) error {
	var (
		configIn       string
		configOut      string
		credentialsIn  string
		credentialsOut string
		metaPath       string
		mode           string
		panelURL       string
		nodeID         int
		nodeType       string
		machineID      int
		kernelType     string
		healthPort     int
		gomemlimit     string
		gogc           int
		installRoot    string
		token          string
		releaseVersion string
	)

	for i := 0; i < len(args); i++ {
		if i+1 >= len(args) {
			break
		}
		switch args[i] {
		case "--config":
			i++
			configIn = args[i]
		case "--output":
			i++
			configOut = args[i]
		case "--credentials-in":
			i++
			credentialsIn = args[i]
		case "--credentials-out":
			i++
			credentialsOut = args[i]
		case "--meta":
			i++
			metaPath = args[i]
		case "--mode":
			i++
			mode = args[i]
		case "--panel-url", "--panel", "-a", "--api":
			i++
			panelURL = args[i]
		case "--node-id":
			i++
			v, err := strconv.Atoi(args[i])
			if err != nil {
				return fmt.Errorf("invalid --node-id: %w", err)
			}
			nodeID = v
		case "--node-type":
			i++
			nodeType = args[i]
		case "--machine-id":
			i++
			v, err := strconv.Atoi(args[i])
			if err != nil {
				return fmt.Errorf("invalid --machine-id: %w", err)
			}
			machineID = v
		case "--kernel":
			i++
			kernelType = args[i]
		case "--health-port":
			i++
			v, err := strconv.Atoi(args[i])
			if err != nil {
				return fmt.Errorf("invalid --health-port: %w", err)
			}
			healthPort = v
		case "--gomemlimit":
			i++
			gomemlimit = args[i]
		case "--gogc":
			i++
			v, err := strconv.Atoi(args[i])
			if err != nil {
				return fmt.Errorf("invalid --gogc: %w", err)
			}
			gogc = v
		case "--install-root":
			i++
			installRoot = args[i]
		case "--token":
			i++
			token = args[i]
		case "--version":
			i++
			releaseVersion = args[i]
		}
	}

	if mode == "" {
		return errors.New("--mode is required (node or machine)")
	}
	if panelURL == "" {
		return errors.New("--panel-url is required")
	}
	if mode == "node" && nodeID <= 0 {
		return errors.New("--node-id is required for node mode")
	}
	if mode == "machine" && machineID <= 0 {
		return errors.New("--machine-id is required for machine mode")
	}
	if kernelType == "" || isLegacyKernelType(kernelType) {
		kernelType = "xray"
	}

	inst := config.Config{
		Panel: config.PanelConfig{URL: panelURL},
		Kernel: config.KernelConfig{
			Type:     kernelType,
			LogLevel: "warn",
		},
		Log:        config.LogConfig{Level: "info", Output: "stdout"},
		HealthPort: healthPort,
	}

	if mode == "machine" {
		inst.Machine = &config.MachineConfig{MachineID: machineID}
	} else {
		inst.Panel.NodeID = nodeID
		if nodeType != "" {
			inst.Panel.NodeType = nodeType
		}
	}

	instanceID, err := inst.AutoInstanceID()
	if err != nil {
		return fmt.Errorf("generate instance ID: %w", err)
	}
	inst.InstanceID = instanceID

	if installRoot == "" {
		installRoot = "/etc/xboard-node"
	}
	inst.Kernel.ConfigDir = filepath.Join(installRoot, "instances", instanceID)

	envKey := "INSTANCE_" + strings.ToUpper(strings.ReplaceAll(instanceID, "-", "_"))
	if mode == "machine" {
		envKey += "_MACHINE_TOKEN"
		inst.Machine.TokenEnv = envKey
	} else {
		envKey += "_API_KEY"
		inst.Panel.TokenEnv = envKey
	}

	if gomemlimit != "" {
		inst.Runtime.GoMemLimit = gomemlimit
	}
	if gogc > 0 {
		inst.Runtime.GoGCPercent = gogc
	}

	root := &config.RootConfig{}
	hasExisting := false
	wasFlatLegacy := false
	if configIn != "" {
		if loaded, loadErr := loadWritableRootConfig(configIn); loadErr == nil {
			root = loaded
			wasFlatLegacy = len(root.Instances) == 0 && (root.Config.Panel.URL != "" || root.Config.IsStandalone())
			hasExisting = len(root.Instances) > 0 || wasFlatLegacy || root.Config.Kernel.Type != ""
		}
	}

	var instances []config.Config
	if hasExisting {
		instances = normalizeRootInstances(root)
		if wasFlatLegacy {
			// Avoid duplicating the legacy single-instance fields at top level once moved into instances[].
			root.Config = config.Config{}
		}
		seen := make(map[string]bool)
		deduped := make([]config.Config, 0, len(instances))
		for _, existing := range instances {
			autoID, idErr := existing.AutoInstanceID()
			if idErr == nil && autoID != "" {
				existing.InstanceID = autoID
			}
			id := existing.InstanceID
			if id != "" && seen[id] {
				continue
			}
			if id != "" {
				seen[id] = true
			}
			deduped = append(deduped, existing)
		}
		instances = deduped
	}

	selfIdx := -1
	for i, existing := range instances {
		if existing.InstanceID == instanceID {
			selfIdx = i
			break
		}
	}
	// Avoid health_port conflict with other existing instances (ValidateStartupLayout
	// rejects duplicate non-zero health_port across instances).
	if inst.HealthPort > 0 {
		for i, existing := range instances {
			if i == selfIdx {
				continue
			}
			if existing.HealthPort == inst.HealthPort {
				inst.HealthPort = 0
				break
			}
		}
	}
	if selfIdx >= 0 {
		instances[selfIdx] = inst
	} else {
		instances = append(instances, inst)
	}
	root.Instances = instances

	if configOut == "" {
		configOut = configIn
	}
	if configOut == "" {
		return errors.New("--output (or --config) is required")
	}
	if err := writeRootConfig(configOut, root); err != nil {
		return err
	}

	if token != "" && credentialsOut != "" {
		if err := mergeCredentials(credentialsIn, credentialsOut, envKey, token); err != nil {
			return err
		}
	}

	if metaPath != "" {
		if err := writeInstallMetaVersioned(metaPath, root, releaseVersion, instanceID); err != nil {
			return err
		}
	}

	fmt.Printf("INSTANCE_ID=%s\n", instanceID)
	fmt.Printf("ENV_KEY=%s\n", envKey)
	return nil
}

func mergeCredentials(srcPath, dstPath, key, value string) error {
	entries := make(map[string]string)
	var order []string
	if srcPath != "" {
		data, err := os.ReadFile(srcPath)
		if err == nil {
			for _, raw := range strings.Split(string(data), "\n") {
				if k, v, ok := parseEnvLine(raw); ok {
					if _, exists := entries[k]; !exists {
						order = append(order, k)
					}
					entries[k] = v
				}
			}
		}
	}
	if _, exists := entries[key]; !exists {
		order = append(order, key)
	}
	entries[key] = value

	var buf strings.Builder
	for _, k := range order {
		fmt.Fprintf(&buf, "%s=%s\n", k, entries[k])
	}
	return os.WriteFile(dstPath, []byte(buf.String()), 0o600)
}

func writeInstallMetaVersioned(path string, root *config.RootConfig, ver, latestID string) error {
	if ver == "" {
		ver = "unknown"
	}
	instances := normalizeRootInstances(root)
	items := make([]instanceSummary, 0, len(instances))
	for i, inst := range instances {
		id := inst.InstanceID
		if id == "" {
			var err error
			id, err = inst.AutoInstanceID()
			if err != nil {
				return err
			}
		}
		if latestID == "" {
			latestID = id
		}
		hp := inst.HealthPort
		if hp == 0 && i == 0 && root.Config.HealthPort > 0 {
			hp = root.Config.HealthPort
		}
		item := instanceSummary{
			ID:         id,
			PanelURL:   inst.Panel.URL,
			Mode:       instanceMode(inst),
			NodeID:     intPtr(inst.Panel.NodeID),
			MachineID:  machineIDPtr(&inst),
			HealthPort: hp,
		}
		if item.Mode == "machine" {
			item.NodeID = nil
		} else if len(inst.Nodes) > 0 {
			nodeIDs := make([]int, 0, len(inst.Nodes))
			for _, n := range inst.Nodes {
				if n.NodeID > 0 {
					nodeIDs = append(nodeIDs, n.NodeID)
				}
			}
			if len(nodeIDs) > 0 {
				item.NodeIDs = nodeIDs
				if item.NodeID == nil && len(nodeIDs) == 1 {
					item.NodeID = intPtr(nodeIDs[0])
				}
			}
		}
		items = append(items, item)
	}
	meta := installMeta{
		ConfigMode:       "instances",
		Version:          ver,
		LatestInstanceID: latestID,
		InstanceCount:    len(items),
		Instances:        items,
		UpdatedAt:        time.Now().UTC().Format("2006-01-02T15:04:05Z"),
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal install meta: %w", err)
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o644)
}

func runConfigHealthPort(args []string) error {
	cfgPath := defaultConfigPath
	for i := 0; i < len(args); i++ {
		if args[i] == "--config" && i+1 < len(args) {
			i++
			cfgPath = args[i]
		}
	}
	if port, ok := resolveHealthPortFromConfig(cfgPath); ok && port > 0 {
		fmt.Println(port)
	}
	return nil
}
