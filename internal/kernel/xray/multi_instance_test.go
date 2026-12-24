package xray

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/miekg/dns"
	"github.com/xtls/xray-core/common/buf"
	xrayLog "github.com/xtls/xray-core/common/log"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/infra/conf/serial"
	"github.com/xtls/xray-core/proxy/shadowsocks"
	"github.com/xtls/xray-core/transport/internet"
)

func startTaggedEchoServer(t *testing.T, prefix string) (int, func()) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo %s: %v", prefix, err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 1024)
				for {
					n, err := conn.Read(buf)
					if n > 0 {
						if _, werr := conn.Write([]byte(prefix + string(buf[:n]))); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, func() { _ = ln.Close() }
}

func reserveFreeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserveFreeTCPPort: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func openSSStream(t *testing.T, port int, spec *model.NodeSpec, u model.UserSpec, destAddr xnet.Address, destPort int) (net.Conn, func(payload, want string)) {
	t.Helper()
	c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		t.Fatalf("dial ss port %d: %v", port, err)
	}
	t.Cleanup(func() { _ = c.Close() })

	user, err := toMemoryUser(spec.Protocol, spec, u)
	if err != nil {
		t.Fatalf("toMemoryUser: %v", err)
	}
	if err := c.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("SetDeadline: %v", err)
	}
	writer, err := shadowsocks.WriteTCPRequest(&protocol.RequestHeader{
		User:    user,
		Address: destAddr,
		Port:    xnet.Port(destPort),
	}, c)
	if err != nil {
		t.Fatalf("WriteTCPRequest: %v", err)
	}
	var reader buf.BufferedReader
	roundTrip := func(payload, want string) {
		t.Helper()
		if err := c.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatalf("SetDeadline: %v", err)
		}
		if err := writer.WriteMultiBuffer(buf.MergeBytes(nil, []byte(payload))); err != nil {
			t.Fatalf("write payload %q: %v", payload, err)
		}
		if reader.Reader == nil {
			var rerr error
			reader.Reader, rerr = shadowsocks.ReadTCPResponse(user, c)
			if rerr != nil {
				t.Fatalf("ReadTCPResponse: %v", rerr)
			}
		}
		reply := make([]byte, len(want))
		if _, err := io.ReadFull(&reader, reply); err != nil {
			t.Fatalf("read reply (want %q): %v", want, err)
		}
		if string(reply) != want {
			t.Fatalf("reply = %q, want %q", string(reply), want)
		}
	}
	return c, roundTrip
}

func startLocalIPv4DNSServer(t *testing.T, records map[string]net.IP) (string, *atomic.Int64) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp dns: %v", err)
	}
	var queries atomic.Int64
	srv := &dns.Server{
		PacketConn: pc,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
			queries.Add(1)
			msg := new(dns.Msg).SetReply(req)
			for _, q := range req.Question {
				name := strings.ToLower(strings.TrimSuffix(q.Name, "."))
				if q.Qtype == dns.TypeA {
					if ip, ok := records[name]; ok {
						msg.Answer = append(msg.Answer, &dns.A{
							Hdr: dns.RR_Header{
								Name:   q.Name,
								Rrtype: dns.TypeA,
								Class:  dns.ClassINET,
								Ttl:    60,
							},
							A: ip.To4(),
						})
					}
				}
			}
			_ = w.WriteMsg(msg)
		}),
	}
	go srv.ActivateAndServe()
	t.Cleanup(func() { _ = srv.Shutdown() })
	return pc.LocalAddr().String(), &queries
}

// TestMultiInstance_SingleNodeAddStopFailReloadDoesNotDisruptSibling verifies
// Machine-mode multi-instance isolation end to end: adding, stopping, failing
// to start, or failing to reload sibling nodes in the same process must never
// disrupt an online node's existing connections, new connections, dialerProxy
// chained outbounds (even with identical outbound tag names), routing, logs,
// or traffic statistics.
func TestMultiInstance_SingleNodeAddStopFailReloadDoesNotDisruptSibling(t *testing.T) {
	var logBuf lockedBuffer
	processXrayLogger.setOutput(&logBuf)
	defer processXrayLogger.setOutput(os.Stdout)

	baseLive := processSystemDialer.liveCount()

	echoAPort, stopEchoA := startTaggedEchoServer(t, "A:")
	defer stopEchoA()
	echoBPort, stopEchoB := startTaggedEchoServer(t, "B:")
	defer stopEchoB()
	relayAPort, stopRelayA := startTaggedEchoServer(t, "RA:")
	defer stopRelayA()
	relayBPort, stopRelayB := startTaggedEchoServer(t, "RB:")
	defer stopRelayB()

	makeNodeSpec := func(port, directEchoPort, chainedEchoPort int) model.NodeSpec {
		return model.NodeSpec{
			Protocol:   "shadowsocks",
			Cipher:     "aes-128-gcm",
			ListenIP:   "127.0.0.1",
			ServerPort: port,
			// Both nodes intentionally use the EXACT same custom outbound tags
			// ("relay" and "chained") to verify dialerProxy scoping never
			// cross-contaminates across sibling instances.
			CustomOutbounds: []model.OutboundConfig{
				{
					Tag:      "direct",
					Protocol: "freedom",
					Settings: M{
						"firewall": []M{{
							"action":  "allow",
							"network": "tcp",
							"ip":      []string{"127.0.0.1"},
							"port":    directEchoPort,
						}},
					},
				},
				{
					Tag:      "relay",
					Protocol: "freedom",
					Settings: M{
						"redirect": fmt.Sprintf("127.0.0.1:%d", chainedEchoPort),
						"firewall": []M{{
							"action":  "allow",
							"network": "tcp",
							"ip":      []string{"127.0.0.1"},
							"port":    chainedEchoPort,
						}},
					},
				},
				{
					Tag:      "chained",
					Protocol: "freedom",
					ProxyTag: "relay",
				},
			},
			CustomRoutes: []map[string]any{
				{
					"type":        "field",
					"port":        "19999",
					"outboundTag": "chained",
				},
			},
		}
	}

	userA := model.UserSpec{ID: 101, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"}
	userB := model.UserSpec{ID: 202, UUID: "3ce726aa-feba-4897-82c0-a53ad75de074"}

	specA := makeNodeSpec(reserveFreeTCPPort(t), echoAPort, relayAPort)
	nodeA := New(config.KernelConfig{Type: "xray"})
	if err := nodeA.Start(&specA, []model.UserSpec{userA}); err != nil {
		t.Fatalf("nodeA.Start: %v", err)
	}
	defer nodeA.Stop()

	// Keep an existing connection open on Node A across all sibling mutations.
	_, pingExistingA := openSSStream(t, specA.ServerPort, &specA, userA, xnet.LocalHostIP, echoAPort)
	pingExistingA("init", "A:init")

	// Verify Node A's chained dialerProxy outbound reaches relayA.
	_, pingChainA0 := openSSStream(t, specA.ServerPort, &specA, userA, xnet.LocalHostIP, 19999)
	pingChainA0("c0", "RA:c0")

	// 1. Add sibling Node B with the same "relay" / "chained" outbound tags.
	specB := makeNodeSpec(reserveFreeTCPPort(t), echoBPort, relayBPort)
	nodeB := New(config.KernelConfig{Type: "xray"})
	if err := nodeB.Start(&specB, []model.UserSpec{userB}); err != nil {
		t.Fatalf("nodeB.Start: %v", err)
	}

	// Both nodes must reach their OWN dialerProxy targets (no obm overwrite).
	_, pingChainA1 := openSSStream(t, specA.ServerPort, &specA, userA, xnet.LocalHostIP, 19999)
	pingChainA1("c1", "RA:c1")
	connChainB, pingChainB := openSSStream(t, specB.ServerPort, &specB, userB, xnet.LocalHostIP, 19999)
	pingChainB("cb", "RB:cb")
	pingExistingA("step1", "A:step1")

	// 2. Stop / remove sibling Node B.
	_ = connChainB.Close()
	nodeB.Stop()
	pingExistingA("step2", "A:step2")
	_, pingNewA2 := openSSStream(t, specA.ServerPort, &specA, userA, xnet.LocalHostIP, echoAPort)
	pingNewA2("n2", "A:n2")
	_, pingChainA2 := openSSStream(t, specA.ServerPort, &specA, userA, xnet.LocalHostIP, 19999)
	pingChainA2("c2", "RA:c2")

	// 3. Sibling Node C fails to start (port conflict with non-reuseport echoAPort + invalid config).
	nodeC := New(config.KernelConfig{Type: "xray"})
	conflictSpec := specA
	conflictSpec.ServerPort = echoAPort
	if err := nodeC.Start(&conflictSpec, []model.UserSpec{userB}); err == nil {
		nodeC.Stop()
		t.Fatal("expected nodeC.Start on occupied port to fail")
	}
	badSpec := model.NodeSpec{Protocol: "vmess", ServerPort: reserveFreeTCPPort(t)}
	if err := nodeC.Start(&badSpec, []model.UserSpec{userB}); err == nil {
		nodeC.Stop()
		t.Fatal("expected nodeC.Start with invalid protocol to fail")
	}
	pingExistingA("step3", "A:step3")
	_, pingChainA3 := openSSStream(t, specA.ServerPort, &specA, userA, xnet.LocalHostIP, 19999)
	pingChainA3("c3", "RA:c3")

	// 4. Sibling Node D starts, fails hot-reload onto occupied port, then stops.
	specD := makeNodeSpec(reserveFreeTCPPort(t), echoBPort, relayBPort)
	nodeD := New(config.KernelConfig{Type: "xray"})
	if err := nodeD.Start(&specD, []model.UserSpec{userB}); err != nil {
		t.Fatalf("nodeD.Start: %v", err)
	}
	badReloadD := specD
	badReloadD.ServerPort = echoAPort
	if err := nodeD.Reload(&badReloadD, []model.UserSpec{userB}); err == nil {
		t.Fatal("expected nodeD.Reload onto occupied port to fail")
	}
	if !nodeD.IsRunning() {
		t.Fatal("expected nodeD to remain running after failed port reload")
	}
	nodeD.Stop()

	// Verify Node A's existing connection, new connections, chained outbound,
	// logging, and traffic statistics all remain healthy.
	pingExistingA("step4", "A:step4")
	_, pingNewA4 := openSSStream(t, specA.ServerPort, &specA, userA, xnet.LocalHostIP, echoAPort)
	pingNewA4("n4", "A:n4")
	_, pingChainA4 := openSSStream(t, specA.ServerPort, &specA, userA, xnet.LocalHostIP, 19999)
	pingChainA4("c4", "RA:c4")

	logBuf.Reset()
	xrayLog.Record(&xrayLog.GeneralMessage{
		Severity: xrayLog.Severity_Warning,
		Content:  "node-a-healthy-after-sibling-churn",
	})
	if !strings.Contains(logBuf.String(), "node-a-healthy-after-sibling-churn") {
		t.Fatalf("expected xray warning logging to remain active, got %q", logBuf.String())
	}

	traffic, _, connCount, err := nodeA.GetUserTraffic(t.Context())
	if err != nil {
		t.Fatalf("nodeA.GetUserTraffic: %v", err)
	}
	if traffic[userA.ID][0] <= 0 || traffic[userA.ID][1] <= 0 {
		t.Fatalf("expected non-zero uplink/downlink stats for userA, got %v", traffic[userA.ID])
	}
	if connCount == 0 {
		t.Fatalf("expected active connections tracked on nodeA, got 0")
	}

	// Only Node A should remain registered above baseline.
	if got := processSystemDialer.liveCount(); got != baseLive+1 {
		t.Fatalf("processSystemDialer.liveCount() = %d, want %d", got, baseLive+1)
	}
}

// TestMultiInstance_DNSResolutionIsolatedOnCloseAndFailure verifies that closing
// a later-created sibling instance never cancels or breaks ForceIPv4 domain
// resolution (internet.LookupForIP) for remaining live instances in the same
// process.
func TestMultiInstance_DNSResolutionIsolatedOnCloseAndFailure(t *testing.T) {
	echoPort, stopEcho := startTaggedEchoServer(t, "DNS:")
	defer stopEcho()

	dnsAddr, dnsQueries := startLocalIPv4DNSServer(t, map[string]net.IP{
		"echo-a.test": net.IPv4(127, 0, 0, 1),
	})
	dnsHost, dnsPortStr, err := net.SplitHostPort(dnsAddr)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", dnsAddr, err)
	}
	var dnsPort int
	fmt.Sscanf(dnsPortStr, "%d", &dnsPort)

	buildDNSInstance := func(listenPort int, user model.UserSpec) (*Xray, model.NodeSpec) {
		spec := model.NodeSpec{
			Protocol:   "shadowsocks",
			Cipher:     "aes-128-gcm",
			ListenIP:   "127.0.0.1",
			ServerPort: listenPort,
			CustomOutbounds: []model.OutboundConfig{{
				Tag:      "direct",
				Protocol: "freedom",
				Settings: M{
					"firewall": []M{{
						"action":  "allow",
						"network": "tcp",
						"ip":      []string{"127.0.0.1"},
						"port":    echoPort,
					}},
				},
			}},
		}
		cfgMap, err := buildConfigValidated(&spec, []model.UserSpec{user})
		if err != nil {
			t.Fatalf("buildConfigValidated: %v", err)
		}
		// Point the instance's DNS at the hermetic local IPv4 DNS server while
		// keeping ForceIPv4 on freedom so freedom.Process & DialSystem exercise
		// xray's internet.LookupForIP path deterministically offline.
		cfgMap["dns"] = M{
			"servers": []M{{
				"address": dnsHost,
				"port":    dnsPort,
			}},
			"queryStrategy": "UseIPv4",
		}
		raw, err := json.Marshal(cfgMap)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		pbCfg, err := serial.LoadJSONConfig(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("serial.LoadJSONConfig: %v", err)
		}
		inst, ld, err := newXrayInstance(pbCfg)
		if err != nil {
			t.Fatalf("newXrayInstance: %v", err)
		}
		x := New(config.KernelConfig{Type: "xray"})
		applyDispatcherConfig(ld, spec.Protocol, &spec, []model.UserSpec{user}, nil)
		if err := startWithTimeout(inst, startTimeout); err != nil {
			_ = inst.Close()
			t.Fatalf("startWithTimeout: %v", err)
		}
		x.mu.Lock()
		x.instance = inst
		x.limitDispatcher = ld
		x.users = []model.UserSpec{user}
		x.nodeConfig = &spec
		x.protocol = spec.Protocol
		x.inboundTag = spec.Protocol + "-in"
		x.running.Store(true)
		x.mu.Unlock()
		return x, spec
	}

	userA := model.UserSpec{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"}
	userB := model.UserSpec{ID: 2, UUID: "3ce726aa-feba-4897-82c0-a53ad75de074"}

	nodeA, specA := buildDNSInstance(reserveFreeTCPPort(t), userA)
	defer nodeA.Stop()
	nodeB, _ := buildDNSInstance(reserveFreeTCPPort(t), userB)

	// Close the later-created instance B. In upstream xray-core, this canceled
	// the global internet.dnsClient and broke ALL domain lookups on node A.
	nodeB.Stop()

	// Domain-addressed Shadowsocks connection through nodeA must resolve
	// "echo-a.test" via internet.LookupForIP (ForceIPv4) and reach echoPort.
	connDomain, pingDomain := openSSStream(t, specA.ServerPort, &specA, userA, xnet.DomainAddress("echo-a.test"), echoPort)
	pingDomain("hello-dns", "DNS:hello-dns")
	_ = connDomain.Close()

	if dnsQueries.Load() == 0 {
		t.Fatal("expected local DNS server to receive at least one IPv4 lookup")
	}

	// Background-context LookupForIP must also fall back to live nodeA DNS
	// instead of returning context.Canceled from closed nodeB.
	ips, err := internet.LookupForIP(context.Background(), "echo-a.test", internet.DomainStrategy_FORCE_IP4, nil)
	if err != nil {
		t.Fatalf("LookupForIP(background) after sibling close failed: %v", err)
	}
	if len(ips) == 0 || !ips[0].Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("LookupForIP(background) = %v, want [127.0.0.1]", ips)
	}

	// Verify nodeA traffic stats recorded the domain-routed connection.
	traffic, _, _, err := nodeA.GetUserTraffic(t.Context())
	if err != nil {
		t.Fatalf("GetUserTraffic: %v", err)
	}
	if traffic[userA.ID][0] == 0 || traffic[userA.ID][1] == 0 {
		t.Fatalf("expected non-zero stats on nodeA, got %v", traffic[userA.ID])
	}
}

// TestMultiInstance_ConcurrentCreateCloseAndDialNoRace exercises concurrent
// instance creation, startup, failure, and teardown alongside active DNS
// lookups, dialerProxy handler lookups, and xray logging to catch data races
// and registry leaks.
func TestMultiInstance_ConcurrentCreateCloseAndDialNoRace(t *testing.T) {
	var logBuf lockedBuffer
	processXrayLogger.setOutput(&logBuf)
	defer processXrayLogger.setOutput(os.Stdout)

	baseLive := processSystemDialer.liveCount()

	dnsAddr, _ := startLocalIPv4DNSServer(t, map[string]net.IP{
		"concurrent.test": net.IPv4(127, 0, 0, 1),
	})
	dnsHost, dnsPortStr, _ := net.SplitHostPort(dnsAddr)
	var dnsPort int
	fmt.Sscanf(dnsPortStr, "%d", &dnsPort)

	user := model.UserSpec{ID: 1, UUID: "279d4f89-3a2c-488d-a67c-2d39a72acdde"}

	makePB := func(port int) *bytes.Reader {
		spec := model.NodeSpec{
			Protocol:   "shadowsocks",
			Cipher:     "aes-128-gcm",
			ListenIP:   "127.0.0.1",
			ServerPort: port,
			CustomOutbounds: []model.OutboundConfig{
				{Tag: "relay", Protocol: "freedom"},
				{Tag: "chained", Protocol: "freedom", ProxyTag: "relay"},
			},
		}
		cfgMap, err := buildConfigValidated(&spec, []model.UserSpec{user})
		if err != nil {
			t.Fatalf("buildConfigValidated: %v", err)
		}
		cfgMap["dns"] = M{
			"servers": []M{{
				"address": dnsHost,
				"port":    dnsPort,
			}},
			"queryStrategy": "UseIPv4",
		}
		raw, err := json.Marshal(cfgMap)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		return bytes.NewReader(raw)
	}

	pbStable, err := serial.LoadJSONConfig(makePB(reserveFreeTCPPort(t)))
	if err != nil {
		t.Fatalf("LoadJSONConfig(stable): %v", err)
	}
	stableInst, _, err := newXrayInstance(pbStable)
	if err != nil {
		t.Fatalf("newXrayInstance(stable): %v", err)
	}
	if err := stableInst.Start(); err != nil {
		_ = stableInst.Close()
		t.Fatalf("stableInst.Start: %v", err)
	}
	defer stableInst.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var readerWG sync.WaitGroup
	errCh := make(chan error, 8)

	// Continuous DNS lookups on stableInst + background context + outbound lookup + logging.
	for range 3 {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				ips, err := internet.LookupForIP(stableInst.Ctx, "concurrent.test", internet.DomainStrategy_FORCE_IP4, nil)
				if err != nil || len(ips) == 0 {
					select {
					case errCh <- fmt.Errorf("stableInst LookupForIP failed: ips=%v err=%w", ips, err):
					default:
					}
					return
				}
				if h := processSystemDialer.GetHandler("relay"); h == nil {
					select {
					case errCh <- errors.New("expected live relay handler"):
					default:
					}
					return
				}
				xrayLog.Record(&xrayLog.GeneralMessage{
					Severity: xrayLog.Severity_Warning,
					Content:  "concurrent-log-check",
				})
			}
		}()
	}

	// Concurrent sibling churn: create, start, and close instances across goroutines.
	var churnWG sync.WaitGroup
	for range 4 {
		churnWG.Add(1)
		go func() {
			defer churnWG.Done()
			for range 5 {
				pb, err := loadJSONConfigWithAssetDir(readAllBytes(t, makePB(reserveFreeTCPPort(t))), t.TempDir())
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				inst, _, err := newXrayInstanceWithAssetDir(pb, t.TempDir())
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				_ = inst.Start()
				_ = inst.Close()
			}
		}()
	}

	churnWG.Wait()
	cancel()
	readerWG.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent multi-instance error: %v", err)
	}

	if got := processSystemDialer.liveCount(); got != baseLive+1 {
		t.Fatalf("processSystemDialer.liveCount() after churn = %d, want %d", got, baseLive+1)
	}
}

func readAllBytes(t *testing.T, r io.Reader) []byte {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("io.ReadAll: %v", err)
	}
	return b
}
