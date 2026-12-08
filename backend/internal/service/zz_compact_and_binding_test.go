package service

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// buildOfficialCompactTemplate 复刻官方 (P1)beta compact_20260112 用例的形状：
// **一条** user message 里装 1784 条 Record（约 21 万字符）。
func buildOfficialCompactTemplate() []byte {
	var sb strings.Builder
	for i := 1; i <= 1784; i++ {
		fmt.Fprintf(&sb, "Record %d: the quick brown fox jumps over the lazy dog near warehouse %d, shipment status pending, priority level %d.\n", i, i%38+1, i%5)
	}
	req := map[string]any{
		"model":      "claude-sonnet-4-6",
		"max_tokens": 4096,
		"messages": []map[string]any{{
			"role":    "user",
			"content": "下面是一批日志记录，请只用一句话告诉我一共有多少条：\n\n" + sb.String(),
		}},
		"context_management": map[string]any{
			"edits": []map[string]any{{
				"type":                   "compact_20260112",
				"trigger":                map[string]any{"type": "input_tokens", "value": 50000},
				"pause_after_compaction": true,
			}},
		},
	}
	b, _ := json.Marshal(req)
	return b
}

// TestCompactEmu_OfficialSingleMessageTemplate 覆盖官方用例的单条超长 message 形状。
// 修复前：len(messages)=1 < claudeCompactMinMessages(4) → 直接跳过，网关回 200 但
// stop_reason=end_turn、无 compaction 块。
func TestCompactEmu_OfficialSingleMessageTemplate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	body := buildOfficialCompactTemplate()
	t.Logf("input chars=%d", len(body))
	out := emulateClaudeCompaction(c, body)
	if len(out) >= len(body) {
		t.Fatalf("no compaction happened: in=%d out=%d", len(body), len(out))
	}
	t.Logf("output chars=%d reduction=%.1f%%", len(out), 100*(1-float64(len(out))/float64(len(body))))
	if gjson.GetBytes(out, "context_management").Exists() {
		t.Fatal("context_management should be stripped after local compaction")
	}
	emu := emulatedClaudeCompactionFromContext(c)
	if emu == nil {
		t.Fatal("emulation not registered in context")
	}
	t.Logf("summary len=%d preTokens=%d appliedEdits=%d", len(emu.Summary), emu.PreTokens, len(emu.AppliedEdits))
	if len(emu.AppliedEdits) == 0 {
		t.Fatal("applied_edits empty")
	}
	if got := len(gjson.GetBytes(out, "messages").Array()); got != 1 {
		t.Fatalf("expected single message preserved, got %d", got)
	}
	text := gjson.GetBytes(out, "messages.0.content").String()
	if !strings.Contains(text, "folded") {
		t.Fatalf("folded marker missing, head=%.200s", text)
	}
	// 末尾保留：提问的尾巴必须还在
	if !strings.Contains(text, "Record 1784") {
		t.Fatalf("tail not preserved, tail=%.200s", text[len(text)-200:])
	}
}

// TestCompactEmu_MultiMessageStillFolds 确认既有的「按消息折叠」路径没被破坏。
func TestCompactEmu_MultiMessageStillFolds(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	msgs := make([]map[string]any, 0, 30)
	for i := 0; i < 30; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{"role": role, "content": strings.Repeat("lorem ipsum ", 200)})
	}
	req := map[string]any{
		"model":      "claude-sonnet-4-6",
		"max_tokens": 4096,
		"messages":   msgs,
		"context_management": map[string]any{
			"edits": []map[string]any{{"type": "compact_20260112", "trigger": map[string]any{"type": "input_tokens", "value": 1000}}},
		},
	}
	body, _ := json.Marshal(req)
	out := emulateClaudeCompaction(c, body)
	if len(out) >= len(body) {
		t.Fatalf("no compaction: in=%d out=%d", len(body), len(out))
	}
	if got := len(gjson.GetBytes(out, "messages").Array()); got > 5 {
		t.Fatalf("expected collapsed messages, got %d", got)
	}
	t.Logf("messages 30 -> %d", len(gjson.GetBytes(out, "messages").Array()))
}

// TestCompactEmu_NegativeControl 未超阈值时必须原样透传。
func TestCompactEmu_NegativeControl(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	body := []byte(`{"model":"claude-sonnet-4-6","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"context_management":{"edits":[{"type":"compact_20260112","trigger":{"type":"input_tokens","value":50000}}]}}`)
	out := emulateClaudeCompaction(c, body)
	if string(out) != string(body) {
		t.Fatalf("small request must pass through untouched")
	}
	if emulatedClaudeCompactionFromContext(c) != nil {
		t.Fatal("must not register emulation for small request")
	}
}

// TestThinkingBinding_StripsBlockBindingAndDropsBlocks 覆盖 (P0) beta thinking-binding 用例。
// 修复前：block_binding 被 sanitize 保留并送上游 → 上游 400
//
//	thinking.adaptive.block_binding: Extra inputs are not permitted
func TestThinkingBinding_StripsBlockBindingAndDropsBlocks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	req := httptest.NewRequest("POST", "/v1/messages", nil)
	req.Header.Set("anthropic-beta", "thinking-binding-controls-2026-08-01")
	c.Request = req
	body := []byte(`{"model":"claude-opus-4-8","thinking":{"type":"adaptive","display":"summarized","block_binding":{"prefix_mismatch_behavior":"drop_block"}},"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"abc"},{"type":"text","text":"ok"}]},{"role":"user","content":"go"}]}`)
	out := emulateClaudeThinkingDropBlock(c, body)
	if gjson.GetBytes(out, "thinking.block_binding").Exists() {
		t.Fatal("block_binding must be stripped before upstream")
	}
	if gjson.GetBytes(out, "thinking.type").String() != "adaptive" {
		t.Fatal("thinking.type must be preserved")
	}
	if gjson.GetBytes(out, "thinking.display").String() != "summarized" {
		t.Fatal("thinking.display must be preserved")
	}
	// assistant 消息本身保留（它还有 text 块），但 content 里只剩 text 块。
	if got := len(gjson.GetBytes(out, "messages").Array()); got != 3 {
		t.Fatalf("message count should stay 3, got %d", got)
	}
	blocks := gjson.GetBytes(out, "messages.1.content").Array()
	if len(blocks) != 1 || blocks[0].Get("type").String() != "text" {
		t.Fatalf("thinking block not dropped: %s", gjson.GetBytes(out, "messages.1.content").Raw)
	}
	if emulatedClaudeThinkingDropped(c) == nil {
		t.Fatal("emulation not registered")
	}
	// 回执必须出现在非流式响应里
	resp := []byte(`{"type":"message","content":[{"type":"text","text":"26C"}]}`)
	resp = injectClaudeThinkingDroppedTransform(c, resp)
	if gjson.GetBytes(resp, "input_transformations.0.type").String() != "thinking_dropped" {
		t.Fatalf("receipt missing: %s", string(resp))
	}
}
