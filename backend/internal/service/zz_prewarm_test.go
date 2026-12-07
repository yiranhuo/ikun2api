package service

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newPrewarmTestContext() *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	return c
}

func TestIsClaudePrewarmRequest(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"zero", `{"max_tokens":0,"messages":[{"role":"user","content":"warmup"}]}`, true},
		{"zero with cache_control", `{"max_tokens":0,"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"warmup"}]}`, true},
		{"one", `{"max_tokens":1,"messages":[]}`, false},
		{"missing", `{"messages":[]}`, false},
		{"stream", `{"max_tokens":0,"stream":true,"messages":[]}`, false},
		{"thinking enabled", `{"max_tokens":0,"thinking":{"type":"enabled"},"messages":[]}`, false},
		{"output format", `{"max_tokens":0,"output_config":{"format":{"type":"json_schema"}},"messages":[]}`, false},
		{"tool choice any", `{"max_tokens":0,"tool_choice":{"type":"any"},"messages":[]}`, false},
		{"tool choice auto", `{"max_tokens":0,"tool_choice":{"type":"auto"},"messages":[]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isClaudePrewarmRequest([]byte(tc.body)))
		})
	}
}

func TestEmulateClaudePrewarmRaisesMaxTokens(t *testing.T) {
	body := []byte(`{"max_tokens":0,"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"warmup"}]}`)
	out := emulateClaudePrewarm(newPrewarmTestContext(), body)
	require.Equal(t, int64(1), gjson.GetBytes(out, "max_tokens").Int(), "max_tokens must be raised to 1")
	// 缓存断点与 system 原样保留：prewarm 的目的是写这份缓存
	require.Equal(t, "a", gjson.GetBytes(out, "system.0.text").String())
	require.Equal(t, "ephemeral", gjson.GetBytes(out, "system.0.cache_control.type").String())
}

func TestInjectEmulatedClaudePrewarmRewritesResponse(t *testing.T) {
	c := newPrewarmTestContext()
	body := []byte(`{"max_tokens":0,"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"warmup"}]}`)
	_ = emulateClaudePrewarm(c, body)

	resp := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
		"content":[{"type":"text","text":"228 tokens of junk"}],"stop_reason":"end_turn","stop_sequence":null,
		"usage":{"input_tokens":13,"cache_creation_input_tokens":1846,"cache_read_input_tokens":0,
		"output_tokens":228,"output_tokens_details":{"thinking_tokens":198}}}`)
	out := injectEmulatedClaudePrewarm(c, resp)

	require.Equal(t, 0, len(gjson.GetBytes(out, "content").Array()), "content must be empty")
	require.Equal(t, "max_tokens", gjson.GetBytes(out, "stop_reason").String())
	require.Equal(t, int64(0), gjson.GetBytes(out, "usage.output_tokens").Int(), "zero output tokens billed")
	require.Equal(t, int64(0), gjson.GetBytes(out, "usage.output_tokens_details.thinking_tokens").Int())
	// 缓存写入必须保留：那是真实发生的计费
	require.Equal(t, int64(1846), gjson.GetBytes(out, "usage.cache_creation_input_tokens").Int())
	require.Equal(t, int64(13), gjson.GetBytes(out, "usage.input_tokens").Int())
}

func TestInjectEmulatedClaudePrewarmNoopWithoutPrewarm(t *testing.T) {
	c := newPrewarmTestContext()
	resp := []byte(`{"id":"msg_1","type":"message","stop_reason":"end_turn","content":[{"type":"text","text":"hi"}],"usage":{"output_tokens":5}}`)
	out := injectEmulatedClaudePrewarm(c, resp)
	require.Equal(t, string(resp), string(out), "normal responses must pass through untouched")
}
