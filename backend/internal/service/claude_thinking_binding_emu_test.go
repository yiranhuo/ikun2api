package service

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// 带 thinking 块 + tool_use 的 assistant 历史 + tool_result。
const thinkingBindingEmuBody = `{"model":"claude-opus-4-8","max_tokens":100,` +
	`"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}},` +
	`"messages":[` +
	`{"role":"user","content":"q"},` +
	`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"abc"},` +
	`{"type":"tool_use","id":"t1","name":"x","input":{}}]},` +
	`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`

func newThinkingBindingEmuContext(t *testing.T, beta string) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	if beta != "" {
		c.Request.Header.Set("anthropic-beta", beta)
	}
	return c
}

// 缺 thinking-binding-controls beta 时不能动 body。
func TestEmulateClaudeThinkingDropBlockRequiresBeta(t *testing.T) {
	body := []byte(thinkingBindingEmuBody)
	c := newThinkingBindingEmuContext(t, "")
	if out := emulateClaudeThinkingDropBlock(c, body); string(out) != string(body) {
		t.Fatalf("未带 beta 时不应改写 body")
	}
}

// 带了 beta 但声明的是 reject：不能动，reject 语义交给上游。
func TestEmulateClaudeThinkingDropBlockRespectsReject(t *testing.T) {
	body := []byte(`{"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"reject"}},` +
		`"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"abc"}]}]}`)
	c := newThinkingBindingEmuContext(t, "thinking-binding-controls-2026-08-01")
	if out := emulateClaudeThinkingDropBlock(c, body); string(out) != string(body) {
		t.Fatalf("reject 语义不应被网关改写")
	}
}

// 带 beta + drop_block：删掉 thinking 块，保留 tool_use，并记下回执状态。
func TestEmulateClaudeThinkingDropBlockDropsAndRecords(t *testing.T) {
	c := newThinkingBindingEmuContext(t, "thinking-binding-controls-2026-08-01")
	out := emulateClaudeThinkingDropBlock(c, []byte(thinkingBindingEmuBody))

	if n := gjson.GetBytes(out, "messages.1.content.#").Int(); n != 1 {
		t.Fatalf("thinking 块应被删除，剩余块数=%d body=%s", n, out)
	}
	if typ := gjson.GetBytes(out, "messages.1.content.0.type").String(); typ != "tool_use" {
		t.Fatalf("tool_use 块应保留，实际=%s", typ)
	}
	if n := len(gjson.GetBytes(out, "messages").Array()); n != 3 {
		t.Fatalf("消息条数应保持 3，实际=%d", n)
	}
	emu := emulatedClaudeThinkingDropped(c)
	if emu == nil || emu.Dropped != 1 {
		t.Fatalf("回执状态应记录 dropped=1，实际=%+v", emu)
	}

	// 回执写进响应体
	resp := []byte(`{"type":"message","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn"}`)
	got := injectClaudeThinkingDroppedTransform(c, resp)
	if typ := gjson.GetBytes(got, "input_transformations.0.type").String(); typ != "thinking_dropped" {
		t.Fatalf("响应应带 input_transformations，实际=%s", got)
	}
	if reason := gjson.GetBytes(got, "stop_reason").String(); reason != "end_turn" {
		t.Fatalf("不应改动 stop_reason，实际=%s", reason)
	}
}

// content 全是 thinking 块时整条消息删除，避免向上游发空 content。
func TestDropHistoryThinkingBlocksRemovesEmptyMessage(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"q"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"abc"}]}]}`)
	out, dropped, ok := dropHistoryThinkingBlocks(body)
	if !ok || dropped != 1 {
		t.Fatalf("dropped=%d ok=%v", dropped, ok)
	}
	var req map[string]any
	if err := json.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	if n := len(req["messages"].([]any)); n != 1 {
		t.Fatalf("空 content 的 assistant 消息应整条删除，剩余=%d", n)
	}
}

// 没丢过块时不能凭空造 input_transformations。
func TestInjectClaudeThinkingDroppedTransformSkipsWhenNoDrop(t *testing.T) {
	c := newThinkingBindingEmuContext(t, "thinking-binding-controls-2026-08-01")
	resp := []byte(`{"type":"message","content":[]}`)
	if got := injectClaudeThinkingDroppedTransform(c, resp); string(got) != string(resp) {
		t.Fatalf("未丢块时不应添加 input_transformations")
	}
}
