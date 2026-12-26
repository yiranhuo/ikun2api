package slotkernel

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTaggedAccountID(t *testing.T) {
	mkReq := func(auth string) *http.Request {
		r := httptest.NewRequest("CONNECT", "api.anthropic.com:443", nil)
		if auth != "" {
			r.Header.Set("Proxy-Authorization", auth)
		}
		return r
	}
	basic := func(v string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte(v)) }
	require.Equal(t, int64(42), taggedAccountID(mkReq(basic("crag-a42:x"))))
	require.Equal(t, int64(9002), taggedAccountID(mkReq("basic "+base64.StdEncoding.EncodeToString([]byte("crag-a9002:pw")))))
	require.Equal(t, int64(0), taggedAccountID(mkReq(basic("other:y"))), "unmarked proxy credentials are not attributed")
	require.Equal(t, int64(0), taggedAccountID(mkReq(basic("crag-a0:x"))), "account id must be positive")
	require.Equal(t, int64(0), taggedAccountID(mkReq(basic("crag-ax:x"))))
	require.Equal(t, int64(0), taggedAccountID(mkReq("")))
	require.Equal(t, int64(0), taggedAccountID(nil))
}

// TestTelemetryGate_WireObserverAttributesCragTraffic：带账号标记的代理 URL（crag 内核的
// http://crag-a<id>:x@gate 形态）经闸门转发 /v1/messages 时，出站请求被采样进 wire 漂移环，
// 归属到正确账号；代理标记不得透传给上游；未标记的代理请求不产生样本（负对照）。
func TestTelemetryGate_WireObserverAttributesCragTraffic(t *testing.T) {
	var mu = make(chan string, 16)
	var sawProxyAuth bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			sawProxyAuth = true
		}
		mu <- r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	settings := DefaultSlotKernelSettings()
	settings.Wire.CaptureEnabled = true
	settings.Wire.SampleRate = 1
	settings.Wire.RingSize = 10
	raw := mustJSON(t, settings)
	svc := NewSlotKernelService(NewDefaultSettingsProvider(&fakeSettingStore{raw: raw, rev: 1}), filepath.Join(t.TempDir(), "slots"))
	gate := NewTelemetryGate(*svc.Provider().GetRuntime(context.Background()))
	require.NotNil(t, gate)
	gate.AllowReservedTargets = true // loopback httptest upstreams; C3 guard opt-out for tests
	gate.SetService(svc)
	gateURL, err := gate.Start()
	require.NoError(t, err)
	defer gate.Close(context.Background())
	svc.SetTelemetryGate(gate, gateURL)

	up, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	gp, err := url.Parse(gateURL)
	require.NoError(t, err)

	body := `{"model":"claude-opus-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	// 正例：代理 URL 带 crag-a9012 标记
	proxyURL := *gp
	proxyURL.User = url.UserPassword("crag-a9012", "x")
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&proxyURL)}}
	req, err := http.NewRequest("POST", "http://"+up.Host+"/v1/messages?beta=true", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-beta", "claude-code-20250219, oauth-2025-04-20")
	resp, err := client.Do(req)
	require.NoError(t, err)
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
	require.Equal(t, "/v1/messages", <-mu)
	require.False(t, sawProxyAuth, "account marker must be stripped before forwarding upstream")

	samples := svc.WireSnapshot(10)
	require.Len(t, samples, 1, "tagged /v1/messages request must produce one wire sample")
	require.Equal(t, int64(9012), samples[0].AccountID)
	require.Equal(t, "claude-opus-4-5", samples[0].Model)
	require.NotEmpty(t, samples[0].BetaSet, "beta set hash must be recorded")
	require.NotEmpty(t, samples[0].HeaderNames)
	for _, h := range samples[0].HeaderNames {
		require.NotEqual(t, "proxy-authorization", h, "account marker must never appear in the observed header names")
	}

	// 负对照：未标记代理 URL（旧常驻槽形态）不产生新样本
	plain := *gp
	plain.User = nil
	client2 := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&plain)}}
	req2, err := http.NewRequest("POST", "http://"+up.Host+"/v1/messages", strings.NewReader(body))
	require.NoError(t, err)
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := client2.Do(req2)
	require.NoError(t, err)
	_, _ = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	require.Equal(t, "/v1/messages", <-mu)
	require.Len(t, svc.WireSnapshot(10), 1, "unmarked proxy request must not add a sample")

	// 非 /v1/messages 路径（即使带标记）不采样
	req3, err := http.NewRequest("POST", "http://"+up.Host+"/api/eval/sdk-x", strings.NewReader(body))
	require.NoError(t, err)
	// 该路径会被硬闸拦截，不会到达上游，也不会产生样本
	resp3, err := client.Do(req3)
	require.NoError(t, err)
	_, _ = io.ReadAll(resp3.Body)
	_ = resp3.Body.Close()
	require.Len(t, svc.WireSnapshot(10), 1, "blocked path must not add a wire sample")
}
