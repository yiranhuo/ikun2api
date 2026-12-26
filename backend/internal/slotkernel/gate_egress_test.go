package slotkernel

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeEgressProxy 是一个最小的上游出口代理：明文请求按绝对 URI 转发到
// plainTarget，CONNECT 一律隧道到 tlsTarget（忽略目标 host，简化夹具）。
// 它记录所有经过的明文 URL / CONNECT host 与 Proxy-Authorization，用于断言
// 闸门确实把不同账号的流量送到了各自绑定的代理，且没有把账号标记透传出去。
type fakeEgressProxy struct {
	t           *testing.T
	ln          net.Listener
	plainTarget string
	tlsTarget   string

	mu        sync.Mutex
	plainHits []string
	connHits  []string
	authSeen  []string
}

func newFakeEgressProxy(t *testing.T, plainTarget, tlsTarget string) *fakeEgressProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &fakeEgressProxy{t: t, ln: ln, plainTarget: plainTarget, tlsTarget: tlsTarget}
	go p.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return p
}

func (p *fakeEgressProxy) URL() string {
	return "http://cragproxy-user:cragproxy-pass@" + p.ln.Addr().String()
}

func (p *fakeEgressProxy) serve() {
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.handle(conn)
	}
}

func (p *fakeEgressProxy) handle(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	auth := req.Header.Get("Proxy-Authorization")
	p.mu.Lock()
	p.authSeen = append(p.authSeen, auth)
	p.mu.Unlock()
	if req.Method == http.MethodConnect {
		p.mu.Lock()
		p.connHits = append(p.connHits, req.Host)
		p.mu.Unlock()
		up, err := net.DialTimeout("tcp", p.tlsTarget, 5*time.Second)
		if err != nil {
			_, _ = conn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"))
			return
		}
		defer up.Close()
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(up, br)
			done <- struct{}{}
		}()
		_, _ = io.Copy(conn, up)
		<-done
		return
	}
	p.mu.Lock()
	p.plainHits = append(p.plainHits, req.URL.String())
	p.mu.Unlock()
	out := req.Clone(context.Background())
	out.RequestURI = ""
	out.URL.Scheme = "http"
	out.URL.Host = p.plainTarget
	out.Host = p.plainTarget
	out.Header.Del("Proxy-Authorization")
	resp, err := http.DefaultTransport.RoundTrip(out)
	if err != nil {
		_, _ = conn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"))
		return
	}
	defer resp.Body.Close()
	_ = resp.Write(conn)
}

func (p *fakeEgressProxy) snapshot() (plain, conns, auths int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.plainHits), len(p.connHits), len(p.authSeen)
}

func (p *fakeEgressProxy) lastPlain() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.plainHits) == 0 {
		return ""
	}
	return p.plainHits[len(p.plainHits)-1]
}

// newGateEgressTestEnv 起一个带真实 TelemetryGate 的 SlotKernelService，settings 中
// egress_block=true、require_bound_proxy=require，账号→代理映射由 accounts 给出。
func newGateEgressTestEnv(t *testing.T, requireBound bool, accounts map[int64]string) (*SlotKernelService, *TelemetryGate, string) {
	t.Helper()
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-fake")
	require.NoError(t, os.WriteFile(cli, []byte("#!/bin/sh\necho 2.1.353\n"), 0o755))
	settings := DefaultSlotKernelSettings()
	settings.Enabled = true
	settings.Version = "2.1.353"
	settings.Process.CLIPath = cli
	settings.Process.RequiredVersion = "2.1.353"
	settings.Process.MaxProcs = 1
	settings.Capacity.MaxSlots = 1
	settings.Capacity.MaxSlotsPerAccount = 1
	settings.Egress.RequireBoundProxy = requireBound
	settings.Telemetry.Profile = "off"
	settings.Telemetry.EgressBlock = true
	raw := mustMarshalJSON(t, settings)

	svc := NewSlotKernelService(NewDefaultSettingsProvider(&fakeSettingStore{raw: raw, rev: 1}), filepath.Join(dir, "slots"))
	binder := &EgressBinder{
		RequireBoundProxy: requireBound,
		ProxyURLByAccount: func(accountID int64) (string, error) {
			return accounts[accountID], nil
		},
	}
	svc.SetEgressBinder(binder)

	gate := NewTelemetryGate(*svc.Provider().GetRuntime(context.Background()))
	require.NotNil(t, gate)
	// These tests route sandbox-loopback httptest upstreams through the gate on
	// purpose (fake egress proxy); opt out of the C3 reserved-target guard.
	gate.AllowReservedTargets = true
	gate.SetService(svc)
	gateURL, err := gate.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = gate.Close(context.Background()) })
	svc.SetTelemetryGate(gate, gateURL)
	return svc, gate, gateURL
}

// taggedGateClient 构造一个走闸门、带 crag-a<acct> 标记并能校验闸门 CA 的客户端。
func taggedGateClient(t *testing.T, gate *TelemetryGate, gateURL string, acct int64) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	caBytes, err := os.ReadFile(gate.CAPath())
	require.NoError(t, err)
	require.True(t, pool.AppendCertsFromPEM(caBytes))
	u, err := url.Parse(TaggedProxyURL(gateURL, acct))
	require.NoError(t, err)
	return &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(u),
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}, Timeout: 20 * time.Second}
}

// TestTelemetryGate_EgressProxyPerAccount：egress_block=true 时闸门必须把每个账号
// 的明文与 HTTPS 流量都送到该账号绑定的出口代理，且账号标记不能以 Proxy-Authorization
// 的形式泄漏到代理或上游（proxy 凭据来自解析出的代理 URL）。
func TestTelemetryGate_EgressProxyPerAccount(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	plainUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, "plain:"+r.URL.Path)
		mu.Unlock()
		require.Empty(t, r.Header.Get("Proxy-Authorization"), "account tag must not reach plain upstream")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"plain"}`))
	}))
	defer plainUpstream.Close()
	tlsUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, "tls:"+r.URL.Path)
		mu.Unlock()
		require.Empty(t, r.Header.Get("Proxy-Authorization"), "account tag must not reach tls upstream")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"tls"}`))
	}))
	defer tlsUpstream.Close()
	plainHP := strings.TrimPrefix(plainUpstream.URL, "http://")
	tlsHP := strings.TrimPrefix(tlsUpstream.URL, "https://")

	proxyA := newFakeEgressProxy(t, plainHP, tlsHP)
	proxyB := newFakeEgressProxy(t, plainHP, tlsHP)

	_, gate, gateURL := newGateEgressTestEnv(t, true, map[int64]string{
		77: proxyA.URL(),
		88: proxyB.URL(),
	})
	// httptest 上游自签：允许闸门到上游的 TLS 校验放宽（生产上游是公网证书）。
	gate.tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}

	// 账号 77：明文 HTTP 走 proxyA
	c77 := taggedGateClient(t, gate, gateURL, 77)
	resp, err := c77.Post("http://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
	pa, ca, _ := proxyA.snapshot()
	pb, cb, _ := proxyB.snapshot()
	require.Equal(t, 1, pa, "plain traffic of account 77 must go through its bound proxy")
	require.Equal(t, 0, pb)
	require.Equal(t, 0, ca)
	require.Equal(t, 0, cb)
	require.Contains(t, proxyA.lastPlain(), "api.anthropic.com")

	// 账号 88：HTTPS 走 proxyB（CONNECT）
	c88 := taggedGateClient(t, gate, gateURL, 88)
	resp2, err := c88.Post("https://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	require.Equal(t, 200, resp2.StatusCode)
	require.Contains(t, string(body2), `"kind":"tls"`)
	pa, ca, _ = proxyA.snapshot()
	pb, cb, _ = proxyB.snapshot()
	require.Equal(t, 1, pa)
	require.Equal(t, 0, pb)
	require.Equal(t, 0, ca, "account 77 traffic must never use account 88's proxy")
	require.Equal(t, 1, cb, "HTTPS traffic of account 88 must CONNECT through its bound proxy")

	// 账号 77 的 HTTPS 走 proxyA
	resp3, err := c77.Post("https://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	_, _ = io.ReadAll(resp3.Body)
	_ = resp3.Body.Close()
	require.Equal(t, 200, resp3.StatusCode)
	_, ca, _ = proxyA.snapshot()
	require.Equal(t, 1, ca)

	// 两个代理都只收到自己的代理凭据，从未见到闸门的 crag-a 标记。
	for name, p := range map[string]*fakeEgressProxy{"A": proxyA, "B": proxyB} {
		p.mu.Lock()
		auths := append([]string(nil), p.authSeen...)
		p.mu.Unlock()
		for _, a := range auths {
			require.NotContains(t, a, "crag-a", "proxy %s saw gate account tag in Proxy-Authorization", name)
			require.Contains(t, a, "Basic ")
			raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(a, "Basic "))
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(string(raw), "cragproxy-user:"), "proxy %s received %q as credentials", name, string(raw))
		}
	}

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"plain:/v1/messages", "tls:/v1/messages", "tls:/v1/messages"}, seen)
}

// TestTelemetryGate_EgressRequiredButUnbound：require_bound_proxy=true 时，没有绑定
// 代理的账号（以及解析代理失败的调用）必须被闸门拒绝 502，不能回退到直连。
func TestTelemetryGate_EgressRequiredButUnbound(t *testing.T) {
	var hits int
	var hmu sync.Mutex
	plainUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hmu.Lock()
		hits++
		hmu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer plainUpstream.Close()
	tlsUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hmu.Lock()
		hits++
		hmu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer tlsUpstream.Close()
	plainHP := strings.TrimPrefix(plainUpstream.URL, "http://")
	tlsHP := strings.TrimPrefix(tlsUpstream.URL, "https://")
	proxyA := newFakeEgressProxy(t, plainHP, tlsHP)

	_, gate, gateURL := newGateEgressTestEnv(t, true, map[int64]string{77: proxyA.URL()})
	gate.tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	gate.dialer = &net.Dialer{Timeout: 2 * time.Second}

	// 账号 79 无绑定代理
	c79 := taggedGateClient(t, gate, gateURL, 79)
	resp, err := c79.Post("http://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	require.Contains(t, string(body), "no bound egress proxy")

	// CONNECT 前的出口解析失败要回 502（客户端 transport 会把非 200 的 CONNECT 响应
	// 变成 "Bad Gateway" 错误，这里直接读原始响应行确认状态码）。
	resp2, err := c79.Post("https://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{}`))
	require.Error(t, err)
	require.Nil(t, resp2)
	require.Contains(t, err.Error(), "Bad Gateway")
	gateAddr := gate.Addr()
	rawConn, err := net.DialTimeout("tcp", gateAddr, 3*time.Second)
	require.NoError(t, err)
	tag := base64.StdEncoding.EncodeToString([]byte("crag-a79:x"))
	_, err = rawConn.Write([]byte("CONNECT api.anthropic.com:443 HTTP/1.1\r\nHost: api.anthropic.com:443\r\nProxy-Authorization: Basic " + tag + "\r\n\r\n"))
	require.NoError(t, err)
	line, err := bufio.NewReader(rawConn).ReadString('\n')
	require.NoError(t, err)
	_ = rawConn.Close()
	require.Contains(t, line, "502")

	// 闸门的直连 dialAddr 指向测试上游：若发生回退直连，计数会变化。
	gate.dialAddr = plainHP
	resp3, err := c79.Post("http://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	_, _ = io.ReadAll(resp3.Body)
	_ = resp3.Body.Close()
	require.Equal(t, http.StatusBadGateway, resp3.StatusCode)

	hmu.Lock()
	require.Equal(t, 0, hits, "no direct fallback allowed when bound proxy is required")
	hmu.Unlock()
	pa, ca, _ := proxyA.snapshot()
	require.Equal(t, 0, pa)
	require.Equal(t, 0, ca)

	// 解析出错（不区分 require 取值）同样 fail-closed。
	gate.ResolveEgress = func(int64) (string, error) { return "", ErrNoBoundProxy }
	resp4, err := c79.Post("http://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	_, _ = io.ReadAll(resp4.Body)
	_ = resp4.Body.Close()
	require.Equal(t, http.StatusBadGateway, resp4.StatusCode)
}

// TestTelemetryGate_EgressOptionalDirectFallback：require_bound_proxy=false 且账号没有
// 绑定代理时仍允许直连（走闸门默认 transport）；有绑定代理的账号依旧走代理。
func TestTelemetryGate_EgressOptionalDirectFallback(t *testing.T) {
	var directHits int
	var hmu sync.Mutex
	plainUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hmu.Lock()
		directHits++
		hmu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer plainUpstream.Close()
	plainHP := strings.TrimPrefix(plainUpstream.URL, "http://")
	proxyA := newFakeEgressProxy(t, plainHP, plainHP)

	_, gate, gateURL := newGateEgressTestEnv(t, false, map[int64]string{77: proxyA.URL()})
	gate.dialAddr = plainHP

	c79 := taggedGateClient(t, gate, gateURL, 79)
	resp, err := c79.Post("http://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
	hmu.Lock()
	require.Equal(t, 1, directHits)
	hmu.Unlock()
	pa, _, _ := proxyA.snapshot()
	require.Equal(t, 0, pa, "unbound account must not use another account's proxy")

	c77 := taggedGateClient(t, gate, gateURL, 77)
	resp2, err := c77.Post("http://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	_, _ = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	require.Equal(t, 200, resp2.StatusCode)
	pa, _, _ = proxyA.snapshot()
	require.Equal(t, 1, pa, "bound account must still use its proxy when egress_block is on")
}
