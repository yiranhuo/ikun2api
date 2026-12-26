package slotkernel

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// C1: exit probe parses ipinfo / ip-api / ipify / cloudflare-trace payloads and
// always goes through the client it is handed (which in production is bound to
// the account's egress proxy).
func TestProbeExitEndpoint_Parsers(t *testing.T) {
	cases := []struct {
		name, body, parser, wantIP, wantCC string
	}{
		{"ipinfo", `{"ip":"203.0.113.7","country":"US","city":"Ashburn"}`, "ipinfo", "203.0.113.7", "US"},
		{"ip-api", `{"query":"198.51.100.9","countryCode":"jp","country":"Japan"}`, "ip-api", "198.51.100.9", "JP"},
		{"ipify", `{"ip":"192.0.2.33"}`, "ipify", "192.0.2.33", ""},
		{"cf-trace", "fl=123\nh=www.cloudflare.com\nip=198.18.0.9\nts=1\nloc=de\n", "cf-trace", "198.18.0.9", "DE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			// The client is bound to the endpoint URL; probeExitEndpoint only uses
			// the URL for the request, so the test points at the local server.
			info, err := probeExitEndpoint(context.Background(), srv.Client(), exitProbeEndpoint{URL: srv.URL, Parser: tc.parser})
			require.NoError(t, err)
			require.Equal(t, tc.wantIP, info.IP)
			require.Equal(t, tc.wantCC, info.CountryCode)
		})
	}
}

// C1: the exit-info cache is keyed by proxy URL and reused until TTL expiry.
func TestEgressBinder_ExitCacheReuse(t *testing.T) {
	b := NewEgressBinder(nil)
	b.Interval = 10 * time.Minute
	url := "http://127.0.0.1:1" // unreachable: a network probe would error
	b.exitCache = map[string]EgressExitInfo{url: {IP: "1.1.1.1", CountryCode: "DE", CheckedAt: time.Now()}}
	info := b.exitInfo(context.Background(), url)
	require.Equal(t, "1.1.1.1", info.IP)
	require.Equal(t, "DE", info.CountryCode)
	require.Empty(t, info.Err, "fresh cache entry must not hit the network")

	// Expired cache entry must re-probe (and fail, since the proxy is unreachable).
	b.exitCache[url] = EgressExitInfo{IP: "1.1.1.1", CountryCode: "DE", CheckedAt: time.Now().Add(-11 * time.Minute)}
	stale := b.exitInfo(context.Background(), url)
	require.NotEmpty(t, stale.Err)
}

// C1: country mismatch → ErrEgressUnhealthy with actual IP / actual country /
// expected country in the message; matching or unconstrained accounts pass.
func TestEgressBinder_ExitCountryMismatch(t *testing.T) {
	b := NewEgressBinder(nil)
	b.Interval = 10 * time.Minute
	proxyURL := "http://127.0.0.1:2"
	b.exitCache = map[string]EgressExitInfo{proxyURL: {IP: "203.0.113.55", CountryCode: "DE", CheckedAt: time.Now()}}

	b.ExpectedCountryByAccount = func(int64) string { return "US" }
	err := b.verifyExit(context.Background(), 42, proxyURL)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrEgressUnhealthy), "mismatch must be ErrEgressUnhealthy immediately, got %v", err)
	msg := err.Error()
	require.Contains(t, msg, "DE")
	require.Contains(t, msg, "US")
	require.Contains(t, msg, "203.0.113.55")
	snap, ok := b.EgressExitSnapshot(42)
	require.True(t, ok)
	require.Equal(t, "DE", snap.CountryCode)
	require.Equal(t, "203.0.113.55", snap.IP)

	// matching country → nil
	b2 := NewEgressBinder(nil)
	b2.exitCache = map[string]EgressExitInfo{proxyURL: {IP: "203.0.113.55", CountryCode: "US", CheckedAt: time.Now()}}
	b2.ExpectedCountryByAccount = func(int64) string { return "us" }
	require.NoError(t, b2.verifyExit(context.Background(), 42, proxyURL))

	// no expected country → nil
	b3 := NewEgressBinder(nil)
	b3.exitCache = map[string]EgressExitInfo{proxyURL: {IP: "203.0.113.55", CountryCode: "DE", CheckedAt: time.Now()}}
	require.NoError(t, b3.verifyExit(context.Background(), 42, proxyURL))
}
