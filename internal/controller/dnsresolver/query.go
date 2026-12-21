// Copyright 2026 Illumio, Inc. All Rights Reserved.

package dnsresolver

import (
	"context"
	"fmt"
	"math"
	"net"
	"net/netip"
	"time"

	"github.com/miekg/dns"
)

// ednsBufferSize is the EDNS0 UDP payload size advertised in queries: the
// size recommended to avoid IP fragmentation.
const ednsBufferSize = 1232

// dnsQuerier sends A queries to one CoreDNS replica.
type dnsQuerier struct {
	udp *dns.Client
	tcp *dns.Client
}

func newDNSQuerier() *dnsQuerier {
	return &dnsQuerier{
		udp: &dns.Client{Net: "udp", UDPSize: ednsBufferSize},
		tcp: &dns.Client{Net: "tcp"},
	}
}

// query sends an A query for the absolute name (which skips the search path,
// so the name never matches a cluster-local Service) over UDP with EDNS0, and
// retries over TCP if the answer is truncated.
func (q *dnsQuerier) query(ctx context.Context, server replica, name string) (response, error) {
	msg := new(dns.Msg)
	msg.SetQuestion(dns.Fqdn(name), dns.TypeA)
	msg.SetEdns0(ednsBufferSize, false)

	in, _, err := q.udp.ExchangeContext(ctx, msg, server.String())
	if err == nil && in.Truncated {
		in, _, err = q.tcp.ExchangeContext(ctx, msg, server.String())
	}

	if err != nil {
		return response{}, fmt.Errorf("query %s on %s: %w", name, server, err)
	}

	return parseResponse(in)
}

// parseResponse returns the IPv4 addresses and TTL of an answer. NXDOMAIN and
// NOERROR without an A record are negative answers, with the negative-caching
// TTL of the SOA record in the authority section. Other response codes are
// errors.
func parseResponse(in *dns.Msg) (response, error) {
	switch in.Rcode {
	case dns.RcodeSuccess, dns.RcodeNameError:
	default:
		return response{}, fmt.Errorf("DNS response code %s", dns.RcodeToString[in.Rcode])
	}

	var ips []netip.Addr

	// minTTL is only used when the answer has an IP, so at least one A record
	// has lowered it from its initial value.
	minTTL := uint32(math.MaxUint32)
	seen := make(map[netip.Addr]struct{})

	for _, rr := range in.Answer {
		switch v := rr.(type) {
		case *dns.A:
			addr, ok := addrFromIP(v.A)
			if !ok {
				continue
			}

			minTTL = min(minTTL, v.Hdr.Ttl)

			if _, dup := seen[addr]; !dup {
				seen[addr] = struct{}{}
				ips = append(ips, addr)
			}
		case *dns.CNAME:
			// A CNAME can be repointed when its own TTL expires.
			minTTL = min(minTTL, v.Hdr.Ttl)
		}
	}

	if len(ips) > 0 {
		return response{ips: ips, ttl: seconds(minTTL)}, nil
	}

	for _, rr := range in.Ns {
		if soa, ok := rr.(*dns.SOA); ok {
			return response{ttl: seconds(min(soa.Hdr.Ttl, soa.Minttl))}, nil
		}
	}

	return response{}, nil
}

func addrFromIP(ip net.IP) (netip.Addr, bool) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, false
	}

	addr = addr.Unmap()

	return addr, addr.Is4()
}

func seconds(s uint32) time.Duration {
	return time.Duration(s) * time.Second
}
