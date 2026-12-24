package xray

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestGoResolverIPv4OnlyAndFailover(t *testing.T) {
	var calls [2]atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method: %s", r.Method)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/dns-message" {
			t.Errorf("unexpected Content-Type: %q", ct)
		}
		if acc := r.Header.Get("Accept"); acc != "application/dns-message" {
			t.Errorf("unexpected Accept: %q", acc)
		}
		wire, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		req := new(dns.Msg)
		if err := req.Unpack(wire); err != nil {
			t.Errorf("unpack dns query: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Id != 0 {
			t.Errorf("expected RFC 8484 query ID 0, got %d", req.Id)
		}
		q := req.Question[0]
		if q.Qtype != dns.TypeA {
			t.Errorf("unexpected upstream question: %v", q)
		}

		msg := new(dns.Msg).SetReply(req)
		switch r.URL.Path {
		case "/primary":
			calls[0].Add(1)
			msg.Rcode = dns.RcodeServerFailure
		case "/secondary":
			calls[1].Add(1)
			msg.Answer = []dns.RR{
				&dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(192, 0, 2, 1)},
				&dns.AAAA{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET}, AAAA: net.IPv6loopback},
			}
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}

		respWire, err := msg.Pack()
		if err != nil {
			t.Errorf("pack dns reply: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(respWire)
	}))
	t.Cleanup(srv.Close)

	resolver := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialDNS(ctx, srv.Client(), srv.URL+"/primary", srv.URL+"/secondary")
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ips, err := resolver.LookupHost(ctx, "target.example.invalid.")
	if err != nil || len(ips) != 1 || ips[0] != "192.0.2.1" || calls[0].Load() != 1 || calls[1].Load() != 1 {
		t.Fatalf("ips=%v err=%v requests=%d/%d", ips, err, calls[0].Load(), calls[1].Load())
	}
}
