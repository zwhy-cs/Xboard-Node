package xray

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/miekg/dns"
)

const maxDoHResponseBytes = 64 * 1024

var dohHTTPClient = &http.Client{
	Timeout: 4 * time.Second,
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second}
			return d.DialContext(ctx, "tcp4", addr)
		},
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 4 * time.Second,
	},
}

// DialDNS applies the same Google DoH upstreams and IPv4-only policy to Go
// lookups as to Xray. A resolver dial does not expose the question type, so
// answer AAAA locally on a pipe.
func DialDNS(ctx context.Context, _, _ string) (net.Conn, error) {
	return dialDNS(ctx, dohHTTPClient, primaryDoHURL, secondaryDoHURL)
}

func dialDNS(ctx context.Context, client *http.Client, endpoints ...string) (net.Conn, error) {
	c, pipe := net.Pipe()
	go func() {
		defer pipe.Close()
		conn := dns.Conn{Conn: pipe}
		req, err := conn.ReadMsg()
		if err != nil || len(req.Question) != 1 {
			return
		}
		origID := req.Id
		resp := new(dns.Msg).SetReply(req)
		resp.RecursionAvailable = true
		if req.Question[0].Qtype != dns.TypeAAAA {
			resp.Rcode = dns.RcodeServerFailure
			req.Id = 0 // RFC 8484 §4.1
			wire, packErr := req.Pack()
			if packErr == nil {
				for _, endpoint := range endpoints {
					reply, err := exchangeDoH(ctx, client, endpoint, wire)
					if err == nil && (reply.Rcode == dns.RcodeSuccess || reply.Rcode == dns.RcodeNameError) {
						reply.Id = origID
						resp = reply
						break
					}
				}
			}
		}
		// The Go resolver accepts AAAA answers even in a reply to an A query.
		resp.Answer = slices.DeleteFunc(resp.Answer, func(rr dns.RR) bool { return rr.Header().Rrtype == dns.TypeAAAA })
		_ = conn.WriteMsg(resp)
	}()
	return c, nil
}

func exchangeDoH(ctx context.Context, client *http.Client, endpoint string, wire []byte) (*dns.Msg, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(wire))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/dns-message")
	httpReq.Header.Set("Accept", "application/dns-message")

	httpResp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(httpResp.Body, maxDoHResponseBytes))
	if err != nil {
		return nil, err
	}
	if httpResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("doh %s: unexpected status %d", endpoint, httpResp.StatusCode)
	}

	reply := new(dns.Msg)
	if err := reply.Unpack(body); err != nil {
		return nil, err
	}
	return reply, nil
}
