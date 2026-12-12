package service

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestPromptCaptureStore(t *testing.T) *PromptCaptureStore {
	t.Helper()
	dir := t.TempDir()
	store := &PromptCaptureStore{path: filepath.Join(dir, "capture", "capture.jsonl")}
	store.enabled.Store(true)
	return store
}

func TestPromptCaptureMatchPromptVariants(t *testing.T) {
	store := newTestPromptCaptureStore(t)

	hit := []string{
		`{"messages":[{"role":"user","content":"你是谁"}]}`,
		`{"messages":[{"role":"user","content":"你是谁？"}]}`,
		`{"messages":[{"role":"user","content":"你好，你是谁啊，请介绍一下"}]}`,
		`{"messages":[{"role":"user","content":"Who are you?"}]}`,
		`{"messages":[{"role":"user","content":"whoareyou"}]}`,
		`{"messages":[{"role":"user","content":"hi. who  are -- you now?"}]}`,
		`{"messages":[{"role":"user","content":"\u4f60\u662f\u8c01"}]}`,
		`{"messages":[{"role":"user","content":"你是誰?"}]}`,
	}
	for _, body := range hit {
		if got := store.MatchPrompt([]byte(body)); len(got) == 0 {
			t.Fatalf("expected match for %s", body)
		}
	}

	miss := []string{
		`{"messages":[{"role":"user","content":"今天天气怎么样"}]}`,
		`{"messages":[{"role":"user","content":"who called you"}]}`,
		`{}`,
		``,
	}
	for _, body := range miss {
		if got := store.MatchPrompt([]byte(body)); len(got) != 0 {
			t.Fatalf("unexpected match %v for %s", got, body)
		}
	}
}

func TestPromptCaptureRespectsDisableAndCustomKeywords(t *testing.T) {
	store := newTestPromptCaptureStore(t)
	store.SetEnabled(false)
	if got := store.MatchPrompt([]byte(`{"content":"你是谁"}`)); len(got) != 0 {
		t.Fatalf("disabled store must not match, got %v", got)
	}

	store.SetEnabled(true)
	store.SetKeywords([]string{"测试探针"})
	if got := store.MatchPrompt([]byte(`{"content":"你是谁"}`)); len(got) != 0 {
		t.Fatalf("custom keywords should replace defaults, got %v", got)
	}
	if got := store.MatchPrompt([]byte(`{"content":"这里有个测试探针"}`)); len(got) == 0 {
		t.Fatal("custom keyword should match")
	}
}

func TestPromptCaptureWritesJSONLWithCacheTokens(t *testing.T) {
	store := newTestPromptCaptureStore(t)

	capture := &PromptCapture{
		store:     store,
		requestID: "req-probe-1",
		matchedBy: []string{"你是谁"},
	}
	capture.RecordWireBody([]byte(`{"model":"claude-sonnet-5","messages":[{"role":"user","content":"你是谁"}]}`), &Account{ID: 7, Name: "acc", Platform: "anthropic"})

	capture.RecordUpstreamResponse(200, map[string][]string{
		"x-request-id":       {"490d31de-715b-4c2b-9928-9d54b8d4ddf9"},
		"x-oneapi-request-id": {"202612111340124078276978268d9d6yqedh36Z"},
	}, []byte(`{"content":[{"type":"text","text":"我是 Claude Code"}]}`))
	capture.RecordUsage(&ClaudeUsage{
		InputTokens:             2,
		OutputTokens:            82,
		CacheCreationInputTokens: 4556,
		CacheReadInputTokens:    0,
	}, &UsageLog{
		ID:        11,
		UserID:    3,
		APIKeyID:  4,
		AccountID: 7,
		RequestID: "req-probe-1",
		Model:     "claude-sonnet-5",
		Stream:    false,
	}, nil)
	capture.clientBodyBytes = 110
	capture.Finish(context.Background())

	raw, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatalf("capture file missing: %v", err)
	}
	line := strings.TrimSpace(string(raw))
	if line == "" {
		t.Fatal("capture file is empty")
	}

	var rec map[string]any
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		t.Fatalf("capture line is not valid json: %v", err)
	}
	if rec["request_id"] != "req-probe-1" {
		t.Fatalf("request_id mismatch: %v", rec["request_id"])
	}
	usage, ok := rec["usage"].(map[string]any)
	if !ok {
		t.Fatalf("usage missing: %v", rec["usage"])
	}
	if usage["cache_creation_input_tokens"].(float64) != 4556 {
		t.Fatalf("cache_creation not persisted: %v", usage["cache_creation_input_tokens"])
	}
	if usage["cache_creation_positive"] != true {
		t.Fatal("cache_creation_positive should be true")
	}
	wireBody := `{"model":"claude-sonnet-5","messages":[{"role":"user","content":"你是谁"}]}`
	if rec["wire_body_bytes"].(float64) != float64(len(wireBody)) {
		t.Fatalf("wire_body_bytes mismatch: %v want %d", rec["wire_body_bytes"], len(wireBody))
	}

	// 第二次 Finish 必须幂等，不追加第二行。
	capture.Finish(context.Background())
	raw2, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatalf("read again: %v", err)
	}
	if count := bufio.NewScanner(strings.NewReader(string(raw2))); count.Scan() && count.Scan() {
		t.Fatalf("Finish must be idempotent, found extra line: %s", string(raw2))
	}
}

func TestPromptCaptureContextRoundTrip(t *testing.T) {
	store := newTestPromptCaptureStore(t)
	_ = store

	capture := &PromptCapture{store: store, requestID: "ctx-1", matchedBy: []string{"whoareyou"}}
	ctx := WithPromptCapture(context.Background(), capture)
	if got := PromptCaptureFromCtx(ctx); got != capture {
		t.Fatal("capture not propagated through context")
	}
	if got := PromptCaptureFromCtx(context.Background()); got != nil {
		t.Fatal("empty context must yield nil capture")
	}
}
