package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
)

func TestRunRunners_SingleRunnerReturnsError(t *testing.T) {
	wantErr := errors.New("boom")
	err := runRunnersWithBackoff(context.Background(), []runnerSpec{
		{
			name: "single-node",
			run: func(context.Context) error {
				return wantErr
			},
		},
	}, 5*time.Millisecond, 20*time.Millisecond, time.Second)
	if !errors.Is(err, wantErr) {
		t.Fatalf("runRunnersWithBackoff() error = %v, want %v", err, wantErr)
	}
}

func TestRunRunners_MultiRunnerIsolatesFailuresAndRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		failingAttempts  atomic.Int32
		flakyAttempts    atomic.Int32
		flakyRecovered   = make(chan struct{})
		healthyStarted   = make(chan struct{})
		healthyCancelled atomic.Bool
	)

	runners := []runnerSpec{
		{
			name: "always-failing-node",
			run: func(ctx context.Context) error {
				failingAttempts.Add(1)
				return errors.New("config invalid")
			},
		},
		{
			name: "flaky-node",
			run: func(ctx context.Context) error {
				if flakyAttempts.Add(1) < 3 {
					return errors.New("temporary failure")
				}
				close(flakyRecovered)
				<-ctx.Done()
				return nil
			},
		},
		{
			name: "healthy-sibling-node",
			run: func(ctx context.Context) error {
				close(healthyStarted)
				<-ctx.Done()
				healthyCancelled.Store(true)
				return nil
			},
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- runRunnersWithBackoff(ctx, runners, 5*time.Millisecond, 20*time.Millisecond, time.Second)
	}()

	select {
	case <-healthyStarted:
	case <-time.After(time.Second):
		t.Fatal("healthy sibling runner did not start")
	}

	select {
	case <-flakyRecovered:
	case <-time.After(time.Second):
		t.Fatal("flaky runner did not recover via isolated retry")
	}

	if healthyCancelled.Load() {
		t.Fatal("healthy sibling runner was disrupted by failing siblings")
	}
	if failingAttempts.Load() < 2 {
		t.Fatalf("expected always-failing runner to retry independently, attempts=%d", failingAttempts.Load())
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runRunnersWithBackoff() returned unexpected error on shutdown: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("runRunnersWithBackoff() did not exit after context cancellation")
	}
}

func TestBuildInstanceRunners_ExpandsNodesAndMachines(t *testing.T) {
	instances := []*config.Config{
		{
			InstanceID: "panel-machine-1",
			Panel:      config.PanelConfig{URL: "https://panel.example.com"},
			Machine:    &config.MachineConfig{MachineID: 1, Token: "tok"},
		},
		{
			InstanceID: "panel-nodes",
			Panel:      config.PanelConfig{URL: "https://panel.example.com", Token: "tok"},
			Nodes: []config.NodeEntry{
				{NodeID: 10},
				{NodeID: 11},
			},
		},
	}

	runners := buildInstanceRunners(instances)
	if len(runners) != 3 {
		t.Fatalf("len(runners) = %d, want 3", len(runners))
	}
	if runners[0].startDelay != 0 || runners[1].startDelay != 0 || runners[2].startDelay != 250*time.Millisecond {
		t.Fatalf("unexpected start delays: %v, %v, %v", runners[0].startDelay, runners[1].startDelay, runners[2].startDelay)
	}
}

func TestStartHealthServer_BindsLoopbackOnly(t *testing.T) {
	srv, ln, err := startHealthServer(0)
	if err != nil {
		t.Fatalf("startHealthServer(0) error = %v", err)
	}
	defer srv.Close()

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener addr type %T", ln.Addr())
	}
	if !tcpAddr.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("health listener IP = %v, want 127.0.0.1", tcpAddr.IP)
	}

	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz error = %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /healthz body error = %v", err)
	}
	if string(body) != `{"status":"ok"}` {
		t.Fatalf("GET /healthz body = %q, want %q", string(body), `{"status":"ok"}`)
	}
}
