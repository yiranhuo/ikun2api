//go:build unit

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

)

// nativeRewriteFixture 复用入方向测试那套「只开换签」的服务装配。
func nativeRewriteFixture(t *testing.T) *thinkingSignatureRestoreFixture {
	t.Helper()
	return newThinkingSignatureRestoreFixture(t, true)
}

// TestNativeSignatureDeltaSuppressed 上游的 signature_delta 必须被扣住不下发。
func TestNativeSignatureDeltaSuppressed(t *testing.T) {
	fixture := nativeRewriteFixture(t)
	svc := fixture.service
	rw := svc.newThinkingSignatureNativeRewriter(context.Background(), "claude-opus-4-8")
	if rw == nil {
		t.Fatal("rewriter should be constructed when rewrite mode is on")
	}

	// 先给一个 thinking 块，再累积一点正文，最后来真签名 delta。
	start := []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
	var out [2][]byte
	if n := rw.rewriteInto(start, &out); n != 1 {
		t.Fatalf("content_block_start: got n=%d want 1", n)
	}

	delta := []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let me think"}}`)
	if n := rw.rewriteInto(delta, &out); n != 1 {
		t.Fatalf("thinking_delta: got n=%d want 1", n)
	}

	sigDelta := []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"AAAA"}}`)
	if n := rw.rewriteInto(sigDelta, &out); n != 0 {
		t.Fatalf("signature_delta must be dropped: got n=%d want 0", n)
	}
}

// TestNativeStopEmitsFakeSignatureBeforeStop 是这个改动的核心：
// content_block_stop 之前必须先补一条 signature_delta，且签名要是我们自己签的。
func TestNativeStopEmitsFakeSignatureBeforeStop(t *testing.T) {
	fixture := nativeRewriteFixture(t)
	svc := fixture.service
	rw := svc.newThinkingSignatureNativeRewriter(context.Background(), "claude-opus-4-8")
	if rw == nil {
		t.Fatal("rewriter should be constructed")
	}

	var out [2][]byte
	rw.rewriteInto([]byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`), &out)
	rw.rewriteInto([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"some reasoning"}}`), &out)
	rw.rewriteInto([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"REALSIG"}}`), &out)

	stop := []byte(`{"type":"content_block_stop","index":0}`)
	n := rw.rewriteInto(stop, &out)
	if n != 2 {
		t.Fatalf("content_block_stop: got n=%d want 2 (carry + stop)", n)
	}

	// out[0] 必须是 signature_delta
	var carry map[string]any
	if err := json.Unmarshal(out[0], &carry); err != nil {
		t.Fatalf("carry is not valid json: %v", err)
	}
	if carry["type"] != "content_block_delta" {
		t.Fatalf("carry type = %v, want content_block_delta", carry["type"])
	}
	delta, _ := carry["delta"].(map[string]any)
	if delta["type"] != "signature_delta" {
		t.Fatalf("carry delta.type = %v, want signature_delta", delta["type"])
	}
	fake, _ := delta["signature"].(string)
	if fake == "" {
		t.Fatal("carry signature is empty — 换签没生效")
	}
	if fake == "REALSIG" {
		t.Fatal("carry signature 仍是上游真签名，没有替换")
	}

	// out[1] 必须是原 stop 事件
	if !strings.Contains(string(out[1]), `"content_block_stop"`) {
		t.Fatalf("out[1] should be the stop event, got %s", out[1])
	}

	// 假签名必须能被自己的引擎验过，且时间戳是当下
	engine := fixture.engine
	decoded, err := engine.Verify(fake, "claude-opus-4-8")
	if err != nil {
		t.Fatalf("generated signature failed self-verify: %v", err)
	}
	lag := time.Since(time.Unix(decoded.Meta.Timestamp, 0))
	if lag > time.Minute || lag < -time.Minute {
		t.Fatalf("signature timestamp lag = %v, want ~0", lag)
	}
}

// TestNativeNonThinkingBlockUntouched 非 thinking 块（text / tool_use）必须原样放行。
func TestNativeNonThinkingBlockUntouched(t *testing.T) {
	fixture := nativeRewriteFixture(t)
	svc := fixture.service
	rw := svc.newThinkingSignatureNativeRewriter(context.Background(), "claude-opus-4-8")
	if rw == nil {
		t.Fatal("rewriter should be constructed")
	}

	var out [2][]byte
	rw.rewriteInto([]byte(`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`), &out)

	in := []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello"}}`)
	before := string(in)
	if n := rw.rewriteInto(in, &out); n != 1 {
		t.Fatalf("text_delta: got n=%d want 1", n)
	}
	if string(out[0]) != before {
		t.Fatalf("text_delta was modified:\n got: %s\nwant: %s", out[0], before)
	}

	stop := []byte(`{"type":"content_block_stop","index":1}`)
	if n := rw.rewriteInto(stop, &out); n != 1 {
		t.Fatalf("非 thinking 块的 stop 不该补发签名: got n=%d want 1", n)
	}
	if string(out[0]) != string(stop) {
		t.Fatalf("非 thinking 块的 stop 被改写了: %s", out[0])
	}
}

// TestNativeMissingSignatureKeepsBlock 上游没给签名时不得凭空造。
func TestNativeMissingSignatureKeepsBlock(t *testing.T) {
	fixture := nativeRewriteFixture(t)
	svc := fixture.service
	rw := svc.newThinkingSignatureNativeRewriter(context.Background(), "claude-opus-4-8")
	if rw == nil {
		t.Fatal("rewriter should be constructed")
	}

	var out [2][]byte
	rw.rewriteInto([]byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`), &out)
	rw.rewriteInto([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"x"}}`), &out)

	// 没有 signature_delta 直接 stop
	stop := []byte(`{"type":"content_block_stop","index":0}`)
	if n := rw.rewriteInto(stop, &out); n != 1 {
		t.Fatalf("无上游签名时不该补发: got n=%d want 1", n)
	}
}

// TestNativeRewriterNilWhenDisabled 换签关闭时不该构造改写器。
func TestNativeRewriterNilWhenDisabled(t *testing.T) {
	svc := &GatewayService{
		settingService: &SettingService{settingRepo: thinkingSignatureDisabledRepo{}},
	}
	if rw := svc.newThinkingSignatureNativeRewriter(context.Background(), "claude-opus-4-8"); rw != nil {
		t.Fatal("rewrite 关闭时 rewriter 必须是 nil")
	}
}

// thinkingSignatureDisabledRepo 返回一个 enabled=false 的设置。
type thinkingSignatureDisabledRepo struct {
	SettingRepository
}

func (thinkingSignatureDisabledRepo) GetValue(ctx context.Context, key string) (string, error) {
	if key != SettingKeyThinkingSignatureEngine {
		return "", ErrSettingNotFound
	}
	return `{"enabled":false,"mode":"passthrough","secret":"","reject_unknown":true,"keep_upstream_mapping":true,"mapping_ttl_seconds":604800}`, nil
}
