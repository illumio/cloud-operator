// Copyright 2026 Illumio, Inc. All Rights Reserved.

package dnsresolver

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func rrA(t *testing.T, name string, ttl uint32, ip string) *dns.A {
	t.Helper()

	return &dns.A{
		Hdr: dns.RR_Header{Name: dns.Fqdn(name), Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: ttl},
		A:   net.ParseIP(ip),
	}
}

func rrCNAME(name string, ttl uint32, target string) *dns.CNAME {
	return &dns.CNAME{
		Hdr:    dns.RR_Header{Name: dns.Fqdn(name), Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: ttl},
		Target: dns.Fqdn(target),
	}
}

func rrSOA(ttl, minttl uint32) *dns.SOA {
	return &dns.SOA{
		Hdr:    dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: ttl},
		Ns:     "ns.example.com.",
		Mbox:   "admin.example.com.",
		Minttl: minttl,
	}
}

func TestParseResponse(t *testing.T) {
	tests := map[string]struct {
		rcode   int
		answer  []dns.RR
		ns      []dns.RR
		want    response
		wantErr string
	}{
		"A records, duplicates removed": {
			answer: []dns.RR{
				rrA(t, testName, 30, "10.20.89.10"),
				rrA(t, testName, 25, "10.20.104.183"),
				rrA(t, testName, 30, "10.20.89.10"),
			},
			want: response{
				ips: []netip.Addr{netip.MustParseAddr("10.20.89.10"), netip.MustParseAddr("10.20.104.183")},
				ttl: 25 * time.Second,
			},
		},
		"CNAME chain: lowest TTL including the CNAME": {
			answer: []dns.RR{
				rrCNAME("api.example.com", 3, "lb.example.net"),
				rrA(t, "lb.example.net", 30, "10.20.89.10"),
			},
			want: response{ips: []netip.Addr{netip.MustParseAddr("10.20.89.10")}, ttl: 3 * time.Second},
		},
		"NXDOMAIN: negative TTL from the SOA": {
			rcode: dns.RcodeNameError,
			ns:    []dns.RR{rrSOA(900, 60)},
			want:  response{ttl: 60 * time.Second},
		},
		"NOERROR without an A record: negative TTL capped by the SOA's own TTL": {
			answer: []dns.RR{rrCNAME("api.example.com", 30, "lb.example.net")},
			ns:     []dns.RR{rrSOA(10, 60)},
			want:   response{ttl: 10 * time.Second},
		},
		"negative answer without SOA": {
			rcode: dns.RcodeNameError,
			want:  response{},
		},
		"SERVFAIL is an error": {
			rcode:   dns.RcodeServerFailure,
			wantErr: "DNS response code SERVFAIL",
		},
		"REFUSED is an error": {
			rcode:   dns.RcodeRefused,
			wantErr: "DNS response code REFUSED",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			msg := new(dns.Msg)
			msg.Rcode = tt.rcode
			msg.Answer = tt.answer
			msg.Ns = tt.ns

			got, err := parseResponse(msg)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// startDNSServer serves the handlers over UDP and TCP on the same loopback
// port, as CoreDNS does, and returns the replica to query.
func startDNSServer(t *testing.T, udpHandler, tcpHandler dns.HandlerFunc) replica {
	t.Helper()

	var lc net.ListenConfig

	pc, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	require.NoError(t, err)

	server := netip.MustParseAddrPort(pc.LocalAddr().String())

	ln, err := lc.Listen(t.Context(), "tcp", server.String())
	require.NoError(t, err)

	servers := []*dns.Server{
		{PacketConn: pc, Handler: udpHandler},
		{Listener: ln, Handler: tcpHandler},
	}

	for _, s := range servers {
		started := make(chan struct{})
		s.NotifyStartedFunc = func() { close(started) }

		go func() { _ = s.ActivateAndServe() }()

		<-started

		t.Cleanup(func() { _ = s.Shutdown() })
	}

	return server
}

func reply(t *testing.T, truncated bool, ips ...string) dns.HandlerFunc {
	t.Helper()

	return func(w dns.ResponseWriter, req *dns.Msg) {
		msg := new(dns.Msg)
		msg.SetReply(req)
		msg.Truncated = truncated

		for _, ip := range ips {
			msg.Answer = append(msg.Answer, rrA(t, req.Question[0].Name, 30, ip))
		}

		_ = w.WriteMsg(msg)
	}
}

func TestDNSQuerier(t *testing.T) {
	var gotQuestion dns.Question

	udpHandler := func(w dns.ResponseWriter, req *dns.Msg) {
		gotQuestion = req.Question[0]

		assert.NotNil(t, req.IsEdns0(), "queries use EDNS0")
		reply(t, false, "10.20.89.10")(w, req)
	}

	server := startDNSServer(t, udpHandler, reply(t, false, "192.0.2.1"))

	ctx, cancel := context.WithTimeout(t.Context(), LookupTimeout)
	defer cancel()

	got, err := newDNSQuerier().query(ctx, server, testName)
	require.NoError(t, err)
	assert.Equal(t, response{ips: []netip.Addr{netip.MustParseAddr("10.20.89.10")}, ttl: 30 * time.Second}, got)
	assert.Equal(t, testName+".", gotQuestion.Name, "the query uses the absolute name")
	assert.Equal(t, dns.TypeA, gotQuestion.Qtype)
}

func TestDNSQuerierRetriesOverTCPWhenTruncated(t *testing.T) {
	server := startDNSServer(t, reply(t, true), reply(t, false, "10.20.89.10", "10.20.104.183"))

	ctx, cancel := context.WithTimeout(t.Context(), LookupTimeout)
	defer cancel()

	got, err := newDNSQuerier().query(ctx, server, testName)
	require.NoError(t, err)
	assert.Equal(t,
		[]netip.Addr{netip.MustParseAddr("10.20.89.10"), netip.MustParseAddr("10.20.104.183")}, got.ips)
}

// An NXDOMAIN answer with a SOA in the authority section, sent over the wire,
// is a negative answer with the SOA's negative TTL, not an error.
func TestDNSQuerierNXDOMAIN(t *testing.T) {
	nxdomain := func(w dns.ResponseWriter, req *dns.Msg) {
		msg := new(dns.Msg)
		msg.SetRcode(req, dns.RcodeNameError)
		msg.Ns = []dns.RR{rrSOA(30, 60)}

		_ = w.WriteMsg(msg)
	}

	server := startDNSServer(t, nxdomain, reply(t, false))

	ctx, cancel := context.WithTimeout(t.Context(), LookupTimeout)
	defer cancel()

	got, err := newDNSQuerier().query(ctx, server, testName)
	require.NoError(t, err)
	assert.Equal(t, response{ttl: 30 * time.Second}, got)
}

func TestDNSQuerierTimeout(t *testing.T) {
	server := startDNSServer(t, func(dns.ResponseWriter, *dns.Msg) {}, reply(t, false))

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	_, err := newDNSQuerier().query(ctx, server, testName)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "query "+testName+" on "+server.String())
}
