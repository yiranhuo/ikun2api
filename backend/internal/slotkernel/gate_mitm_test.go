package slotkernel

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestTelemetryGate_MITMBlocksHTTPSPaths：CONNECT 放行的 host 也终止 TLS，
// HTTPS 上的 /api/eval/ 被本地短路（上游收不到），普通 /v1/messages 正常转发。
func TestTelemetryGate_MITMBlocksHTTPSPaths(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"upstream":true}`))
	}))
	defer upstream.Close()

	settings := DefaultSlotKernelSettings()
	gate := NewTelemetryGate(*settings)
	require.NotNil(t, gate)
	gate.dialAddr = strings.TrimPrefix(upstream.URL, "https://")
	proxyURL, err := gate.Start()
	require.NoError(t, err)
	defer gate.Close(t.Context())
	require.NotEmpty(t, gate.CAPath())
	gate.tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // httptest 的上游是自签

	// 信任闸门 CA 的客户端
	pool := x509.NewCertPool()
	caBytes, err := os.ReadFile(gate.CAPath())
	require.NoError(t, err)
	require.True(t, pool.AppendCertsFromPEM(caBytes))
	pu, err := url.Parse(proxyURL)
	require.NoError(t, err)
	client := &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(pu),
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}}

	// 1) HTTPS 遥测路径 → 闸门本地 200 JSON，上游收不到
	resp, err := client.Post("https://api.anthropic.com/api/eval/sdk-xyz", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
	require.Equal(t, "{}", strings.TrimSpace(string(body)))

	// 2) 普通 HTTPS 路径 → 透传到上游（TLS 验证上游证书用 upstream 自身，这里放宽 InsecureSkipVerify）
	client.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true
	resp2, err := client.Post("https://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	require.Equal(t, 200, resp2.StatusCode)
	require.Contains(t, string(body2), `"upstream":true`)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"/v1/messages"}, seen, "上游只应收到放行路径")
}
