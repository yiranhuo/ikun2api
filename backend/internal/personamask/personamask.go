// Package personamask hides gateway-injected Claude Code persona traces from
// client-visible responses ("hidden injection").
//
// It provides:
//   - Config / BuildConfig to compile injected texts into a matcher config.
//   - TextMasker: a streaming, chunk-boundary-safe text masker.
//   - MaskText / MaskResponseBody: one-shot helpers for plain text and
//     non-streaming Anthropic Messages API JSON bodies.
//   - Token estimation + usage deduction helpers (DeductUsageMap,
//     RecomputeTotalTokens) mirroring vm2api's hidePersonaUsage.
//   - SSEWriter: masks Anthropic Messages API SSE events produced by
//     slotkernel.Bridge while hiding persona usage from usage objects.
package personamask

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"sort"
	"strings"
	"unicode/utf8"
)

// billingLiteral is the case-insensitive prefix of the gateway billing header line.
const billingLiteral = "x-anthropic-billing-header:"

const (
	// maxTargets caps the number of compiled targets kept in a Config.
	maxTargets = 512
	// maxBufferBytes bounds the TextMasker hold-back buffer; when exceeded
	// without a match the head is force-flushed.
	maxBufferBytes = 65536
	// forceKeepTail is how many trailing bytes are retained after a force flush
	// so a potential partial target suffix can still resolve.
	forceKeepTail = 64
)

// Config describes injected texts that must be hidden from client-visible responses.
type Config struct {
	Targets     []string // normalized injected texts, longest first; deduplicated; each >= 12 chars
	Billing     bool     // also mask "x-anthropic-billing-header: ..." to the end of the line (case-insensitive prefix)
	Replacement string   // text emitted in place of a masked match (usually "")
}

// BuildConfig compiles injected texts. Rules: trim "\r"; keep targets with len >= 12;
// additionally for any target containing "\n", split into paragraphs (on "\n\n") and also
// keep paragraphs with len >= 60 as separate targets; sort targets longest-first;
// deduplicate; cap at 512 targets. billing adds the billing-line rule. Never returns nil.
func BuildConfig(targets []string, billing bool, replacement string) *Config {
	all := make([]string, 0, len(targets))
	for _, raw := range targets {
		// Normalize CRLF/CR: the gateway texts are injected with "\n" line
		// endings, responses may carry "\r". Strip every '\r' so paragraph
		// splitting on "\n\n" works for CRLF sources as well.
		t := strings.ReplaceAll(raw, "\r", "")
		if len(t) < 12 {
			continue
		}
		all = append(all, t)
		if strings.Contains(t, "\n") {
			for _, para := range strings.Split(t, "\n\n") {
				if len(para) >= 60 {
					all = append(all, para)
				}
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return len(all[i]) > len(all[j]) })
	out := make([]string, 0, len(all))
	seen := make(map[string]struct{}, len(all))
	for _, t := range all {
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
		if len(out) >= maxTargets {
			break
		}
	}
	return &Config{Targets: out, Billing: billing, Replacement: replacement}
}

// Empty reports whether nothing can be masked.
func (c *Config) Empty() bool {
	return c == nil || (len(c.Targets) == 0 && !c.Billing)
}

// isSpaceByte reports whether b is an ASCII whitespace byte skipped after a
// non-empty replacement.
func isSpaceByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	}
	return false
}

// TextMasker is a streaming, stateful text masker for one text/thinking stream.
type TextMasker struct {
	targets     []string // longest first, deduplicated (per NewTextMasker)
	first       [256][]int
	billing     bool
	replacement string

	buf    []byte
	skipWS bool // a non-empty replacement was emitted and following whitespace is skipped

	// billingOpen is set when an over-long billing line (> maxBufferBytes, no
	// newline yet) was force-consumed: the replacement was already emitted
	// and the rest of the line must be dropped up to the newline.
	billingOpen bool
}

// NewTextMasker creates a streaming masker for cfg. A nil cfg behaves as an
// empty config (pass-through).
func NewTextMasker(cfg *Config) *TextMasker {
	m := &TextMasker{}
	if cfg != nil {
		m.billing = cfg.Billing
		m.replacement = cfg.Replacement
		m.targets = append([]string(nil), cfg.Targets...)
	}
	// Keep only non-empty targets and order longest-first per first byte so a
	// handler-built Config (not passed through BuildConfig) still behaves.
	kept := m.targets[:0]
	for _, t := range m.targets {
		if len(t) > 0 {
			kept = append(kept, t)
		}
	}
	m.targets = kept
	for i, t := range m.targets {
		m.first[t[0]] = append(m.first[t[0]], i)
	}
	for b := range m.first {
		bucket := m.first[b]
		if len(bucket) > 1 {
			sort.SliceStable(bucket, func(i, j int) bool {
				return len(m.targets[bucket[i]]) > len(m.targets[bucket[j]])
			})
		}
	}
	return m
}

// canStart reports whether b can begin a potential match, using the first-byte index.
func (m *TextMasker) canStart(b byte) bool {
	if len(m.first[b]) > 0 {
		return true
	}
	return m.billing && (b == 'x' || b == 'X')
}

const (
	matchNone = iota
	matchFull
	matchPartial
)

// matchAt checks for a match at buf[i:]. It returns (end, kind):
//   - matchFull: a complete match covers buf[i:end].
//   - matchPartial: buf[i:] is a prefix of a target (or of the billing literal,
//     or a billing line still waiting for its terminating '\n') and more input
//     may complete it; only when !flushing.
//   - matchNone: nothing starts here.
func (m *TextMasker) matchAt(buf []byte, i int, flushing bool) (int, int) {
	if i >= len(buf) {
		return 0, matchNone
	}
	rest := buf[i:]
	for _, idx := range m.first[buf[i]] {
		t := m.targets[idx]
		if len(rest) >= len(t) {
			if t == string(rest[:len(t)]) {
				return i + len(t), matchFull
			}
			continue
		}
		if !flushing && strings.HasPrefix(t, string(rest)) {
			return 0, matchPartial
		}
	}
	if m.billing && (buf[i] == 'x' || buf[i] == 'X') {
		n := len(billingLiteral)
		if len(rest) < n {
			if strings.EqualFold(string(rest), billingLiteral[:len(rest)]) {
				if !flushing {
					return 0, matchPartial
				}
			}
		} else if strings.EqualFold(string(rest[:n]), billingLiteral) {
			if j := bytes.IndexByte(rest[n:], '\n'); j >= 0 {
				return i + n + j, matchFull
			}
			if flushing {
				return len(buf), matchFull
			}
			return 0, matchPartial
		}
	}
	return 0, matchNone
}

// process scans buf and returns the bytes safe to emit now. When !flushing, a
// suffix that may still become a match is retained in m.buf. When flushing,
// nothing is retained: a billing line without '\n' is consumed to the end and
// incomplete target prefixes are emitted as plain text.
func (m *TextMasker) process(flushing bool) []byte {
	buf := m.buf
	if len(buf) == 0 {
		return nil
	}
	out := make([]byte, 0, len(buf))
	i := 0
	if m.skipWS {
		for i < len(buf) && isSpaceByte(buf[i]) {
			i++
		}
		if i >= len(buf) {
			// The whole buffer was whitespace after a replacement: drop it.
			if flushing {
				m.skipWS = false
			}
			m.buf = m.buf[:0]
			return nil
		}
		m.skipWS = false
	}
	if m.billingOpen {
		j := bytes.IndexByte(buf[i:], '\n')
		if j < 0 {
			// Still inside the (already emitted) billing line: drop the rest.
			m.buf = m.buf[:0]
			return out
		}
		pos := i + j // the '\n' itself stays in the stream
		if m.replacement != "" {
			for pos < len(buf) && isSpaceByte(buf[pos]) {
				pos++
			}
			if pos >= len(buf) && !flushing {
				m.skipWS = true
			}
		}
		m.billingOpen = false
		safe := pos
		i = pos
		for i < len(buf) {
			if !m.canStart(buf[i]) {
				i++
				continue
			}
			end, kind := m.matchAt(buf, i, flushing)
			if kind == matchNone {
				i++
				continue
			}
			if kind == matchPartial {
				break
			}
			out = append(out, buf[safe:i]...)
			out = append(out, m.replacement...)
			p := end
			if m.replacement != "" {
				for p < len(buf) && isSpaceByte(buf[p]) {
					p++
				}
				if p >= len(buf) {
					m.skipWS = true
				}
			}
			safe = p
			i = p
		}
		if i >= len(buf) {
			if safe < len(buf) {
				out = append(out, buf[safe:]...)
			}
			m.buf = m.buf[:0]
			return out
		}
		out = append(out, buf[safe:i]...)
		m.buf = append(m.buf[:0], buf[i:]...)
		return out
	}
	safe := i
	for i < len(buf) {
		if !m.canStart(buf[i]) {
			i++
			continue
		}
		end, kind := m.matchAt(buf, i, flushing)
		if kind == matchNone {
			i++
			continue
		}
		if kind == matchPartial {
			break
		}
		out = append(out, buf[safe:i]...)
		out = append(out, m.replacement...)
		pos := end
		if m.replacement != "" {
			for pos < len(buf) && isSpaceByte(buf[pos]) {
				pos++
			}
			if pos >= len(buf) {
				// More whitespace may follow in the next chunk (or after a
				// force flush); keep skipping until a non-space byte arrives.
				m.skipWS = true
			}
		}
		safe = pos
		i = pos
	}
	if i >= len(buf) {
		if safe < len(buf) {
			out = append(out, buf[safe:]...)
		}
		m.buf = m.buf[:0]
		return out
	}
	// A partial match starts at i: emit everything before it and hold the suffix.
	out = append(out, buf[safe:i]...)
	m.buf = append(m.buf[:0], buf[i:]...)
	return out
}

// forceFlushHead emits the head of an oversized hold-back buffer. The cut is
// moved forward to a UTF-8 rune boundary so no emitted output splits a rune,
// and is never placed inside a complete match (or a partial match prefix other
// than the leading one) so confirmed matches still get replaced. The head is
// run through the masking machinery in flush mode; the retained tail stays in
// the buffer for the next scan.
func (m *TextMasker) forceFlushHead() []byte {
	buf := m.buf
	cut := len(buf) - forceKeepTail
	if cut <= 0 {
		return nil
	}
	for cut < len(buf) && !utf8.RuneStart(buf[cut]) {
		cut++
	}
	// An over-long billing line without '\n': its content is confirmed match
	// bytes. Drop the head (emitting Replacement once when non-empty) and
	// remember that the rest of the line must be dropped until the newline.
	if m.billing && m.isOpenBilling(buf) {
		out := []byte(nil)
		if m.replacement != "" {
			out = []byte(m.replacement)
			m.skipWS = false
		}
		m.billingOpen = true
		m.buf = append(m.buf[:0], buf[cut:]...)
		return out
	}
	for i := 0; i < cut; {
		if !utf8.RuneStart(buf[i]) || !m.canStart(buf[i]) {
			i++
			continue
		}
		end, kind := m.matchAt(buf, i, false)
		if kind == matchFull {
			if end > cut {
				cut = i
				break
			}
			i = end
			continue
		}
		if kind == matchPartial {
			if i == 0 {
				// The buffer starts with a potential match prefix: hold it
				// (correctness over the memory cap; bounded by the longest
				// target length).
				return nil
			}
			cut = i
			break
		}
		i++
	}
	if cut <= 0 {
		return nil
	}
	head := append([]byte(nil), buf[:cut]...)
	tail := append([]byte(nil), buf[cut:]...)
	m.buf = head
	out := m.process(true)
	leftover := append([]byte(nil), m.buf...)
	nb := make([]byte, 0, len(leftover)+len(tail))
	nb = append(nb, leftover...)
	nb = append(nb, tail...)
	m.buf = nb
	return out
}

// isOpenBilling reports whether buf begins with the billing literal
// (case-insensitive) and has no terminating '\n' yet.
func (m *TextMasker) isOpenBilling(buf []byte) bool {
	n := len(billingLiteral)
	if len(buf) <= n || !strings.EqualFold(string(buf[:n]), billingLiteral) {
		return false
	}
	return bytes.IndexByte(buf[n:], '\n') < 0
}

// Push consumes a chunk and returns the text that is safe to emit now. A suffix
// that is a prefix of a potential target (or of the billing header) is held back
// in the internal buffer until disambiguated. Matches found are replaced by
// Replacement. When Replacement is non-empty, after a replace skip following
// whitespace that immediately follows the match; when Replacement is empty just
// drop the match text. Buffer cap 65536 bytes: if exceeded without a match, the
// head is force-flushed so memory is bounded (never drops text except confirmed
// matches).
func (m *TextMasker) Push(chunk string) string {
	if m == nil {
		return chunk
	}
	if chunk == "" {
		return ""
	}
	m.buf = append(m.buf, chunk...)
	out := m.process(false)
	for len(m.buf) > maxBufferBytes {
		head := m.forceFlushHead()
		if len(head) == 0 {
			break
		}
		out = append(out, head...)
		out = append(out, m.process(false)...)
	}
	return string(out)
}

// Flush returns any held-back buffered text (with masking applied to the
// remainder) and resets the buffer.
func (m *TextMasker) Flush() string {
	if m == nil {
		return ""
	}
	out := m.process(true)
	if len(m.buf) > 0 {
		// Defensive: process(true) never holds a suffix, but never drop text.
		out = append(out, m.buf...)
		m.buf = m.buf[:0]
	}
	m.skipWS = false
	m.billingOpen = false
	return string(out)
}

// Pending reports whether buffered (held-back) text exists.
func (m *TextMasker) Pending() bool {
	return m != nil && len(m.buf) > 0
}

// MaskText masks a complete string in one shot (creates a masker, Push+Flush).
// A nil or empty cfg returns input unchanged.
func MaskText(cfg *Config, s string) string {
	if cfg == nil || cfg.Empty() {
		return s
	}
	m := NewTextMasker(cfg)
	return m.Push(s) + m.Flush()
}

// maskContentBlocks masks text/thinking content blocks in place (decoded JSON
// []any of map[string]any). It reports whether anything changed.
func maskContentBlocks(cfg *Config, content any) bool {
	if cfg == nil || cfg.Empty() {
		return false
	}
	blocks, ok := content.([]any)
	if !ok {
		return false
	}
	changed := false
	for _, raw := range blocks {
		blk, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := blk["type"].(string)
		switch typ {
		case "text":
			if s, ok := blk["text"].(string); ok {
				if masked := MaskText(cfg, s); masked != s {
					blk["text"] = masked
					changed = true
				}
			}
		case "thinking":
			if s, ok := blk["thinking"].(string); ok {
				if masked := MaskText(cfg, s); masked != s {
					blk["thinking"] = masked
					changed = true
				}
			}
			if s, ok := blk["text"].(string); ok {
				if masked := MaskText(cfg, s); masked != s {
					blk["text"] = masked
					changed = true
				}
			}
		}
	}
	return changed
}

// encodeJSON marshals v to compact single-line JSON without HTML escaping.
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// decodeObject decodes a JSON object preserving numeric literals (json.Number).
func decodeObject(data []byte) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, false
	}
	// Reject trailing non-whitespace tokens: malformed JSON must pass through
	// untouched.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	return obj, true
}

// MaskResponseBody masks a non-streaming Anthropic Messages API response JSON
// body:
//   - top-level "content" array: string "text" fields of blocks with type "text",
//     and "thinking" fields of blocks with type "thinking" (also "text" if present
//     on thinking blocks)
//   - "message"."content" (if the body is an event envelope with .message.content)
//
// JSON structure is preserved and other fields stay semantically identical
// (map[string]any decode with json.Number + re-encode). The original body is
// returned unchanged on parse errors, nil cfg or an empty cfg.
func MaskResponseBody(cfg *Config, body []byte) []byte {
	if cfg == nil || cfg.Empty() || len(body) == 0 {
		return body
	}
	root, ok := decodeObject(body)
	if !ok {
		return body
	}
	changed := false
	if content, ok := root["content"]; ok {
		if maskContentBlocks(cfg, content) {
			changed = true
		}
	}
	if msg, ok := root["message"].(map[string]any); ok {
		if content, ok := msg["content"]; ok {
			if maskContentBlocks(cfg, content) {
				changed = true
			}
		}
	}
	if !changed {
		return body
	}
	out, err := encodeJSON(root)
	if err != nil {
		return body
	}
	return out
}

// HidePlan describes how many input tokens were injected by the gateway and the
// floor to preserve.
type HidePlan struct {
	HideTokens     int // total injected persona tokens to hide (legacy single-bucket mode)
	MinInputTokens int // minimum caller-visible input tokens to keep (>= 1)

	// Bucket mode (mirrors vm2api boxHideTokens / hidePersonaUsage). When any
	// of these is set, deduction uses the bucket algorithm (see buckets.go):
	// InputHide is taken from uncached input_tokens, CacheHide is taken from the
	// cache buckets only, and CachedPrefix relocates InputHide to the cache
	// deduction when the outbound prompt carried a cache breakpoint after the
	// injected prefix (the injected blocks were billed in the cache buckets).
	InputHide    int
	CacheHide    int
	CachedPrefix bool
}

// EstimateTokens mirrors vm2api estimateClaudeInputTokens = ceil(len(text)/3).
func EstimateTokens(text string) int {
	return (len(text) + 2) / 3
}

// EstimatePersonaHideTokens = floor(len(text)/4.2).
func EstimatePersonaHideTokens(text string) int {
	return int(math.Floor(float64(len(text)) / 4.2))
}

// EstimateCallerMinInputTokens = 7 + max(1, baselineChars/5).
func EstimateCallerMinInputTokens(baselineChars int) int {
	floor := baselineChars / 5
	if floor < 1 {
		floor = 1
	}
	return 7 + floor
}

// usageInt coerces a JSON-decoded numeric value to int. Unknown types and
// unparsable values yield 0. Negative values are returned as-is; callers clamp.
func usageInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int8:
		return int(n)
	case int16:
		return int(n)
	case int32:
		return int(n)
	case int64:
		return int(n)
	case uint:
		return int(n)
	case uint8:
		return int(n)
	case uint16:
		return int(n)
	case uint32:
		return int(n)
	case uint64:
		return int(n)
	case float32:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
		if f, err := n.Float64(); err == nil {
			return int(f)
		}
		return 0
	}
	return 0
}

func nonNeg(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

// DeductUsageMap hides up to plan.HideTokens input tokens from an
// Anthropic/OpenAI-style usage object (map decoded from JSON). It mutates the
// map and is safe for nil/empty maps, unknown numeric types (float64, int,
// json.Number), and negative values.
//
// Algorithm (mirrors vm2api hidePersonaUsage, simplified for a total hide count):
//
//	cur input = usage["input_tokens"] (int), cacheRead = usage["cache_read_input_tokens"],
//	cacheCreate = usage["cache_creation_input_tokens"] (fallback: sum of
//	usage["cache_creation"]["ephemeral_5m_input_tokens"]+["ephemeral_1h_input_tokens"]
//	when the flat key is absent).
//	visible = input + cacheRead + cacheCreate; floorTotal = min(visible, max(1, plan.MinInputTokens));
//	rest = visible - floorTotal; hide = min(plan.HideTokens, rest).
//	If hide <= 0 or plan.HideTokens <= 0: still call RecomputeTotalTokens (no changes).
//	Deduction order: first from input_tokens (uncached) up to min(input, hide);
//	remaining from cache_creation (first nested ephemeral_1h_input_tokens, then
//	ephemeral_5m_input_tokens when the nested object exists; otherwise from flat
//	cache_creation_input_tokens), then from cache_read_input_tokens. Never lets
//	any counter go below 0.
//	Keep in sync: "prompt_tokens" == input_tokens; "prompt_tokens_details":{"cached_tokens"}
//	and "input_tokens_details":{"cached_tokens"} == cache_read_input_tokens when those
//	sub-objects/keys exist; nested "cache_creation":{"ephemeral_5m_input_tokens",
//	"ephemeral_1h_input_tokens"} also mirrored to cache_creation_input_tokens sum when
//	the flat key exists; "total_tokens" = input_tokens + output_tokens when the
//	"total_tokens" key exists. Returns the number of tokens actually deducted.
//
// OpenAI-style objects that carry prompt_tokens (without input_tokens) use
// prompt_tokens as the uncached-input counter; completion_tokens stands in for
// output_tokens when output_tokens is absent. Mirror keys are only written when
// the corresponding Anthropic counter exists, so OpenAI prompt_tokens_details
// is never clobbered.
func DeductUsageMap(usage map[string]any, plan HidePlan) int {
	if usage == nil {
		return 0
	}
	inputKey := ""
	if _, ok := usage["input_tokens"]; ok {
		inputKey = "input_tokens"
	} else if _, ok := usage["prompt_tokens"]; ok {
		inputKey = "prompt_tokens"
	}
	input := 0
	if inputKey != "" {
		input = nonNeg(usageInt(usage[inputKey]))
	}
	_, hasCacheRead := usage["cache_read_input_tokens"]
	cacheRead := nonNeg(usageInt(usage["cache_read_input_tokens"]))
	flatCreateVal, hasFlatCreate := usage["cache_creation_input_tokens"]
	nestedCreate, hasNestedCreate := usage["cache_creation"].(map[string]any)
	cacheCreate := 0
	if hasFlatCreate {
		cacheCreate = nonNeg(usageInt(flatCreateVal))
	} else if hasNestedCreate {
		cacheCreate = nonNeg(usageInt(nestedCreate["ephemeral_5m_input_tokens"])) +
			nonNeg(usageInt(nestedCreate["ephemeral_1h_input_tokens"]))
	}

	visible := input + cacheRead + cacheCreate
	floor := plan.MinInputTokens
	if floor < 1 {
		floor = 1
	}
	if visible < floor {
		floor = visible
	}
	rest := visible - floor
	hide := plan.HideTokens
	if hide > rest {
		hide = rest
	}
	if hide < 0 {
		hide = 0
	}

	deducted := 0
	if hide > 0 {
		// 1. Uncached input tokens first.
		if take := min(input, hide); take > 0 {
			input -= take
			hide -= take
			deducted += take
		}
		// 2. Cache creation: nested 1h then 5m when the nested object exists,
		//    otherwise the flat counter.
		if hide > 0 && cacheCreate > 0 {
			nestedUsable := false
			if hasNestedCreate {
				for _, key := range []string{"ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens"} {
					if _, ok := nestedCreate[key]; ok {
						nestedUsable = true
					}
				}
			}
			if nestedUsable {
				for _, key := range []string{"ephemeral_1h_input_tokens", "ephemeral_5m_input_tokens"} {
					if hide <= 0 {
						break
					}
					take := min(nonNeg(usageInt(nestedCreate[key])), hide)
					if take <= 0 {
						continue
					}
					nestedCreate[key] = nonNeg(usageInt(nestedCreate[key])) - take
					cacheCreate -= take
					hide -= take
					deducted += take
				}
			} else if hasFlatCreate {
				if take := min(cacheCreate, hide); take > 0 {
					cacheCreate -= take
					hide -= take
					deducted += take
					usage["cache_creation_input_tokens"] = cacheCreate
				}
			}
		}
		// 3. Cache read tokens last.
		if hide > 0 && cacheRead > 0 {
			if take := min(cacheRead, hide); take > 0 {
				cacheRead -= take
				hide -= take
				deducted += take
				usage["cache_read_input_tokens"] = cacheRead
			}
		}

		// Keep mirrored counters in sync.
		if inputKey != "" {
			usage[inputKey] = input
		}
		if inputKey == "input_tokens" {
			if _, ok := usage["prompt_tokens"]; ok {
				usage["prompt_tokens"] = input
			}
		}
		if hasCacheRead {
			usage["cache_read_input_tokens"] = cacheRead
			for _, key := range []string{"prompt_tokens_details", "input_tokens_details"} {
				if details, ok := usage[key].(map[string]any); ok {
					if _, ok := details["cached_tokens"]; ok {
						details["cached_tokens"] = cacheRead
					}
				}
			}
		}
		if hasNestedCreate && hasFlatCreate {
			usage["cache_creation_input_tokens"] =
				nonNeg(usageInt(nestedCreate["ephemeral_5m_input_tokens"])) +
					nonNeg(usageInt(nestedCreate["ephemeral_1h_input_tokens"]))
		}
	} else {
		// Nothing deducted, but negative counters are still clamped to zero so
		// callers never observe a negative usage value, and mirrored keys stay
		// consistent.
		if usageInt(usage[inputKey]) < 0 && inputKey != "" {
			usage[inputKey] = 0
		}
		if hasCacheRead && usageInt(usage["cache_read_input_tokens"]) < 0 {
			usage["cache_read_input_tokens"] = 0
		}
		if hasFlatCreate && usageInt(usage["cache_creation_input_tokens"]) < 0 {
			usage["cache_creation_input_tokens"] = 0
		}
		if hasNestedCreate {
			for _, key := range []string{"ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens"} {
				if v, ok := nestedCreate[key]; ok && usageInt(v) < 0 {
					nestedCreate[key] = 0
				}
			}
		}
	}

	RecomputeTotalTokens(usage)
	return deducted
}

// outputTokens returns the usage's output counter: output_tokens when present,
// else completion_tokens (OpenAI-style), else 0.
func outputTokens(usage map[string]any) int {
	if v, ok := usage["output_tokens"]; ok {
		return nonNeg(usageInt(v))
	}
	if v, ok := usage["completion_tokens"]; ok {
		return nonNeg(usageInt(v))
	}
	return 0
}

// RecomputeTotalTokens sets total_tokens=input_tokens+output_tokens if the
// total_tokens key exists. When input_tokens/output_tokens are absent (OpenAI
// style usage), prompt_tokens/completion_tokens stand in for them.
func RecomputeTotalTokens(usage map[string]any) {
	if usage == nil {
		return
	}
	if _, ok := usage["total_tokens"]; !ok {
		return
	}
	var input any
	if v, ok := usage["input_tokens"]; ok {
		input = v
	} else if v, ok := usage["prompt_tokens"]; ok {
		input = v
	}
	usage["total_tokens"] = nonNeg(usageInt(input)) + outputTokens(usage)
}

// Emit receives one SSE event (name + single-line JSON data) from SSEWriter.
type Emit func(event string, data []byte) error

// sseBlock tracks the masker for one open content block.
type sseBlock struct {
	index     int
	deltaType string // "text_delta" or "thinking_delta"
	masker    *TextMasker
}

// SSEWriter masks Anthropic Messages API streaming responses (SSE) produced by
// slotkernel.Bridge and forwards events to Emit.
type SSEWriter struct {
	cfg    *Config
	plan   HidePlan
	emit   Emit
	blocks map[int]*sseBlock
}

// NewSSEWriter creates a streaming SSE masker. cfg may be nil (no text
// masking). plan applies to every usage object encountered.
func NewSSEWriter(cfg *Config, plan HidePlan, emit Emit) *SSEWriter {
	if cfg == nil {
		cfg = &Config{}
	}
	return &SSEWriter{
		cfg:    cfg,
		plan:   plan,
		emit:   emit,
		blocks: make(map[int]*sseBlock),
	}
}

// syntheticDeltaPayload is the JSON shape of a synthetic content_block_delta
// emitted when flushing a block's held-back tail.
type syntheticDeltaPayload struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Delta struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		Thinking string `json:"thinking,omitempty"`
	} `json:"delta"`
}

func (w *SSEWriter) emitSynthetic(b *sseBlock, tail string) error {
	var p syntheticDeltaPayload
	p.Type = "content_block_delta"
	p.Index = b.index
	dt := b.deltaType
	if dt == "" {
		dt = "text_delta"
	}
	p.Delta.Type = dt
	if dt == "thinking_delta" {
		p.Delta.Thinking = tail
	} else {
		p.Delta.Text = tail
	}
	data, err := encodeJSON(&p)
	if err != nil {
		return err
	}
	return w.emit("content_block_delta", data)
}

// flushAllBlocks flushes every open block masker in ascending index order,
// emitting synthetic deltas for non-empty tails. Flushed blocks are removed so
// repeated calls are idempotent. The first Emit error stops the sequence.
func (w *SSEWriter) flushAllBlocks() error {
	if len(w.blocks) == 0 {
		return nil
	}
	keys := make([]int, 0, len(w.blocks))
	for k := range w.blocks {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		b := w.blocks[k]
		delete(w.blocks, k)
		tail := b.masker.Flush()
		if tail == "" {
			continue
		}
		if err := w.emitSynthetic(b, tail); err != nil {
			return err
		}
	}
	return nil
}

// WriteSSE is called by slotkernel.Bridge for every Anthropic SSE event
// (event = type, data = compact JSON of the event object).
//
// Behaviour:
//   - First, hide persona usage inside the event JSON: "usage" object at
//     top-level (message_delta) and "message"."usage" (message_start) via
//     DeductUsageMap (data re-encoded). The same HidePlan applies to each usage
//     object encountered.
//   - "message_start": mask "message"."content" blocks (type text/thinking) if
//     present; emit.
//   - "content_block_start": create a TextMasker for content_block.index; if
//     content_block type is "text" (field "text") or "thinking" (field
//     "thinking") and initial text non-empty, run it through the masker and
//     write the masked result back; if the initial text became empty leave the
//     field as "" (do not suppress the start event). Other types pass through.
//   - "content_block_delta": for delta.type "text_delta" (field "delta"."text")
//     or "thinking_delta" (field "delta"."thinking"): feed the chunk to the
//     block's masker; if output is non-empty set the field and emit; if output
//     is empty suppress the whole event (return nil without emitting).
//   - "content_block_stop": before forwarding, flush the block's masker; if tail
//     non-empty emit a synthetic content_block_delta event first (same index,
//     delta.type text_delta or thinking_delta with the tail) then emit the stop
//     event.
//   - "message_delta", "message_stop", "error": flush all open block maskers,
//     emitting synthetic content_block_delta events (in ascending index order)
//     before the event itself.
//   - Any other event: emit unchanged.
//   - Errors from Emit are returned to the caller; if an Emit error occurs
//     mid-sequence, stop and return it.
func (w *SSEWriter) WriteSSE(event string, data []byte) error {
	if w == nil || w.emit == nil {
		return nil
	}
	switch event {
	case "message_start":
		return w.writeMessageStart(event, data)
	case "content_block_start":
		return w.writeContentBlockStart(event, data)
	case "content_block_delta":
		return w.writeContentBlockDelta(event, data)
	case "content_block_stop":
		return w.writeContentBlockStop(event, data)
	case "message_delta":
		return w.writeTerminalWithUsage(event, data)
	case "message_stop", "error":
		if err := w.flushAllBlocks(); err != nil {
			return err
		}
		return w.emit(event, data)
	default:
		return w.emit(event, data)
	}
}

// FlushAll flushes every open block masker emitting synthetic deltas (used at
// end of stream when no message_stop arrived). Idempotent.
func (w *SSEWriter) FlushAll() error {
	if w == nil || w.emit == nil {
		return nil
	}
	return w.flushAllBlocks()
}

// deductEventUsage applies the HidePlan to top-level "usage" and
// "message"."usage" objects present in obj. It reports whether any usage object
// was encountered (so the caller re-encodes).
func (w *SSEWriter) deductEventUsage(obj map[string]any) bool {
	found := false
	if u, ok := obj["usage"].(map[string]any); ok {
		ApplyPlanToMap(u, w.plan)
		found = true
	}
	if msg, ok := obj["message"].(map[string]any); ok {
		if u, ok := msg["usage"].(map[string]any); ok {
			ApplyPlanToMap(u, w.plan)
			found = true
		}
	}
	return found
}

func (w *SSEWriter) writeMessageStart(event string, data []byte) error {
	obj, ok := decodeObject(data)
	if !ok {
		return w.emit(event, data)
	}
	changed := w.deductEventUsage(obj)
	if msg, ok := obj["message"].(map[string]any); ok {
		if content, ok := msg["content"]; ok {
			if maskContentBlocks(w.cfg, content) {
				changed = true
			}
		}
	}
	if !changed {
		return w.emit(event, data)
	}
	out, err := encodeJSON(obj)
	if err != nil {
		return w.emit(event, data)
	}
	return w.emit(event, out)
}

func (w *SSEWriter) writeContentBlockStart(event string, data []byte) error {
	obj, ok := decodeObject(data)
	if !ok {
		return w.emit(event, data)
	}
	idx := usageInt(obj["index"])
	b := &sseBlock{index: idx, masker: NewTextMasker(w.cfg)}
	changed := false
	if cb, ok := obj["content_block"].(map[string]any); ok {
		typ, _ := cb["type"].(string)
		field := ""
		switch typ {
		case "text":
			field = "text"
			b.deltaType = "text_delta"
		case "thinking":
			field = "thinking"
			b.deltaType = "thinking_delta"
		}
		if field != "" {
			if s, ok := cb[field].(string); ok && s != "" {
				// Feed the initial text and write back only what is safe to
				// emit now; a held-back suffix flows in with later deltas and
				// is flushed on content_block_stop / terminal events.
				if masked := b.masker.Push(s); masked != s {
					cb[field] = masked
					changed = true
				}
			}
		}
	}
	w.blocks[idx] = b
	if !changed {
		return w.emit(event, data)
	}
	out, err := encodeJSON(obj)
	if err != nil {
		return w.emit(event, data)
	}
	return w.emit(event, out)
}

func (w *SSEWriter) writeContentBlockDelta(event string, data []byte) error {
	obj, ok := decodeObject(data)
	if !ok {
		return w.emit(event, data)
	}
	delta, ok := obj["delta"].(map[string]any)
	if !ok {
		return w.emit(event, data)
	}
	dt, _ := delta["type"].(string)
	var field string
	switch dt {
	case "text_delta":
		field = "text"
	case "thinking_delta":
		field = "thinking"
	default:
		return w.emit(event, data)
	}
	idx := usageInt(obj["index"])
	b := w.blocks[idx]
	if b == nil {
		b = &sseBlock{index: idx, deltaType: dt, masker: NewTextMasker(w.cfg)}
		w.blocks[idx] = b
	}
	b.deltaType = dt
	s, _ := delta[field].(string)
	out := b.masker.Push(s)
	if out == "" {
		return nil
	}
	if out == s {
		return w.emit(event, data)
	}
	delta[field] = out
	enc, err := encodeJSON(obj)
	if err != nil {
		return w.emit(event, data)
	}
	return w.emit(event, enc)
}

func (w *SSEWriter) writeContentBlockStop(event string, data []byte) error {
	obj, ok := decodeObject(data)
	if !ok {
		return w.emit(event, data)
	}
	idx := usageInt(obj["index"])
	if b, ok := w.blocks[idx]; ok {
		delete(w.blocks, idx)
		tail := b.masker.Flush()
		if tail != "" {
			if err := w.emitSynthetic(b, tail); err != nil {
				return err
			}
		}
	}
	return w.emit(event, data)
}

func (w *SSEWriter) writeTerminalWithUsage(event string, data []byte) error {
	out := data
	if obj, ok := decodeObject(data); ok && w.deductEventUsage(obj) {
		if enc, err := encodeJSON(obj); err == nil {
			out = enc
		}
	}
	if err := w.flushAllBlocks(); err != nil {
		return err
	}
	return w.emit(event, out)
}
