package xray

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestGoResolverIPv4OnlyAndFailover(t *testing.T) {
	var calls [2]atomic.Int32
	var servers []string
	for i := range calls {
		pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
			q := req.Question[0]
			if q.Qtype != dns.TypeA {
				t.Errorf("unexpected upstream question: %v", q)
			}
			calls[i].Add(1)
			msg := new(dns.Msg).SetReply(req)
			if i == 0 {
				msg.Rcode = dns.RcodeServerFailure
			} else {
				msg.Answer = []dns.RR{
					&dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(192, 0, 2, 1)},
					&dns.AAAA{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET}, AAAA: net.IPv6loopback},
				}
			}
			_ = w.WriteMsg(msg)
		})}
		go server.ActivateAndServe()
		t.Cleanup(func() { _ = server.Shutdown() })
		servers = append(servers, pc.LocalAddr().String())
	}
	resolver := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialDNS(ctx, network, servers...)
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ips, err := resolver.LookupHost(ctx, "target.example.invalid.")
	if err != nil || len(ips) != 1 || ips[0] != "192.0.2.1" || calls[0].Load() != 1 || calls[1].Load() != 1 {
		t.Fatalf("ips=%v err=%v requests=%d/%d", ips, err, calls[0].Load(), calls[1].Load())
	}
}
