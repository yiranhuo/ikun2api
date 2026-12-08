package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCountTokensBorrowableBodySanitizes(t *testing.T) {
	body := []byte(`{
		"model":"claude-opus-4-8",
		"max_tokens":4096,
		"stream":true,
		"stop_sequences":["\n\n"],
		"system":[{"type":"text","text":"You are helpful."}],
		"messages":[{"role":"user","content":"who are you"}],
		"thinking":{"type":"adaptive","display":"summarized"},
		"tools":[{"name":"t","description":"d","input_schema":{"type":"object"}}]
	}`)

	out, err := countTokensBorrowableBody(body)
	require.NoError(t, err)
	require.True(t, json.Valid(out))

	// 生成相关字段必须被剥掉
	require.False(t, gjson.GetBytes(out, "stream").Exists(), "stream must be dropped")
	require.False(t, gjson.GetBytes(out, "stop_sequences").Exists(), "stop_sequences must be dropped")

	// 计量相关字段必须保留
	require.Equal(t, "claude-opus-4-8", gjson.GetBytes(out, "model").String())
	require.Equal(t, "who are you", gjson.GetBytes(out, "messages.0.content").String())
	require.Equal(t, "You are helpful.", gjson.GetBytes(out, "system.0.text").String())
	require.Equal(t, "adaptive", gjson.GetBytes(out, "thinking.type").String())
	require.Equal(t, "t", gjson.GetBytes(out, "tools.0.name").String())

	// max_tokens 固定为 1
	require.Equal(t, int64(1), gjson.GetBytes(out, "max_tokens").Int())
}

func TestCountTokensBorrowableBodyRejectsInvalid(t *testing.T) {
	_, err := countTokensBorrowableBody([]byte(`{not json`))
	require.Error(t, err)

	_, err = countTokensBorrowableBody(nil)
	require.Error(t, err)
}

func TestCountTokensBorrowableBodyStripsCacheControl(t *testing.T) {
	body := []byte(`{
		"model":"claude-opus-5-5",
		"max_tokens":1024,
		"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]},
		            {"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"sig"}]}],
		"tools":[{"name":"t","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}]
	}`)

	out, err := countTokensBorrowableBody(body)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := gjson.GetBytes(out, "max_tokens").Int(); got != 1 {
		t.Fatalf("max_tokens = %d, want 1", got)
	}
	// 缓存标记必须全部消失，否则上游会把输入拆成 input_tokens + cache_*。
	if gjson.GetBytes(out, "system.0.cache_control").Exists() {
		t.Fatal("system cache_control not stripped")
	}
	if gjson.GetBytes(out, "messages.0.content.0.cache_control").Exists() {
		t.Fatal("message cache_control not stripped")
	}
	if gjson.GetBytes(out, "tools.0.cache_control").Exists() {
		t.Fatal("tool cache_control not stripped")
	}
	// 影响计数的内容必须留下。
	if gjson.GetBytes(out, "messages.1.content.0.signature").String() != "sig" {
		t.Fatal("thinking history dropped unexpectedly")
	}
	if got := len(gjson.GetBytes(out, "tools").Array()); got != 1 {
		t.Fatalf("tools len = %d, want 1", got)
	}
}

func TestCountTokensStripCacheControlNested(t *testing.T) {
	payload := map[string]any{
		"a": []any{
			map[string]any{"cache_control": map[string]any{"type": "ephemeral"}},
			map[string]any{"deep": map[string]any{"cache_control": "x", "keep": "y"}},
		},
	}
	countTokensStripCacheControl(payload)
	enc, _ := json.Marshal(payload)
	if gjson.GetBytes(enc, "a.0.cache_control").Exists() {
		t.Fatal("top-level nested cache_control not stripped")
	}
	if gjson.GetBytes(enc, "a.1.deep.cache_control").Exists() {
		t.Fatal("deep nested cache_control not stripped")
	}
	if gjson.GetBytes(enc, "a.1.deep.keep").String() != "y" {
		t.Fatal("unrelated field was removed")
	}
}
