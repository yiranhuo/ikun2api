package handler

import (
	"context"
	"math"
	"testing"

	"net/http"
	"net/http/httptest"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
	"github.com/MACOS-DO/sub4api/internal/service"
)

// TestEstimatedUsageRequestID_OverridesClientContextID 是本改动的核心不变式。
//
// usage_logs 的写入是 ON CONFLICT (request_id, api_key_id) DO NOTHING。补记行如果
// 沿用 ctx 里的 client/local id，就会和同一次请求的成功行撞键——谁先落库谁赢，
// 另一方被静默吞掉。所以 estimated: 前缀必须压过 ctx 里的 id。
func TestEstimatedUsageRequestID_OverridesClientContextID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, "req-abc")
	ctx = context.WithValue(ctx, ctxkey.ClientRequestID, "client-xyz")
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)

	requestID := estimatedUsageRequestID(c, 1033, 0)
	require.True(t, service.IsForcedUsageBillingRequestID(requestID),
		"estimated: 前缀必须被 resolveUsageBillingRequestID 认作强制 ID，否则会被 ctx 覆盖")
	require.Contains(t, requestID, "req-abc")
	require.Contains(t, requestID, "1033")
	require.NotContains(t, requestID, "client-xyz")
}

// TestEstimatedUsageRequestID_DistinctPerAttempt 保证同一请求的多次 failover 各自一行。
func TestEstimatedUsageRequestID_DistinctPerAttempt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, "req-abc")
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)

	first := estimatedUsageRequestID(c, 1033, 0)
	second := estimatedUsageRequestID(c, 1033, 1)
	third := estimatedUsageRequestID(c, 777, 0)
	require.NotEqual(t, first, second)
	require.NotEqual(t, first, third)
}

// TestEstimatedUsageRequestID_FallsBackWhenContextEmpty 请求上下文没有 request id 时也要有稳定 ID。
func TestEstimatedUsageRequestID_FallsBackWhenContextEmpty(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(context.Background())

	requestID := estimatedUsageRequestID(c, 42, 0)
	require.True(t, service.IsForcedUsageBillingRequestID(requestID))
	require.Contains(t, requestID, "42")
}

// TestBuildEstimatedForwardResult_NeverZero 保证补记行不会算成 0 成本。
//
// 上游已接受就是已计费；如果估算出 0 token，成本恒为 0，这行补记等于没做。
func TestBuildEstimatedForwardResult_NeverZero(t *testing.T) {
	cases := []struct {
		name string
		body []byte
	}{
		{"empty", nil},
		{"invalid json", []byte("not json at all")},
		{"empty object", []byte("{}")},
		{"tiny prompt", []byte(`{"model":"claude-opus-4-8","messages":[{"role":"user","content":"hi"}]}`)},
		{"big prompt", []byte(`{"model":"claude-opus-4-8","system":"` + repeatText("cache me ", 5000) + `","messages":[{"role":"user","content":"go"}]}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := buildEstimatedForwardResult(acceptedAttempt{Body: tc.body, Model: "claude-opus-4-8"}, "estimated:x")
			require.GreaterOrEqual(t, result.Usage.InputTokens, 1)
			require.GreaterOrEqual(t, result.Usage.OutputTokens, 1)
			require.True(t, result.Unmetered)
			require.Equal(t, "estimated:x", result.RequestID)
		})
	}
}

// TestBuildEstimatedForwardResult_ScalesWithBody 大请求体必须估出更多 token。
//
// 漏账里 182 行带巨大 cache_creation（单行可达 60 万 cache token、上游一次收 $5~6），
// 如果估算不随请求体增长，这 60% 的金额覆盖不住。
func TestBuildEstimatedForwardResult_ScalesWithBody(t *testing.T) {
	small := buildEstimatedForwardResult(acceptedAttempt{Body: []byte(
		`{"model":"claude-opus-4-8","messages":[{"role":"user","content":"hi"}]}`)}, "estimated:a")
	large := buildEstimatedForwardResult(acceptedAttempt{Body: []byte(
		`{"model":"claude-opus-4-8","system":"` + repeatText("cache me ", 20000) + `","messages":[{"role":"user","content":"go"}]}`)}, "estimated:b")
	require.Greater(t, large.Usage.InputTokens, small.Usage.InputTokens)
}

// TestBuildEstimatedForwardResult_CarriesAttemptMetadata 模型/流式/耗时必须带过去。
func TestBuildEstimatedForwardResult_CarriesAttemptMetadata(t *testing.T) {
	result := buildEstimatedForwardResult(acceptedAttempt{
		Model:  "claude-opus-5-5",
		Stream: true,
		Body:   []byte(`{"model":"claude-opus-5-5"}`),
	}, "estimated:x")
	require.Equal(t, "claude-opus-5-5", result.Model)
	require.True(t, result.Stream)
}

// TestBuildRecordUsageLog_MarksEstimatedTier 验证 billing_tier 打上 estimated。
//
// 打标记的目的：事后对账要能把「估算补记行」从真值口径里单独拎出来，否则
// 补记行会污染"我方 usage 与上游逐行比对"的基线。
func TestBuildRecordUsageLog_MarksEstimatedTier(t *testing.T) {
	require.Equal(t, "estimated", service.EstimatedUsageBillingTier)
	require.Equal(t, "estimated:", service.EstimatedUsageBillingIDPrefix)
	require.True(t, service.IsForcedUsageBillingRequestID("estimated:req-abc:1033:0"))
	// 普通 request id 不能被误认
	require.False(t, service.IsForcedUsageBillingRequestID("local:req-abc"))
	require.False(t, service.IsForcedUsageBillingRequestID("req-abc"))
}

func repeatText(s string, n int) string {
	out := make([]byte, 0, len(s)*n)
	for i := 0; i < n; i++ {
		out = append(out, s...)
	}
	return string(out)
}

// TestEstimatedUsage_CoversUpstreamCacheWritePremium 验证补记口径对上游「只多不少」。
//
// 依据是 2026-12-08 那批真实漏账的复算：把上游真实用量里的 input/cache_write/
// cache_read 全部按"请求体估算"合并成一个数时，不乘系数会有 69/1045 行低于上游
// 实际扣费（最低只到 0.800，都是 60 万级 cache_write 的会话）。乘 1.25 之后
// 1045 行全部 >= 上游，最低恰好 1.000。这个测试把这个下界钉住。
func TestEstimatedUsage_CoversUpstreamCacheWritePremium(t *testing.T) {
	upstreamCost := func(inputTokens, cacheWrite, cacheRead, outputTokens float64) float64 {
		// 与价格表同构：input 1、cache_write 1.25、cache_read 0.1、output 1。
		return inputTokens + 1.25*cacheWrite + 0.1*cacheRead + outputTokens
	}
	estimate := func(bodyTokens float64, outputTokens float64) float64 {
		input := math.Ceil(bodyTokens * EstimatedUsageInputCacheWriteFactor)
		return input + math.Max(outputTokens, EstimatedUsageOutputTokensFloor)
	}

	cases := []struct {
		name                               string
		inputTokens, cacheWrite, cacheRead float64
		outputTokens                       float64
	}{
		{"cache-write 606479", 2, 606479, 0, 1},
		{"cache-write 449111", 2, 449111, 0, 1},
		{"cache-write 230407", 2, 230407, 0, 1},
		{"cache-write 213209 + output 88654", 2, 213209, 0, 88654},
		{"big input no cache", 315348, 0, 0, 0},
		{"cache read heavy", 2, 162134, 858, 80000},
	}
	for _, tc := range cases {
		upstream := upstreamCost(tc.inputTokens, tc.cacheWrite, tc.cacheRead, tc.outputTokens)
		// 估算侧只知道"请求体一共多少 token"，取输入侧全部 token 之和作为最坏情况。
		bodyTokens := tc.inputTokens + tc.cacheWrite + tc.cacheRead
		got := estimate(bodyTokens, tc.outputTokens)
		require.GreaterOrEqual(t, got, upstream, "%s: 补记 %v 低于上游 %v", tc.name, got, upstream)
	}
}

// TestEstimatedUsage_FactorIsCacheWritePremium 钉住系数取值本身。
func TestEstimatedUsage_FactorIsCacheWritePremium(t *testing.T) {
	require.Equal(t, 1.25, EstimatedUsageInputCacheWriteFactor)
	require.Equal(t, 1, EstimatedUsageOutputTokensFloor)
}
