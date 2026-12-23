package slotkernel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func driftTestBody(t *testing.T, billingLine string) []byte {
	t.Helper()
	doc := map[string]any{
		"model": "claude-opus-4-5",
		"system": []map[string]string{
			{"type": "text", "text": billingLine},
			{"type": "text", "text": "You are Claude Code."},
		},
		"messages": []map[string]any{
			{"role": "user", "content": "hello from a drift test"},
		},
	}
	body, err := json.Marshal(doc)
	require.NoError(t, err)
	return body
}

func TestDriftRing_AddWrapsAndSnapshotNewestFirst(t *testing.T) {
	r := NewDriftRing(3)
	require.Equal(t, 0, r.Len())
	require.Nil(t, r.Snapshot(2))

	for i := 1; i <= 5; i++ {
		r.Add(WireSample{AccountID: int64(i)})
	}
	require.Equal(t, 3, r.Len())

	got := r.Snapshot(10)
	require.Len(t, got, 3)
	require.Equal(t, int64(5), got[0].AccountID)
	require.Equal(t, int64(4), got[1].AccountID)
	require.Equal(t, int64(3), got[2].AccountID)

	require.Len(t, r.Snapshot(2), 2)
	require.Equal(t, int64(5), r.Snapshot(2)[0].AccountID)
	require.Equal(t, int64(4), r.Snapshot(2)[1].AccountID)
	require.Nil(t, r.Snapshot(0))
	require.Nil(t, r.Snapshot(-1))

	// 写满后继续 Add：最旧的 3 被挤出，顺序为 6,5,4。
	r.Add(WireSample{AccountID: 6})
	snap := r.Snapshot(3)
	require.Len(t, snap, 3)
	require.Equal(t, int64(6), snap[0].AccountID)
	require.Equal(t, int64(5), snap[1].AccountID)
	require.Equal(t, int64(4), snap[2].AccountID)

	// Add 与 Snapshot 都做切片深拷贝，外部修改不影响环内数据。
	orig := WireSample{AccountID: 7, HeaderNames: []string{"x-a"}, Reasons: []string{"r-a"}}
	r.Add(orig)
	orig.HeaderNames[0] = "mutated"
	orig.Reasons[0] = "mutated"
	snap = r.Snapshot(3)
	require.Equal(t, int64(7), snap[0].AccountID)
	require.Equal(t, []string{"x-a"}, snap[0].HeaderNames)
	require.Equal(t, []string{"r-a"}, snap[0].Reasons)
	snap[0].HeaderNames[0] = "changed-by-snapshot"
	require.Equal(t, []string{"x-a"}, r.Snapshot(1)[0].HeaderNames)

	// size<=0 使用默认容量，至少能容纳一条。
	def := NewDriftRing(0)
	def.Add(WireSample{AccountID: 99})
	require.Equal(t, 1, def.Len())
	require.Equal(t, int64(99), def.Snapshot(1)[0].AccountID)
}

func TestClassifyWireSample_FromFixture(t *testing.T) {
	at := time.Unix(1_700_000_000, 123).UTC()
	body := driftTestBody(t, "x-anthropic-billing-header: cc_version=2.1.353.05d; cc_entrypoint=sdk-cli; cch=00000;")

	s := ClassifyWireSample(at, 42, body, []string{
		"X-Api-Key: sk-secret-value",
		"Content-Type",
		"Anthropic-Beta",
		"content-type",
	}, "2.1.353")

	require.Equal(t, at, s.At)
	require.Equal(t, int64(42), s.AccountID)
	require.Equal(t, "claude-opus-4-5", s.Model)
	require.True(t, s.HasBilling)
	require.True(t, s.CCHPresent)
	require.False(t, s.CCHMatch)
	require.False(t, s.FP3Match)
	require.True(t, s.FPVersionMatch)
	// 头名小写、去重、排序；误传的头值被截掉，永不进入样本。
	require.Equal(t, []string{"anthropic-beta", "content-type", "x-api-key"}, s.HeaderNames)
	require.NotContains(t, s.HeaderNames, "sk-secret-value")
	require.Contains(t, s.Reasons, DriftReasonCCHMismatch)
	require.Contains(t, s.Reasons, DriftReasonFP3Mismatch)
	require.NotContains(t, s.Reasons, DriftReasonNoBilling)
	require.NotContains(t, s.Reasons, DriftReasonBillingVersionMismatch)

	a := &DriftAnalyzer{Threshold: 3}
	require.GreaterOrEqual(t, a.Score([]WireSample{s}), 3)
	require.True(t, a.Alert([]WireSample{s}))
	summary := a.Summarize([]WireSample{s})
	require.Equal(t, 1, summary[DriftReasonCCHMismatch])
	require.Equal(t, 1, summary[DriftReasonFP3Mismatch])
	require.Zero(t, summary[DriftReasonNoBilling])

	// 期望版本不符：多一条 billing_version_mismatch，分数 +1（其它项不变）。
	mismatch := ClassifyWireSample(at, 42, body, nil, "2.1.352")
	require.False(t, mismatch.FPVersionMatch)
	require.Contains(t, mismatch.Reasons, DriftReasonBillingVersionMismatch)
	require.Equal(t, a.Score([]WireSample{s})+1, a.Score([]WireSample{mismatch}))

	// 完整版本串（含 fp3 后缀）也可作为期望版本。
	fullVersion := ClassifyWireSample(at, 42, body, nil, "2.1.353.05d")
	require.True(t, fullVersion.FPVersionMatch)
	require.NotContains(t, fullVersion.Reasons, DriftReasonBillingVersionMismatch)

	// 无 billing 块：no_billing，基础分 3。
	noBillBody, err := json.Marshal(map[string]any{
		"model":    "claude-opus-4-5",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	require.NoError(t, err)
	noBill := ClassifyWireSample(at, 7, noBillBody, []string{"Authorization: Bearer secret"}, "2.1.353")
	require.False(t, noBill.HasBilling)
	require.Equal(t, []string{DriftReasonNoBilling}, noBill.Reasons)
	require.Equal(t, []string{"authorization"}, noBill.HeaderNames)
	require.Equal(t, 3, a.Score([]WireSample{noBill}))
	require.True(t, a.Alert([]WireSample{noBill}))

	// 有 billing 但没有 cch：记 no_cch，CCHMatch 为 false。
	noCCH := ClassifyWireSample(at, 42, driftTestBody(t, "x-anthropic-billing-header: cc_version=2.1.353.05d; cc_entrypoint=sdk-cli;"), nil, "2.1.353")
	require.True(t, noCCH.HasBilling)
	require.False(t, noCCH.CCHPresent)
	require.Contains(t, noCCH.Reasons, DriftReasonNoCCH)
	require.NotContains(t, noCCH.Reasons, DriftReasonCCHMismatch)
}

func TestDriftAnalyzer_ScoreAndAlert(t *testing.T) {
	clean := WireSample{HasBilling: true, CCHPresent: true, CCHMatch: true, FP3Match: true, FPVersionMatch: true}
	noBilling := WireSample{Reasons: []string{DriftReasonNoBilling}}
	noCCH := WireSample{HasBilling: true, FP3Match: true, Reasons: []string{DriftReasonNoCCH}}
	cchOnly := WireSample{HasBilling: true, CCHPresent: true, FP3Match: true, Reasons: []string{DriftReasonCCHMismatch}}
	fp3Only := WireSample{HasBilling: true, CCHPresent: true, CCHMatch: true, Reasons: []string{DriftReasonFP3Mismatch}}
	both := WireSample{HasBilling: true, CCHPresent: true, Reasons: []string{DriftReasonCCHMismatch, DriftReasonFP3Mismatch}}
	versionOnly := WireSample{
		HasBilling: true, CCHPresent: true, CCHMatch: true, FP3Match: true,
		Reasons: []string{DriftReasonBillingVersionMismatch},
	}
	others := WireSample{
		HasBilling: true, CCHPresent: true, CCHMatch: true, FP3Match: true,
		Reasons: []string{"unexpected_header:x", "unexpected_header:y", "unexpected_header:x", ""},
	}
	// 核心布尔原因即便在 Reasons 里重复出现，也不重复加分。
	dupCore := WireSample{
		HasBilling: true, CCHPresent: true, FP3Match: true,
		Reasons: []string{DriftReasonCCHMismatch, DriftReasonCCHMismatch},
	}

	scoreTests := []struct {
		name    string
		samples []WireSample
		want    int
	}{
		{"empty", nil, 0},
		{"clean", []WireSample{clean}, 0},
		{"no_billing", []WireSample{noBilling}, 3},
		{"no_cch", []WireSample{noCCH}, 3},
		{"cch_mismatch_only", []WireSample{cchOnly}, 3},
		{"fp3_mismatch_only", []WireSample{fp3Only}, 2},
		{"cch_and_fp3", []WireSample{both}, 5},
		{"billing_version_only", []WireSample{versionOnly}, 1},
		{"distinct_other_reasons", []WireSample{others}, 2},
		{"duplicate_core_reason_not_double_counted", []WireSample{dupCore}, 3},
		{"sum_across_samples", []WireSample{clean, cchOnly, fp3Only, noBilling, others}, 10},
	}
	a := &DriftAnalyzer{Threshold: 3}
	for _, tc := range scoreTests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, a.Score(tc.samples))
		})
	}

	// 阈值判定：2 分不告警，3 分告警。
	require.False(t, a.Alert([]WireSample{fp3Only}))
	require.True(t, a.Alert([]WireSample{cchOnly}))
	require.True(t, a.Alert([]WireSample{noBilling}))

	a.Threshold = 4
	require.False(t, a.Alert([]WireSample{cchOnly}))
	require.True(t, a.Alert([]WireSample{both}))

	// Threshold<=0 回退到默认阈值 3；nil 接收者同理。
	for _, analyzer := range []*DriftAnalyzer{{Threshold: 0}, {Threshold: -1}, nil, {}} {
		require.False(t, analyzer.Alert([]WireSample{fp3Only}))
		require.True(t, analyzer.Alert([]WireSample{cchOnly}))
	}

	// Summarize 按样本计数（同一样本内重复原因只计一次）。
	summary := a.Summarize([]WireSample{cchOnly, dupCore, fp3Only, both})
	require.Equal(t, map[string]int{
		DriftReasonCCHMismatch: 3,
		DriftReasonFP3Mismatch: 2,
	}, summary)
	require.Empty(t, a.Summarize(nil))
}

func TestComputeBetaSetHash(t *testing.T) {
	h1 := ComputeBetaSetHash([]string{"beta-b, beta-a", "beta-c"})
	h2 := ComputeBetaSetHash([]string{"beta-c ", "beta-a", "beta-b"})
	require.Len(t, h1, 12)
	require.Equal(t, h1, h2)

	sum := sha256.Sum256([]byte("beta-a,beta-b,beta-c"))
	require.Equal(t, hex.EncodeToString(sum[:])[:12], h1)

	// 重复 token、空 token、空白差异都不影响结果。
	require.Equal(t, ComputeBetaSetHash([]string{"a"}), ComputeBetaSetHash([]string{"a,a", " a ", "", ","}))
	// token 集合不同，摘要不同。
	require.NotEqual(t, h1, ComputeBetaSetHash([]string{"beta-a", "beta-b"}))
	require.NotEqual(t, ComputeBetaSetHash([]string{"a"}), ComputeBetaSetHash([]string{"b"}))
	// 空输入 = sha256("")[:12]。
	emptySum := sha256.Sum256(nil)
	require.Equal(t, hex.EncodeToString(emptySum[:])[:12], ComputeBetaSetHash(nil))
}
