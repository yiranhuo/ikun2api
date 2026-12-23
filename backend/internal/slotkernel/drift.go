package slotkernel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/claudewire"
)

// 漂移原因（写入 WireSample.Reasons，供面板聚合）。
const (
	DriftReasonNoBilling              = "no_billing"
	DriftReasonNoCCH                  = "no_cch"
	DriftReasonCCHMismatch            = "cch_mismatch"
	DriftReasonFP3Mismatch            = "fp3_mismatch"
	DriftReasonBillingVersionMismatch = "billing_version_mismatch"
)

const defaultDriftThreshold = 3

// WireSample 是一次脱敏后的出站 wire 观测（不含请求体/响应体，不含任何头值或 token）。
type WireSample struct {
	At             time.Time `json:"at"`
	AccountID      int64     `json:"account_id"`
	Model          string    `json:"model,omitempty"`
	HasBilling     bool      `json:"has_billing"`
	CCHPresent     bool      `json:"cch_present"`
	CCHMatch       bool      `json:"cch_match"`
	FP3Match       bool      `json:"fp3_match"`
	FPVersionMatch bool      `json:"fp_version_match"`
	// BetaSet 是 anthropic-beta token 集合的摘要（ComputeBetaSetHash 的结果）。
	BetaSet     string   `json:"beta_set,omitempty"`
	HeaderNames []string `json:"header_names,omitempty"`
	Reasons     []string `json:"reasons,omitempty"`
}

// ClassifyWireSample 从原始 Anthropic 请求体 + 头名 + 期望 CC 版本构造样本。
//
//   - VerifyBody 提供 HasBilling / CCHPresent / CCHMatch / FP3Match；
//   - ParseBillingFromBody 提供 billing 版本，与期望 version 不一致时记
//     DriftReasonBillingVersionMismatch；
//   - headerNames 只保留小写头名（去重、排序）；即使调用方误传 "Name: value"，
//     也只会保留冒号前的名字，值不会进入样本；
//   - anthropic-beta 的值不在本签名里：调用方另行调用 ComputeBetaSetHash，
//     并把结果写入 WireSample.BetaSet。
func ClassifyWireSample(at time.Time, accountID int64, body []byte, headerNames []string, version string) WireSample {
	sample := WireSample{
		At:          at,
		AccountID:   accountID,
		HeaderNames: normalizeHeaderNames(headerNames),
	}
	var meta struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &meta); err == nil {
		sample.Model = meta.Model
	}

	report := claudewire.VerifyBody(body)
	sample.HasBilling = report.HasBilling
	sample.CCHPresent = report.CCHPresent
	sample.CCHMatch = report.CCHMatch
	sample.FP3Match = report.FP3Match

	billing, billingOK := claudewire.ParseBillingFromBody(body)
	expected := strings.TrimSpace(version)
	sample.FPVersionMatch = billingOK && expected != "" &&
		(billing.Semver == expected || billing.Version == expected)

	if !report.HasBilling {
		sample.Reasons = append(sample.Reasons, DriftReasonNoBilling)
		return sample
	}
	switch {
	case !report.CCHPresent:
		sample.Reasons = append(sample.Reasons, DriftReasonNoCCH)
	case !report.CCHMatch:
		sample.Reasons = append(sample.Reasons, DriftReasonCCHMismatch)
	}
	if !report.FP3Match {
		sample.Reasons = append(sample.Reasons, DriftReasonFP3Mismatch)
	}
	if expected != "" && !sample.FPVersionMatch {
		sample.Reasons = append(sample.Reasons, DriftReasonBillingVersionMismatch)
	}
	return sample
}

// normalizeHeaderNames 归一化头名：去冒号后的值、转小写、去空、去重、排序。
func normalizeHeaderNames(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, raw := range names {
		if i := strings.IndexByte(raw, ':'); i >= 0 {
			raw = raw[:i]
		}
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ComputeBetaSetHash 接收 anthropic-beta 头的各个值（单值可含逗号分隔的多个
// token，多头按行叠加），去重、按字典序排序后用 "," 连接，返回 sha256 十六进制前 12 位。
// 结果与 token 的输入顺序、重复次数和空 token 无关。
func ComputeBetaSetHash(betaValues []string) string {
	seen := make(map[string]struct{})
	tokens := make([]string, 0, len(betaValues))
	for _, value := range betaValues {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token == "" {
				continue
			}
			if _, ok := seen[token]; ok {
				continue
			}
			seen[token] = struct{}{}
			tokens = append(tokens, token)
		}
	}
	sort.Strings(tokens)
	sum := sha256.Sum256([]byte(strings.Join(tokens, ",")))
	return hex.EncodeToString(sum[:])[:12]
}

// DriftRing 是有界环形缓冲，并发安全。每个样本写入时深拷贝头名/原因切片。
type DriftRing struct {
	mu    sync.Mutex
	buf   []WireSample
	head  int // 最旧样本下标（缓冲写满后生效）
	count int
}

// NewDriftRing 构造容量为 size 的环；size<=0 时取默认配置的 wire.ring_size（100）。
func NewDriftRing(size int) *DriftRing {
	if size <= 0 {
		size = DefaultSlotKernelSettings().Wire.RingSize
	}
	if size <= 0 {
		size = 100
	}
	return &DriftRing{buf: make([]WireSample, size)}
}

// Add 追加样本；写满后覆盖最旧样本。
func (r *DriftRing) Add(s WireSample) {
	if r == nil || len(r.buf) == 0 {
		return
	}
	sample := cloneWireSample(s)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.count < len(r.buf) {
		r.buf[(r.head+r.count)%len(r.buf)] = sample
		r.count++
		return
	}
	r.buf[r.head] = sample
	r.head = (r.head + 1) % len(r.buf)
}

// Snapshot 返回最新在前、至多 n 条的脱敏样本副本；n<=0 或环为空时返回 nil。
func (r *DriftRing) Snapshot(n int) []WireSample {
	if r == nil || n <= 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.count == 0 {
		return nil
	}
	if n > r.count {
		n = r.count
	}
	out := make([]WireSample, 0, n)
	newest := (r.head + r.count - 1) % len(r.buf)
	for i := 0; i < n; i++ {
		idx := (newest - i + len(r.buf)) % len(r.buf)
		out = append(out, cloneWireSample(r.buf[idx]))
	}
	return out
}

// Len 返回当前样本数。
func (r *DriftRing) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

func cloneWireSample(s WireSample) WireSample {
	if s.HeaderNames != nil {
		s.HeaderNames = append([]string(nil), s.HeaderNames...)
	}
	if s.Reasons != nil {
		s.Reasons = append([]string(nil), s.Reasons...)
	}
	return s
}

// DriftAnalyzer 对窗口内样本计算整数异常分。
//
// 计分规则（所有样本求和）：
//   - HasBilling && !CCHMatch：+3（缺 cch 同样不匹配，统一 +3）；
//   - !HasBilling：+3；
//   - HasBilling && !FP3Match：+2；
//   - Reasons 中每条「其它」原因（billing_version_mismatch、unexpected_header:...
//     等）：每个样本内去重后每条 +1。no_billing / no_cch / cch_mismatch /
//     fp3_mismatch 已由上面的布尔项计分，不重复加分；空串忽略。
type DriftAnalyzer struct {
	Threshold int
}

// isBooleanDriftReason 报告原因是否已由布尔项计分（不再额外 +1）。
func isBooleanDriftReason(reason string) bool {
	switch reason {
	case DriftReasonNoBilling, DriftReasonNoCCH, DriftReasonCCHMismatch, DriftReasonFP3Mismatch:
		return true
	}
	return false
}

// Score 返回样本集合的漂移总分。
func (a *DriftAnalyzer) Score(samples []WireSample) int {
	score := 0
	for _, s := range samples {
		if !s.HasBilling || !s.CCHMatch {
			score += 3
		}
		if s.HasBilling && !s.FP3Match {
			score += 2
		}
		seen := make(map[string]struct{}, len(s.Reasons))
		for _, reason := range s.Reasons {
			if reason == "" || isBooleanDriftReason(reason) {
				continue
			}
			if _, dup := seen[reason]; dup {
				continue
			}
			seen[reason] = struct{}{}
			score++
		}
	}
	return score
}

// Alert 报告 Score 是否达到阈值；Threshold<=0（或 nil 接收者）按 3 处理。
func (a *DriftAnalyzer) Alert(samples []WireSample) bool {
	threshold := defaultDriftThreshold
	if a != nil && a.Threshold > 0 {
		threshold = a.Threshold
	}
	return a.Score(samples) >= threshold
}

// Summarize 按原因统计样本数：同一原因在单个样本里重复出现只计一次。
func (a *DriftAnalyzer) Summarize(samples []WireSample) map[string]int {
	counts := make(map[string]int)
	for _, s := range samples {
		seen := make(map[string]struct{}, len(s.Reasons))
		for _, reason := range s.Reasons {
			if reason == "" {
				continue
			}
			if _, dup := seen[reason]; dup {
				continue
			}
			seen[reason] = struct{}{}
			counts[reason]++
		}
	}
	return counts
}
