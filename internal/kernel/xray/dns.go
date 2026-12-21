package xray

import (
	"context"
	"net"
	"slices"

	"github.com/miekg/dns"
)

// DialDNS applies the same upstreams to Go lookups as to Xray. A resolver
// dial does not expose the question type, so answer AAAA locally on a pipe.
func DialDNS(ctx context.Context, network, _ string) (net.Conn, error) {
	return dialDNS(ctx, network, primaryDNS+":53", secondaryDNS+":53")
}

func dialDNS(ctx context.Context, network string, servers ...string) (net.Conn, error) {
	client, pipe := net.Pipe()
	go func() {
		defer pipe.Close()
		conn := dns.Conn{Conn: pipe}
		req, err := conn.ReadMsg()
		if err != nil || len(req.Question) != 1 {
			return
		}
		resp := new(dns.Msg).SetReply(req)
		resp.RecursionAvailable = true
		if req.Question[0].Qtype != dns.TypeAAAA {
			resp.Rcode = dns.RcodeServerFailure
			upstream := dns.Client{Net: network + "4"}
			for _, server := range servers {
				reply, _, err := upstream.ExchangeContext(ctx, req, server)
				if err == nil && (reply.Rcode == dns.RcodeSuccess || reply.Rcode == dns.RcodeNameError) {
					resp = reply
					break
				}
			}
		}
		// The Go resolver accepts AAAA answers even in a reply to an A query.
		resp.Answer = slices.DeleteFunc(resp.Answer, func(rr dns.RR) bool { return rr.Header().Rrtype == dns.TypeAAAA })
		_ = conn.WriteMsg(resp)
	}()
	return client, nil
}
