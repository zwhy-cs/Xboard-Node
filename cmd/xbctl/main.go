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
	defaultConfigPath       = "/etc/xboard-node/config.yml"
	defaultMetaPath         = "/etc/xboard-node/install-meta.json"
	defaultBinaryPath       = "/usr/local/bin/xboard-node"
	defaultCLIPath          = "/usr/local/bin/xbctl"
	serviceName             = "xboard-node.service"
	serviceFilePath         = "/etc/systemd/system/xboard-node.service"
	serviceDropInDir        = "/etc/systemd/system/xboard-node.service.d"
	templateServiceName     = "xboard-node@.service"
	templateServiceFilePath = "/etc/systemd/system/xboard-node@.service"
	defaultInstallRoot      = "/etc/xboard-node"
	defaultXrayLogLines     = 20
	maxStatusLogLines       = 5000
	fallbackJournalLines    = 5000
	xrayLogLinePattern      = `^[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}`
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
		in, cleanup, err := openInteractiveInput(os.Stdin, defaultOpenTTY)
		if err == nil {
			defer cleanup()
			return runMenuFrom(in, os.Stdout)
		}
		printUsage()
		return nil
	}
	switch args[0] {
	case "status":
		return runStatus(args[1:])
	case "uninstall":
		return runUninstall(args[1:])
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
  sudo xbctl status [-n N]      查看当前 Xboard-Node 状态并显示最新 xray 日志（默认 20 条）
  sudo xbctl uninstall [--yes]  彻底完全删除 Xboard-Node（含服务、程序、配置与数据）
  sudo xbctl restart            重启 Xboard-Node 服务`)
}

func dispatchMenuChoice(choice string, onStatus, onUninstall, onRestart func() error) error {
	trimmed := strings.TrimSpace(choice)
	switch trimmed {
	case "1":
		return onStatus()
	case "2":
		return onUninstall()
	case "3":
		return onRestart()
	case "0", "":
		return nil
	default:
		return fmt.Errorf("无效选项: %s", trimmed)
	}
}

var errNoInteractiveTTY = errors.New("当前非交互式终端且无可用 TTY，请使用 --yes 参数确认")

func defaultOpenTTY() (*os.File, error) {
	return os.Open("/dev/tty")
}

func openInteractiveInput(stdin *os.File, openTTY func() (*os.File, error)) (io.Reader, func(), error) {
	if stdin != nil && term.IsTerminal(int(stdin.Fd())) {
		return stdin, func() {}, nil
	}
	if openTTY != nil {
		tty, err := openTTY()
		if err == nil && tty != nil {
			return tty, func() { _ = tty.Close() }, nil
		}
	}
	return nil, nil, errNoInteractiveTTY
}

func promptUninstallConfirmation(stdin *os.File, openTTY func() (*os.File, error), out io.Writer) (bool, error) {
	in, cleanup, err := openInteractiveInput(stdin, openTTY)
	if err != nil {
		return false, err
	}
	defer cleanup()
	return readUninstallConfirmation(in, out)
}

func readUninstallConfirmation(in io.Reader, out io.Writer) (bool, error) {
	if out == nil {
		out = os.Stdout
	}
	fmt.Fprint(out, "确认彻底完全删除 Xboard-Node（包含服务、程序、配置、凭据及运行数据）? [y/N]: ")
	reader := bufio.NewReader(in)
	answer, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer = strings.TrimSpace(answer)
	return answer == "y" || answer == "Y", nil
}

func runMenuFrom(in io.Reader, out io.Writer) error {
	if out == nil {
		out = os.Stdout
	}
	reader := bufio.NewReader(in)
	fmt.Fprintln(out, "Xboard-Node 管理菜单:")
	fmt.Fprintln(out, "  1. 查看当前 Xboard-Node 状态及最新 xray 日志")
	fmt.Fprintln(out, "  2. 彻底完全删除 Xboard-Node")
	fmt.Fprintln(out, "  3. 重启 Xboard-Node")
	fmt.Fprintln(out, "  0. 退出")
	fmt.Fprint(out, "请选择 [0-3]: ")

	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return dispatchMenuChoice(
		line,
		func() error { return runStatus(nil) },
		func() error { return runUninstall(nil) },
		runRestart,
	)
}

// ── 1. status (+ latest xray logs) ────────────────────────────────────

func parseStatusArgs(args []string) (int, error) {
	lines := defaultXrayLogLines
	for i := 0; i < len(args); i++ {
		arg := args[i]
		var valStr string
		switch {
		case arg == "-n" || arg == "--lines":
			if i+1 >= len(args) {
				return 0, fmt.Errorf("%s requires a positive integer", arg)
			}
			i++
			valStr = strings.TrimSpace(args[i])
		case strings.HasPrefix(arg, "-n="):
			valStr = strings.TrimSpace(strings.TrimPrefix(arg, "-n="))
		case strings.HasPrefix(arg, "--lines="):
			valStr = strings.TrimSpace(strings.TrimPrefix(arg, "--lines="))
		default:
			return 0, fmt.Errorf("unknown status flag: %s", arg)
		}
		n, err := strconv.Atoi(valStr)
		if err != nil || n <= 0 || n > maxStatusLogLines {
			return 0, fmt.Errorf("invalid log lines %q (must be 1..%d)", valStr, maxStatusLogLines)
		}
		lines = n
	}
	return lines, nil
}

func runStatus(args []string) error {
	logLines, err := parseStatusArgs(args)
	if err != nil {
		return err
	}

	fmt.Println("Xboard-Node 状态")
	fmt.Println()

	permDenied := false
	if os.Geteuid() != 0 {
		if _, err := os.ReadDir(defaultInstallRoot); isPermissionDenied(err) {
			permDenied = true
		}
	}

	ver := "unknown"
	if !permDenied {
		if meta, err := loadInstallMeta(defaultMetaPath); err == nil && strings.TrimSpace(meta.Version) != "" {
			ver = normalizeVersionString(meta.Version)
		} else if isPermissionDenied(err) {
			permDenied = true
		}
	}
	if ver == "unknown" && fileExists(defaultBinaryPath) {
		if out, err := exec.Command(defaultBinaryPath, "-v").CombinedOutput(); err == nil {
			ver = normalizeVersionString(string(out))
		}
	}

	hasStandardService := fileExists(serviceFilePath) || systemctlUnitInstalled(serviceName)
	legacyUnits := discoverLegacyInstanceUnits()
	legacyConfigs := discoverLegacyNodeConfigs(defaultInstallRoot)

	stdState := systemctlState()
	serviceUnhealthy := false
	if hasStandardService && stdState != "active" {
		serviceUnhealthy = true
	}

	health := instanceAwareHealth()
	if strings.HasPrefix(health, "unknown (") {
		permDenied = true
	} else if !hasStandardService && len(legacyUnits) > 0 && !fileExists(defaultConfigPath) {
		health = "n/a (legacy template mode)"
	} else if health == "down" {
		serviceUnhealthy = true
	}

	fmt.Printf("  version:  %s\n", ver)
	if hasStandardService || len(legacyUnits) == 0 {
		fmt.Printf("  service:  %s\n", stdState)
	}
	for _, unit := range legacyUnits {
		st := systemctlUnitState(unit)
		if st != "active" {
			serviceUnhealthy = true
		}
		fmt.Printf("  legacy:   %s (%s)\n", unit, st)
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
	fmt.Printf("最新 %d 条 xray 日志:\n", logLines)
	units := collectStatusJournalUnits(hasStandardService, legacyUnits)
	lines, logErr := fetchLatestXrayLogsForUnits(units, logLines)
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
	} else {
		for _, l := range lines {
			fmt.Println(l)
		}
	}

	if shouldShowFallbackServiceLogs(lines, serviceUnhealthy) {
		svcLines, svcErr := fetchRecentServiceLogsForUnits(units, logLines)
		if svcErr == nil && len(svcLines) > 0 {
			fmt.Println()
			fmt.Printf("最近 %d 条 xboard-node 服务日志 (兜底排障):\n", len(svcLines))
			for _, l := range svcLines {
				fmt.Println(l)
			}
		}
	}
	return nil
}

func shouldShowFallbackServiceLogs(xrayLines []string, serviceUnhealthy bool) bool {
	return len(xrayLines) == 0 || serviceUnhealthy
}

func extractRecentServiceLogLines(raw string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	rawLines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	lines := make([]string, 0, limit)
	for _, r := range rawLines {
		line := strings.TrimSpace(r)
		if line == "" || line == "-- No entries --" || strings.HasPrefix(line, "-- Boot ") || strings.HasPrefix(line, "Hint: You are currently not seeing messages") {
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines
}

func fetchRecentServiceLogsForUnits(units []string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	if _, err := exec.LookPath("journalctl"); err != nil {
		return nil, fmt.Errorf("journalctl unavailable: %w", err)
	}
	args := buildJournalctlXrayArgs(units, limit, false)
	out, err := runJournalctl(args)
	if err != nil {
		return nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return extractRecentServiceLogLines(string(out), limit), nil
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
	rows, _ := collectInstanceRows()

	fmt.Println("检测到当前 Xboard-Node 安装:")
	for _, line := range formatUninstallPreviewLines(systemctlState(), systemdUnits, systemctlUnitState, rows, legacyConfigs) {
		fmt.Println(line)
	}

	if !yes {
		confirmed, err := promptUninstallConfirmation(os.Stdin, defaultOpenTTY, os.Stdout)
		if err != nil {
			return err
		}
		if !confirmed {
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

	selfExecPath, _ := os.Executable()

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

	// Completely purge config, credentials, legacy certs, backups, runtime dirs, and custom dirs.
	purgeDirs := []string{
		filepath.Join(defaultInstallRoot, "certs"),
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

	// Remove xbctl itself last (including non-standard executable location if applicable).
	if err := os.Remove(defaultCLIPath); err != nil && !os.IsNotExist(err) {
		warnings = append(warnings, fmt.Sprintf("remove %s: %v", defaultCLIPath, err))
	}
	if selfExecPath != "" {
		cleanSelf := filepath.Clean(selfExecPath)
		if cleanSelf != filepath.Clean(defaultCLIPath) && isSafeSelfExecutablePath(cleanSelf) {
			if err := os.Remove(cleanSelf); err != nil && !os.IsNotExist(err) {
				warnings = append(warnings, fmt.Sprintf("remove %s: %v", cleanSelf, err))
			} else {
				fmt.Printf("Removed %s\n", cleanSelf)
			}
		}
	}

	// Post-uninstall residual verification.
	residuals := verifyUninstallClean(customPurgePaths)
	for _, r := range residuals {
		warnings = append(warnings, "residual: "+r)
	}

	return finalizeUninstallResult(warnings)
}

func formatUninstallPreviewLines(serviceState string, systemdUnits []string, unitStateFn func(string) string, rows []instanceRow, legacyConfigs []string) []string {
	lines := []string{fmt.Sprintf("  service: %s", serviceState)}
	for _, unit := range systemdUnits {
		if unit == "" || unit == serviceName || unit == templateServiceName {
			continue
		}
		st := "unknown"
		if unitStateFn != nil {
			st = unitStateFn(unit)
		}
		lines = append(lines, fmt.Sprintf("  legacy:  %s (%s)", unit, st))
	}
	for _, r := range rows {
		lines = append(lines, fmt.Sprintf("  instance: %s (mode=%s, panel=%s, %s)", r.ID, r.Mode, r.Panel, r.Target))
	}
	for _, cfg := range legacyConfigs {
		lines = append(lines, fmt.Sprintf("  legacy-config: %s", cfg))
	}
	return lines
}

func finalizeUninstallResult(warnings []string) error {
	if len(warnings) > 0 {
		fmt.Println("删除未彻底完成，检测到以下警告或残留:")
		for _, w := range warnings {
			fmt.Printf("  - %s\n", w)
		}
		return fmt.Errorf("uninstall incomplete: %d warning(s)/residual(s) detected", len(warnings))
	}

	fmt.Println("残留复检通过: 无遗留进程、systemd 单元、二进制或配置目录")
	fmt.Println("Xboard-Node 已彻底完全删除")
	return nil
}

// ── 3. restart ────────────────────────────────────────────────────────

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
			printRecentServiceLogs(serviceName, 20)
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

func normalizeVersionString(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "unknown"
	}
	// e.g. "xboard-node v1.0.3 (built 2026-...)" -> "v1.0.3"
	fields := strings.Fields(s)
	if len(fields) >= 2 && (fields[0] == "xboard-node" || fields[0] == "xbctl") {
		return strings.TrimSpace(fields[1])
	}
	if len(fields) >= 1 {
		return fields[0]
	}
	return "unknown"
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

func isXboardNodeProcess(comm, exe string) bool {
	c := strings.TrimSpace(comm)
	if c == "xboard-node" || strings.HasPrefix(c, "xboard-node-") {
		return true
	}
	if strings.TrimSpace(exe) != "" {
		base := filepath.Base(strings.TrimSuffix(strings.TrimSpace(exe), " (deleted)"))
		if base == "xboard-node" || strings.HasPrefix(base, "xboard-node-") {
			return true
		}
	}
	return false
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
		comm := ""
		if commBytes, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "comm")); err == nil {
			comm = string(commBytes)
		}
		exe := ""
		if link, err := os.Readlink(filepath.Join("/proc", entry.Name(), "exe")); err == nil {
			exe = link
		}
		if isXboardNodeProcess(comm, exe) {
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
		killDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(killDeadline) {
			still, _ := findXboardNodePIDs()
			if len(still) == 0 {
				return
			}
			time.Sleep(100 * time.Millisecond)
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
	killDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(killDeadline) {
		if err := exec.Command("pgrep", "-x", "xboard-node").Run(); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func isPermissionDenied(err error) bool {
	return err != nil && errors.Is(err, os.ErrPermission)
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

	for _, dir := range expandSystemdScanDirs([]string{
		"/etc/systemd/system",
		"/run/systemd/system",
		"/lib/systemd/system",
		"/usr/lib/systemd/system",
	}) {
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

func expandSystemdScanDirs(baseDirs []string) []string {
	dirSet := make(map[string]bool)
	var out []string
	add := func(d string) {
		clean := filepath.Clean(d)
		if !dirSet[clean] {
			dirSet[clean] = true
			out = append(out, clean)
		}
	}
	for _, base := range baseDirs {
		add(base)
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() && (strings.HasSuffix(name, ".wants") || strings.HasSuffix(name, ".requires")) {
				add(filepath.Join(base, name))
			}
		}
	}
	return out
}

func collectSystemdCleanupTargets() (files []string, dirs []string) {
	files, dirs = collectSystemdCleanupTargetsIn([]string{
		"/etc/systemd/system",
		"/run/systemd/system",
		"/lib/systemd/system",
		"/usr/lib/systemd/system",
	})
	fileSet := make(map[string]bool, len(files)+10)
	dirSet := make(map[string]bool, len(dirs)+2)
	for _, f := range files {
		fileSet[f] = true
	}
	for _, d := range dirs {
		dirSet[d] = true
	}
	for _, p := range []string{
		serviceFilePath,
		serviceFilePath + ".bak",
		serviceFilePath + ".new",
		templateServiceFilePath,
		templateServiceFilePath + ".bak",
		templateServiceFilePath + ".new",
		"/lib/systemd/system/" + serviceName,
		"/lib/systemd/system/" + templateServiceName,
		"/usr/lib/systemd/system/" + serviceName,
		"/usr/lib/systemd/system/" + templateServiceName,
		"/etc/systemd/system/multi-user.target.wants/" + serviceName,
	} {
		fileSet[p] = true
	}
	dirSet[serviceDropInDir] = true
	dirSet[templateServiceFilePath+".d"] = true

	files = files[:0]
	for f := range fileSet {
		files = append(files, f)
	}
	dirs = dirs[:0]
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(files)
	sort.Strings(dirs)
	return files, dirs
}

func collectSystemdCleanupTargetsIn(baseDirs []string) (files []string, dirs []string) {
	fileSet := make(map[string]bool)
	dirSet := make(map[string]bool)
	for _, dir := range expandSystemdScanDirs(baseDirs) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			full := filepath.Join(dir, name)
			if strings.HasPrefix(name, ".xboard-node") && strings.Contains(name, ".service.tmp-") {
				fileSet[full] = true
				continue
			}
			if !strings.HasPrefix(name, "xboard-node") {
				continue
			}
			if strings.HasSuffix(name, ".service.d") {
				if info, lerr := os.Lstat(full); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
					fileSet[full] = true
				} else {
					dirSet[full] = true
				}
			} else if strings.HasSuffix(name, ".service") || strings.HasSuffix(name, ".service.bak") || strings.HasSuffix(name, ".service.new") {
				fileSet[full] = true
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

func isSafeSelfExecutablePath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	clean := filepath.Clean(p)
	return filepath.Base(clean) == "xbctl"
}

func verifyUninstallClean(extraPaths []string) []string {
	var residuals []string
	if pids, ok := findXboardNodePIDs(); ok && len(pids) > 0 {
		pidStrs := make([]string, 0, len(pids))
		for _, pid := range pids {
			pidStrs = append(pidStrs, strconv.Itoa(pid))
		}
		residuals = append(residuals, fmt.Sprintf("running xboard-node process(es): pid=%s", strings.Join(pidStrs, ",")))
	}
	unitFiles, unitDirs := collectSystemdCleanupTargets()
	for _, f := range unitFiles {
		if pathExists(f) {
			residuals = append(residuals, "systemd file: "+f)
		}
	}
	for _, d := range unitDirs {
		if pathExists(d) {
			residuals = append(residuals, "systemd dir: "+d)
		}
	}
	for _, p := range []string{
		defaultBinaryPath,
		defaultCLIPath,
		"/usr/bin/xboard-node",
		"/usr/bin/xbctl",
		defaultInstallRoot,
		"/var/log/xboard-node",
		"/var/lib/xboard-node",
		"/var/cache/xboard-node",
		"/run/xboard-node",
	} {
		if pathExists(p) {
			residuals = append(residuals, "path: "+p)
		}
	}
	seenExtra := make(map[string]bool)
	for _, p := range extraPaths {
		clean := filepath.Clean(p)
		if seenExtra[clean] {
			continue
		}
		seenExtra[clean] = true
		if pathExists(clean) {
			residuals = append(residuals, "custom path: "+clean)
		}
	}
	return residuals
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

func collectCustomCleanupPaths(configPath string) []string {
	seen := make(map[string]bool)
	var candidates []string
	addIfSafe := func(p string) {
		if isSafeCustomCleanupPath(p) {
			clean := filepath.Clean(p)
			if !seen[clean] {
				seen[clean] = true
				candidates = append(candidates, clean)
			}
		}
	}

	if root, err := loadWritableRootConfig(configPath); err == nil {
		collectFrom := func(c config.Config) {
			addIfSafe(c.Kernel.ConfigDir)
			addIfSafe(c.Kernel.GeoDataDir)
			addIfSafe(c.Kernel.CustomConfig)
			out := strings.TrimSpace(c.Log.Output)
			if out != "" && out != "stdout" && out != "stderr" {
				addIfSafe(out)
			}
			for _, n := range c.Nodes {
				if n.Kernel != nil {
					addIfSafe(n.Kernel.ConfigDir)
					addIfSafe(n.Kernel.GeoDataDir)
					addIfSafe(n.Kernel.CustomConfig)
				}
			}
		}
		collectFrom(root.Config)
		for _, inst := range root.Instances {
			collectFrom(inst)
		}
	}

	// Also walk raw YAML so legacy keys removed from typed structs (such as cert_dir)
	// are still discovered and cleaned safely during complete uninstall.
	if data, err := os.ReadFile(configPath); err == nil {
		for _, p := range collectRawYAMLCustomCleanupPaths(data) {
			addIfSafe(p)
		}
	}

	sort.Strings(candidates)
	return candidates
}

func collectRawYAMLCustomCleanupPaths(data []byte) []string {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil
	}
	var out []string
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n == nil {
			return
		}
		switch n.Kind {
		case yaml.DocumentNode, yaml.SequenceNode:
			for _, c := range n.Content {
				walk(c)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				k := strings.ToLower(strings.TrimSpace(n.Content[i].Value))
				v := n.Content[i+1]
				switch k {
				case "config_dir", "geo_data_dir", "custom_config", "cert_dir", "output":
					if v.Kind == yaml.ScalarNode {
						val := strings.TrimSpace(v.Value)
						if val != "" && val != "stdout" && val != "stderr" && isSafeCustomCleanupPath(val) {
							out = append(out, filepath.Clean(val))
						}
					}
				default:
					walk(v)
				}
			}
		}
	}
	walk(&doc)
	return out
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

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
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
	if root.Config.Panel.URL != "" {
		return []config.Config{root.Config}
	}
	return nil
}

func hasNonZeroWS(ws config.WSConfig) bool {
	return ws.StatusInterval != 0 || ws.HandshakeTimeout != 0 ||
		ws.BackoffInitial != 0 || ws.BackoffMax != 0 || ws.DiscoveryInterval != 0
}

func hasNonZeroNode(n config.NodeConfig) bool {
	return n.PushInterval != 0 || n.PullInterval != 0 ||
		n.TrackInterval != 0 || n.DeviceReportInterval != 0
}

func writeRootConfig(path string, root *config.RootConfig) error {
	fromLegacyFlat := len(root.Instances) == 0 && root.Config.Panel.URL != ""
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
		return errors.New("usage: xbctl config <init|health-port|cleanup-paths>")
	}
	switch args[0] {
	case "init":
		return runConfigInit(args[1:])
	case "health-port":
		return runConfigHealthPort(args[1:])
	case "cleanup-paths":
		return runConfigCleanupPaths(args[1:])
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
	if mode == "node" && strings.TrimSpace(nodeType) != "" {
		normalizedType := strings.ToLower(strings.TrimSpace(nodeType))
		if normalizedType != "vless" && normalizedType != "shadowsocks" {
			return fmt.Errorf("unsupported --node-type %q: only vless (REALITY) and shadowsocks are supported", nodeType)
		}
		nodeType = normalizedType
	}
	normalizedKernel := strings.ToLower(strings.TrimSpace(kernelType))
	if normalizedKernel == "" {
		kernelType = "xray"
	} else if normalizedKernel == "xray" {
		kernelType = "xray"
	} else {
		return fmt.Errorf("unsupported --kernel %q: only xray is supported", kernelType)
	}

	inst := config.Config{
		Panel: config.PanelConfig{URL: panelURL},
		Kernel: config.KernelConfig{
			Type:     kernelType,
			LogLevel: "warning",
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
			wasFlatLegacy = len(root.Instances) == 0 && root.Config.Panel.URL != ""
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
	ver = normalizeVersionString(ver)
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
