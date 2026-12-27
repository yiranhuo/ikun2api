package slotkernel

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/proxyutil"
)

// ErrNoBoundProxy 表示槽要求绑定出口代理（egress.require_bound_proxy=true）
// 但账号没有配置代理。
var ErrNoBoundProxy = errors.New("slotkernel: account has no bound proxy but egress.require_bound_proxy is true")

// ProxyResolver 抽象「账号 → 代理 URL」，避免 slotkernel 依赖 service.Account。
type ProxyResolver interface {
	// ProxyURLForAccount 返回账号绑定的代理 URL（空串表示没有代理）。
	ProxyURLForAccount(accountID int64) (string, error)
}

// EgressBinder 负责为槽选定出口代理并做轻量健康探测（TCP + HTTP CONNECT）。
type EgressBinder struct {
	RequireBoundProxy bool
	ProxyURL          string // 固定代理（可选；空则用 resolver）
	ProxyURLByAccount func(accountID int64) (string, error)
	TargetHost        string // 默认 api.anthropic.com
	TargetPort        string // 默认 443
	Interval          time.Duration
	DialTimeout       time.Duration

	// C1: expected exit country per account (ISO 3166-1 alpha-2, e.g. "US").
	// Empty means "no constraint". Wired from the account repo in service wiring.
	ExpectedCountryByAccount func(accountID int64) string

	mu            sync.Mutex
	failures      int
	lastErr       error
	lastCheckedAt time.Time

	// C1: exit IP + country cache. Keyed by proxy URL (a shared proxy has one
	// exit) with per-account last observation for the /console channel rows.
	exitMu        sync.Mutex
	exitCache     map[string]EgressExitInfo
	exitByAccount map[int64]EgressExitInfo

	// C5: read-only DoH observation (POST application/dns-message through the
	// bound proxy). Keyed by proxy URL with per-account last observation.
	dohMu        sync.Mutex
	dohCache     map[string]EgressDoHInfo
	dohByAccount map[int64]EgressDoHInfo

	// C4: last safety report per account (see safety_report.go).
	safetyMu     sync.Mutex
	safetyByAcct map[int64]*SafetyReport
}

// EgressExitInfo is the observed exit of an egress proxy: the public IP and
// country seen by an external echo service reached THROUGH that proxy, plus
// when it was checked and whether the last probe errored.
type EgressExitInfo struct {
	IP          string    `json:"ip,omitempty"`
	Country     string    `json:"country,omitempty"`
	CountryCode string    `json:"country_code,omitempty"`
	CheckedAt   time.Time `json:"checked_at,omitempty"`
	LatencyMs   int64     `json:"latency_ms,omitempty"`
	Err         string    `json:"error,omitempty"`
}

// exitCacheTTL clamps the exit-info cache lifetime into [5m, 30m]; default 10m.
func (b *EgressBinder) exitCacheTTL() time.Duration {
	ttl := b.Interval
	if ttl < 5*time.Minute {
		ttl = 5 * time.Minute
	}
	if ttl > 30*time.Minute {
		ttl = 30 * time.Minute
	}
	return ttl
}

// NewEgressBinder 用生效配置构造 binder。
func NewEgressBinder(cfg *EffectiveSlotConfig) *EgressBinder {
	require := true
	interval := 30 * time.Second
	if cfg != nil {
		require = cfg.Egress.RequireBoundProxy
		interval = time.Duration(cfg.Egress.ProxyHealthIntervalSeconds) * time.Second
	}
	return &EgressBinder{
		RequireBoundProxy: require,
		TargetHost:        "api.anthropic.com",
		TargetPort:        "443",
		Interval:          interval,
		DialTimeout:       5 * time.Second,
	}
}

// BindProxy 为账号选出出口代理 URL。require_bound_proxy=true 且没有代理 → ErrNoBoundProxy。
func (b *EgressBinder) BindProxy(ctx context.Context, accountID int64) (string, error) {
	if b == nil {
		return "", errors.New("slotkernel: nil egress binder")
	}
	b.mu.Lock()
	require := b.RequireBoundProxy
	b.mu.Unlock()
	return b.bindProxy(ctx, accountID, require)
}

// BindProxyWithRequire 与 BindProxy 相同，但使用调用方传入的 require_bound_proxy
// （运行时设置可变；共享 binder 的 RequireBoundProxy 是构造期的值）。
func (b *EgressBinder) BindProxyWithRequire(ctx context.Context, accountID int64, require bool) (string, error) {
	if b == nil {
		return "", errors.New("slotkernel: nil egress binder")
	}
	return b.bindProxy(ctx, accountID, require)
}

func (b *EgressBinder) bindProxy(ctx context.Context, accountID int64, require bool) (string, error) {
	proxyURL := strings.TrimSpace(b.ProxyURL)
	if proxyURL == "" && b.ProxyURLByAccount != nil {
		u, err := b.ProxyURLByAccount(accountID)
		if err != nil {
			return "", fmt.Errorf("slotkernel: resolve proxy for account: %w", err)
		}
		proxyURL = strings.TrimSpace(u)
	}
	if proxyURL == "" && require {
		return "", ErrNoBoundProxy
	}
	_ = ctx
	return proxyURL, nil
}

// DueForProbe 报告是否到了下一次健康探测的时间（按 Interval 节流；从未探测过 → true）。
func (b *EgressBinder) DueForProbe() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Interval <= 0 || b.lastCheckedAt.IsZero() {
		return true
	}
	return time.Since(b.lastCheckedAt) >= b.Interval
}

// CheckHealth 对代理做一次健康探测：TCP 连上代理并向目标 host:port 发
// HTTP CONNECT；只有 2xx 才算健康。连续 3 次失败 → 返回 ErrEgressUnhealthy
// 并把槽状态判为 degraded。
var ErrEgressUnhealthy = errors.New("slotkernel: egress proxy unhealthy (3 consecutive failures)")

// CheckHealth is the legacy CONNECT-only probe. Production lease/kernel paths
// call CheckHealthForAccount, which adds the C1 exit-IP/country verification.
func (b *EgressBinder) CheckHealth(ctx context.Context, proxyURL string) error {
	return b.checkHealth(ctx, 0, proxyURL, false)
}

// CheckHealthForAccount is CheckHealth plus C1 exit verification for one
// account: after the proxy tunnel is proven alive, observe the exit IP and
// country through the same proxy (cached 5–30 min) and reject with
// ErrEgressUnhealthy when the account pins an expected country and the actual
// exit country differs.
func (b *EgressBinder) CheckHealthForAccount(ctx context.Context, accountID int64, proxyURL string) error {
	return b.checkHealth(ctx, accountID, proxyURL, true)
}

func (b *EgressBinder) checkHealth(ctx context.Context, accountID int64, proxyURL string, verifyExit bool) error {
	if b == nil {
		return errors.New("slotkernel: nil egress binder")
	}
	if strings.TrimSpace(proxyURL) == "" {
		// 没有代理：直连目标做一次 TCP 探测即可（只有 require_bound_proxy=false 才会走到）。
		if err := b.tcpProbe(ctx, net.JoinHostPort(b.targetHost(), b.targetPort())); err != nil {
			return b.recordFailure(err)
		}
		b.recordSuccess()
		return nil
	}
	u, err := parseProxyURL(proxyURL)
	if err != nil {
		return b.recordFailure(err)
	}
	addr := net.JoinHostPort(u.host, u.port)
	dialer := &net.Dialer{Timeout: b.dialTimeout(), KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return b.recordFailure(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(b.dialTimeout()))
	target := net.JoinHostPort(b.targetHost(), b.targetPort())
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if u.user != "" {
		req += "Proxy-Authorization: Basic " + basicAuth(u.user, u.pass) + "\r\n"
	}
	req += "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		return b.recordFailure(err)
	}
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return b.recordFailure(err)
	}
	fields := strings.Fields(line)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return b.recordFailure(fmt.Errorf("unexpected CONNECT response %q", strings.TrimSpace(line)))
	}
	var code int
	_, _ = fmt.Sscanf(fields[1], "%d", &code)
	if code < 200 || code >= 300 {
		return b.recordFailure(fmt.Errorf("CONNECT returned %s", strings.TrimSpace(line)))
	}
	// C1: exit IP + country through the same proxy, cached; country mismatch is
	// an immediate unhealthy verdict with actual vs expected in the error.
	if verifyExit {
		if merr := b.verifyExit(ctx, accountID, proxyURL); merr != nil {
			return merr
		}
	}
	b.recordSuccess()
	// C5: read-only DoH probe through the same proxy (cached; never fatal for
	// the lease — it only feeds the C4 dns_over_proxy item and /console).
	if verifyExit {
		_ = b.observeDoH(ctx, accountID, proxyURL)
	}
	return nil
}

// verifyExit observes (or reuses cached) exit info for proxyURL and compares
// the country with the account's expected country. A probe *failure* is
// recorded on the exit info but is not fatal by itself (probe echo endpoints
// may be unreachable from an API-only proxy); a country *mismatch* is fatal.
func (b *EgressBinder) verifyExit(ctx context.Context, accountID int64, proxyURL string) error {
	info := b.exitInfo(ctx, proxyURL)
	if accountID > 0 {
		b.exitMu.Lock()
		if b.exitByAccount == nil {
			b.exitByAccount = map[int64]EgressExitInfo{}
		}
		b.exitByAccount[accountID] = info
		b.exitMu.Unlock()
	}
	expected := ""
	if b.ExpectedCountryByAccount != nil && accountID > 0 {
		expected = strings.ToUpper(strings.TrimSpace(b.ExpectedCountryByAccount(accountID)))
	}
	if expected != "" && info.Err == "" && info.CountryCode != "" && strings.ToUpper(info.CountryCode) != expected {
		mismatch := fmt.Errorf("egress exit country mismatch: actual %s expected %s (exit ip %s, account %d)", strings.ToUpper(info.CountryCode), expected, info.IP, accountID)
		b.recordFailure(mismatch) // counts toward the failure/degradation counter
		return fmt.Errorf("%w: %v", ErrEgressUnhealthy, mismatch)
	}
	return nil
}

// exitInfo returns cached exit info when fresh, otherwise probes through the proxy.
func (b *EgressBinder) exitInfo(ctx context.Context, proxyURL string) EgressExitInfo {
	key := strings.TrimSpace(proxyURL)
	b.exitMu.Lock()
	if b.exitCache == nil {
		b.exitCache = map[string]EgressExitInfo{}
	}
	if cached, ok := b.exitCache[key]; ok && !cached.CheckedAt.IsZero() && time.Since(cached.CheckedAt) < b.exitCacheTTL() {
		b.exitMu.Unlock()
		return cached
	}
	b.exitMu.Unlock()

	info := b.probeExit(ctx, proxyURL)
	info.CheckedAt = time.Now()
	b.exitMu.Lock()
	b.exitCache[key] = info
	b.exitMu.Unlock()
	return info
}

// probeExit calls a public IP echo service THROUGH the proxy (HTTPS preferred,
// then plain-HTTP fallbacks) and returns IP + country. Never uses the host's
// direct network path.
func (b *EgressBinder) probeExit(ctx context.Context, proxyURL string) EgressExitInfo {
	client, err := b.exitClient(proxyURL)
	if err != nil {
		return EgressExitInfo{Err: err.Error()}
	}
	defer client.CloseIdleConnections()
	var lastErr error
	for _, ep := range exitProbeEndpoints {
		info, err := probeExitEndpoint(ctx, client, ep)
		if err == nil && info.IP != "" {
			return info
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no exit probe endpoint configured")
	}
	return EgressExitInfo{Err: lastErr.Error()}
}

type exitProbeEndpoint struct {
	URL    string
	Parser string // ipinfo | ip-api | ipify | cf-trace
}

// Ordered fallbacks: HTTPS-only proxies (API whitelists) first, then the
// plain-HTTP endpoints already used by the admin proxy probe.
var exitProbeEndpoints = []exitProbeEndpoint{
	{"https://ipinfo.io/json", "ipinfo"},
	{"https://www.cloudflare.com/cdn-cgi/trace", "cf-trace"},
	{"http://ip-api.com/json/?lang=zh-CN", "ip-api"},
	{"https://api.ipify.org?format=json", "ipify"},
}

func (b *EgressBinder) exitClient(proxyURL string) (*http.Client, error) {
	raw := strings.TrimSpace(proxyURL)
	tr := &http.Transport{
		ForceAttemptHTTP2:     false,
		TLSHandshakeTimeout:   b.dialTimeout(),
		ResponseHeaderTimeout: b.dialTimeout() + 3*time.Second,
		DisableKeepAlives:     true,
	}
	if raw != "" {
		if !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		pu, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("slotkernel: exit probe: parse proxy: %w", err)
		}
		if err := proxyutil.ConfigureTransportProxy(tr, pu); err != nil {
			return nil, fmt.Errorf("slotkernel: exit probe: configure proxy: %w", err)
		}
	}
	return &http.Client{Transport: tr, Timeout: b.dialTimeout() + 6*time.Second}, nil
}

func probeExitEndpoint(ctx context.Context, client *http.Client, ep exitProbeEndpoint) (EgressExitInfo, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.URL, nil)
	if err != nil {
		return EgressExitInfo{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return EgressExitInfo{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return EgressExitInfo{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return EgressExitInfo{}, fmt.Errorf("%s: status %d", ep.URL, resp.StatusCode)
	}
	info := EgressExitInfo{LatencyMs: time.Since(start).Milliseconds()}
	switch ep.Parser {
	case "ipinfo":
		var v struct {
			IP      string `json:"ip"`
			Country string `json:"country"`
			City    string `json:"city"`
		}
		if err := json.Unmarshal(body, &v); err != nil {
			return EgressExitInfo{}, err
		}
		info.IP, info.CountryCode = strings.TrimSpace(v.IP), strings.ToUpper(strings.TrimSpace(v.Country))
		info.Country = v.City
	case "ip-api":
		var v struct {
			Query       string `json:"query"`
			CountryCode string `json:"countryCode"`
			Country     string `json:"country"`
		}
		if err := json.Unmarshal(body, &v); err != nil {
			return EgressExitInfo{}, err
		}
		info.IP, info.CountryCode, info.Country = strings.TrimSpace(v.Query), strings.ToUpper(strings.TrimSpace(v.CountryCode)), v.Country
	case "ipify":
		var v struct {
			IP string `json:"ip"`
		}
		if err := json.Unmarshal(body, &v); err != nil {
			return EgressExitInfo{}, err
		}
		info.IP = strings.TrimSpace(v.IP)
	case "cf-trace":
		for _, line := range strings.Split(string(body), "\n") {
			if strings.HasPrefix(line, "ip=") {
				info.IP = strings.TrimSpace(strings.TrimPrefix(line, "ip="))
			}
			if strings.HasPrefix(line, "loc=") {
				info.CountryCode = strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(line, "loc=")))
			}
		}
	default:
		return EgressExitInfo{}, fmt.Errorf("unknown exit probe parser %q", ep.Parser)
	}
	if info.IP == "" {
		return EgressExitInfo{}, errors.New("exit probe: empty ip")
	}
	return info, nil
}

// EgressExitSnapshot returns the last exit observation for an account's
// egress proxy (C1 — /console channel rows).
func (b *EgressBinder) EgressExitSnapshot(accountID int64) (EgressExitInfo, bool) {
	if b == nil {
		return EgressExitInfo{}, false
	}
	b.exitMu.Lock()
	defer b.exitMu.Unlock()
	info, ok := b.exitByAccount[accountID]
	return info, ok
}

func (b *EgressBinder) targetHost() string {
	if b.TargetHost != "" {
		return b.TargetHost
	}
	return "api.anthropic.com"
}

func (b *EgressBinder) targetPort() string {
	if b.TargetPort != "" {
		return b.TargetPort
	}
	return "443"
}

func (b *EgressBinder) dialTimeout() time.Duration {
	if b.DialTimeout > 0 {
		return b.DialTimeout
	}
	return 5 * time.Second
}

func (b *EgressBinder) tcpProbe(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: b.dialTimeout()}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}

func (b *EgressBinder) recordFailure(err error) error {
	b.mu.Lock()
	b.failures++
	n := b.failures
	b.lastErr = err
	b.lastCheckedAt = time.Now()
	b.mu.Unlock()
	if n >= 3 {
		return fmt.Errorf("%w: %v", ErrEgressUnhealthy, err)
	}
	return fmt.Errorf("slotkernel: egress probe failed (%d/3): %w", n, err)
}

func (b *EgressBinder) recordSuccess() {
	b.mu.Lock()
	b.failures = 0
	b.lastErr = nil
	b.lastCheckedAt = time.Now()
	b.mu.Unlock()
}

// HealthSnapshot 返回当前探测状态（不用调网络）。
func (b *EgressBinder) HealthSnapshot() (failures int, lastErr error, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failures, b.lastErr, b.lastCheckedAt
}

// Healthy 报告最近探测是否健康。
func (b *EgressBinder) Healthy() bool {
	f, _, _ := b.HealthSnapshot()
	return f == 0
}

type parsedProxy struct {
	host, port, user, pass string
}

func parseProxyURL(raw string) (parsedProxy, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return parsedProxy{}, errors.New("empty proxy url")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	seps := strings.Index(s, "://")
	scheme := strings.ToLower(s[:seps])
	rest := s[seps+3:]
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return parsedProxy{}, fmt.Errorf("unsupported proxy scheme %q", scheme)
	}
	var user, pass string
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		auth := rest[:at]
		rest = rest[at+1:]
		if c := strings.Index(auth, ":"); c >= 0 {
			user, pass = auth[:c], auth[c+1:]
		} else {
			user = auth
		}
	}
	host, port := rest, "80"
	if scheme == "https" {
		port = "443"
	}
	if c := strings.LastIndex(rest, ":"); c >= 0 && !strings.Contains(rest[c+1:], "]") {
		host, port = rest[:c], rest[c+1:]
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return parsedProxy{}, errors.New("proxy url missing host")
	}
	return parsedProxy{host: host, port: port, user: user, pass: pass}, nil
}

var _ = http.StatusOK

func basicAuth(user, pass string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
}
