package main

import (
	"bufio"
	"bytes"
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
	defaultInstallRoot   = "/etc/xboard-node"
	defaultConfigPath    = "/etc/xboard-node/config.yml"
	defaultBinaryPath    = "/usr/local/bin/xboard-node"
	defaultCLIPath       = "/usr/local/bin/xbctl"
	serviceName          = "xboard-node.service"
	serviceFilePath      = "/etc/systemd/system/xboard-node.service"
	templateServiceName  = "xboard-node@.service"
	defaultXrayLogLines  = 20
	maxStatusLogLines    = 5000
	fallbackJournalLines = 5000
	xrayLogLinePattern   = `^[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}`
)

var (
	version   = "dev"
	buildTime = "unknown"

	systemdBaseDirs = []string{
		"/etc/systemd/system",
		"/run/systemd/system",
		"/lib/systemd/system",
		"/usr/lib/systemd/system",
	}
	errNoInteractiveTTY = errors.New("当前非交互式终端且无可用 TTY，请使用 --yes 参数确认")
)

type instanceRow struct {
	ID      string
	Mode    string
	Panel   string
	Target  string
	Service string
	Health  string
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
	switch strings.TrimSpace(choice) {
	case "1":
		return onStatus()
	case "2":
		return onUninstall()
	case "3":
		return onRestart()
	case "0", "":
		return nil
	default:
		return fmt.Errorf("无效选项: %s", strings.TrimSpace(choice))
	}
}

func defaultOpenTTY() (*os.File, error) { return os.Open("/dev/tty") }

func openInteractiveInput(stdin *os.File, openTTY func() (*os.File, error)) (io.Reader, func(), error) {
	if stdin != nil && term.IsTerminal(int(stdin.Fd())) {
		return stdin, func() {}, nil
	}
	if openTTY != nil {
		if tty, err := openTTY(); err == nil && tty != nil {
			return tty, func() { _ = tty.Close() }, nil
		}
	}
	return nil, nil, errNoInteractiveTTY
}

func runMenuFrom(in io.Reader, out io.Writer) error {
	if out == nil {
		out = os.Stdout
	}
	fmt.Fprintln(out, "Xboard-Node 管理菜单:")
	fmt.Fprintln(out, "  1. 查看当前 Xboard-Node 状态及最新 xray 日志")
	fmt.Fprintln(out, "  2. 彻底完全删除 Xboard-Node")
	fmt.Fprintln(out, "  3. 重启 Xboard-Node")
	fmt.Fprintln(out, "  0. 退出")
	fmt.Fprint(out, "请选择 [0-3]: ")

	line, err := bufio.NewReader(in).ReadString('\n')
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

func readUninstallConfirmation(in io.Reader, out io.Writer) (bool, error) {
	if out == nil {
		out = os.Stdout
	}
	fmt.Fprint(out, "确认彻底完全删除 Xboard-Node（包含服务、程序、配置、凭据及运行数据）? [y/N]: ")
	answer, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	a := strings.TrimSpace(answer)
	return a == "y" || a == "Y", nil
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
		if _, err := os.ReadDir(defaultInstallRoot); errors.Is(err, os.ErrPermission) {
			permDenied = true
		}
	}

	ver := "unknown"
	if fileExists(defaultBinaryPath) {
		if out, err := exec.Command(defaultBinaryPath, "-v").CombinedOutput(); err == nil {
			ver = normalizeVersionString(string(out))
		}
	}

	svcState := systemctlUnitState(serviceName)
	health := checkHealth(defaultConfigPath)
	if strings.HasPrefix(health, "unknown (") {
		permDenied = true
	}
	unhealthy := (fileExists(serviceFilePath) && svcState != "active") || health == "down"

	fmt.Printf("  version:  %s\n", ver)
	fmt.Printf("  service:  %s\n", svcState)
	fmt.Printf("  health:   %s\n", health)
	fmt.Println()

	rows, rowErr := collectInstanceRows(defaultConfigPath, svcState, health)
	if errors.Is(rowErr, os.ErrPermission) {
		permDenied = true
	}
	if len(rows) > 0 {
		printRows(rows)
	} else if permDenied {
		fmt.Println("  (无权读取实例配置，请使用 sudo xbctl status)")
	} else {
		fmt.Printf("  (未检测到实例配置: %v)\n", rowErr)
	}

	if permDenied {
		fmt.Println()
		fmt.Println("提示: 当前非 root 用户无权读取 /etc/xboard-node 配置或完整系统日志，请使用 sudo xbctl status")
	}

	fmt.Println()
	fmt.Printf("最新 %d 条 xray 日志:\n", logLines)
	xrayLines, logErr := fetchLatestXrayLogs(serviceName, logLines)
	if logErr != nil {
		fmt.Printf("  (获取日志失败: %v)\n", logErr)
		return nil
	}
	if len(xrayLines) == 0 {
		if permDenied {
			fmt.Println("  (暂无可见 xray 日志，请使用 sudo xbctl status 查看完整系统日志)")
		} else {
			fmt.Println("  (暂无 xray 日志)")
		}
	} else {
		for _, l := range xrayLines {
			fmt.Println(l)
		}
	}

	if len(xrayLines) == 0 || unhealthy {
		if svcLines, err := fetchRecentServiceLogs(serviceName, logLines); err == nil && len(svcLines) > 0 {
			fmt.Println()
			fmt.Printf("最近 %d 条 xboard-node 服务日志 (兜底排障):\n", len(svcLines))
			for _, l := range svcLines {
				fmt.Println(l)
			}
		}
	}
	return nil
}

func runJournalctl(args []string) ([]byte, error) {
	out, err := exec.Command("journalctl", args...).CombinedOutput()
	if os.Geteuid() != 0 && (err != nil || strings.Contains(string(out), "not seeing messages")) {
		if _, sudoErr := exec.LookPath("sudo"); sudoErr == nil {
			if out2, err2 := exec.Command("sudo", append([]string{"-n", "journalctl"}, args...)...).CombinedOutput(); err2 == nil {
				return out2, nil
			}
		}
	}
	return out, err
}

func fetchLatestXrayLogs(unit string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	if _, err := exec.LookPath("journalctl"); err != nil {
		return nil, fmt.Errorf("journalctl unavailable: %w", err)
	}
	args := []string{"-u", unit, "--no-pager", "-o", "cat", "-g", xrayLogLinePattern, "-n", strconv.Itoa(limit)}
	if out, err := runJournalctl(args); err == nil {
		return extractXrayLogLines(string(out), limit), nil
	}
	fbArgs := []string{"-u", unit, "--no-pager", "-o", "cat", "-n", strconv.Itoa(fallbackJournalLines)}
	out, err := runJournalctl(fbArgs)
	if err != nil {
		return nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return extractXrayLogLines(string(out), limit), nil
}

func fetchRecentServiceLogs(unit string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	out, err := runJournalctl([]string{"-u", unit, "--no-pager", "-o", "cat", "-n", strconv.Itoa(limit)})
	if err != nil {
		return nil, err
	}
	return extractRecentServiceLogLines(string(out), limit), nil
}

func extractXrayLogLines(raw string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	var out []string
	for _, r := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if line := strings.TrimSpace(r); isXrayLogLine(line) {
			out = append(out, line)
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

func extractRecentServiceLogLines(raw string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	var out []string
	for _, r := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(r)
		if line == "" || line == "-- No entries --" || strings.HasPrefix(line, "-- Boot ") || strings.HasPrefix(line, "Hint: You are currently not seeing messages") {
			continue
		}
		out = append(out, line)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// isXrayLogLine matches xray-core console timestamps: "YYYY/MM/DD HH:MM:SS".
func isXrayLogLine(line string) bool {
	if len(line) < 19 {
		return false
	}
	d := func(b byte) bool { return b >= '0' && b <= '9' }
	return d(line[0]) && d(line[1]) && d(line[2]) && d(line[3]) && line[4] == '/' &&
		d(line[5]) && d(line[6]) && line[7] == '/' &&
		d(line[8]) && d(line[9]) && line[10] == ' ' &&
		d(line[11]) && d(line[12]) && line[13] == ':' &&
		d(line[14]) && d(line[15]) && line[16] == ':' &&
		d(line[17]) && d(line[18])
}

// ── 2. uninstall (complete purge for Node mode & Machine mode) ────────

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
			// Always performs complete purge; accepted for compatibility.
		default:
			return fmt.Errorf("unknown uninstall flag: %s", a)
		}
	}

	units := discoverXboardSystemdUnits()
	rows, _ := collectInstanceRows(defaultConfigPath, systemctlUnitState(serviceName), "")

	fmt.Println("检测到当前 Xboard-Node 安装:")
	fmt.Printf("  service: %s\n", systemctlUnitState(serviceName))
	for _, u := range units {
		if u != serviceName && u != templateServiceName {
			fmt.Printf("  unit:    %s (%s)\n", u, systemctlUnitState(u))
		}
	}
	for _, r := range rows {
		fmt.Printf("  instance: %s (mode=%s, panel=%s, %s)\n", r.ID, r.Mode, r.Panel, r.Target)
	}

	if !yes {
		in, cleanup, err := openInteractiveInput(os.Stdin, defaultOpenTTY)
		if err != nil {
			return err
		}
		defer cleanup()
		ok, err := readUninstallConfirmation(in, os.Stdout)
		if err != nil {
			return err
		}
		if !ok {
			fmt.Println("已取消删除")
			return nil
		}
	}

	var warnings []string
	selfExecPath, _ := os.Executable()

	// 1. Stop and disable all xboard-node systemd units (standard + any legacy xboard-node@*).
	if _, err := exec.LookPath("systemctl"); err == nil {
		allUnits := dedupeStrings(append([]string{serviceName}, units...))
		for _, u := range allUnits {
			if u != templateServiceName {
				_ = exec.Command("systemctl", "stop", u).Run()
			}
			_ = exec.Command("systemctl", "disable", u).Run()
		}
	}

	// 2. Terminate any lingering xboard-node processes holding ports.
	terminateLingeringProcesses()

	// 3. Remove all xboard-node systemd unit files, drop-ins, wants symlinks, and temp files.
	unitFiles, unitDirs := collectSystemdCleanupTargets(systemdBaseDirs)
	for _, f := range unitFiles {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			warnings = append(warnings, fmt.Sprintf("remove %s: %v", f, err))
		}
	}
	for _, d := range unitDirs {
		if err := os.RemoveAll(d); err != nil && !os.IsNotExist(err) {
			warnings = append(warnings, fmt.Sprintf("remove %s: %v", d, err))
		}
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		_ = exec.Command("systemctl", "daemon-reload").Run()
		_ = exec.Command("systemctl", "reset-failed").Run()
	}

	// 4. Remove binaries, symlinks, and leftover temp/backup files (remove xbctl last).
	for _, p := range []string{
		defaultBinaryPath,
		defaultBinaryPath + ".bak",
		defaultBinaryPath + ".new",
		"/usr/local/bin/.xboard-node.new",
		"/usr/bin/xboard-node",
		defaultCLIPath + ".bak",
		defaultCLIPath + ".new",
		"/usr/local/bin/.xbctl.new",
		"/usr/bin/xbctl",
	} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			warnings = append(warnings, fmt.Sprintf("remove %s: %v", p, err))
		}
	}

	// 5. Purge all config, credentials, instances, backups, certs, and runtime directories.
	for _, d := range []string{
		defaultInstallRoot,
		"/var/log/xboard-node",
		"/var/lib/xboard-node",
		"/var/cache/xboard-node",
		"/run/xboard-node",
	} {
		if !pathExists(d) {
			continue
		}
		if err := os.RemoveAll(d); err != nil {
			warnings = append(warnings, fmt.Sprintf("remove %s: %v", d, err))
		} else {
			fmt.Printf("Removed %s\n", d)
		}
	}

	// 6. Remove xbctl itself last.
	if err := os.Remove(defaultCLIPath); err != nil && !os.IsNotExist(err) {
		warnings = append(warnings, fmt.Sprintf("remove %s: %v", defaultCLIPath, err))
	}
	if cleanSelf := filepath.Clean(selfExecPath); selfExecPath != "" && cleanSelf != defaultCLIPath && filepath.Base(cleanSelf) == "xbctl" && filepath.IsAbs(cleanSelf) {
		if err := os.Remove(cleanSelf); err != nil && !os.IsNotExist(err) {
			warnings = append(warnings, fmt.Sprintf("remove %s: %v", cleanSelf, err))
		}
	}

	// 7. Verify zero residuals remain.
	for _, r := range verifyUninstallClean(systemdBaseDirs) {
		warnings = append(warnings, "residual: "+r)
	}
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
	if !fileExists(serviceFilePath) && !systemctlUnitInstalled(serviceName) {
		return fmt.Errorf("未检测到已安装的 Xboard-Node 服务 (%s)", serviceName)
	}
	fmt.Println("正在重启 Xboard-Node...")
	cmd := exec.Command("systemctl", "restart", serviceName)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("restart service: %w", err)
	}
	if err := waitForServiceHealthy(30 * time.Second); err != nil {
		if lines, lerr := fetchRecentServiceLogs(serviceName, 20); lerr == nil {
			for _, l := range lines {
				fmt.Println(l)
			}
		}
		return fmt.Errorf("service restarted but health check failed: %w", err)
	}
	fmt.Printf("重启成功 (service=%s, health=%s)\n", systemctlUnitState(serviceName), checkHealth(defaultConfigPath))
	return nil
}

func waitForServiceHealthy(timeout time.Duration) error {
	if checkHealth(defaultConfigPath) == "disabled" {
		time.Sleep(2 * time.Second)
		if st := systemctlUnitState(serviceName); st != "active" {
			return fmt.Errorf("service state is %q (expected active)", st)
		}
		return nil
	}
	deadline := time.Now().Add(timeout)
	graceUntil := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := systemctlUnitState(serviceName)
		if st == "active" && checkHealth(defaultConfigPath) == "ok" {
			return nil
		}
		if time.Now().After(graceUntil) && (st == "failed" || st == "inactive") {
			return fmt.Errorf("service exited prematurely (state=%s)", st)
		}
		time.Sleep(1 * time.Second)
	}
	return fmt.Errorf("health check timed out after %v (service=%s)", timeout, systemctlUnitState(serviceName))
}

// ── Process & Systemd helpers ─────────────────────────────────────────

func isXboardNodeProcess(comm, exe string) bool {
	c := strings.TrimSpace(comm)
	if c == "xboard-node" || strings.HasPrefix(c, "xboard-node-") {
		return true
	}
	if exe = strings.TrimSpace(exe); exe != "" {
		base := filepath.Base(strings.TrimSuffix(exe, " (deleted)"))
		if base == "xboard-node" || strings.HasPrefix(base, "xboard-node-") {
			return true
		}
	}
	return false
}

func findXboardNodePIDs() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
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
		commBytes, _ := os.ReadFile(filepath.Join("/proc", entry.Name(), "comm"))
		exe, _ := os.Readlink(filepath.Join("/proc", entry.Name(), "exe"))
		if isXboardNodeProcess(string(commBytes), exe) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func terminateLingeringProcesses() {
	pids := findXboardNodePIDs()
	if len(pids) == 0 {
		return
	}
	for _, pid := range pids {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Signal(syscall.SIGTERM)
		}
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if len(findXboardNodePIDs()) == 0 {
			return
		}
	}
	for _, pid := range findXboardNodePIDs() {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if len(findXboardNodePIDs()) == 0 {
			return
		}
	}
}

func expandSystemdScanDirs(baseDirs []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(d string) {
		if clean := filepath.Clean(d); !seen[clean] {
			seen[clean] = true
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
			if e.IsDir() && (strings.HasSuffix(e.Name(), ".wants") || strings.HasSuffix(e.Name(), ".requires")) {
				add(filepath.Join(base, e.Name()))
			}
		}
	}
	return out
}

func discoverXboardSystemdUnits() []string {
	seen := make(map[string]bool)
	add := func(u string) {
		u = strings.TrimSpace(u)
		if strings.HasPrefix(u, "xboard-node") && strings.HasSuffix(u, ".service") {
			seen[u] = true
		}
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		for _, args := range [][]string{
			{"list-units", "--all", "--no-legend", "--plain", "xboard-node*"},
			{"list-unit-files", "--no-legend", "--plain", "xboard-node*"},
		} {
			if out, err := exec.Command("systemctl", args...).Output(); err == nil {
				for _, line := range strings.Split(string(out), "\n") {
					if fields := strings.Fields(line); len(fields) > 0 {
						add(fields[0])
					}
				}
			}
		}
	}
	for _, dir := range expandSystemdScanDirs(systemdBaseDirs) {
		if entries, err := os.ReadDir(dir); err == nil {
			for _, e := range entries {
				add(e.Name())
			}
		}
	}
	units := make([]string, 0, len(seen))
	for u := range seen {
		units = append(units, u)
	}
	sort.Strings(units)
	return units
}

func collectSystemdCleanupTargets(baseDirs []string) (files []string, dirs []string) {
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
				if info, err := os.Lstat(full); err == nil && info.Mode()&os.ModeSymlink != 0 {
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

func verifyUninstallClean(baseDirs []string) []string {
	var residuals []string
	if pids := findXboardNodePIDs(); len(pids) > 0 {
		strs := make([]string, len(pids))
		for i, p := range pids {
			strs[i] = strconv.Itoa(p)
		}
		residuals = append(residuals, "running xboard-node process(es): pid="+strings.Join(strs, ","))
	}
	unitFiles, unitDirs := collectSystemdCleanupTargets(baseDirs)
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
		defaultBinaryPath, defaultCLIPath, "/usr/bin/xboard-node", "/usr/bin/xbctl",
		defaultInstallRoot, "/var/log/xboard-node", "/var/lib/xboard-node", "/var/cache/xboard-node", "/run/xboard-node",
	} {
		if pathExists(p) {
			residuals = append(residuals, "path: "+p)
		}
	}
	return residuals
}

// ── Config & Status helpers ───────────────────────────────────────────

func loadRawRootConfig(path string) (*config.RootConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	rc := &config.RootConfig{}
	if err := yaml.Unmarshal(data, rc); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if len(rc.Instances) == 0 {
		var flat config.Config
		if err := yaml.Unmarshal(data, &flat); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
		rc.Config = flat
	}
	return rc, nil
}

func extractInstances(root *config.RootConfig) []config.Config {
	if len(root.Instances) > 0 {
		return append([]config.Config(nil), root.Instances...)
	}
	if root.Config.Panel.URL != "" {
		return []config.Config{root.Config}
	}
	return nil
}

func resolveHealthPort(cfgPath string) (int, error) {
	root, err := loadRawRootConfig(cfgPath)
	if err != nil {
		return 0, err
	}
	for _, inst := range root.Instances {
		if inst.HealthPort > 0 {
			return inst.HealthPort, nil
		}
	}
	return root.Config.HealthPort, nil
}

func checkHealth(cfgPath string) string {
	port, err := resolveHealthPort(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "unknown (requires root)"
		}
		return "disabled"
	}
	if port <= 0 {
		return "disabled"
	}
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		return "down"
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return "ok"
	}
	return "down"
}

func collectInstanceRows(cfgPath, svcState, health string) ([]instanceRow, error) {
	root, err := loadRawRootConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	instances := extractInstances(root)
	if len(instances) == 0 {
		return nil, fmt.Errorf("no instances configured in %s", cfgPath)
	}
	rows := make([]instanceRow, 0, len(instances))
	for _, inst := range instances {
		id := inst.InstanceID
		if id == "" {
			id, _ = inst.AutoInstanceID()
		}
		mode := "node"
		var target string
		if inst.IsMachineMode() {
			mode = "machine"
			target = fmt.Sprintf("machine_id=%d", inst.Machine.MachineID)
		} else if len(inst.Nodes) > 0 {
			ids := make([]string, len(inst.Nodes))
			for i, n := range inst.Nodes {
				ids[i] = strconv.Itoa(n.NodeID)
			}
			target = "node_ids=" + strings.Join(ids, ",")
		} else {
			target = fmt.Sprintf("node_id=%d", inst.Panel.NodeID)
		}
		rows = append(rows, instanceRow{
			ID: id, Mode: mode, Panel: inst.Panel.URL, Target: target, Service: svcState, Health: health,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows, nil
}

func printRows(rows []instanceRow) {
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tMODE\tPANEL\tTARGET\tSERVICE\tHEALTH")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Mode, r.Panel, r.Target, r.Service, r.Health)
	}
	tw.Flush()
	fmt.Print(buf.String())
}

// ── Internal config helper (used by install.sh) ───────────────────────

func runConfig(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: xbctl config <init|health-port>")
	}
	switch args[0] {
	case "init":
		return runConfigInit(args[1:])
	case "health-port":
		return runConfigHealthPort(args[1:])
	default:
		return fmt.Errorf("unknown config command: %s", args[0])
	}
}

func runConfigHealthPort(args []string) error {
	cfgPath := defaultConfigPath
	for i := 0; i < len(args); i++ {
		if args[i] == "--config" && i+1 < len(args) {
			i++
			cfgPath = args[i]
		}
	}
	if port, err := resolveHealthPort(cfgPath); err == nil && port > 0 {
		fmt.Println(port)
	}
	return nil
}

func runConfigInit(args []string) error {
	var (
		configIn, configOut, credIn, credOut string
		mode, panelURL, nodeType, token      string
		gomemlimit, installRoot              string
		nodeID, machineID, healthPort, gogc  int
	)
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--config":
			i++
			configIn = args[i]
		case "--output":
			i++
			configOut = args[i]
		case "--credentials-in":
			i++
			credIn = args[i]
		case "--credentials-out":
			i++
			credOut = args[i]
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
		}
	}

	if mode != "node" && mode != "machine" {
		return errors.New("--mode must be node or machine")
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
		nt := strings.ToLower(strings.TrimSpace(nodeType))
		if nt != "vless" && nt != "shadowsocks" {
			return fmt.Errorf("unsupported --node-type %q: only vless (REALITY) and shadowsocks are supported", nodeType)
		}
		nodeType = nt
	}
	if installRoot == "" {
		installRoot = defaultInstallRoot
	}

	inst := config.Config{
		Panel: config.PanelConfig{URL: panelURL},
		Kernel: config.KernelConfig{
			Type:     "xray",
			LogLevel: "warning",
		},
		Log:        config.LogConfig{Level: "info", Output: "stdout"},
		HealthPort: healthPort,
		Runtime:    config.RuntimeConfig{GoMemLimit: gomemlimit, GoGCPercent: gogc},
	}
	if mode == "machine" {
		inst.Machine = &config.MachineConfig{MachineID: machineID}
	} else {
		inst.Panel.NodeID = nodeID
		inst.Panel.NodeType = nodeType
	}

	instanceID, err := inst.AutoInstanceID()
	if err != nil {
		return fmt.Errorf("generate instance ID: %w", err)
	}
	inst.InstanceID = instanceID
	inst.Kernel.ConfigDir = filepath.Join(installRoot, "instances", instanceID)

	envKey := "INSTANCE_" + strings.ToUpper(strings.ReplaceAll(instanceID, "-", "_"))
	if mode == "machine" {
		envKey += "_MACHINE_TOKEN"
		inst.Machine.TokenEnv = envKey
	} else {
		envKey += "_API_KEY"
		inst.Panel.TokenEnv = envKey
	}

	root := &config.RootConfig{}
	if configIn != "" {
		if loaded, err := loadRawRootConfig(configIn); err == nil {
			root = loaded
			if len(root.Instances) == 0 && root.Config.Panel.URL != "" {
				root.Instances = []config.Config{root.Config}
				root.Config = config.Config{}
			}
		}
	}

	instances := make([]config.Config, 0, len(root.Instances)+1)
	seen := make(map[string]bool)
	selfIdx := -1
	for _, existing := range root.Instances {
		if autoID, err := existing.AutoInstanceID(); err == nil && autoID != "" {
			existing.InstanceID = autoID
		}
		if existing.InstanceID != "" && seen[existing.InstanceID] {
			continue
		}
		if existing.InstanceID != "" {
			seen[existing.InstanceID] = true
		}
		if existing.InstanceID == instanceID {
			selfIdx = len(instances)
		}
		instances = append(instances, existing)
	}

	// Avoid duplicate non-zero health_port across instances.
	if inst.HealthPort > 0 {
		for i, existing := range instances {
			if i != selfIdx && existing.HealthPort == inst.HealthPort {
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
	data, err := yaml.Marshal(root)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(configOut, data, 0o600); err != nil {
		return err
	}
	if token != "" && credOut != "" {
		if err := mergeCredentials(credIn, credOut, envKey, token); err != nil {
			return err
		}
	}
	fmt.Printf("INSTANCE_ID=%s\nENV_KEY=%s\n", instanceID, envKey)
	return nil
}

func mergeCredentials(srcPath, dstPath, key, value string) error {
	entries := make(map[string]string)
	var order []string
	if srcPath != "" {
		if data, err := os.ReadFile(srcPath); err == nil {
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

func parseEnvLine(raw string) (string, string, bool) {
	line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
	k, v, ok := strings.Cut(line, "=")
	if !ok {
		return "", "", false
	}
	k, v = strings.TrimSpace(k), strings.TrimSpace(v)
	if k == "" {
		return "", "", false
	}
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		v = v[1 : len(v)-1]
	}
	return k, v, true
}

// ── Small utilities ───────────────────────────────────────────────────

func ensureRoot(cmd string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("%s requires root privileges; run with sudo", cmd)
	}
	return nil
}

func normalizeVersionString(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) >= 2 && (fields[0] == "xboard-node" || fields[0] == "xbctl") {
		return fields[1]
	}
	if len(fields) >= 1 {
		return fields[0]
	}
	return "unknown"
}

func systemctlUnitState(unit string) string {
	out, err := exec.Command("systemctl", "is-active", unit).CombinedOutput()
	if s := strings.TrimSpace(string(out)); s != "" {
		return s
	}
	if err != nil {
		return "unknown"
	}
	return "inactive"
}

func systemctlUnitInstalled(unit string) bool {
	out, err := exec.Command("systemctl", "list-unit-files", "--no-legend", "--plain", unit).Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == unit {
			return true
		}
	}
	return false
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
