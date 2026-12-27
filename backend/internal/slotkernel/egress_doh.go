package slotkernel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// C5: read-only DNS-over-HTTPS probe through the account's egress proxy.
//
// It resolves api.anthropic.com by POSTing an RFC 8484 application/dns-message
// query to a public DoH resolver THROUGH the bound proxy. The gateway never
// takes over the native CLI's resolver — this is observability only: the
// result feeds the C4 "dns_over_proxy" check item and the /console channel row.

// DoHProbeDomain is the domain the C5 probe resolves.
const DoHProbeDomain = "api.anthropic.com"

// ErrDoHProbeFailed wraps probe failures.
var ErrDoHProbeFailed = errors.New("slotkernel: DoH probe failed")

// EgressDoHInfo is the last DoH observation for a proxy/account.
type EgressDoHInfo struct {
	OK               bool      `json:"ok"`
	Endpoint         string    `json:"endpoint,omitempty"`
	Domain           string    `json:"domain,omitempty"`
	Answers          []string  `json:"answers,omitempty"`
	LatencyMs        int64     `json:"latency_ms"`
	CheckedAt        time.Time `json:"checked_at,omitempty"`
	ClockSkewSeconds int64     `json:"clock_skew_seconds,omitempty"`
	Err              string    `json:"error,omitempty"`
}

// dohEndpoints are tried in order; both accept RFC 8484 POST.
var dohEndpoints = []string{
	"https://cloudflare-dns.com/dns-query",
	"https://dns.google/dns-query",
}

// dohCacheTTL reuses the exit-info TTL clamp (5–30 min).
func (b *EgressBinder) dohTTL() time.Duration { return b.exitCacheTTL() }

// buildDoHQuery packs a recursive A query for domain with a transaction id.
func buildDoHQuery(domain string, id uint16) ([]byte, error) {
	if !strings.HasSuffix(domain, ".") {
		domain += "."
	}
	name, err := dnsmessage.NewName(domain)
	if err != nil {
		return nil, err
	}
	msg := dnsmessage.Message{
		Header: dnsmessage.Header{ID: id, RecursionDesired: true},
		Questions: []dnsmessage.Question{{
			Name:  name,
			Type:  dnsmessage.TypeA,
			Class: dnsmessage.ClassINET,
		}},
	}
	return msg.Pack()
}

// parseDoHResponse validates the DNS message and extracts A/AAAA answers.
func parseDoHResponse(body []byte, wantID uint16) ([]string, error) {
	var m dnsmessage.Message
	if err := m.Unpack(body); err != nil {
		return nil, fmt.Errorf("unpack dns message: %w", err)
	}
	if m.Header.ID != wantID {
		return nil, fmt.Errorf("dns transaction id mismatch: got %d want %d", m.Header.ID, wantID)
	}
	if m.Header.RCode != dnsmessage.RCodeSuccess {
		return nil, fmt.Errorf("dns rcode %s", m.Header.RCode)
	}
	var out []string
	for _, ans := range m.Answers {
		switch r := ans.Body.(type) {
		case *dnsmessage.AResource:
			out = append(out, net.IP(r.A[:]).String())
		case *dnsmessage.AAAAResource:
			out = append(out, net.IP(r.AAAA[:]).String())
		}
	}
	if len(out) == 0 {
		return nil, errors.New("dns response carries no A/AAAA answer")
	}
	return out, nil
}

// probeDoH performs the DoH POST through proxyURL (exitClient honours the
// proxy for https targets via CONNECT). It never consults the host resolver
// for the queried name: only the DoH endpoint hostname is resolved by the
// proxied transport itself, exactly like any other proxied HTTPS request.
func (b *EgressBinder) probeDoH(ctx context.Context, proxyURL string) EgressDoHInfo {
	info := EgressDoHInfo{Domain: DoHProbeDomain, CheckedAt: time.Now()}
	client, err := b.exitClient(proxyURL)
	if err != nil {
		info.Err = err.Error()
		return info
	}
	defer client.CloseIdleConnections()
	var lastErr error
	for i, ep := range dohEndpoints {
		id := uint16(0x1000 + i + int(info.CheckedAt.UnixNano()&0x0fff))
		query, qerr := buildDoHQuery(DoHProbeDomain, id)
		if qerr != nil {
			lastErr = qerr
			continue
		}
		start := time.Now()
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, ep, bytes.NewReader(query))
		if rerr != nil {
			lastErr = rerr
			continue
		}
		req.Header.Set("Content-Type", "application/dns-message")
		req.Header.Set("Accept", "application/dns-message")
		resp, derr := client.Do(req)
		if derr != nil {
			lastErr = derr
			continue
		}
		body, berr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		if berr != nil {
			lastErr = berr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("%s: status %d", ep, resp.StatusCode)
			continue
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(strings.ToLower(ct), "application/dns-message") {
			lastErr = fmt.Errorf("%s: unexpected content-type %q", ep, ct)
			continue
		}
		answers, perr := parseDoHResponse(body, id)
		if perr != nil {
			lastErr = perr
			continue
		}
		info.OK = true
		info.Endpoint = ep
		info.Answers = answers
		info.LatencyMs = time.Since(start).Milliseconds()
		if date := resp.Header.Get("Date"); date != "" {
			if t, terr := http.ParseTime(date); terr == nil {
				info.ClockSkewSeconds = int64(time.Since(t).Seconds())
			}
		}
		info.CheckedAt = time.Now()
		return info
	}
	if lastErr == nil {
		lastErr = errors.New("no DoH endpoint configured")
	}
	info.Err = lastErr.Error()
	info.CheckedAt = time.Now()
	return info
}

// dohInfo returns cached DoH info when fresh, otherwise probes.
func (b *EgressBinder) dohInfo(ctx context.Context, proxyURL string) EgressDoHInfo {
	key := strings.TrimSpace(proxyURL)
	b.dohMu.Lock()
	if b.dohCache == nil {
		b.dohCache = map[string]EgressDoHInfo{}
	}
	if cached, ok := b.dohCache[key]; ok && !cached.CheckedAt.IsZero() && time.Since(cached.CheckedAt) < b.dohTTL() {
		b.dohMu.Unlock()
		return cached
	}
	b.dohMu.Unlock()
	info := b.probeDoH(ctx, proxyURL)
	b.dohMu.Lock()
	b.dohCache[key] = info
	b.dohMu.Unlock()
	return info
}

// observeDoH records the DoH observation for one account.
func (b *EgressBinder) observeDoH(ctx context.Context, accountID int64, proxyURL string) EgressDoHInfo {
	info := b.dohInfo(ctx, proxyURL)
	if accountID > 0 {
		b.dohMu.Lock()
		if b.dohByAccount == nil {
			b.dohByAccount = map[int64]EgressDoHInfo{}
		}
		b.dohByAccount[accountID] = info
		b.dohMu.Unlock()
	}
	return info
}

// CheckDoH runs (or reuses) the probe for proxyURL and returns the result.
func (b *EgressBinder) CheckDoH(ctx context.Context, proxyURL string) EgressDoHInfo {
	if b == nil {
		return EgressDoHInfo{Domain: DoHProbeDomain, Err: "nil egress binder"}
	}
	return b.dohInfo(ctx, proxyURL)
}

// EgressDoHSnapshot returns the last DoH observation recorded for an account.
func (b *EgressBinder) EgressDoHSnapshot(accountID int64) (EgressDoHInfo, bool) {
	if b == nil {
		return EgressDoHInfo{}, false
	}
	b.dohMu.Lock()
	defer b.dohMu.Unlock()
	info, ok := b.dohByAccount[accountID]
	return info, ok
}
