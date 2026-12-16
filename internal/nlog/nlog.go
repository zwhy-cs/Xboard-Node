package nlog

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	ColorReset  = "\033[0m"
	ColorGray   = "\033[90m"
	ColorWhite  = "\033[37m"
	ColorYellow = "\033[33m"
	ColorRed    = "\033[31m"
	ColorCyan   = "\033[36m"
	ColorGreen  = "\033[32m"
	ColorBlue   = "\033[34m"
)

// NodeLog provides structured logging with node context: LEVEL [protocol:port] message.
type NodeLog struct {
	prefix string
}

var (
	mu          sync.RWMutex
	nodeLoggers = make(map[string]*NodeLog)

	logMu     sync.RWMutex
	logWriter io.Writer = os.Stdout
	logMin              = slog.LevelInfo
	logColor            = true
)

// Init configures process-wide log output.
func Init(w io.Writer, minLevel slog.Level, color bool) {
	if w == nil {
		w = os.Stdout
	}
	logMu.Lock()
	defer logMu.Unlock()
	logWriter = w
	logMin = minLevel
	logColor = color
}

func formatMsg(msg string, args []any) string {
	if len(args) == 0 {
		return msg
	}
	var b strings.Builder
	b.WriteString(msg)
	for i := 0; i < len(args); i += 2 {
		if i+1 < len(args) {
			fmt.Fprintf(&b, " %v=%v", args[i], args[i+1])
		} else {
			fmt.Fprintf(&b, " %v", args[i])
		}
	}
	return b.String()
}

// ForNode returns a NodeLog for the given protocol and port.
func ForNode(protocol string, port int) *NodeLog {
	key := fmt.Sprintf("%s:%d", normalizeProto(protocol), port)
	mu.RLock()
	if nl, ok := nodeLoggers[key]; ok {
		mu.RUnlock()
		return nl
	}
	mu.RUnlock()

	mu.Lock()
	defer mu.Unlock()
	if nl, ok := nodeLoggers[key]; ok {
		return nl
	}
	nl := &NodeLog{prefix: key}
	nodeLoggers[key] = nl
	return nl
}

// Core returns the NodeLog for core/system messages.
func Core() *NodeLog {
	mu.RLock()
	if nl, ok := nodeLoggers["core"]; ok {
		mu.RUnlock()
		return nl
	}
	mu.RUnlock()

	mu.Lock()
	defer mu.Unlock()
	if nl, ok := nodeLoggers["core"]; ok {
		return nl
	}
	nl := &NodeLog{prefix: "core"}
	nodeLoggers["core"] = nl
	return nl
}

func normalizeProto(p string) string {
	switch strings.ToLower(p) {
	case "shadowsocks", "ss":
		return "shadowsocks"
	case "vless":
		return "vless"
	default:
		return p
	}
}

func (nl *NodeLog) Debug(msg string, args ...any) {
	logWithColor(slog.LevelDebug, nl.prefix, msg, args...)
}

func (nl *NodeLog) Info(msg string, args ...any) {
	logWithColor(slog.LevelInfo, nl.prefix, msg, args...)
}

func (nl *NodeLog) Warn(msg string, args ...any) {
	logWithColor(slog.LevelWarn, nl.prefix, msg, args...)
}

func (nl *NodeLog) Error(msg string, args ...any) {
	logWithColor(slog.LevelError, nl.prefix, msg, args...)
}

func logWithColor(level slog.Level, prefix, msg string, args ...any) {
	logMu.RLock()
	min := logMin
	color := logColor
	logMu.RUnlock()

	if level < min {
		return
	}

	now := time.Now().Format("15:04:05.000")
	fullMsg := formatMsg(msg, args)

	var levelStr string
	switch level {
	case slog.LevelDebug:
		levelStr = "DEBUG"
	case slog.LevelInfo:
		levelStr = "INFO "
	case slog.LevelWarn:
		levelStr = "WARN "
	case slog.LevelError:
		levelStr = "ERROR"
	default:
		levelStr = "?????"
	}

	var line string
	if !color {
		line = fmt.Sprintf("%s %s [%s] %s\n", now, strings.TrimSpace(levelStr), prefix, fullMsg)
	} else {
		var levelColor string
		switch level {
		case slog.LevelDebug:
			levelColor = ColorGreen
		case slog.LevelInfo:
			levelColor = ColorWhite
		case slog.LevelWarn:
			levelColor = ColorYellow
		case slog.LevelError:
			levelColor = ColorRed
		default:
			levelColor = ColorWhite
		}

		prefixColor := ColorCyan
		if prefix == "core" {
			prefixColor = ColorBlue
		}

		line = fmt.Sprintf("%s%s%s %s%s%s %s[%s]%s %s\n",
			ColorGray, now, ColorReset,
			levelColor, levelStr, ColorReset,
			prefixColor, prefix, ColorReset,
			fullMsg,
		)
	}

	logMu.RLock()
	_, _ = io.WriteString(logWriter, line)
	logMu.RUnlock()
}

func ReportPushed(users, online int) {
	Core().Info(fmt.Sprintf("report pushed: %d users, %d online", users, online))
}

func TrackerStats(conns, users int) {
	Core().Debug(fmt.Sprintf("tracker: %d conns, %d users online", conns, users))
}
