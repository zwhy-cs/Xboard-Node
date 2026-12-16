package xray

import (
	"context"
	"io"
	stdlog "log"
	"os"
	"reflect"
	"sync"
	"sync/atomic"

	appLog "github.com/xtls/xray-core/app/log"
	xrayLog "github.com/xtls/xray-core/common/log"
)

type xrayLogInstanceConfig struct {
	errorSeverity xrayLog.Severity
	errorEnabled  bool
	accessEnabled bool
	dnsEnabled    bool
	active        bool
}

// managedXrayLogger provides a process-global xray-core common/log.Handler that
// aggregates log settings across all live xray instances in the process.
//
// Upstream xray-core stores a single process-wide logHandler (common/log/log.go),
// and each app/log.Instance overwrites it on New() and disables itself on Close().
// In Machine mode / multi-node mode, or when a port-change hot-reload fails and
// closes the failed candidate instance, upstream behavior would permanently
// silence xray logs for all remaining live instances.
//
// managedXrayLogger intercepts (*appLog.Config)(nil) creation so every instance
// registers and deregisters only its own entry while keeping the shared handler
// active and writing in xray's native "YYYY/MM/DD HH:MM:SS.uuuuuu" format.
type managedXrayLogger struct {
	mu        sync.Mutex
	instances map[uint64]xrayLogInstanceConfig
	nextID    atomic.Uint64

	effectiveSeverity atomic.Int32
	errorEnabled      atomic.Bool
	accessEnabled     atomic.Bool
	dnsEnabled        atomic.Bool

	writeMu sync.Mutex
	writer  *stdlog.Logger
}

func newManagedXrayLogger(out io.Writer) *managedXrayLogger {
	if out == nil {
		out = os.Stdout
	}
	l := &managedXrayLogger{
		instances: make(map[uint64]xrayLogInstanceConfig),
		writer:    stdlog.New(out, "", stdlog.Ldate|stdlog.Ltime|stdlog.Lmicroseconds),
	}
	l.effectiveSeverity.Store(int32(xrayLog.Severity_Warning))
	l.errorEnabled.Store(true)
	l.accessEnabled.Store(true)
	l.dnsEnabled.Store(false)
	return l
}

var processXrayLogger = newManagedXrayLogger(os.Stdout)

func init() {
	xrayLog.RegisterHandler(processXrayLogger)
	logConfigType := reflect.TypeOf((*appLog.Config)(nil))
	typeCreatorRegistry[logConfigType] = managedXrayLogFactory
}

func managedXrayLogFactory(_ context.Context, cfg interface{}) (interface{}, error) {
	logCfg, _ := cfg.(*appLog.Config)
	entry := xrayLogInstanceConfig{
		errorSeverity: xrayLog.Severity_Warning,
		errorEnabled:  true,
		accessEnabled: true,
		dnsEnabled:    false,
		active:        true,
	}
	if logCfg != nil {
		entry.errorEnabled = logCfg.GetErrorLogType() != appLog.LogType_None
		entry.accessEnabled = logCfg.GetAccessLogType() != appLog.LogType_None
		entry.dnsEnabled = logCfg.GetEnableDnsLog()
		entry.errorSeverity = logCfg.GetErrorLogLevel()
	}

	id := processXrayLogger.register(entry)
	xrayLog.RegisterHandler(processXrayLogger)

	return &managedXrayLogFeature{
		id:      id,
		manager: processXrayLogger,
		cfg:     entry,
	}, nil
}

func (l *managedXrayLogger) register(cfg xrayLogInstanceConfig) uint64 {
	id := l.nextID.Add(1)
	l.mu.Lock()
	l.instances[id] = cfg
	l.recalculateLocked()
	l.mu.Unlock()
	return id
}

func (l *managedXrayLogger) unregister(id uint64) {
	l.mu.Lock()
	delete(l.instances, id)
	l.recalculateLocked()
	l.mu.Unlock()
}

func (l *managedXrayLogger) recalculateLocked() {
	hasActive := false
	maxSev := xrayLog.Severity_Unknown
	errEn := false
	accEn := false
	dnsEn := false

	for _, entry := range l.instances {
		if !entry.active {
			continue
		}
		hasActive = true
		if entry.errorEnabled {
			errEn = true
			if entry.errorSeverity > maxSev {
				maxSev = entry.errorSeverity
			}
		}
		if entry.accessEnabled {
			accEn = true
		}
		if entry.dnsEnabled {
			dnsEn = true
		}
	}

	if !hasActive {
		l.effectiveSeverity.Store(int32(xrayLog.Severity_Warning))
		l.errorEnabled.Store(true)
		l.accessEnabled.Store(true)
		l.dnsEnabled.Store(false)
		return
	}

	l.effectiveSeverity.Store(int32(maxSev))
	l.errorEnabled.Store(errEn)
	l.accessEnabled.Store(accEn)
	l.dnsEnabled.Store(dnsEn)
}

func (l *managedXrayLogger) setOutput(out io.Writer) {
	if out == nil {
		out = os.Stdout
	}
	l.writeMu.Lock()
	l.writer = stdlog.New(out, "", stdlog.Ldate|stdlog.Ltime|stdlog.Lmicroseconds)
	l.writeMu.Unlock()
}

// Handle implements xray common/log.Handler.
func (l *managedXrayLogger) Handle(msg xrayLog.Message) {
	if msg == nil {
		return
	}
	switch m := msg.(type) {
	case *xrayLog.AccessMessage:
		if !l.accessEnabled.Load() {
			return
		}
	case *xrayLog.DNSLog:
		if !l.dnsEnabled.Load() || !l.accessEnabled.Load() {
			return
		}
	case *xrayLog.GeneralMessage:
		if !l.errorEnabled.Load() {
			return
		}
		if m.Severity > xrayLog.Severity(l.effectiveSeverity.Load()) {
			return
		}
	default:
		return
	}

	l.writeMu.Lock()
	if l.writer != nil {
		l.writer.Print(msg.String())
	}
	l.writeMu.Unlock()
}

// Severity implements xray common/log.SeverityLogger.
func (l *managedXrayLogger) Severity() xrayLog.Severity {
	if !l.errorEnabled.Load() {
		return xrayLog.Severity_Unknown
	}
	return xrayLog.Severity(l.effectiveSeverity.Load())
}

var _ xrayLog.SeverityLogger = (*managedXrayLogger)(nil)

// managedXrayLogFeature implements xray's features.Feature for (*appLog.Instance)(nil).
type managedXrayLogFeature struct {
	id      uint64
	manager *managedXrayLogger
	cfg     xrayLogInstanceConfig
}

func (*managedXrayLogFeature) Type() interface{} {
	return (*appLog.Instance)(nil)
}

func (f *managedXrayLogFeature) Start() error {
	f.manager.mu.Lock()
	if _, exists := f.manager.instances[f.id]; !exists {
		entry := f.cfg
		entry.active = true
		f.manager.instances[f.id] = entry
		f.manager.recalculateLocked()
	} else {
		entry := f.manager.instances[f.id]
		entry.active = true
		f.manager.instances[f.id] = entry
		f.manager.recalculateLocked()
	}
	f.manager.mu.Unlock()
	xrayLog.RegisterHandler(f.manager)
	return nil
}

func (f *managedXrayLogFeature) Close() error {
	f.manager.unregister(f.id)
	xrayLog.RegisterHandler(f.manager)
	return nil
}
