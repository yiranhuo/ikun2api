package slotkernel

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func mustMarshalJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func newWireObservedSlotKernel(t *testing.T, capture bool, sampleRate float64) *SlotKernelService {
	t.Helper()
	settings := DefaultSlotKernelSettings()
	settings.Enabled = true
	settings.Wire.CaptureEnabled = capture
	settings.Wire.SampleRate = sampleRate
	settings.Wire.RingSize = 20
	raw := mustMarshalJSON(t, settings)
	return NewSlotKernelService(
		NewDefaultSettingsProvider(&fakeSettingStore{raw: raw, rev: 1}),
		filepath.Join(t.TempDir(), "slots"),
	)
}

// TestTaggedProxyURL_StampsUserinfo：账号标记必须写进代理 URL 的 userinfo（crag-a<id>:x），
// 原 scheme/host/port/path/query 保持不变；同账号重复调用是幂等的，换账号重新标记会
// 替换旧 userinfo；非法输入（空串 / id<=0 / 不可解析 / 无 host）原样返回。
func TestTaggedProxyURL_StampsUserinfo(t *testing.T) {
	got := TaggedProxyURL("http://127.0.0.1:18080", 42)
	require.Equal(t, "http://crag-a42:x@127.0.0.1:18080", got)

	u, err := url.Parse(got)
	require.NoError(t, err)
	require.Equal(t, "http", u.Scheme)
	require.Equal(t, "127.0.0.1:18080", u.Host)
	require.Equal(t, "crag-a42", u.User.Username())
	pw, ok := u.User.Password()
	require.True(t, ok)
	require.Equal(t, "x", pw)

	// 幂等：同一账号重复标记得到完全相同的 URL。
	require.Equal(t, got, TaggedProxyURL(got, 42))

	// 换账号重新标记：userinfo 被替换，host/scheme 不动。
	retagged := TaggedProxyURL(got, 9002)
	u2, err := url.Parse(retagged)
	require.NoError(t, err)
	require.Equal(t, "crag-a9002", u2.User.Username())
	require.Equal(t, "127.0.0.1:18080", u2.Host)
	require.Equal(t, "http", u2.Scheme)

	// 原有凭据被替换，path/query 保留。
	withCreds := TaggedProxyURL("http://user:pass@proxy.local:3128/base?x=1", 7)
	u3, err := url.Parse(withCreds)
	require.NoError(t, err)
	require.Equal(t, "crag-a7", u3.User.Username())
	require.Equal(t, "proxy.local:3128", u3.Host)
	require.Equal(t, "/base", u3.Path)
	require.Equal(t, "x=1", u3.RawQuery)

	// 护栏：空串 / 非正 id / 不可解析 / 无 host 一律原样返回。
	require.Equal(t, "", TaggedProxyURL("", 42))
	require.Equal(t, "http://127.0.0.1:18080", TaggedProxyURL("http://127.0.0.1:18080", 0))
	require.Equal(t, "http://127.0.0.1:18080", TaggedProxyURL("http://127.0.0.1:18080", -3))
	require.Equal(t, got, TaggedProxyURL(got, 0), "non-positive id returns input unchanged even when already tagged")
	require.Equal(t, "http://%zz", TaggedProxyURL("http://%zz", 42))
	require.Equal(t, "http://", TaggedProxyURL("http://", 42))
}

// TestTaggedProxyURL_RoundTripsThroughProxyAuthorization：TaggedProxyURL 产出的 userinfo
// 被代理客户端编码成 Proxy-Authorization: Basic 后，taggedAccountID 能还原账号 id；
// 普通代理凭据、畸形头、缺失头都归零（不归属任何账号）。
func TestTaggedProxyURL_RoundTripsThroughProxyAuthorization(t *testing.T) {
	const accountID int64 = 31415
	tagged := TaggedProxyURL("http://127.0.0.1:18080", accountID)
	u, err := url.Parse(tagged)
	require.NoError(t, err)
	pw, ok := u.User.Password()
	require.True(t, ok)
	r := httptest.NewRequest(http.MethodConnect, "http://api.anthropic.com:443", nil)
	r.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pw)))
	require.Equal(t, accountID, taggedAccountID(r))

	// 未标记的代理 URL 凭据：不归属。
	plain, err := url.Parse("http://user:pass@127.0.0.1:18080")
	require.NoError(t, err)
	ppw, _ := plain.User.Password()
	r2 := httptest.NewRequest(http.MethodConnect, "http://api.anthropic.com:443", nil)
	r2.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(plain.User.Username()+":"+ppw)))
	require.Equal(t, int64(0), taggedAccountID(r2), "untagged proxy credentials must not be attributed")

	// 畸形 / 非 Basic / 缺失头。
	r3 := httptest.NewRequest(http.MethodGet, "http://example.invalid/", nil)
	r3.Header.Set("Proxy-Authorization", "Basic !!!not-base64!!!")
	require.Equal(t, int64(0), taggedAccountID(r3))
	r4 := httptest.NewRequest(http.MethodGet, "http://example.invalid/", nil)
	r4.Header.Set("Proxy-Authorization", "Bearer crag-a5:x")
	require.Equal(t, int64(0), taggedAccountID(r4))
	r5 := httptest.NewRequest(http.MethodGet, "http://example.invalid/", nil)
	require.Equal(t, int64(0), taggedAccountID(r5))
}

// TestTelemetryGate_OnAPIResponseGating：SetService 装好的 OnAPIResponse 闸门只对
// 「accountID > 0 且 body 非空」的响应触发，并把 accountID/状态码/响应头/响应体原样交给
// 计费监控与 SetResponseObserver 安装的回写 observer；无标记或空体的响应两条路径都不触发。
func TestTelemetryGate_OnAPIResponseGating(t *testing.T) {
	svc := newWireObservedSlotKernel(t, true, 1)
	gate := NewTelemetryGate(*svc.Provider().GetRuntime(context.Background()))
	require.NotNil(t, gate)
	gate.SetService(svc)
	require.NotNil(t, gate.OnAPIResponse)

	type captured struct {
		accountID  int64
		statusCode int
		header     http.Header
		body       []byte
	}
	var got []captured
	svc.SetResponseObserver(func(accountID int64, statusCode int, header http.Header, body []byte) {
		got = append(got, captured{
			accountID:  accountID,
			statusCode: statusCode,
			header:     header.Clone(),
			body:       append([]byte(nil), body...),
		})
	})

	hdr := http.Header{}
	hdr.Set("anthropic-ratelimit-unified-5h-status", "allowed")
	hdr.Set("anthropic-ratelimit-unified-status", "allowed")
	hdr.Set("anthropic-ratelimit-unified-5h-reset", "1700000000000")
	body := []byte(`{"type":"message","usage":{"service_tier":"standard"}}`)

	gate.OnAPIResponse(77, http.StatusOK, hdr, body)
	require.Len(t, got, 1)
	require.Equal(t, int64(77), got[0].accountID)
	require.Equal(t, http.StatusOK, got[0].statusCode)
	require.Equal(t, "allowed", got[0].header.Get("anthropic-ratelimit-unified-5h-status"))
	require.Equal(t, body, got[0].body)
	snap := svc.BillingSnapshot()
	require.Equal(t, int64(1), snap.ObservedCount)
	require.NotNil(t, snap.LastObservation)
	require.Equal(t, int64(77), snap.LastObservation.AccountID)
	require.Equal(t, "standard", snap.LastObservation.ServiceTier)
	require.Equal(t, "allowed", snap.LastObservation.UnifiedStatus)

	// 负例：accountID <= 0 或空 body（nil / 零长）都不进 observer，也不进计费监控。
	gate.OnAPIResponse(0, http.StatusOK, hdr, body)
	gate.OnAPIResponse(-1, http.StatusOK, hdr, body)
	gate.OnAPIResponse(77, http.StatusOK, hdr, nil)
	gate.OnAPIResponse(77, http.StatusOK, hdr, []byte{})
	require.Len(t, got, 1)
	require.Equal(t, int64(1), svc.BillingSnapshot().ObservedCount)

	// 错误状态码照常透传（429 冷却回写走 observer 的 statusCode 分支）。
	gate.OnAPIResponse(77, http.StatusTooManyRequests, hdr, []byte(`{"type":"error","error":{"type":"rate_limit_error"}}`))
	require.Len(t, got, 2)
	require.Equal(t, int64(77), got[1].accountID)
	require.Equal(t, http.StatusTooManyRequests, got[1].statusCode)
	require.Equal(t, int64(2), svc.BillingSnapshot().ObservedCount)
}

// TestSlotKernel_ObserveAPIRequestRecordsLastModel：observeAPIRequest 按账号记下最近
// 观测到的模型（供 429/529 回写按模型冷却）并写入 wire 漂移环；accountID<=0 / 空 body /
// 采样率 0 都不记录；nil service 安全。
func TestSlotKernel_ObserveAPIRequestRecordsLastModel(t *testing.T) {
	svc := newWireObservedSlotKernel(t, true, 1)
	body := []byte(`{"model":"claude-opus-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)

	svc.observeAPIRequest(4242, []string{"content-type"}, []string{"oauth-2025-04-20"}, body)
	require.Equal(t, "claude-opus-4-5", svc.LastObservedModel(4242))
	require.Equal(t, "", svc.LastObservedModel(9999), "accounts must be isolated")
	samples := svc.WireSnapshot(10)
	require.Len(t, samples, 1)
	require.Equal(t, int64(4242), samples[0].AccountID)
	require.Equal(t, "claude-opus-4-5", samples[0].Model)

	// 同账号后续请求覆盖记忆的模型。
	svc.observeAPIRequest(4242, nil, nil, []byte(`{"model":"claude-sonnet-4-5"}`))
	require.Equal(t, "claude-sonnet-4-5", svc.LastObservedModel(4242))

	// 护栏：非法账号 / 空体不改变状态也不新增样本。
	before := len(svc.WireSnapshot(10))
	svc.observeAPIRequest(0, nil, nil, body)
	svc.observeAPIRequest(-5, nil, nil, body)
	svc.observeAPIRequest(4242, nil, nil, nil)
	svc.observeAPIRequest(4242, nil, nil, []byte{})
	require.Equal(t, "claude-sonnet-4-5", svc.LastObservedModel(4242))
	require.Len(t, svc.WireSnapshot(10), before)

	// nil service 安全。
	var nilSvc *SlotKernelService
	require.Equal(t, "", nilSvc.LastObservedModel(4242))
	require.NotPanics(t, func() {
		nilSvc.observeAPIRequest(4242, nil, nil, body)
		nilSvc.observeAPIResponse(4242, http.StatusOK, nil, body)
		nilSvc.SetResponseObserver(func(int64, int, http.Header, []byte) {})
	})

	// 采样率 0（且未开启采集）时不记录模型。
	offSvc := newWireObservedSlotKernel(t, true, 0)
	offSvc.observeAPIRequest(4242, nil, nil, body)
	require.Equal(t, "", offSvc.LastObservedModel(4242))
	require.Empty(t, offSvc.WireSnapshot(10))

	disabledSvc := newWireObservedSlotKernel(t, false, 1)
	disabledSvc.observeAPIRequest(4242, nil, nil, body)
	require.Equal(t, "", disabledSvc.LastObservedModel(4242))
	require.Empty(t, disabledSvc.WireSnapshot(10))
}
