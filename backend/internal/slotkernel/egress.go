package slotkernel

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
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

	mu            sync.Mutex
	failures      int
	lastErr       error
	lastCheckedAt time.Time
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

func (b *EgressBinder) CheckHealth(ctx context.Context, proxyURL string) error {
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
	b.recordSuccess()
	return nil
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
