package slotkernel

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsForbiddenEgressIP_ReservedRanges(t *testing.T) {
	forbidden := []string{
		"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "0.0.0.0", "192.0.0.1", "192.0.2.5", "198.18.0.1", "198.19.255.255",
		"198.51.100.7", "203.0.113.9", "240.0.0.1", "224.0.0.1", "255.255.255.255",
		"::1", "::", "fe80::1", "fc00::1", "fd12::1", "ff02::1", "100::1", "2001:db8::1",
		"::ffff:127.0.0.1", "::ffff:10.1.2.3", "::ffff:169.254.169.254",
		"64:ff9b::7f00:1", "64:ff9b::a00:1", "64:ff9b:1::a00:1",
		"2002:7f00:1::", "2002:a9fe:a9fe::1", "2001:0:4136:e378:8000:63bf:80ff:fffe",
	}
	for _, raw := range forbidden {
		ip := net.ParseIP(raw)
		require.NotNil(t, ip, raw)
		require.True(t, IsForbiddenEgressIP(ip), "expected forbidden: %s", raw)
	}
	allowed := []string{"1.1.1.1", "8.8.8.8", "43.131.251.155", "2606:4700:4700::1111", "198.18.0.254", "::ffff:1.1.1.1", "64:ff9b::101:101"}
	for _, raw := range allowed {
		ip := net.ParseIP(raw)
		require.NotNil(t, ip, raw)
		require.False(t, IsForbiddenEgressIP(ip), "expected allowed: %s", raw)
	}
}

func newGuardGate(t *testing.T) *TelemetryGate {
	t.Helper()
	gate := NewTelemetryGate(*DefaultSlotKernelSettings())
	require.NotNil(t, gate)
	gate.lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		if host == "internal.example" {
			return []net.IP{net.ParseIP("10.11.12.13")}, nil
		}
		if host == "api.anthropic.com" {
			return []net.IP{net.ParseIP("160.79.104.10")}, nil
		}
		return nil, nil
	}
	return gate
}

// C3: CONNECT to loopback / RFC1918 / metadata / with an embedded IPv4 gets 403
// and records a telemetry_blocked entry; the tunnel is never established.
func TestTelemetryGate_ConnectRejectsReservedTargets(t *testing.T) {
	gate := newGuardGate(t)
	var hits []string
	gate.OnBlocked = func(host, path string) { hits = append(hits, host+"|"+path) }
	for _, target := range []string{"127.0.0.1:6379", "10.0.0.5:22", "169.254.169.254:80", "[::1]:8080", "[::ffff:127.0.0.1]:80", "[64:ff9b::7f00:1]:443", "192.168.1.1:80", "0.0.0.0:80", "100.64.1.1:443", "internal.example:443"} {
		hj := &fakeHijacker{}
		req := httptest.NewRequest(http.MethodConnect, "https://api.anthropic.com/", nil)
		req.Host = target
		gate.handleConnect(hj, req)
		require.False(t, hj.hijacked, "target %s must not be hijacked", target)
		require.Contains(t, hj.response(), "403", "target %s must get 403", target)
	}
	require.NotEmpty(t, hits)
	require.Contains(t, hits, "127.0.0.1|*connect*")
	require.Contains(t, hits, "internal.example|*connect*")
}

// C3 negative control: a public target passes the check (it then fails at the
// hijack step of the fake writer, which is expected).
func TestTelemetryGate_ConnectAllowsPublicTarget(t *testing.T) {
	gate := newGuardGate(t)
	var hits []string
	gate.OnBlocked = func(host, path string) { hits = append(hits, host) }
	hj := &fakeHijacker{}
	req := httptest.NewRequest(http.MethodConnect, "https://api.anthropic.com/", nil)
	req.Host = "api.anthropic.com:443"
	gate.handleConnect(hj, req)
	require.Empty(t, hits)
	require.NotContains(t, hj.response(), "egress target blocked")
}

// C3 plain HTTP proxy requests to reserved hosts are refused too.
func TestTelemetryGate_PlainRejectsReservedTarget(t *testing.T) {
	gate := newGuardGate(t)
	var hits []string
	gate.OnBlocked = func(host, path string) { hits = append(hits, host+"|"+path) }
	for _, target := range []string{"127.0.0.1:8080", "169.254.169.254", "internal.example:80"} {
		req := httptest.NewRequest(http.MethodGet, "http://"+target+"/latest/meta-data/", nil)
		req.RequestURI = ""
		rec := httptest.NewRecorder()
		gate.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code, target)
		require.Contains(t, rec.Body.String(), "egress target blocked")
	}
	require.Len(t, hits, 3)
}

// fakeHijacker records whether Hijack was reached without needing a socket.
type fakeHijacker struct {
	hijacked bool
	hdr      http.Header
	code     int
	body     strings.Builder
}

func (f *fakeHijacker) Header() http.Header {
	if f.hdr == nil {
		f.hdr = http.Header{}
	}
	return f.hdr
}
func (f *fakeHijacker) Write(p []byte) (int, error) { return f.body.Write(p) }
func (f *fakeHijacker) WriteHeader(code int)        { f.code = code }
func (f *fakeHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	f.hijacked = true
	return nil, nil, io.EOF
}

// response flattens status code + body for assertions.
func (f *fakeHijacker) response() string {
	code := f.code
	if code == 0 {
		code = 200
	}
	return strconv.Itoa(code) + " " + http.StatusText(code) + " " + f.body.String()
}

var _ = tls.Config{}
var _ = url.Parse
