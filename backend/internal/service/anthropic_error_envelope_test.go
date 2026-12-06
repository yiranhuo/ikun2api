//go:build unit

package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// TestAnthropicRequestIDShape 校验生成的 request_id 与官方同形：
// 前缀 req_ + 24 字符 base62，与官方实测样本完全一致的长度与字符集。
func TestAnthropicRequestIDShape(t *testing.T) {
	const official = "req_011Chk3rSs5o31oG0goBVzkg"
	id := NewAnthropicRequestID()

	if len(id) != len(official) {
		t.Fatalf("request_id 长度 %d，官方 %d（%q）", len(id), len(official), id)
	}
	if !strings.HasPrefix(id, anthropicRequestIDPrefix) {
		t.Fatalf("request_id 缺前缀: %q", id)
	}
	body := strings.TrimPrefix(id, anthropicRequestIDPrefix)
	if len(body) != anthropicIDBodyLen {
		t.Fatalf("request_id 正文长度 %d，期望 %d", len(body), anthropicIDBodyLen)
	}
	for _, ch := range body {
		if !strings.ContainsRune(anthropicIDAlphabet, ch) {
			t.Fatalf("request_id 含非 base62 字符 %q: %q", ch, id)
		}
	}
}

// TestAnthropicIDTimeSegmentMatchesOfficialSamples 用 12 个官方真实采样点
// 校验时间片编码。容许 ±2 个刻度：官方样本的采样时刻是在客户端侧的
// "发出前" 记录，与服务端取时间存在毫秒级偏差，按 195ms 一格折算就是 ±1~2。
func TestAnthropicIDTimeSegmentMatchesOfficialSamples(t *testing.T) {
	samples := []struct {
		at   time.Time
		want string
	}{
		{time.UnixMilli(1796540928306), "011Chk406"},
		{time.UnixMilli(1796540931132), "011Chk40K"},
		{time.UnixMilli(1796540933959), "011Chk40Z"},
		{time.UnixMilli(1796540936905), "011Chk40p"},
		{time.UnixMilli(1796540939912), "011Chk413"},
		{time.UnixMilli(1796540942762), "011Chk41I"},
		{time.UnixMilli(1796540945620), "011Chk41W"},
		{time.UnixMilli(1796540948416), "011Chk41l"},
		{time.UnixMilli(1796540951503), "011Chk422"},
		{time.UnixMilli(1796540954693), "011Chk42H"},
		{time.UnixMilli(1796540957662), "011Chk42X"},
		{time.UnixMilli(1796540960843), "011Chk42n"},
	}
	for _, s := range samples {
		got := anthropicIDTimeSegment(s.at)
		if got == s.want {
			continue
		}
		// 解码比较刻度差，容忍 ±2
		wantBucket := decodeBase62(t, s.want)
		gotBucket := decodeBase62(t, got)
		diff := int64(gotBucket) - int64(wantBucket)
		if diff < 0 {
			diff = -diff
		}
		if diff > 2 {
			t.Fatalf("%s: 时间片 %q，官方 %q，刻度差 %d", s.at.Format(time.RFC3339), got, s.want, diff)
		}
	}
}

func decodeBase62(t *testing.T, s string) uint64 {
	t.Helper()
	var v uint64
	for _, ch := range []byte(s) {
		idx := strings.IndexByte(anthropicIDAlphabet, ch)
		if idx < 0 {
			t.Fatalf("非 base62 字符 %q", ch)
		}
		v = v*62 + uint64(idx)
	}
	return v
}

// TestAnthropicIDTimeSegmentIsMonotonic 校验时间片随时间是单调不减的，
// 这与官方 12 个采样点观察到的行为一致。
func TestAnthropicIDTimeSegmentIsMonotonic(t *testing.T) {
	base := time.UnixMilli(1796540928306)
	prev := decodeBase62(t, anthropicIDTimeSegment(base))
	for i := 1; i <= 40; i++ {
		at := base.Add(time.Duration(i) * 137 * time.Millisecond)
		cur := decodeBase62(t, anthropicIDTimeSegment(at))
		if cur < prev {
			t.Fatalf("时间片在第 %d 步倒退: %d -> %d", i, prev, cur)
		}
		prev = cur
	}
}

// TestAnthropicIDRandomSegmentIsRandom 校验随机段每次都不同、长度固定。
func TestAnthropicIDRandomSegmentIsRandom(t *testing.T) {
	seen := make(map[string]struct{}, 200)
	chars := anthropicIDBodyLen - anthropicIDTimeChars
	for i := 0; i < 200; i++ {
		seg := anthropicIDRandomSegment(chars)
		if len(seg) != chars {
			t.Fatalf("随机段长度 %d，期望 %d", len(seg), chars)
		}
		if _, dup := seen[seg]; dup {
			t.Fatalf("随机段重复: %q", seg)
		}
		seen[seg] = struct{}{}
	}
}

// TestAnthropicRequestIDUniqueAcrossCalls 校验连续两个 request_id 不同。
func TestAnthropicRequestIDUniqueAcrossCalls(t *testing.T) {
	a := NewAnthropicRequestID()
	b := NewAnthropicRequestID()
	if a == b {
		t.Fatalf("连续两次生成相同 request_id: %q", a)
	}
}

// TestAnthropicErrorBodyMatchesOfficialShape 校验错误信封的字段与顺序。
// 官方实测原文：
//
//	{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid `signature` in `thinking` block"},"request_id":"req_011Chk3rSs5o31oG0goBVzkg"}
func TestAnthropicErrorBodyMatchesOfficialShape(t *testing.T) {
	body := NewAnthropicErrorBody("invalid_request_error",
		"messages.1.content.0: Invalid `signature` in `thinking` block",
		"req_011Chk3rSs5o31oG0goBVzkg")
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const want = `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"},"request_id":"req_011Chk3rSs5o31oG0goBVzkg"}`
	if string(raw) != want {
		t.Fatalf("错误体与官方不同形\n got: %s\nwant: %s", raw, want)
	}
}

// TestWriteAnthropicOfficialErrorSetsRequestID 校验写出时顶层带 request_id，
// 且同一次请求内多次写出的 ID 一致。
func TestWriteAnthropicOfficialErrorSetsRequestID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	writeAnthropicOfficialError(c, http.StatusBadRequest, "invalid_request_error", "boom")
	first := AnthropicRequestIDFromContext(c)
	if !strings.HasPrefix(first, anthropicRequestIDPrefix) {
		t.Fatalf("context 里的 request_id 不合法: %q", first)
	}

	var got struct {
		Type      string `json:"type"`
		Error     struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, rec.Body.String())
	}
	if got.Type != "error" || got.Error.Type != "invalid_request_error" || got.Error.Message != "boom" {
		t.Fatalf("信封内容不对: %+v", got)
	}
	if got.RequestID != first {
		t.Fatalf("响应体 request_id %q != context %q", got.RequestID, first)
	}
}

// TestSignatureErrorTextHasNoTail 校验签名错误文案不带任何附加尾巴。
// 官方对所有 signature 失败只回 `messages.N.content.M: Invalid `signature` in `thinking` block`，
// 多写原因会让判据分析师一眼看出是本地产的。
func TestSignatureErrorTextHasNoTail(t *testing.T) {
	cases := []string{
		SignatureErrorTextFromPosition("messages.1.content.0", nil),
		SignatureErrorTextFromPosition("messages.1.content.0", ErrSignatureUnknown),
		SignatureErrorTextFromPosition("messages.1.content.0", ErrSignatureDigest),
		SignatureErrorText(1, 0, ErrSignatureModel),
	}
	const want = "messages.1.content.0: Invalid `signature` in `thinking` block"
	for _, got := range cases {
		if got != want {
			t.Fatalf("文案不是官方原文\n got: %s\nwant: %s", got, want)
		}
	}
}

// TestThinkingSignatureUnknownErrorHasNoTail 校验本地拒绝的 error 文本。
func TestThinkingSignatureUnknownErrorHasNoTail(t *testing.T) {
	err := newThinkingSignatureUnknownError("messages.2.content.1")
	const want = "messages.2.content.1: Invalid `signature` in `thinking` block"
	if err.Error() != want {
		t.Fatalf("got %q want %q", err.Error(), want)
	}
}

// TestThinkingSignatureFieldMissingErrorText 校验缺字段文案。
func TestThinkingSignatureFieldMissingErrorText(t *testing.T) {
	err := newThinkingSignatureFieldMissingError("messages.1.content.0")
	const want = "messages.1.content.0.thinking.signature: Field required"
	if err.Error() != want {
		t.Fatalf("got %q want %q", err.Error(), want)
	}
}

// TestLooksLikeAnthropicID 钉住 req_/msg_ 官方形态判定。
//
// 为什么需要它：中转层的 X-Request-Id 常是 UUID，直接塞进 body 会一眼假。
// 判定必须严格——前缀对、正文 24 字符、全 base62。
func TestLooksLikeAnthropicID(t *testing.T) {
	cases := []struct {
		id   string
		want bool
	}{
		{"req_011Chk3rSs5o31oG0goBVzkg", true},
		{"msg_011Chk62hCjNRTpO09dk6cmf", true},
		{"req_011Chk", false},                       // 正文太短
		{"req_011Chk3rSs5o31oG0goBVzkgX", false},    // 正文太长
		{"1491f0ee-1198-4caf-ae09-0d1a45a66abd", false}, // UUID，官方不用这形态
		{"6ff5582b-99f6-4a70-a3bf-f8caf00b71cd", false},
		{"", false},
		{"req_011Chk3rSs5o31oG0goBVz-g", false}, // 含非 base62 字符
	}
	for _, c := range cases {
		if got := looksLikeAnthropicID(c.id); got != c.want {
			t.Fatalf("looksLikeAnthropicID(%q) = %v, want %v", c.id, got, c.want)
		}
	}
}
