//go:build unit

package service

import (
	"context"
	"encoding/json"
	"testing"
)

// thinkingSignatureRestoreFixture 装一个只开换签的网关服务，供入方向替换测试使用。
//
// GetThinkingSignatureEngineSettings 走 settingRepo，这里直接塞一个内存实现，
// 省得为了一条纯函数逻辑去起数据库。
type thinkingSignatureRestoreFixture struct {
	service *GatewayService
	engine  *ThinkingSignatureEngine
	secret  string
}

func newThinkingSignatureRestoreFixture(t *testing.T, rejectUnknown bool) *thinkingSignatureRestoreFixture {
	t.Helper()
	secret := "11" + "2233445566778899aabbccddeeff0011" + "2233445566778899aabbccddeeff0011"
	engine := NewThinkingSignatureEngine(secret)
	settings := DefaultThinkingSignatureEngineSettings()
	settings.Enabled = true
	settings.Mode = ThinkingSignatureModeRewrite
	settings.Secret = secret
	settings.RejectUnknown = rejectUnknown
	svc := &GatewayService{
		settingService: &SettingService{
			settingRepo: newThinkingSignatureMemorySettingRepo(t, SettingKeyThinkingSignatureEngine, settings),
		},
	}
	return &thinkingSignatureRestoreFixture{service: svc, engine: engine, secret: secret}
}

func newThinkingSignatureMemorySettingRepo(t *testing.T, key string, value any) SettingRepository {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	return &thinkingSignatureMemorySettingRepo{key: key, raw: string(raw)}
}

type thinkingSignatureMemorySettingRepo struct {
	SettingRepository
	key string
	raw string
}

func (r *thinkingSignatureMemorySettingRepo) GetValue(_ context.Context, key string) (string, error) {
	if key != r.key {
		return "", ErrSettingNotFound
	}
	return r.raw, nil
}

// buildThinkingRequest 拼一条带 thinking 历史的请求体。
func buildThinkingRequest(t *testing.T, block map[string]any) []byte {
	t.Helper()
	body := map[string]any{
		"model": "claude-opus-4-8",
		"messages": []any{
			map[string]any{"role": "user", "content": "Prove sqrt(2) is irrational."},
			map[string]any{"role": "assistant", "content": []any{
				block,
				map[string]any{"type": "text", "text": "It is irrational."},
			}},
			map[string]any{"role": "user", "content": "Say OK."},
		},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	return raw
}

// TestRestoreThinkingSignaturesMissingFieldRejected 覆盖一个容易被忽略的差异：
// thinking 块「没有 signature 字段」与「signature 为空字符串」在官方是两种结果。
//
//	官方实测："" -> 200；缺字段 -> 400 messages.N.content.M.thinking.signature: Field required
//
// gjson 对缺失字段返回空串，历史实现把两者当成同一件事放行，等于绕过了官方的
// schema 校验。这条测试锁住分开判断的行为。
func TestRestoreThinkingSignaturesMissingFieldRejected(t *testing.T) {
	fx := newThinkingSignatureRestoreFixture(t, true)
	cases := []struct {
		name        string
		block       map[string]any
		wantReject  bool
		wantReason  string
		wantMessage string
	}{
		{
			name:  "空字符串放行",
			block: map[string]any{"type": "thinking", "thinking": "abc", "signature": ""},
		},
		{
			name:        "缺字段拒绝",
			block:       map[string]any{"type": "thinking", "thinking": "abc"},
			wantReject:  true,
			wantReason:  thinkingSignatureFieldMissing,
			wantMessage: "messages.1.content.0.thinking.signature: Field required",
		},
		{
			name:  "上游真签名原样放行",
			block: map[string]any{"type": "thinking", "thinking": "abc", "signature": "CAISuwEKDiJjbGF1ZGUAAA=="},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := buildThinkingRequest(t, tc.block)
			got := fx.service.restoreThinkingSignatures(context.Background(), body, true)
			if tc.wantReject {
				if got.RejectedAt == "" {
					t.Fatalf("expected rejection, got none (unknown=%d)", got.Unknown)
				}
				if got.RejectReason != tc.wantReason {
					t.Fatalf("reject reason = %q, want %q", got.RejectReason, tc.wantReason)
				}
				err := newThinkingSignatureFieldMissingError(got.RejectedAt)
				if err.Error() != tc.wantMessage {
					t.Fatalf("error text = %q, want %q", err.Error(), tc.wantMessage)
				}
				return
			}
			if got.RejectedAt != "" {
				t.Fatalf("expected pass, got rejection at %s (%s)", got.RejectedAt, got.RejectReason)
			}
		})
	}
}

// TestRestoreThinkingSignaturesRedactedBlockPasses 锁定 redacted_thinking 的行为：
// 它的载荷字段叫 data 不是 signature，按「缺 signature」拒绝会把上游合法块误杀。
func TestRestoreThinkingSignaturesRedactedBlockPasses(t *testing.T) {
	fx := newThinkingSignatureRestoreFixture(t, true)
	body := buildThinkingRequest(t, map[string]any{
		"type": "redacted_thinking",
		"data": "EmwKAhgBEgy3jQxLZ3VubmVy",
	})
	got := fx.service.restoreThinkingSignatures(context.Background(), body, true)
	if got.RejectedAt != "" {
		t.Fatalf("redacted_thinking must pass, got rejection at %s (%s)", got.RejectedAt, got.RejectReason)
	}
	if got.Unknown != 0 {
		t.Fatalf("redacted_thinking must not count as unknown, got %d", got.Unknown)
	}
}

// TestRestoreThinkingSignaturesRoundTrip 验证「我们签的假签名」能被换回真签名。
func TestRestoreThinkingSignaturesRoundTrip(t *testing.T) {
	fx := newThinkingSignatureRestoreFixture(t, true)
	fake, err := fx.engine.Generate("claude-opus-4-8", "some thinking text", 0)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	const realSig = "CAISuwEKDiJjbGF1ZGUAAA-real-upstream-signature"
	if err := fx.service.thinkingSignatureStore().SetThinkingSignatureMapping(
		context.Background(), fake.Encoded, realSig, 0,
	); err != nil {
		t.Fatalf("record mapping: %v", err)
	}
	body := buildThinkingRequest(t, map[string]any{
		"type": "thinking", "thinking": "some thinking text", "signature": fake.Encoded,
	})
	got := fx.service.restoreThinkingSignatures(context.Background(), body, true)
	if got.RejectedAt != "" {
		t.Fatalf("unexpected rejection at %s", got.RejectedAt)
	}
	if got.Restored != 1 {
		t.Fatalf("restored = %d, want 1", got.Restored)
	}
	if !containsBytes(got.Body, []byte(realSig)) {
		t.Fatalf("restored body does not carry the upstream signature")
	}
}

func containsBytes(haystack, needle []byte) bool {
	if len(needle) == 0 {
		return true
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if string(haystack[i:i+len(needle)]) == string(needle) {
			return true
		}
	}
	return false
}
