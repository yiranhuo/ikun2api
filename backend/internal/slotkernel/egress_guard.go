package slotkernel

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// C3 — TelemetryGate CONNECT target IP check.
//
// The gate terminates CONNECT tunnels for the native CLI. Without a target
// guard a compromised CLI (or a prompt-injected tool call) could CONNECT to
// loopback / RFC1918 / link-local metadata / benchmark / multicast addresses
// and reach host-local services through the egress proxy. We resolve the
// CONNECT host once (or parse a literal IP) and refuse every reserved range,
// including IPv4-mapped IPv6, NAT64, 6to4 and Teredo tunnels that embed a
// forbidden IPv4 address.

var forbiddenEgressV4 = mustCIDRList(
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
)

var forbiddenEgressV6 = mustCIDRList(
	"::/96",         // IPv4-compatible / unspecified / loopback ::1
	"100::/64",      // discard-only
	"2001:db8::/32", // documentation
	"fec0::/10",     // deprecated site-local
	"ff00::/8",      // multicast
	"fc00::/7",      // ULA
	"fe80::/10",     // link-local
)

// diagnosticBenchIP is the synthetic address the egress health check uses
// (198.18.0.254:80). It is allowed so diagnostics can still run.
var diagnosticBenchIP = net.ParseIP("198.18.0.254")

func mustCIDRList(cidrs ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic("slotkernel: bad egress guard CIDR " + c)
		}
		out = append(out, n)
	}
	return out
}

func inCIDRs(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// parseEmbeddedV4 extracts an IPv4 address embedded in NAT64 / 6to4 / Teredo
// IPv6 forms. Returns nil when the address does not carry one.
func parseEmbeddedV4(ip net.IP) []net.IP {
	ip16 := ip.To16()
	if ip16 == nil || ip.To4() != nil {
		return nil
	}
	var out []net.IP
	// NAT64 well-known prefix 64:ff9b::/96 → last 32 bits.
	if ip16[0] == 0x00 && ip16[1] == 0x64 && ip16[2] == 0xff && ip16[3] == 0x9b && isZeroBytes(ip16[4:12]) {
		out = append(out, net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]))
	}
	// Local-use NAT64 64:ff9b:1::/48 → last 32 bits (simplified, /96 form).
	if ip16[0] == 0x00 && ip16[1] == 0x64 && ip16[2] == 0xff && ip16[3] == 0x9b && ip16[4] == 0x00 && ip16[5] == 0x01 {
		out = append(out, net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]))
	}
	// 6to4 2002::/16 → bits 16..47.
	if ip16[0] == 0x20 && ip16[1] == 0x02 {
		out = append(out, net.IPv4(ip16[2], ip16[3], ip16[4], ip16[5]))
	}
	// Teredo 2001:0::/32 → obfuscated client IPv4 (last 32 bits XOR 0xffffffff).
	if ip16[0] == 0x20 && ip16[1] == 0x01 && ip16[2] == 0x00 && ip16[3] == 0x00 {
		out = append(out, net.IPv4(^ip16[12], ^ip16[13], ^ip16[14], ^ip16[15]))
	}
	return out
}

func isZeroBytes(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// IsForbiddenEgressIP reports whether ip is a reserved / internal destination
// that must never be reached through the telemetry gate.
func IsForbiddenEgressIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		if v4.Equal(diagnosticBenchIP) {
			return false
		}
		return inCIDRs(v4, forbiddenEgressV4) || v4.IsLoopback() || v4.IsLinkLocalUnicast() || v4.IsLinkLocalMulticast() || v4.IsMulticast() || v4.IsUnspecified()
	}
	if inCIDRs(ip, forbiddenEgressV6) || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	for _, emb := range parseEmbeddedV4(ip) {
		if emb.Equal(diagnosticBenchIP) {
			continue
		}
		if IsForbiddenEgressIP(emb) {
			return true
		}
	}
	return false
}

// stripHostPort returns host without a :port suffix and without [ ] brackets.
func stripHostPort(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return strings.Trim(strings.TrimSpace(host), "[]")
}

// egressTargetForbidden resolves host (literal or DNS name) and reports
// whether any resolved address is forbidden. DNS resolution failures fall
// open: the connection will fail on its own and non-resolvable names are not
// an SSRF vector. The gate only inspects; the actual dial is the transport's.
func (g *TelemetryGate) egressTargetForbidden(ctx context.Context, host string) bool {
	h := stripHostPort(host)
	if h == "" {
		return true
	}
	// Explicit opt-out for unit tests that deliberately route loopback httptest
	// upstreams through the gate (or point dialAddr at one). Production never
	// sets this; the reserved-range guard stays on for every real deployment.
	if g != nil && (g.dialAddr != "" || g.AllowReservedTargets) {
		return false
	}
	if ip := net.ParseIP(h); ip != nil {
		return IsForbiddenEgressIP(ip)
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var ips []net.IP
	if g != nil && g.lookupIP != nil {
		ips, _ = g.lookupIP(rctx, h)
	} else {
		addrs, err := net.DefaultResolver.LookupIPAddr(rctx, h)
		if err == nil {
			for _, a := range addrs {
				ips = append(ips, a.IP)
			}
		}
	}
	for _, ip := range ips {
		if IsForbiddenEgressIP(ip) {
			return true
		}
	}
	return false
}

// rejectForbiddenTarget blocks CONNECT / plain requests aimed at reserved
// addresses. It records the telemetry-blocked event (path "*connect*" for
// CONNECT) and returns true when blocked.
func (g *TelemetryGate) rejectForbiddenTarget(w http.ResponseWriter, host, path string) bool {
	if !g.egressTargetForbidden(context.Background(), host) {
		return false
	}
	if g.OnBlocked != nil {
		g.OnBlocked(stripHostPort(host), path)
	}
	http.Error(w, "slotkernel telemetry gate: egress target blocked", http.StatusForbidden)
	return true
}

// guardDialContext wraps a dial function so reserved IPs are refused at the
// socket layer too (defense in depth for proxy transports that dial directly).
func guardDialContext(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host := stripHostPort(addr)
		if ip := net.ParseIP(host); ip != nil {
			if IsForbiddenEgressIP(ip) {
				return nil, fmt.Errorf("slotkernel egress guard: %s is a reserved address", host)
			}
		} else if addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host); err == nil {
			for _, a := range addrs {
				if IsForbiddenEgressIP(a.IP) {
					return nil, fmt.Errorf("slotkernel egress guard: %s resolves to reserved address %s", host, a.IP)
				}
			}
		}
		return dial(ctx, network, addr)
	}
}
