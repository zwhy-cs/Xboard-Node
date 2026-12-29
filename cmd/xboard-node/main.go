package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel/xray"
	"github.com/cedar2025/xboard-node/internal/machine"
	"github.com/cedar2025/xboard-node/internal/nlog"
	"github.com/cedar2025/xboard-node/internal/service"
)

var (
	version   = "dev"
	buildTime = "unknown"
)

func main() {
	configPath := flag.String("c", "config.yml", "config file path")
	showVersion := flag.Bool("v", false, "show version")
	testConfig := flag.Bool("t", false, "test config file and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("xboard-node %s (built %s)\n", version, buildTime)
		os.Exit(0)
	}

	rootCfg, err := config.LoadRoot(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}

	instances, err := rootCfg.NormalizeInstances()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to normalize config: %v\n", err)
		os.Exit(1)
	}

	if *testConfig {
		if err := config.ValidateStartupLayout(instances); err != nil {
			fmt.Fprintf(os.Stderr, "startup layout validation failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("config ok (%d instance(s))\n", len(instances))
		os.Exit(0)
	}

	config.InitLogger(instances[0].Log)

	// REALITY dials its target with Go's resolver, outside Xray's outbound DNS.
	net.DefaultResolver.PreferGo = true
	net.DefaultResolver.Dial = xray.DialDNS

	// Apply runtime memory tuning before anything else allocates.
	applyRuntimeConfig(instances[0].Runtime)

	runWithReload(rootCfg, *configPath)
}

// startHealthServer starts the local loopback HTTP health-check server on
// 127.0.0.1:port so health checks are never exposed on public interfaces.
func startHealthServer(port int) (*http.Server, net.Listener, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok"}`))
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		nlog.Core().Debug(fmt.Sprintf("health check listening on %s", ln.Addr().String()))
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			nlog.Core().Warn("health check server stopped", "error", err)
		}
	}()
	return srv, ln, nil
}

// runWithReload restarts all node services when the config file changes.
func runWithReload(initialRoot *config.RootConfig, configPath string) {
	var healthSrv *http.Server
	var healthPort int
	startHealth := func(port int) {
		if port <= 0 {
			return
		}
		srv, _, err := startHealthServer(port)
		if err != nil {
			nlog.Core().Error("failed to start health check listener", "addr", fmt.Sprintf("127.0.0.1:%d", port), "error", err)
			os.Exit(1)
		}
		healthSrv = srv
		healthPort = port
	}

	initialInstances, err := initialRoot.NormalizeInstances()
	if err != nil {
		nlog.Core().Error("failed to normalize initial config", "error", err)
		os.Exit(1)
	}
	startHealth(resolveHealthPort(initialRoot, initialInstances))
	defer func() {
		if healthSrv != nil {
			healthSrv.Close()
		}
	}()

	for root := initialRoot; ; {
		ctx, cancel := context.WithCancel(context.Background())

		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

		reloadCh := make(chan *config.RootConfig, 1)

		watcher, err := config.WatchConfigRoot(ctx, configPath, func(newCfg *config.RootConfig) {
			select {
			case reloadCh <- newCfg:
			default:
			}
		})
		if err != nil {
			nlog.Core().Warn("config watcher unavailable, hot-reload disabled", "error", err)
		}

		go func() {
			select {
			case sig := <-sigCh:
				nlog.Core().Info(fmt.Sprintf("received %v, shutting down...", sig))
				cancel()

				select {
				case sig = <-sigCh:
					nlog.Core().Warn("received second signal, forcing exit", "signal", sig)
					os.Exit(1)
				case <-time.After(15 * time.Second):
					nlog.Core().Error("shutdown timed out after 15s, forcing exit")
					os.Exit(2)
				}
			case <-ctx.Done():
			}
		}()

		instances, err := root.NormalizeInstances()
		if err != nil {
			nlog.Core().Error("failed to normalize config", "error", err)
			os.Exit(1)
		}
		if err := config.ValidateStartupLayout(instances); err != nil {
			nlog.Core().Error("startup layout validation failed", "error", err)
			os.Exit(1)
		}

		targetHealthPort := resolveHealthPort(root, instances)
		if targetHealthPort != healthPort {
			if healthSrv != nil {
				healthSrv.Close()
				healthSrv = nil
				healthPort = 0
			}
			startHealth(targetHealthPort)
		}

		runners := buildInstanceRunners(instances)
		errCh := make(chan error, 1)
		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			if err := runRunners(ctx, runners); err != nil {
				errCh <- err
			}
		}()

		var newRoot *config.RootConfig
		select {
		case newRoot = <-reloadCh:
			nlog.Core().Info("config changed, restarting all services...")
			cancel()
			<-doneCh
		case <-doneCh:
		}

		signal.Stop(sigCh)
		if watcher != nil {
			watcher.Stop()
		}

		if newRoot == nil {
			close(errCh)
			if err := <-errCh; err != nil {
				os.Exit(1)
			}
			nlog.Core().Info("stopped")
			return
		}

		newInstances, err := newRoot.NormalizeInstances()
		if err != nil {
			nlog.Core().Error("failed to normalize reloaded config", "error", err)
			os.Exit(1)
		}
		config.InitLogger(newInstances[0].Log)
		applyRuntimeConfig(newInstances[0].Runtime)
		root = newRoot
		nlog.Core().Info("reload complete, services restarting with new config")
	}
}

const (
	isolatedRetryInitial = 5 * time.Second
	isolatedRetryMax     = 60 * time.Second
	isolatedResetAfter   = 2 * time.Minute
)

type runnerSpec struct {
	name       string
	startDelay time.Duration
	run        func(context.Context) error
}

func buildInstanceRunners(instances []*config.Config) []runnerSpec {
	var runners []runnerSpec
	for _, instanceCfg := range instances {
		instanceCfg := instanceCfg
		if instanceCfg.IsMachineMode() {
			runners = append(runners, runnerSpec{
				name: fmt.Sprintf("machine instance=%s machine_id=%d", instanceCfg.InstanceID, instanceCfg.Machine.MachineID),
				run: func(ctx context.Context) error {
					nlog.Core().Info("starting machine instance", "instance", instanceCfg.InstanceID, "machine_id", instanceCfg.Machine.MachineID, "panel_url", instanceCfg.Panel.URL)
					return machine.New(instanceCfg).Run(ctx)
				},
			})
			continue
		}
		nodes := instanceCfg.ExpandNodes()
		nlog.Core().Info("starting node instance", "instance", instanceCfg.InstanceID, "nodes", len(nodes), "panel_url", instanceCfg.Panel.URL)
		for idx, nodeCfg := range nodes {
			nodeCfg := nodeCfg
			delay := time.Duration(idx) * 250 * time.Millisecond
			if delay > 2*time.Second {
				delay = 2 * time.Second
			}
			runners = append(runners, runnerSpec{
				name:       fmt.Sprintf("node instance=%s node_id=%d", nodeCfg.InstanceID, nodeCfg.Panel.NodeID),
				startDelay: delay,
				run: func(ctx context.Context) error {
					return service.New(nodeCfg).Run(ctx)
				},
			})
		}
	}
	return runners
}

// runRunners executes all configured instance/node runners.
//   - With a single runner, any fatal error returns immediately so systemd
//     observes the exit and restarts the service.
//   - With multiple runners (multi-instance or static multi-node configs), each
//     runner is isolated with exponential-backoff retry so one failing node or
//     instance never cancels or disrupts sibling nodes in the same process.
func runRunners(ctx context.Context, runners []runnerSpec) error {
	return runRunnersWithBackoff(ctx, runners, isolatedRetryInitial, isolatedRetryMax, isolatedResetAfter)
}

func runRunnersWithBackoff(
	ctx context.Context,
	runners []runnerSpec,
	initialBackoff, maxBackoff, resetAfter time.Duration,
) error {
	if len(runners) == 0 {
		return nil
	}
	if len(runners) == 1 {
		r := runners[0]
		if err := r.run(ctx); err != nil {
			nlog.Core().Error("runner exited with error", "runner", r.name, "error", err)
			return err
		}
		return nil
	}

	var wg sync.WaitGroup
	for _, r := range runners {
		r := r
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r.startDelay > 0 {
				timer := time.NewTimer(r.startDelay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return
				}
			}

			backoff := initialBackoff
			for {
				started := time.Now()
				err := r.run(ctx)
				if err == nil || ctx.Err() != nil {
					return
				}
				if resetAfter > 0 && time.Since(started) >= resetAfter {
					backoff = initialBackoff
				}
				nlog.Core().Error("isolated runner exited with error, scheduling retry without disrupting siblings",
					"runner", r.name,
					"retry_in", backoff,
					"error", err,
				)
				timer := time.NewTimer(backoff)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return
				}
				if backoff < maxBackoff {
					backoff *= 2
					if backoff > maxBackoff {
						backoff = maxBackoff
					}
				}
			}
		}()
	}
	wg.Wait()
	return nil
}

// resolveHealthPort determines the process-level health check port using the
// same precedence as xbctl: first non-zero instance health_port, falling back
// to the top-level health_port.
func resolveHealthPort(root *config.RootConfig, instances []*config.Config) int {
	for _, inst := range instances {
		if inst != nil && inst.HealthPort > 0 {
			return inst.HealthPort
		}
	}
	if root != nil && root.Config.HealthPort > 0 {
		return root.Config.HealthPort
	}
	return 0
}

// applyRuntimeConfig wires up Go runtime memory limits from the config file.
// Both settings can also be overridden by environment variables (GOMEMLIMIT /
// GOGC) — the env vars take precedence because Go's runtime reads them before
// we can call these functions, but we set them here for completeness and so
// the values are logged.
func applyRuntimeConfig(rt config.RuntimeConfig) {
	// GOGC
	if rt.GoGCPercent > 0 {
		prev := debug.SetGCPercent(rt.GoGCPercent)
		nlog.Core().Info("runtime: GOGC set", "gogc", rt.GoGCPercent, "prev", prev)
	}

	// GOMEMLIMIT — parse human-readable size string (e.g. "30MiB")
	if rt.GoMemLimit != "" {
		limit, err := parseMemLimit(rt.GoMemLimit)
		if err != nil {
			nlog.Core().Warn("runtime: invalid gomemlimit, ignoring", "value", rt.GoMemLimit, "error", err)
		} else {
			prev := debug.SetMemoryLimit(limit)
			nlog.Core().Info("runtime: GOMEMLIMIT set",
				"limit", rt.GoMemLimit,
				"bytes", limit,
				"prev_bytes", prev,
			)
		}
	}
}

// parseMemLimit converts a human-readable size string to bytes.
// Supported suffixes: B, KiB, MiB, GiB, TiB (case-insensitive).
func parseMemLimit(s string) (int64, error) {
	s = strings.TrimSpace(s)
	suffixes := []struct {
		suffix string
		mult   int64
	}{
		{"TiB", 1 << 40},
		{"GiB", 1 << 30},
		{"MiB", 1 << 20},
		{"KiB", 1 << 10},
		{"B", 1},
	}
	upper := strings.ToUpper(s)
	for _, sf := range suffixes {
		if strings.HasSuffix(upper, strings.ToUpper(sf.suffix)) {
			numStr := strings.TrimSuffix(upper, strings.ToUpper(sf.suffix))
			numStr = strings.TrimSpace(numStr)
			var n int64
			if _, err := fmt.Sscanf(numStr, "%d", &n); err != nil {
				return 0, fmt.Errorf("parse number %q: %w", numStr, err)
			}
			return n * sf.mult, nil
		}
	}
	// No suffix: treat as raw bytes.
	var n int64
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return 0, fmt.Errorf("unrecognised size format %q", s)
	}
	return n, nil
}
