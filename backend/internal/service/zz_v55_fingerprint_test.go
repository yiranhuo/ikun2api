package service

import (
	"strings"
	"testing"
)

// V55 一族（opus-5-5 / sonnet-5-5 / haiku-5-5）的 meta 里没有盐，
// 指纹只能冗余落在 seg2/seg3/seg4。这组用例把归属判定钉死：
// 改一字节仍要认出「是我签的」，否则篡改签名会被当成上游真签名放行。
func TestV55FingerprintSurvivesSingleByteTamper(t *testing.T) {
	engine := NewThinkingSignatureEngine("")
	text := "let me work through the pipe problem step by step"

	sig, err := engine.Generate("claude-opus-5-5", text, 0)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if !engine.HasFingerprint(sig.Encoded) {
		t.Fatal("V55 签名应当能被 IsOursLenient 认出")
	}

	// 逐位改一个字节，全部仍要认得出归属。
	// 只取「改动后 base64 仍能解」的位置：末字节参与 padding，
	// 改它属于另一类（截断）问题，不在这条判据范围内。
	for _, pos := range []int{0, 40, 120, len(sig.Encoded) - 8} {
		tampered := sig.Encoded[:pos] + flipB64(sig.Encoded[pos]) + sig.Encoded[pos+1:]
		if !engine.IsOursLenient(tampered) {
			t.Fatalf("改第 %d 字节后应仍判定为本引擎签发", pos)
		}
	}
}

// 上游真签名（不是我们签的）必须判为「不是我们的」，否则会把正常历史拦掉。
func TestV55ForeignSignatureNotClaimed(t *testing.T) {
	engine := NewThinkingSignatureEngine("")
	foreign := strings.Repeat("A", 700)
	if engine.IsOursLenient(foreign) {
		t.Fatal("非本引擎签名不应被认领")
	}
}

func flipB64(b byte) string {
	if b == 'A' {
		return "B"
	}
	return "A"
}
