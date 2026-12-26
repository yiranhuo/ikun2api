package slotkernel

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	mrand "math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/proxyurl"
	"github.com/MACOS-DO/sub4api/internal/pkg/proxyutil"
)

// BlockedHit 是一条遥测拦截计数（host+path → 次数、最近时间）。
type BlockedHit struct {
	Host   string    `json:"host"`
	Path   string    `json:"path"`
	Count  int64     `json:"count"`
	LastAt time.Time `json:"last_at"`
}

// TelemetryGate 是槽进程的出站遥测硬闸（P2-05）：一个本地 HTTP 代理。
//
//   - CONNECT 到的 host 在 blocked_hosts 里 → 直接 403 并断开（Datadog/Sentry 等
//     专用遥测域走这里）。
//   - 明文 HTTP 请求（或 MITM 后的 https）路径在 blocked_paths 里 → 不进上游，
//     直接回 200 空体 JSON（metrics_enabled → {"metrics_logging_enabled":true}，
//     其余 → {}）。这与 vm2api 网关对 /api/eval/、/event_logging/batch 的短路
//     语义一致，目的是让 CC 以为上报成功、不再重试。
//   - 其他流量 → 转发到上游（CONNECT 时做 TCP 隧道）。
//
// Host 匹配：大小写不敏感，精确匹配或以 "."+host 结尾（子域）。
type TelemetryGate struct {
	BlockedHosts []string
	BlockedPaths []string
	// OnBlocked 在每次拦截时回调（由 SlotKernelService 注入，用于计数/指标）。
	OnBlocked func(host, path string)
	// OnAPIRequest 在每次放行转发的 /v1/messages 请求上回调（由 SlotKernelService
	// 注入）：只对带账号标记的代理 URL（crag 内核把上游账号写进代理 userinfo）触发，
	// 用来把逐轮原生进程的出站 wire 观测也喂进漂移环。body 已缓冲并原样恢复。
	OnAPIRequest func(accountID int64, headerNames, betaValues []string, body []byte)
	// OnAPIResponse 在每次放行转发的 /v1/messages 响应上回调（同样只对带账号标记的
	// 代理 URL 触发）：把响应侧 usage.service_tier 与 anthropic-ratelimit-unified-*
	// 响应头交给计费漂移监控，并把状态码/头/体交给账号限流回写（5h 窗口、被动用量、
	// 429/529 冷却）。只读，不改写任何字节。
	OnAPIResponse func(accountID int64, statusCode int, header http.Header, body []byte)

	mu     sync.Mutex
	dialer *net.Dialer
	srv    *http.Server
	ln     net.Listener
	addr   string

	// TLS MITM：CONNECT 放行的 host 用本地 CA 现场签叶证书，解密后按 path 拦截
	// （HTTPS 的 api.anthropic.com/api/eval/ 等只有在 TLS 终止后才能看到路径）。
	caCert *x509.Certificate
	caKey  *ecdsa.PrivateKey
	caPEM  []byte
	caPath string
	leafMu sync.Mutex
	leaves map[string]*tls.Certificate
	tr     *http.Transport
	// dialAddr 供测试把上游拨号重定向到本地 TLS 测试服务器（生产为空）。
	dialAddr string
	// lookupIP 可注入（测试用）；nil 时用 net.DefaultResolver。C3 目标地址检查用。
	lookupIP func(ctx context.Context, host string) ([]net.IP, error)
	// AllowReservedTargets is a test-only switch: unit tests that route loopback
	// httptest upstreams through the gate set it; production leaves it false.
	AllowReservedTargets bool

	// ResolveEgress 把闸门里带账号标记（crag-a<id>）的流量解析到该账号绑定的
	// 出口代理 URL（由 SlotKernelService 注入）。返回空串表示该账号没有绑定代理
	// （egress.require_bound_proxy=false 时允许直连）；返回 error 表示出口解析
	// 失败或 require_bound_proxy=true 但账号无代理 —— 闸门必须拒绝转发，绝不回退直连。
	ResolveEgress func(accountID int64) (string, error)
	proxyMu       sync.Mutex
	proxyTr       map[string]*http.Transport
}

// NewTelemetryGate 构造闸门；settings.Telemetry.EgressBlock=false 或两个列表都空时
// 返回 nil（表示不启用硬闸）。
func NewTelemetryGate(settings SlotKernelSettings) *TelemetryGate {
	if !settings.Telemetry.EgressBlock {
		return nil
	}
	if len(settings.Telemetry.BlockedHosts) == 0 && len(settings.Telemetry.BlockedPaths) == 0 {
		return nil
	}
	return &TelemetryGate{
		BlockedHosts: append([]string(nil), settings.Telemetry.BlockedHosts...),
		BlockedPaths: append([]string(nil), settings.Telemetry.BlockedPaths...),
		dialer:       &net.Dialer{Timeout: 10 * time.Second},
	}
}

// SetService 让闸门把拦截计数写回 SlotKernelService。
func (g *TelemetryGate) SetService(s *SlotKernelService) {
	if g == nil {
		return
	}
	g.OnBlocked = func(host, path string) {
		if s != nil {
			s.RecordTelemetryBlocked(host, path)
		}
	}
	g.OnAPIRequest = func(accountID int64, headerNames, betaValues []string, body []byte) {
		if s != nil {
			s.observeAPIRequest(accountID, headerNames, betaValues, body)
		}
	}
	g.OnAPIResponse = func(accountID int64, statusCode int, header http.Header, body []byte) {
		// G14: error responses are reported as soon as status + headers are
		// known (body still streaming), so observeAPIResponse accepts an empty
		// body when statusCode >= 400. Successful responses still require a body.
		if s != nil && accountID > 0 && (len(body) > 0 || statusCode >= 400) {
			s.observeAPIResponse(accountID, statusCode, header, body)
		}
	}
	// 出口绑定：闸门代替槽进程出站，必须把每个账号的流量送回该账号绑定的代理
	// （TelemetryGate 的本地监听地址只是进程内一跳，不是出口）。没有 binder 注入时
	// 保持旧行为（g.tr 直连），供单测使用。
	g.ResolveEgress = func(accountID int64) (string, error) {
		if s == nil || accountID <= 0 {
			return "", nil
		}
		b := s.EgressBinder()
		if b == nil {
			return "", nil
		}
		require := b.RequireBoundProxy
		if p := s.Provider(); p != nil {
			if rt := p.GetRuntime(context.Background()); rt != nil {
				require = rt.Egress.RequireBoundProxy
			}
		}
		return b.BindProxyWithRequire(context.Background(), accountID, require)
	}
}

// baseTransport 返回不带账号代理的默认 transport（g.tr）。
func (g *TelemetryGate) baseTransport() *http.Transport {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tr == nil {
		g.tr = &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if g.dialAddr != "" {
				addr = g.dialAddr
			}
			return g.dialer.DialContext(ctx, network, addr)
		}, ForceAttemptHTTP2: false}
	}
	return g.tr
}

// transportFor 返回用于转发该账号请求的 transport：带账号标记且解析到绑定代理时
// 走按代理 URL 缓存的代理 transport，否则走默认 transport。
func (g *TelemetryGate) transportFor(accountID int64) (*http.Transport, error) {
	if g == nil {
		return http.DefaultTransport.(*http.Transport), nil
	}
	base := g.baseTransport()
	if accountID <= 0 || g.ResolveEgress == nil {
		return base, nil
	}
	proxyURL, err := g.ResolveEgress(accountID)
	if err != nil {
		return nil, err
	}
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return base, nil
	}
	return g.transportForProxy(proxyURL)
}

// transportForProxy 构造并缓存绑定到指定上游代理的 transport（按 URL 复用连接池）。
func (g *TelemetryGate) transportForProxy(proxyURL string) (*http.Transport, error) {
	g.proxyMu.Lock()
	defer g.proxyMu.Unlock()
	if tr, ok := g.proxyTr[proxyURL]; ok {
		return tr, nil
	}
	_, parsed, err := proxyurl.Parse(proxyURL)
	if err != nil {
		return nil, err
	}
	if parsed == nil {
		return g.baseTransport(), nil
	}
	tr := &http.Transport{
		DialContext:         g.dialer.DialContext,
		ForceAttemptHTTP2:   false,
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 15 * time.Second,
	}
	if err := proxyutil.ConfigureTransportProxy(tr, parsed); err != nil {
		return nil, err
	}
	base := g.baseTransport()
	if base.TLSClientConfig != nil {
		tr.TLSClientConfig = base.TLSClientConfig.Clone()
	}
	if g.proxyTr == nil {
		g.proxyTr = map[string]*http.Transport{}
	}
	g.proxyTr[proxyURL] = tr
	return tr, nil
}

// InvalidateProxyTransports drops every cached per-proxy transport (closing
// their idle connections). Called when an account's proxy binding changes so
// no pooled connection to the previous exit survives the switch.
func (g *TelemetryGate) InvalidateProxyTransports(accountID int64) {
	if g == nil {
		return
	}
	g.proxyMu.Lock()
	old := g.proxyTr
	g.proxyTr = map[string]*http.Transport{}
	g.proxyMu.Unlock()
	for _, tr := range old {
		tr.CloseIdleConnections()
	}
}

// TaggedProxyURL stamps the local telemetry gate URL with the account marker
// (http://crag-a<id>:x@127.0.0.1:<port>) so responses forwarded through the gate
// are attributed to the upstream account for billing observation and rate-limit
// writeback. Unparseable URLs are returned unchanged.
func TaggedProxyURL(proxyURL string, accountID int64) string {
	if proxyURL == "" || accountID <= 0 {
		return proxyURL
	}
	u, err := url.Parse(proxyURL)
	if err != nil || u.Host == "" {
		return proxyURL
	}
	u.User = url.UserPassword("crag-a"+strconv.FormatInt(accountID, 10), "x")
	return u.String()
}

// taggedAccountID 从代理 URL 的 userinfo 标记中取回上游账号 id。crag 内核把代理
// 地址写成 http://crag-a<账号ID>:x@127.0.0.1:<端口>，Node 的代理客户端会把它编码成
// Proxy-Authorization: Basic 头（CONNECT 与绝对 URI 明文请求都带）。没有标记返回 0。
func taggedAccountID(r *http.Request) int64 {
	if r == nil {
		return 0
	}
	h := strings.TrimSpace(r.Header.Get("Proxy-Authorization"))
	if h == "" {
		return 0
	}
	const prefix = "basic "
	if len(h) < len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return 0
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(h[len(prefix):]))
	if err != nil {
		return 0
	}
	user, _, _ := strings.Cut(string(raw), ":")
	idStr, ok := strings.CutPrefix(user, "crag-a")
	if !ok {
		return 0
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// observeRequest 缓冲一个放行转发的 /v1/messages 请求体（读完后原样放回），把
// 头名、beta 值与请求体交给 OnAPIRequest。只做内存缓冲，不改写任何字节。
func (g *TelemetryGate) observeRequest(accountID int64, req *http.Request) {
	if g == nil || accountID <= 0 || req == nil || req.Body == nil || g.OnAPIRequest == nil {
		return
	}
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/v1/messages") {
		return
	}
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil || len(body) == 0 {
		return
	}
	names := make([]string, 0, len(req.Header))
	for k := range req.Header {
		names = append(names, strings.ToLower(k))
	}
	var betas []string
	for _, v := range req.Header.Values("anthropic-beta") {
		for _, tok := range strings.Split(v, ",") {
			if tok = strings.TrimSpace(tok); tok != "" {
				betas = append(betas, tok)
			}
		}
	}
	g.OnAPIRequest(accountID, names, betas, body)
}

// Start 在 127.0.0.1:0 上起代理。返回代理 URL（http://127.0.0.1:port）。
func (g *TelemetryGate) Start() (string, error) {
	if g == nil {
		return "", fmt.Errorf("slotkernel: nil telemetry gate")
	}
	if err := g.initCA(); err != nil {
		return "", err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("slotkernel: telemetry gate listen: %w", err)
	}
	g.mu.Lock()
	g.ln = ln
	if g.tr == nil {
		g.tr = &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if g.dialAddr != "" {
				addr = g.dialAddr
			}
			return g.dialer.DialContext(ctx, network, addr)
		}, ForceAttemptHTTP2: false}
	}
	g.addr = ln.Addr().String()
	g.srv = &http.Server{
		Handler:           g,
		ReadHeaderTimeout: 10 * time.Second,
	}
	srv := g.srv
	g.mu.Unlock()
	go func() {
		_ = srv.Serve(ln)
	}()
	return "http://" + g.addr, nil
}

// Addr 返回监听地址（未启动为空）。
func (g *TelemetryGate) Addr() string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.addr
}

// CAPath 返回本地 CA 证书 PEM 文件路径（供槽进程 NODE_EXTRA_CA_CERTS / SSL_CERT_FILE 使用）。
func (g *TelemetryGate) CAPath() string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.caPath
}

// initCA 生成一张 10 年有效的 P-256 自签 CA，并把证书 PEM 写到临时文件。
func (g *TelemetryGate) initCA() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.caCert != nil && g.caPath != "" {
		return nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("slotkernel: gate CA key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return fmt.Errorf("slotkernel: gate CA serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "slotkernel-telemetry-gate-ca", Organization: []string{"ikun2api slotkernel"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return fmt.Errorf("slotkernel: gate CA cert: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return fmt.Errorf("slotkernel: gate CA parse: %w", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	dir, err := os.MkdirTemp("", "slotkernel-gate-ca-*")
	if err != nil {
		return fmt.Errorf("slotkernel: gate CA dir: %w", err)
	}
	path := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		return fmt.Errorf("slotkernel: gate CA write: %w", err)
	}
	g.caCert = cert
	g.caKey = key
	g.caPEM = pemBytes
	g.caPath = path
	g.leaves = map[string]*tls.Certificate{}
	return nil
}

// leafFor 为指定 host 现场签一张叶证书（缓存）。
func (g *TelemetryGate) leafFor(host string) (*tls.Certificate, error) {
	g.leafMu.Lock()
	defer g.leafMu.Unlock()
	if c, ok := g.leaves[host]; ok {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(30 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, g.caCert, &key.PublicKey, g.caKey)
	if err != nil {
		return nil, err
	}
	cert := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	g.leaves[host] = cert
	return cert, nil
}

// Close 关闭代理。
func (g *TelemetryGate) Close(ctx context.Context) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	srv := g.srv
	g.srv = nil
	g.mu.Unlock()
	g.proxyMu.Lock()
	for _, tr := range g.proxyTr {
		tr.CloseIdleConnections()
	}
	g.proxyMu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

func (g *TelemetryGate) hostBlocked(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	for _, h := range g.BlockedHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

func (g *TelemetryGate) pathBlocked(path string) bool {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	for _, p := range g.BlockedPaths {
		if p != "" && strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// blockedResponse 是路径拦截时回给客户端的伪响应：让 CC 认为上报成功。
func blockedResponse(path string) (int, []byte) {
	if strings.Contains(path, "metrics_enabled") {
		return http.StatusOK, []byte(`{"metrics_logging_enabled":true}`)
	}
	return http.StatusOK, []byte(`{}`)
}

// ServeHTTP 实现代理：CONNECT 做 host 级拦截 + TCP 隧道；绝对 URI 请求做 path 级拦截 + 转发。
func (g *TelemetryGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		g.handleConnect(w, r)
		return
	}
	// 绝对 URI 形式的明文代理请求。
	targetHost := r.URL.Host
	if targetHost == "" {
		targetHost = r.Host
	}
	hostOnly := targetHost
	if h, _, err := net.SplitHostPort(targetHost); err == nil {
		hostOnly = h
	}
	if g.hostBlocked(hostOnly) {
		if g.OnBlocked != nil {
			g.OnBlocked(hostOnly, r.URL.Path)
		}
		http.Error(w, "slotkernel telemetry gate: host blocked", http.StatusForbidden)
		return
	}
	if g.pathBlocked(r.URL.Path) {
		if g.OnBlocked != nil {
			g.OnBlocked(hostOnly, r.URL.Path)
		}
		status, body := blockedResponse(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	// C3: refuse reserved / internal destinations (SSRF into host-local services
	// via the egress proxy).
	if g.rejectForbiddenTarget(w, hostOnly, r.URL.Path) {
		return
	}
	g.forwardPlain(w, r, targetHost, taggedAccountID(r))
}

func (g *TelemetryGate) handleConnect(w http.ResponseWriter, r *http.Request) {
	hostOnly := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		hostOnly = h
	}
	if g.hostBlocked(hostOnly) {
		if g.OnBlocked != nil {
			g.OnBlocked(hostOnly, "*connect*")
		}
		http.Error(w, "slotkernel telemetry gate: host blocked", http.StatusForbidden)
		return
	}
	// C3: CONNECT target must not be a reserved / internal address.
	if g.rejectForbiddenTarget(w, hostOnly, "*connect*") {
		return
	}
	// MITM：用本地 CA 现场签叶证书终止 TLS，才能看到 HTTPS 路径做 path 级拦截。
	if g.caCert == nil {
		if err := g.initCA(); err != nil {
			http.Error(w, "slotkernel telemetry gate: ca init failed", http.StatusInternalServerError)
			return
		}
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "slotkernel telemetry gate: hijack unsupported", http.StatusInternalServerError)
		return
	}
	acctID := taggedAccountID(r)
	tr, terr := g.transportFor(acctID)
	if terr != nil {
		http.Error(w, "slotkernel telemetry gate: no bound egress proxy for account", http.StatusBadGateway)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	var under net.Conn = conn
	if buf != nil && buf.Reader != nil && buf.Reader.Buffered() > 0 {
		under = &bufferedConn{Conn: conn, r: buf.Reader}
	}
	go g.serveMITM(hostOnly, under, acctID, tr)
}

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// serveMITM 在 hijack 后的连接上终止 TLS，逐请求检查 blocked_paths；命中则本地短路回
// 200 JSON，未命中的转发到真实上游（HTTPS）。
func (g *TelemetryGate) serveMITM(hostOnly string, conn net.Conn, acctID int64, tr *http.Transport) {
	defer conn.Close()
	if tr == nil {
		tr = g.baseTransport()
	}
	leaf, err := g.leafFor(hostOnly)
	if err != nil {
		return
	}
	tlsConn := tls.Server(conn, &tls.Config{
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return leaf, nil
		},
	})
	if err := tlsConn.Handshake(); err != nil {
		return
	}
	defer tlsConn.Close()
	br := bufio.NewReader(tlsConn)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		req.RequestURI = ""
		req.URL.Scheme = "https"
		req.URL.Host = hostOnly
		req.Host = hostOnly
		if g.pathBlocked(req.URL.Path) {
			// 必须把请求体读干净，否则 keep-alive 连接的下一轮请求解析会错位。
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
			if g.OnBlocked != nil {
				g.OnBlocked(hostOnly, req.URL.Path)
			}
			status, body := blockedResponse(req.URL.Path)
			writeHTTPResponse(tlsConn, status, "application/json", body, req.Close)
			if req.Close {
				return
			}
			continue
		}
		g.observeRequest(acctID, req)
		// 代理认证头只给闸门自己看；转发给上游前摘掉（上游 transport 会自己加代理凭据）。
		req.Header.Del("Proxy-Authorization")
		resp, err := tr.RoundTrip(req)
		if err != nil {
			status, body := http.StatusBadGateway, []byte(`{"error":"slotkernel telemetry gate: upstream unreachable"}`)
			writeHTTPResponse(tlsConn, status, "application/json", body, true)
			return
		}
		// G14: status and headers are known before the body. For error responses
		// notify observers right away (nil body) so an in-flight native turn is
		// aborted without waiting for a slow/streaming error body. The full body
		// is delivered to observers again after it has been read (billing tier,
		// rate-limit windows).
		messagesResp := acctID > 0 && strings.HasSuffix(req.URL.Path, "/v1/messages") && g.OnAPIResponse != nil
		if messagesResp && resp.StatusCode >= 400 {
			g.OnAPIResponse(acctID, resp.StatusCode, resp.Header.Clone(), nil)
		}
		body, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if rerr != nil {
			writeHTTPResponse(tlsConn, http.StatusBadGateway, "application/json", []byte(`{"error":"slotkernel telemetry gate: upstream read failed"}`), true)
			return
		}
		resp.Body = io.NopCloser(strings.NewReader(string(body)))
		resp.ContentLength = int64(len(body))
		resp.TransferEncoding = nil
		if messagesResp {
			g.OnAPIResponse(acctID, resp.StatusCode, resp.Header.Clone(), body)
		}
		if err := resp.Write(tlsConn); err != nil {
			return
		}
		if resp.Close || req.Close {
			return
		}
	}
}

// writeHTTPResponse 写一个简单 HTTP/1.1 响应（Content-Length 固定）。
func writeHTTPResponse(w io.Writer, status int, contentType string, body []byte, closeConn bool) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "HTTP/1.1 %d %s\r\n", status, http.StatusText(status))
	fmt.Fprintf(&sb, "Content-Type: %s\r\n", contentType)
	fmt.Fprintf(&sb, "Content-Length: %d\r\n", len(body))
	if closeConn {
		sb.WriteString("Connection: close\r\n")
	}
	sb.WriteString("\r\n")
	_, _ = w.Write([]byte(sb.String()))
	_, _ = w.Write(body)
}

func (g *TelemetryGate) forwardPlain(w http.ResponseWriter, r *http.Request, targetHost string, acctID int64) {
	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	outReq.URL.Scheme = "http"
	outReq.URL.Host = ensurePort(targetHost, "80")
	outReq.Host = targetHost
	// 代理 userinfo 标记只给本地闸门看；转发给上游前必须摘掉，不能把内核的
	// 账号标签当成 Proxy-Authorization 透传出站。
	outReq.Header.Del("Proxy-Authorization")
	tr, terr := g.transportFor(acctID)
	if terr != nil {
		http.Error(w, "slotkernel telemetry gate: no bound egress proxy for account", http.StatusBadGateway)
		return
	}
	g.observeRequest(acctID, outReq)
	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		http.Error(w, "slotkernel telemetry gate: forward failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if acctID > 0 && resp.StatusCode >= 400 && strings.HasSuffix(outReq.URL.Path, "/v1/messages") && g.OnAPIResponse != nil {
		// G14: abort in-flight turns before the error body starts streaming.
		g.OnAPIResponse(acctID, resp.StatusCode, resp.Header.Clone(), nil)
	}
	if acctID > 0 && strings.HasSuffix(outReq.URL.Path, "/v1/messages") && g.OnAPIResponse != nil {
		// 明文代理路径：边转发边把响应体镜像到一个有界缓冲，读完后再交给计费漂移
		// 监控。最多保留 observeBodyCap 字节，超出部分仍然照常转发，只是不再采样。
		var mirror bytes.Buffer
		tee := io.TeeReader(resp.Body, &boundedMirror{limit: observeBodyCap, buf: &mirror})
		_, _ = io.Copy(w, tee)
		g.OnAPIResponse(acctID, resp.StatusCode, resp.Header.Clone(), mirror.Bytes())
		return
	}
	_, _ = io.Copy(w, resp.Body)
}

// observeBodyCap 是明文代理路径为计费观测镜像的最大响应体字节数。
const observeBodyCap = 1 << 20

// boundedMirror 只把前 limit 个字节写进 buf，之后静默丢弃（不影响客户端收到的数据）。
type boundedMirror struct {
	limit int
	buf   *bytes.Buffer
}

func (b *boundedMirror) Write(p []byte) (int, error) {
	written := len(p)
	if room := b.limit - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return written, nil
}

func ensurePort(host, port string) string {
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host
	}
	return net.JoinHostPort(strings.Trim(host, "[]"), port)
}

// BlockedSnapshot 返回当前拦截计数快照（按 host+path 聚合，稳定排序）。
func (s *SlotKernelService) BlockedSnapshot() (int64, []BlockedHit) {
	if s == nil {
		return 0, nil
	}
	s.telemetryMu.Lock()
	defer s.telemetryMu.Unlock()
	out := make([]BlockedHit, 0, len(s.telemetryBlocked))
	for _, h := range s.telemetryBlocked {
		if h != nil {
			out = append(out, *h)
		}
	}
	// 稳定排序：count 降序、host 升序、path 升序
	for i := 1; i < len(out); i++ {
		for j := i; j > 0; j-- {
			a, b := out[j-1], out[j]
			less := false
			if a.Count != b.Count {
				less = a.Count < b.Count
			} else if a.Host != b.Host {
				less = a.Host > b.Host
			} else {
				less = a.Path > b.Path
			}
			if less {
				out[j-1], out[j] = out[j], out[j-1]
				continue
			}
			break
		}
	}
	return s.telemetryTotal, out
}

// RecordTelemetryBlocked 记录一次拦截；线程安全，并更新指标。
func (s *SlotKernelService) RecordTelemetryBlocked(host, path string) {
	if s == nil {
		return
	}
	now := time.Now()
	if s.nowFn != nil {
		now = s.nowFn()
	}
	key := host + "|" + path
	s.telemetryMu.Lock()
	if s.telemetryBlocked == nil {
		s.telemetryBlocked = map[string]*BlockedHit{}
	}
	hit := s.telemetryBlocked[key]
	if hit == nil {
		hit = &BlockedHit{Host: host, Path: path}
		s.telemetryBlocked[key] = hit
	}
	hit.Count++
	hit.LastAt = now
	s.telemetryTotal++
	s.telemetryMu.Unlock()
	if m := s.metricsSnapshot(); m != nil {
		m.Inc("telemetry_blocked_total", map[string]string{"host": host, "path": path})
	}
}

// RecordRequestOutcome 记录一次槽请求结果（ok/error/timeout/canceled），供指标使用。
func (s *SlotKernelService) RecordRequestOutcome(outcome string) {
	if s == nil {
		return
	}
	s.telemetryMu.Lock()
	if s.requestsOutcome == nil {
		s.requestsOutcome = map[string]int64{}
	}
	s.requestsOutcome[outcome]++
	s.telemetryMu.Unlock()
	if m := s.metricsSnapshot(); m != nil {
		m.Inc("requests_total", map[string]string{"outcome": outcome})
	}
}

// RecordRestart 记录一次槽重启（指标）。
func (s *SlotKernelService) RecordRestart() {
	if s == nil {
		return
	}
	s.telemetryMu.Lock()
	s.restartsTotal++
	s.telemetryMu.Unlock()
	if m := s.metricsSnapshot(); m != nil {
		m.Inc("restarts_total", nil)
	}
}

// RequestsTotal 返回槽请求总数。
func (s *SlotKernelService) RequestsTotal() int64 {
	if s == nil {
		return 0
	}
	s.telemetryMu.Lock()
	defer s.telemetryMu.Unlock()
	var n int64
	for _, v := range s.requestsOutcome {
		n += v
	}
	return n
}

// RequestsByOutcome 返回按结果（ok/error/timeout/canceled）分组的请求计数快照。
func (s *SlotKernelService) RequestsByOutcome() map[string]int64 {
	out := map[string]int64{}
	if s == nil {
		return out
	}
	s.telemetryMu.Lock()
	defer s.telemetryMu.Unlock()
	for k, v := range s.requestsOutcome {
		out[k] = v
	}
	return out
}

// RestartsTotal 返回重启总数。
func (s *SlotKernelService) RestartsTotal() int64 {
	if s == nil {
		return 0
	}
	s.telemetryMu.Lock()
	defer s.telemetryMu.Unlock()
	return s.restartsTotal
}

// TelemetryBlockedTotal 返回拦截总数。
func (s *SlotKernelService) TelemetryBlockedTotal() int64 {
	if s == nil {
		return 0
	}
	s.telemetryMu.Lock()
	defer s.telemetryMu.Unlock()
	return s.telemetryTotal
}

// metricsSnapshot 惰性构造指标注册表（前缀取 observability.metrics_prefix）。
func (s *SlotKernelService) metricsSnapshot() *Metrics {
	if s == nil {
		return nil
	}
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()
	if s.metrics == nil {
		prefix := ""
		if s.provider != nil {
			if st := s.provider.GetRuntime(context.Background()); st != nil {
				prefix = st.Observability.MetricsPrefix
			}
		}
		s.metrics = NewMetrics(prefix)
	}
	return s.metrics
}

// Metrics 返回指标注册表（管理面 /metrics 暴露用）。
func (s *SlotKernelService) Metrics() *Metrics {
	m := s.metricsSnapshot()
	s.RefreshSlotGauges()
	return m
}

// RefreshSlotGauges 按当前槽表重算 `slotkernel_slots{state}` 仪表（所有状态都显式置值，
// 避免租约释放 / 槽回收后旧状态的计数残留）。只在管理面暴露指标时调用，热路径不调用。
func (s *SlotKernelService) RefreshSlotGauges() {
	if s == nil {
		return
	}
	m := s.metricsSnapshot()
	if m == nil {
		return
	}
	counts := map[SlotState]int{
		SlotCold: 0, SlotStarting: 0, SlotReady: 0, SlotBusy: 0, SlotDegraded: 0, SlotDead: 0,
	}
	s.mu.Lock()
	for _, sl := range s.slots {
		if sl == nil {
			continue
		}
		if st := sl.StateOf(); st != "" {
			counts[st]++
		}
	}
	s.mu.Unlock()
	for st, n := range counts {
		m.Set("slots", map[string]string{"state": string(st)}, float64(n))
	}
}

// AddWireSample 把一次出站 wire 观测写入漂移环，并更新漂移指标。
func (s *SlotKernelService) AddWireSample(sample WireSample) {
	if s == nil {
		return
	}
	s.driftMu.Lock()
	if s.drift == nil {
		size := DefaultSlotKernelSettings().Wire.RingSize
		if s.provider != nil {
			if st := s.provider.GetRuntime(context.Background()); st != nil && st.Wire.RingSize > 0 {
				size = st.Wire.RingSize
			}
		}
		s.drift = NewDriftRing(size)
	}
	s.drift.Add(sample)
	ring := s.drift
	s.driftMu.Unlock()
	s.maybeEvaluateDrift(ring)
}

// evaluateDrift 按当前样本重新计算漂移分并更新指标/告警状态。
func (s *SlotKernelService) maybeEvaluateDrift(ring *DriftRing) {
	if ring == nil {
		return
	}
	threshold := defaultDriftThreshold
	if s.provider != nil {
		if st := s.provider.GetRuntime(context.Background()); st != nil && st.Wire.DriftAlertThreshold > 0 {
			threshold = st.Wire.DriftAlertThreshold
		}
	}
	analyzer := &DriftAnalyzer{Threshold: threshold}
	samples := ring.Snapshot(0)
	score := analyzer.Score(samples)
	alert := analyzer.Alert(samples)
	s.driftMu.Lock()
	s.lastDriftScore = float64(score)
	s.driftAlert = alert
	s.driftMu.Unlock()
	if m := s.metricsSnapshot(); m != nil {
		m.Set("wire_drift_score", nil, float64(score))
		if alert {
			m.Set("wire_drift_alert", nil, 1)
		} else {
			m.Set("wire_drift_alert", nil, 0)
		}
	}
}

// WireSnapshot 返回最近 n 条 wire 样本（n<=0 返回全部）。
func (s *SlotKernelService) WireSnapshot(n int) []WireSample {
	if s == nil {
		return nil
	}
	s.driftMu.Lock()
	ring := s.drift
	s.driftMu.Unlock()
	if ring == nil {
		return nil
	}
	if n <= 0 {
		return ring.Snapshot(ring.Len())
	}
	return ring.Snapshot(n)
}

// DriftStatus 返回当前漂移分与告警状态。
func (s *SlotKernelService) DriftStatus() (float64, bool) {
	if s == nil {
		return 0, false
	}
	s.driftMu.Lock()
	defer s.driftMu.Unlock()
	return s.lastDriftScore, s.driftAlert
}

// WireSampleFromBody 便捷构造 + 入环：调用方传入已解析的模型、头名、beta 值。
func (s *SlotKernelService) WireSampleFromBody(accountID int64, model string, body []byte, headerNames []string, betaValues []string) {
	version := DefaultSlotKernelSettings().Version
	if s != nil && s.provider != nil {
		if st := s.provider.GetRuntime(context.Background()); st != nil && st.Version != "" {
			version = st.Version
		}
	}
	sample := ClassifyWireSample(time.Now(), accountID, body, headerNames, version)
	sample.Model = model
	sample.BetaSet = ComputeBetaSetHash(betaValues)
	s.AddWireSample(sample)
}

// observeAPIRequest 按 wire 配置把一条经闸门观测到的出站请求样本写入漂移环。
// accountID 来自代理 URL 的 crag-a<N> 标记；未标记（旧按常驻槽代理）不在这里采样，
// 旧路径仍由 HTTP 转发侧的 recordSlotWireSample 直接采样。
func (s *SlotKernelService) observeAPIRequest(accountID int64, headerNames, betaValues []string, body []byte) {
	if s == nil || accountID <= 0 || len(body) == 0 {
		return
	}
	settings := DefaultSlotKernelSettings()
	if s.provider != nil {
		if st := s.provider.GetRuntime(context.Background()); st != nil {
			settings = st
		}
	}
	if !settings.Wire.CaptureEnabled || settings.Wire.SampleRate <= 0 {
		return
	}
	if settings.Wire.SampleRate < 1 && mrand.Float64() > settings.Wire.SampleRate {
		return
	}
	var meta struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &meta)
	s.WireSampleFromBody(accountID, meta.Model, body, headerNames, betaValues)
	if meta.Model != "" {
		s.mu.Lock()
		if s.lastModelByAccount == nil {
			s.lastModelByAccount = map[int64]string{}
		}
		if len(s.lastModelByAccount) < 4096 {
			s.lastModelByAccount[accountID] = meta.Model
		}
		s.mu.Unlock()
	}
}

// LastObservedModel returns the upstream model last observed for an account on
// the telemetry gate ("" when unknown). Used to scope 429/529 cooldowns.
func (s *SlotKernelService) LastObservedModel(accountID int64) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastModelByAccount[accountID]
}

// 未使用 import 保护（json 用于 BlockedSnapshot 序列化场景）。
var _ = json.Marshal
