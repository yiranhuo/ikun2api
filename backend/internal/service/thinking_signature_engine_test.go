package service

import (
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

// 这些常量来自对真实上游签名的逐字节反解。任何改动都必须先跑通本测试，
// 否则下发给客户端的签名会在 meta 长度上露馅。
func TestThinkingSignatureMetaLengthMatchesUpstream(t *testing.T) {
	engine := NewThinkingSignatureEngine("")
	// want 值全部来自对真实上游签名的逐字节实测（2026-12-06，youmisub.cloud
	// 全 12 模型各打一次；与 antnext/saviour 侧样本交叉核对）。
	// ★ 注意：meta 长度是「上游实现」而非「模型常量」——同一模型名在
	// antnext 侧 opus-5 是 523B（带 f24/f27），在 youmisub 侧只有 166B
	// （无 f19、无 f24/f27）。所以本表按 youmisub 侧的落点对齐，
	// 并且不要拿 meta 长度去反推模型身份。
	//   opus-4-6/4-7/4-8=188 · sonnet-4-6=192 · opus-5=166
	//   sonnet-5=554 · fable-5=562 · V55 一族=16
	// ★ 实测结论（2026-12-06，youmisub.cloud 全 12 模型 + antnext/saviour 交叉）：
	//  1. V4 一族（opus-4-x / sonnet-4-6）meta 稳定在 188/192B，字段序固定，
	//     是唯一能拿长度当硬指标的一代。
	//  2. V5 一族（opus-5 / sonnet-5 / fable-5）meta 长度**随正文浮动**：
	//     f24 段会跟着密文长度伸缩（实测 sonnet-5 f24=199~210B、opus-5=177B），
	//     所以只校验「有没有 f19/f24/f27」而不校验总长。
	//  3. 同一个模型名在同一条线路上，不同请求可能落到不同上游账号，
	//     meta 布局会变（实测 opus-5 一次 166B 无 f19/f24/f27，另一次 529B 三者齐全）。
	//     因此 meta 长度**不能用来反推模型身份**，只能用来判「像不像」。
	//  4. V55 一族 meta 恒 16B，只有 f1/f3/f7/f8。
	cases := []struct {
		model       string
		wantMeta    int // 0 = 不校验（长度随正文浮动）
		wantFormat  uint64
		wantFamily  ThinkingSigFamily
		wantHasName bool
		wantHasPair bool
		wantHasPfx  bool
	}{
		{"claude-opus-4-6", 188, 0, ThinkingSigFamilyV4, true, true, false},
		{"claude-opus-4-7", 188, 0, ThinkingSigFamilyV4, true, true, false},
		{"claude-opus-4-8", 188, 0, ThinkingSigFamilyV4, true, true, false},
		{"claude-sonnet-4-6", 192, 0, ThinkingSigFamilyV4, true, true, false},
		{"claude-opus-5", 0, 2, ThinkingSigFamilyV5, true, false, false},
		{"claude-sonnet-5", 0, 0, ThinkingSigFamilyV5, true, true, true},
		{"claude-fable-5", 0, 2, ThinkingSigFamilyV5, true, true, true},
		{"claude-opus-5-5", 16, 4, ThinkingSigFamilyV55, false, false, false},
		{"claude-sonnet-5-5", 16, 4, ThinkingSigFamilyV55, false, false, false},
		// haiku-5-5 实测见过 kind="thinking"(16B) 与 kind="narration"(17B) 两种，
		// 两种都合法。本引擎统一写 "thinking"，所以期望 16。
		{"claude-haiku-5-5", 16, 4, ThinkingSigFamilyV55, false, false, false},
		{"claude-fable-5-1", 16, 4, ThinkingSigFamilyV55, false, false, false},
		{"claude-fable-5-2", 16, 4, ThinkingSigFamilyV55, false, false, false},
	}
	for _, tc := range cases {
		sig, err := engine.Generate(tc.model, "some thinking text", 0)
		if err != nil {
			t.Fatalf("%s: generate: %v", tc.model, err)
		}
		decoded, err := DecodeThinkingSignature(sig.Encoded)
		if err != nil {
			t.Fatalf("%s: decode: %v", tc.model, err)
		}
		if tc.wantMeta != 0 && decoded.MetaLen != tc.wantMeta {
			t.Errorf("%s: meta len = %d, want %d", tc.model, decoded.MetaLen, tc.wantMeta)
		}
		if decoded.OuterFormat != tc.wantFormat {
			t.Errorf("%s: outer format = %d, want %d", tc.model, decoded.OuterFormat, tc.wantFormat)
		}
		if decoded.OuterVer != 1 {
			t.Errorf("%s: outer version = %d, want 1", tc.model, decoded.OuterVer)
		}
		if decoded.Family != tc.wantFamily {
			t.Errorf("%s: family = %s, want %s", tc.model, decoded.Family, tc.wantFamily)
		}
		if decoded.Meta.Kind != "thinking" {
			t.Errorf("%s: meta kind = %q", tc.model, decoded.Meta.Kind)
		}
		// 模型名与盐只在前两代存在；V55 官方已砍掉，不写也不算错。
		if tc.wantHasName {
			if decoded.Meta.Model != tc.model {
				t.Errorf("%s: meta model = %q", tc.model, decoded.Meta.Model)
			}
			if decoded.Meta.SaltLen != 64 {
				t.Errorf("%s: salt len = %d, want 64", tc.model, decoded.Meta.SaltLen)
			}
			if decoded.Meta.UUID == "" || len(decoded.Meta.UUID) != 36 {
				t.Errorf("%s: uuid = %q", tc.model, decoded.Meta.UUID)
			}
		} else if decoded.Meta.Model != "" || decoded.Meta.SaltLen != 0 {
			t.Errorf("%s: V55 meta should not carry model/salt, got model=%q salt=%d",
				tc.model, decoded.Meta.Model, decoded.Meta.SaltLen)
		}
		hasPair := false
		for _, id := range decoded.MetaFieldIDs {
			if id == thinkingSigMetaFieldModelPair {
				hasPair = true
			}
		}
		if hasPair != tc.wantHasPair {
			t.Errorf("%s: meta f19 present = %v, want %v (fields %v)",
				tc.model, hasPair, tc.wantHasPair, decoded.MetaFieldIDs)
		}
		if decoded.SegmentLens != [3]int{12, 12, 48} {
			t.Errorf("%s: segment lens = %v", tc.model, decoded.SegmentLens)
		}
	}
}

func TestThinkingSignatureTimestampIsFresh(t *testing.T) {
	engine := NewThinkingSignatureEngine("")
	before := time.Now().Unix()
	sig, err := engine.Generate("claude-opus-4-8", "thinking", 0)
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now().Unix()
	if sig.Timestamp < before || sig.Timestamp > after {
		t.Fatalf("timestamp %d outside [%d,%d]", sig.Timestamp, before, after)
	}
	decoded, err := DecodeThinkingSignature(sig.Encoded)
	if err != nil {
		t.Fatal(err)
	}
	lag := time.Now().Unix() - decoded.Meta.Timestamp
	if lag < 0 || lag >= 10 {
		t.Fatalf("lag = %d, want 0..9", lag)
	}
}

func TestThinkingSignatureUUIDAndSaltNotReused(t *testing.T) {
	engine := NewThinkingSignatureEngine("")
	uuids := map[string]struct{}{}
	rawFirst := ""
	for i := 0; i < 20; i++ {
		sig, err := engine.Generate("claude-opus-4-8", "thinking", 0)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeThinkingSignature(sig.Encoded)
		if err != nil {
			t.Fatal(err)
		}
		if len(decoded.Meta.UUID) != 36 {
			t.Fatalf("uuid len = %d, want 36", len(decoded.Meta.UUID))
		}
		if _, dup := uuids[decoded.Meta.UUID]; dup {
			t.Fatalf("uuid reused: %s", decoded.Meta.UUID)
		}
		uuids[decoded.Meta.UUID] = struct{}{}
		if rawFirst == "" {
			rawFirst = sig.Encoded
		}
	}
	if len(uuids) != 20 {
		t.Fatalf("distinct uuids = %d, want 20", len(uuids))
	}
}

// 密文段长度必须随 thinking 正文浮动，而不是按模型查表定长——
// 这是「壳」与「真签名」最硬的熵指纹分界。
func TestThinkingSignatureCipherLengthFollowsText(t *testing.T) {
	engine := NewThinkingSignatureEngine("")
	small, err := engine.Generate("claude-opus-4-8", strings.Repeat("a", 10), 0)
	if err != nil {
		t.Fatal(err)
	}
	big, err := engine.Generate("claude-opus-4-8", strings.Repeat("a", 3000), 0)
	if err != nil {
		t.Fatal(err)
	}
	smallLen := CipherLenOf(small.Encoded)
	bigLen := CipherLenOf(big.Encoded)
	if bigLen <= smallLen {
		t.Fatalf("cipher len did not grow: small=%d big=%d", smallLen, bigLen)
	}
	if bigLen-smallLen != 2990 {
		t.Fatalf("cipher growth = %d, want 2990", bigLen-smallLen)
	}
}

func TestThinkingSignatureMimicCipherLen(t *testing.T) {
	engine := NewThinkingSignatureEngine("")
	sig, err := engine.Generate("claude-opus-4-8", "short", 7655)
	if err != nil {
		t.Fatal(err)
	}
	if got := CipherLenOf(sig.Encoded); got != 7655 {
		t.Fatalf("cipher len = %d, want 7655", got)
	}
}

func TestThinkingSignatureVerifyAcceptsGenuine(t *testing.T) {
	engine := NewThinkingSignatureEngine("")
	sig, err := engine.Generate("claude-opus-4-8", "thinking", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Verify(sig.Encoded, "claude-opus-4-8"); err != nil {
		t.Fatalf("verify genuine: %v", err)
	}
	if !engine.IsOurs(sig.Encoded) {
		t.Fatal("IsOurs returned false for genuine signature")
	}
}

// 六道闸门逐条对齐判据分析师的 A/B/C/D 检验。
func TestThinkingSignatureVerifyRejectsTampering(t *testing.T) {
	engine := NewThinkingSignatureEngine("")
	sig, err := engine.Generate("claude-opus-4-8", "thinking", 0)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(sig.Encoded)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("empty", func(t *testing.T) {
		if _, err := engine.Verify("", ""); err == nil {
			t.Fatal("empty signature accepted")
		}
	})

	t.Run("all_zero", func(t *testing.T) {
		zero := base64.StdEncoding.EncodeToString(make([]byte, 300))
		if _, err := engine.Verify(zero, "claude-opus-4-8"); err == nil {
			t.Fatal("all-zero signature accepted")
		}
	})

	t.Run("random_300B", func(t *testing.T) {
		rand300, err := randomBytes(300)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Verify(base64.StdEncoding.EncodeToString(rand300), "claude-opus-4-8"); err == nil {
			t.Fatal("random signature accepted")
		}
	})

	t.Run("flip_one_byte", func(t *testing.T) {
		flipped := make([]byte, len(raw))
		copy(flipped, raw)
		flipped[len(flipped)-1] ^= 0x01
		_, err := engine.Verify(base64.StdEncoding.EncodeToString(flipped), "claude-opus-4-8")
		if err == nil {
			t.Fatal("flipped-byte signature accepted")
		}
	})

	t.Run("truncate_90pct", func(t *testing.T) {
		cut := raw[:len(raw)*9/10]
		if _, err := engine.Verify(base64.StdEncoding.EncodeToString(cut), "claude-opus-4-8"); err == nil {
			t.Fatal("truncated signature accepted")
		}
	})

	t.Run("cross_model", func(t *testing.T) {
		_, err := engine.Verify(sig.Encoded, "claude-sonnet-5")
		if err == nil {
			t.Fatal("cross-model replay accepted")
		}
		if err != ErrSignatureModel {
			t.Fatalf("cross-model err = %v, want ErrSignatureModel", err)
		}
	})
}

// 换引擎（换密钥）后，旧签名必须验不过——这是「自己的密钥」与上游密钥无关的必然结果。
func TestThinkingSignatureVerifyRejectsForeignKey(t *testing.T) {
	engineA := NewThinkingSignatureEngine("")
	engineB := NewThinkingSignatureEngine("")
	sig, err := engineA.Generate("claude-opus-4-8", "thinking", 0)
	if err != nil {
		t.Fatal(err)
	}
	if engineB.IsOurs(sig.Encoded) {
		t.Fatal("engine B accepted engine A signature")
	}
}

func TestSignatureErrorTextMatchesOfficial(t *testing.T) {
	got := SignatureErrorText(1, 0, ErrSignatureDigest)
	if !strings.HasPrefix(got, "messages.1.content.0: Invalid `signature` in `thinking` block") {
		t.Fatalf("error text = %q", got)
	}
}

// TestThinkingSignatureFingerprintSurvivesTampering 保证「我签的坏签名」能被认出来。
//
// 这条测的是入方向的分流逻辑：客户端把我们签的签名改一个字节再送回来时，
// Verify 必然失败（HMAC 不匹配），但 HasFingerprint 必须为 true，
// 否则网关会把它当成上游真签名放行，最后由上游回 400，白花一次调用。
func TestThinkingSignatureFingerprintSurvivesTampering(t *testing.T) {
	engine := NewThinkingSignatureEngine("")
	sig, err := engine.Generate("claude-opus-4-8", "thinking text", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !engine.HasFingerprint(sig.Encoded) {
		t.Fatal("genuine signature lost its fingerprint")
	}
	raw := append([]byte(nil), sig.Raw...)
	// 翻转密文里的一个字节（尾字节是 outer f3，属于信封，改末尾更靠前的 body 区）
	raw[len(raw)-40] ^= 0xff
	tampered := base64.StdEncoding.EncodeToString(raw)
	if engine.HasFingerprint(tampered) == false {
		t.Fatal("tampered signature lost its fingerprint; restore path would forward it upstream")
	}
	if _, err := engine.Verify(tampered, "claude-opus-4-8"); err == nil {
		t.Fatal("tampered signature passed verification")
	}
	// 另一个密钥签出来的必须认不出
	other := NewThinkingSignatureEngine("00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	foreign, err := other.Generate("claude-opus-4-8", "thinking text", 0)
	if err != nil {
		t.Fatal(err)
	}
	if engine.HasFingerprint(foreign.Encoded) {
		t.Fatal("foreign signature matched our fingerprint")
	}
}

// TestThinkingSignatureFingerprintRecognizesTruncatedOrZeroed 保证「坏到结构都解不出」
// 的签名仍然被认成本引擎签发，从而在网关本地拒绝，而不是被当成上游真签名放行。
func TestThinkingSignatureFingerprintRecognizesTruncatedOrZeroed(t *testing.T) {
	engine := NewThinkingSignatureEngine("")
	sig, err := engine.Generate("claude-opus-4-8", "thinking text", 0)
	if err != nil {
		t.Fatal(err)
	}
	// 截断到 90%：protobuf 结构必然残缺，DecodeThinkingSignature 会失败。
	cut := base64.StdEncoding.EncodeToString(sig.Raw[:int(float64(len(sig.Raw))*0.9)])
	if !engine.HasFingerprint(cut) {
		t.Fatal("truncated signature lost its fingerprint")
	}
	// 全零 300 字节：结构里没有任何指纹，必须认不出。
	if engine.HasFingerprint(base64.StdEncoding.EncodeToString(make([]byte, 300))) {
		t.Fatal("zero-filled payload matched our fingerprint")
	}
	// 随机 300 字节同理。
	random := make([]byte, 300)
	if _, err := rand.Read(random); err == nil {
		if engine.HasFingerprint(base64.StdEncoding.EncodeToString(random)) {
			t.Fatal("random payload matched our fingerprint")
		}
	}
}
