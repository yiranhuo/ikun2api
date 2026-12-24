package personamask

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// ---- helpers ----

const (
	tgtA = "PERSONA_EXACT_123"                                         // 17 bytes
	tgtB = "You are Claude Code."                                      // 19 bytes
	tgtC = "You are Claude Code, Anthropic's official CLI for Claude." // 61 bytes
)

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func maskViaChunks(m *TextMasker, chunks []string) string {
	var sb strings.Builder
	for _, c := range chunks {
		sb.WriteString(m.Push(c))
	}
	sb.WriteString(m.Flush())
	return sb.String()
}

// ---- BuildConfig ----

func TestBuildConfigBasic(t *testing.T) {
	cfg := BuildConfig([]string{
		"short",
		"0123456789ab",           // exactly 12 -> kept
		"0123456789a",            // 11 -> dropped
		"with\rcarriage\rreturn", // CR removed, 19 bytes kept
	}, false, "")
	if cfg == nil {
		t.Fatal("nil cfg")
	}
	if len(cfg.Targets) != 2 {
		t.Fatalf("want 2 targets, got %d: %q", len(cfg.Targets), cfg.Targets)
	}
	// sorted longest-first
	if len(cfg.Targets[0]) < len(cfg.Targets[1]) {
		t.Fatalf("not longest-first: %q", cfg.Targets)
	}
	for _, tg := range cfg.Targets {
		if strings.ContainsRune(tg, '\r') {
			t.Fatalf("target still has CR: %q", tg)
		}
	}
	if cfg.Billing || cfg.Replacement != "" {
		t.Fatalf("unexpected flags: %+v", cfg)
	}
}

func TestBuildConfigDedupAndSort(t *testing.T) {
	cfg := BuildConfig([]string{tgtA, tgtB, tgtA, tgtB}, false, "")
	if len(cfg.Targets) != 2 {
		t.Fatalf("dedup failed: %q", cfg.Targets)
	}
	if cfg.Targets[0] != tgtC[:0]+string(cfg.Targets[0]) {
		t.Fatal("noop")
	}
	if len(cfg.Targets[0]) < len(cfg.Targets[1]) {
		t.Fatalf("not longest-first: %q", cfg.Targets)
	}
}

func TestBuildConfigParagraphs(t *testing.T) {
	para1 := strings.Repeat("A", 60)
	para2 := strings.Repeat("B", 61)
	short := strings.Repeat("C", 40)
	target := para1 + "\n\n" + para2 + "\n\n" + short
	cfg := BuildConfig([]string{target}, false, "")
	// target itself + para1 + para2 (short dropped)
	if len(cfg.Targets) != 3 {
		t.Fatalf("want 3 targets (whole + 2 paragraphs), got %d: %q", len(cfg.Targets), cfg.Targets)
	}
	has := func(s string) bool {
		for _, tg := range cfg.Targets {
			if tg == s {
				return true
			}
		}
		return false
	}
	if !has(para1) || !has(para2) {
		t.Fatalf("missing paragraph targets: %q", cfg.Targets)
	}
	if has(short) {
		t.Fatalf("short paragraph must not become a target")
	}
	if len(cfg.Targets) != 3 {
		t.Fatalf("unexpected target count: %d", len(cfg.Targets))
	}
	// longest first
	for i := 1; i < len(cfg.Targets); i++ {
		if len(cfg.Targets[i-1]) < len(cfg.Targets[i]) {
			t.Fatalf("not sorted longest-first: %v", cfg.Targets)
		}
	}
}

func TestBuildConfigNoParagraphSplitWithoutNewline(t *testing.T) {
	// A target with no "\n" is never split even if it's just one long text.
	cfg := BuildConfig([]string{strings.Repeat("X", 100)}, false, "")
	if len(cfg.Targets) != 1 {
		t.Fatalf("want 1 target, got %d", len(cfg.Targets))
	}
}

func TestBuildConfigCap512(t *testing.T) {
	targets := make([]string, 0, 800)
	for i := 0; i < 800; i++ {
		// unique 12+ byte strings
		targets = append(targets, strings.Repeat(string(rune('a'+i%26)), 10)+strings.Repeat("z", i%5)+string(rune('A'+i/26%26))+string(rune('0'+i%10))+"abcdef")
	}
	cfg := BuildConfig(targets, false, "")
	if len(cfg.Targets) != 512 {
		t.Fatalf("want cap 512, got %d", len(cfg.Targets))
	}
	seen := map[string]bool{}
	for _, tg := range cfg.Targets {
		if seen[tg] {
			t.Fatalf("duplicate target after cap: %q", tg)
		}
		seen[tg] = true
	}
}

func TestBuildConfigNeverNil(t *testing.T) {
	if BuildConfig(nil, false, "") == nil {
		t.Fatal("nil")
	}
}

func TestConfigEmpty(t *testing.T) {
	var nilCfg *Config
	if !nilCfg.Empty() {
		t.Fatal("nil cfg should be empty")
	}
	if !(&Config{}).Empty() {
		t.Fatal("empty cfg should be empty")
	}
	if (&Config{Billing: true}).Empty() {
		t.Fatal("billing cfg should not be empty")
	}
	if BuildConfig(nil, false, "").Empty() != true {
		t.Fatal("BuildConfig(nil) should be empty")
	}
	if BuildConfig([]string{tgtA}, false, "").Empty() {
		t.Fatal("cfg with targets should not be empty")
	}
}

// ---- MaskText & chunk boundaries ----

func TestMaskTextOneShot(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	in := "hello " + tgtA + " world"
	got := MaskText(cfg, in)
	want := "hello  world"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if MaskText(nil, in) != in {
		t.Fatal("nil cfg should pass through")
	}
	if MaskText(&Config{}, in) != in {
		t.Fatal("empty cfg should pass through")
	}
}

func TestChunkBoundaryEveryPosition(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	cases := []string{
		"prefix " + tgtA + " suffix",
		tgtA,
		tgtA + tgtA,
		"x" + tgtA + tgtA + "y",
		"hello world",
		"nothing to hide here",
		"part-persona " + tgtA[:8],
	}
	for _, in := range cases {
		want := MaskText(cfg, in)
		for cut := 0; cut <= len(in); cut++ {
			m := NewTextMasker(cfg)
			got := m.Push(in[:cut]) + m.Push(in[cut:]) + m.Flush()
			if got != want {
				t.Fatalf("in=%q cut=%d: got %q want %q", in, cut, got, want)
			}
			if got := maskViaChunks(NewTextMasker(cfg), []string{in[:cut], in[cut:]}); got != want {
				t.Fatalf("chunks helper cut=%d got %q want %q", cut, got, want)
			}
		}
		// byte-by-byte
		chunks := make([]string, 0, len(in))
		for i := 0; i < len(in); i++ {
			chunks = append(chunks, in[i:i+1])
		}
		if got := maskViaChunks(NewTextMasker(cfg), chunks); got != want {
			t.Fatalf("byte-by-byte in=%q got %q want %q", in, got, want)
		}
	}
}

func TestChunkBoundaryEveryPositionMultiTarget(t *testing.T) {
	cfg := BuildConfig([]string{tgtA, tgtB, tgtC}, false, "")
	in := "A " + tgtB + " B " + tgtA + " C " + tgtC
	want := MaskText(cfg, in)
	for cut := 0; cut <= len(in); cut++ {
		m := NewTextMasker(cfg)
		got := m.Push(in[:cut]) + m.Push(in[cut:]) + m.Flush()
		if got != want {
			t.Fatalf("cut=%d got %q want %q", cut, got, want)
		}
	}
}

func TestChunkBoundaryEveryPositionWithReplacement(t *testing.T) {
	cfg := BuildConfig([]string{tgtA, tgtB}, false, "[X]")
	in := "lead " + tgtB + "  mid " + tgtA + "  tail"
	want := MaskText(cfg, in)
	for cut := 0; cut <= len(in); cut++ {
		m := NewTextMasker(cfg)
		got := m.Push(in[:cut]) + m.Push(in[cut:]) + m.Flush()
		if got != want {
			t.Fatalf("cut=%d got %q want %q", cut, got, want)
		}
	}
}

func TestPendingAndFlush(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	m := NewTextMasker(cfg)
	if m.Pending() {
		t.Fatal("fresh masker should not be pending")
	}
	if out := m.Push("hello " + tgtA[:5]); out != "hello " {
		t.Fatalf("got %q", out)
	}
	if !m.Pending() {
		t.Fatal("expected pending suffix")
	}
	rest := m.Flush()
	if rest != tgtA[:5] {
		t.Fatalf("flush got %q want %q", rest, tgtA[:5])
	}
	if m.Pending() {
		t.Fatal("flush should clear pending")
	}
	if m.Flush() != "" {
		t.Fatal("second flush should be empty")
	}
}

func TestLongestFirst(t *testing.T) {
	// tgtC starts with tgtB; when tgtC present the whole thing must be masked.
	cfg := BuildConfig([]string{tgtB, tgtC}, false, "")
	if len(cfg.Targets) != 2 || cfg.Targets[0] != tgtC {
		t.Fatalf("not longest-first: %q", cfg.Targets)
	}
	in := "x " + tgtC + " y"
	got := MaskText(cfg, in)
	if strings.Contains(got, "official CLI") || strings.Contains(got, tgtB) {
		t.Fatalf("longest target not masked first: %q", got)
	}
	if got != "x  y" {
		t.Fatalf("got %q", got)
	}
	// When only the shorter is present it still masks.
	if got := MaskText(cfg, "x "+tgtB+" y"); got != "x  y" {
		t.Fatalf("short target: %q", got)
	}
}

func TestOverlappingAndDuplicateTargets(t *testing.T) {
	cfg := BuildConfig([]string{tgtA, tgtA, "PERSONA_EXACT", tgtA, "PERSONA_EXACT_123_EXTRA"}, false, "")
	// duplicates removed
	seen := map[string]int{}
	for _, tg := range cfg.Targets {
		seen[tg]++
	}
	for tg, n := range seen {
		if n != 1 {
			t.Fatalf("duplicate %q x%d", tg, n)
		}
	}
	in := "a " + "PERSONA_EXACT_123_EXTRA" + " b"
	got := MaskText(cfg, in)
	if got != "a  b" {
		t.Fatalf("got %q", got)
	}
	// duplicate targets supplied directly to the masker must still work.
	m := NewTextMasker(&Config{Targets: []string{tgtA, tgtA}})
	if got := m.Push(in) + m.Flush(); strings.Contains(got, tgtA) {
		t.Fatalf("duplicate direct target not masked: %q", got)
	}
}

func TestConsecutiveMatches(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	in := tgtA + tgtA + "x" + tgtA
	if got := MaskText(cfg, in); got != "x" {
		t.Fatalf("got %q", got)
	}
	// across chunks
	chunks := []string{tgtA[:5], tgtA[5:], tgtA[:8], tgtA[8:], "x", tgtA[:1], tgtA[1:]}
	if got := maskViaChunks(NewTextMasker(cfg), chunks); got != "x" {
		t.Fatalf("chunked got %q", got)
	}
}

func TestConsecutiveMatchesWithReplacementWhitespaceSkip(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "[R]")
	in := tgtA + "   " + tgtA + "\n\n" + tgtA + " end"
	got := MaskText(cfg, in)
	want := "[R][R][R]end"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	// across chunk boundaries where the whitespace itself is split
	for cut := 0; cut <= len(in); cut++ {
		m := NewTextMasker(cfg)
		g := m.Push(in[:cut]) + m.Push(in[cut:]) + m.Flush()
		if g != want {
			t.Fatalf("cut=%d got %q want %q", cut, g, want)
		}
	}
}

func TestReplacementEmptyKeepsWhitespace(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	in := "Hello " + tgtA + " world"
	if got := MaskText(cfg, in); got != "Hello  world" {
		t.Fatalf("got %q want %q", got, "Hello  world")
	}
	// also across chunks
	m := NewTextMasker(cfg)
	got := m.Push("Hello "+tgtA[:4]) + m.Push(tgtA[4:]+" world") + m.Flush()
	if got != "Hello  world" {
		t.Fatalf("chunked got %q", got)
	}
}

func TestReplacementWhitespaceSkipAcrossChunks(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "[R]")
	m := NewTextMasker(cfg)
	var sb strings.Builder
	sb.WriteString(m.Push("Hello " + tgtA))
	sb.WriteString(m.Push("   \n"))
	sb.WriteString(m.Push("  world"))
	sb.WriteString(m.Flush())
	if got := sb.String(); got != "Hello [R]world" {
		t.Fatalf("got %q want %q", got, "Hello [R]world")
	}
}

func TestReplacementPrefixTextHeldThenEmitted(t *testing.T) {
	// Text that is a prefix of a target but never completes must be emitted on flush.
	cfg := BuildConfig([]string{tgtA}, false, "")
	m := NewTextMasker(cfg)
	out := m.Push("abc " + tgtA[:6])
	if out != "abc " {
		t.Fatalf("got %q", out)
	}
	if rest := m.Flush(); rest != tgtA[:6] {
		t.Fatalf("flush got %q", rest)
	}
}

func TestNilConfigMasker(t *testing.T) {
	m := NewTextMasker(nil)
	if got := m.Push("hello world") + m.Flush(); got != "hello world" {
		t.Fatalf("got %q", got)
	}
	if m.Pending() {
		t.Fatal("nil cfg masker should not hold text")
	}
	var nm *TextMasker
	if nm.Push("abc") != "abc" {
		t.Fatal("nil masker Push")
	}
	if nm.Flush() != "" || nm.Pending() {
		t.Fatal("nil masker Flush/Pending")
	}
}

// ---- billing ----

func TestBillingLineAcrossChunks(t *testing.T) {
	cfg := BuildConfig(nil, true, "")
	in := "before\nx-anthropic-billing-header: cc_version=2.1.353; cch=abcde;\nafter"
	got := MaskText(cfg, in)
	want := "before\n\nafter"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	for cut := 0; cut <= len(in); cut++ {
		m := NewTextMasker(cfg)
		g := m.Push(in[:cut]) + m.Push(in[cut:]) + m.Flush()
		if g != want {
			t.Fatalf("cut=%d got %q want %q", cut, g, want)
		}
	}
}

func TestBillingCaseInsensitive(t *testing.T) {
	cfg := BuildConfig(nil, true, "")
	in := "a\nX-Anthropic-Billing-Header: foo bar\nb"
	if got := MaskText(cfg, in); got != "a\n\nb" {
		t.Fatalf("got %q", got)
	}
	// partially different case across chunk boundary
	m := NewTextMasker(cfg)
	g := m.Push("a\nX-ANTHROPIC-") + m.Push("BILLING-HEADER: xyz\nb") + m.Flush()
	if g != "a\n\nb" {
		t.Fatalf("chunked got %q", g)
	}
}

func TestBillingWithoutNewlineAtFlush(t *testing.T) {
	cfg := BuildConfig(nil, true, "")
	m := NewTextMasker(cfg)
	if out := m.Push("x-anthropic-billing-header: cc_version=2.1.353"); out != "" {
		t.Fatalf("expected hold, got %q", out)
	}
	if !m.Pending() {
		t.Fatal("billing should be pending without newline")
	}
	if rest := m.Flush(); rest != "" {
		t.Fatalf("flush should drop billing to end, got %q", rest)
	}
	if m.Flush() != "" {
		t.Fatal("second flush")
	}
}

func TestBillingWithoutNewlineAndTrailingText(t *testing.T) {
	cfg := BuildConfig(nil, true, "")
	// No newline at all: everything after the header on the same line goes.
	in := "x-anthropic-billing-header: cc_version=2.1.353; cc_entrypoint=cli;"
	if got := MaskText(cfg, in); got != "" {
		t.Fatalf("got %q", got)
	}
	// Previous line kept.
	in2 := "keep this\n" + in
	if got := MaskText(cfg, in2); got != "keep this\n" {
		t.Fatalf("got %q", got)
	}
}

func TestBillingNotMatchingSimilarPrefix(t *testing.T) {
	cfg := BuildConfig(nil, true, "")
	in := "x-anthropic-billing-headers are fine"
	if got := MaskText(cfg, in); got != in {
		t.Fatalf("got %q want %q", got, in)
	}
	// 'x' prefix that diverges
	in = "x-anthropic-billing-headeX: nope"
	if got := MaskText(cfg, in); got != in {
		t.Fatalf("got %q want %q", got, in)
	}
}

func TestBillingWithNextTargetSameLine(t *testing.T) {
	// After the billing line is dropped (including its newline), the following
	// line can still be an exact target.
	cfg := BuildConfig([]string{tgtA}, true, "")
	in := "x-anthropic-billing-header: junk\n" + tgtA + "\nrest"
	if got := MaskText(cfg, in); got != "\n\nrest" {
		t.Fatalf("got %q want %q", got, "\n\nrest")
	}
}

func TestBillingWithReplacementWhitespaceSkip(t *testing.T) {
	cfg := BuildConfig(nil, true, "[R]")
	// The newline is not part of the consumed billing match; replacement is
	// emitted and whitespace after match skipped.
	in := "x-anthropic-billing-header: junk   \n  next line"
	got := MaskText(cfg, in)
	if !strings.HasPrefix(got, "[R]") {
		t.Fatalf("expected replacement first, got %q", got)
	}
	if strings.Contains(got, "junk") {
		t.Fatalf("billing content leaked: %q", got)
	}
}

func TestBillingExactTargetOrdering(t *testing.T) {
	// An exact target beginning with a billing-active prefix is matched as the
	// exact target first.
	exact := "x-anthropic-billing-header:EXACT"
	cfg := BuildConfig([]string{exact}, true, "")
	in := "a " + exact + " b\nx-anthropic-billing-header: other\nc"
	got := MaskText(cfg, in)
	// The exact target gets dropped (exact rule); the billing line on line 2
	// gets dropped too (billing rule) — both leave nothing where their
	// content was. Exact target stopping at end-of-target means " b" stays.
	if !strings.Contains(got, "a  b") {
		t.Fatalf("exact target ordering: got %q", got)
	}
	if strings.Contains(got, "other") {
		t.Fatalf("billing line 2 leaked: %q", got)
	}
}

// ---- force flush cap ----

func TestForceFlushOversizedBillingLine(t *testing.T) {
	cfg := BuildConfig(nil, true, "")
	m := NewTextMasker(cfg)
	head := "x-anthropic-billing-header: "
	body := strings.Repeat("Z", maxBufferBytes+4096)
	out := m.Push(head + body)
	// The confirmed match head was force-flushed: nothing retained beyond cap.
	if len(m.buf) > maxBufferBytes {
		t.Fatalf("buffer not bounded: %d", len(m.buf))
	}
	if strings.Contains(out, "Z") {
		t.Fatalf("billing content leaked after force flush: %d bytes", len(out))
	}
	// Complete the line later.
	rest := m.Push(body[:100]) + m.Push("\nnext\n") + m.Flush()
	all := out + rest
	if strings.Contains(all, "Z") {
		t.Fatalf("billing content leaked: %d bytes", len(all))
	}
	if !strings.Contains(all, "next") {
		t.Fatalf("text after billing line lost: %q", all)
	}
}

func TestForceFlushOversizedBillingWithReplacement(t *testing.T) {
	cfg := BuildConfig(nil, true, "[R]")
	m := NewTextMasker(cfg)
	out := m.Push("x-anthropic-billing-header: " + strings.Repeat("Z", maxBufferBytes+8192))
	if out != "[R]" {
		t.Fatalf("expected single replacement, got %q", out)
	}
	rest := m.Push(strings.Repeat("Z", 1000)+"\nafter\n") + m.Flush()
	if strings.Contains(rest, "Z") || strings.Contains(rest, "[R]") {
		t.Fatalf("leak or duplicate replacement: %q", rest)
	}
	if !strings.Contains(rest, "after") {
		t.Fatalf("text after billing lost: %q", rest)
	}
}

func TestForceFlushLargePlainTextNoLoss(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	in := strings.Repeat("hello world ", 10000)
	if len(in) <= maxBufferBytes {
		t.Fatalf("test input too small: %d", len(in))
	}
	m := NewTextMasker(cfg)
	out := m.Push(in) + m.Flush()
	if out != in {
		t.Fatalf("plain text changed: got %d bytes want %d", len(out), len(in))
	}
}

func TestForceFlushLargeUTF8NoRuneSplit(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	in := strings.Repeat("你好世界", 8000) // 12 bytes * 8000 = 96KB
	if len(in) <= maxBufferBytes {
		t.Fatalf("test input too small")
	}
	m := NewTextMasker(cfg)
	out := m.Push(in) + m.Flush()
	if out != in {
		t.Fatalf("utf8 text changed: got %d bytes want %d", len(out), len(in))
	}
	if !utf8.ValidString(out) {
		t.Fatal("emitted output is not valid UTF-8")
	}
}

func TestForceFlushUTF8BillingContent(t *testing.T) {
	cfg := BuildConfig(nil, true, "")
	m := NewTextMasker(cfg)
	in := "x-anthropic-billing-header: " + strings.Repeat("中文内容", 10000) + "\nnext"
	out := m.Push(in[:len(in)-10]) + m.Push(in[len(in)-10:]) + m.Flush()
	if strings.Contains(out, "中") || strings.Contains(out, "文") {
		t.Fatalf("billing utf8 content leaked")
	}
	if !strings.Contains(out, "next") {
		t.Fatalf("text after billing lost: %q", out)
	}
}

func TestForceFlushTargetAfterLargePrefix(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	in := strings.Repeat("a", 70000) + tgtA + " tail"
	m := NewTextMasker(cfg)
	out := m.Push(in) + m.Flush()
	if strings.Contains(out, tgtA) {
		t.Fatalf("target not masked after large prefix")
	}
	want := strings.Repeat("a", 70000) + " tail"
	if out != want {
		t.Fatalf("got len %d want %d", len(out), len(want))
	}
}

// ---- MaskResponseBody ----

func TestMaskResponseBodyTextThinking(t *testing.T) {
	cfg := BuildConfig([]string{tgtA, tgtC}, false, "")
	body := []byte(`{
		"id":"msg_1","type":"message","role":"assistant",
		"content":[
			{"type":"text","text":"Hello ` + tgtA + ` world"},
			{"type":"thinking","thinking":"think ` + tgtA + ` done","text":"extra ` + tgtA + ` field"},
			{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"echo ` + tgtA + `"}},
			{"type":"text","text":"` + tgtC + `"}
		],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":100,"output_tokens":10}
	}`)
	out := MaskResponseBody(cfg, body)
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output not valid JSON: %v", err)
	}
	content := got["content"].([]any)
	b0 := content[0].(map[string]any)
	if b0["text"] != "Hello  world" {
		t.Fatalf("text block: %q", b0["text"])
	}
	b1 := content[1].(map[string]any)
	if b1["thinking"] != "think  done" {
		t.Fatalf("thinking block: %q", b1["thinking"])
	}
	if b1["text"] != "extra  field" {
		t.Fatalf("thinking block text field: %q", b1["text"])
	}
	b2 := content[2].(map[string]any)
	if b2["type"] != "tool_use" || !strings.Contains(b2["input"].(map[string]any)["command"].(string), tgtA) {
		t.Fatalf("tool_use block must stay untouched: %v", b2)
	}
	b3 := content[3].(map[string]any)
	if strings.Contains(b3["text"].(string), "official CLI") {
		t.Fatalf("whole target not masked: %q", b3["text"])
	}
	if got["stop_reason"] != "end_turn" {
		t.Fatalf("other top-level fields changed: %v", got["stop_reason"])
	}
	usage := got["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 100 || usage["output_tokens"].(float64) != 10 {
		t.Fatalf("usage changed: %v", usage)
	}
	if !strings.Contains(string(out), `"id":"msg_1"`) {
		t.Fatalf("id not preserved: %s", out)
	}
}

func TestMaskResponseBodyMessageEnvelope(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	body := []byte(`{"type":"message_start","message":{"id":"m","content":[{"type":"text","text":"x ` + tgtA + ` y"},{"type":"thinking","thinking":"` + tgtA + `"}],"usage":{"input_tokens":5}}}`)
	out := MaskResponseBody(cfg, body)
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	msg := got["message"].(map[string]any)
	c := msg["content"].([]any)
	if c[0].(map[string]any)["text"] != "x  y" {
		t.Fatalf("envelope text: %v", c[0])
	}
	if c[1].(map[string]any)["thinking"] != "" {
		t.Fatalf("envelope thinking: %v", c[1])
	}
	if msg["usage"].(map[string]any)["input_tokens"].(float64) != 5 {
		t.Fatalf("usage changed: %v", msg["usage"])
	}
}

func TestMaskResponseBodyPreservesLargeIntegerPrecision(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	body := []byte(`{"content":[{"type":"text","text":"` + tgtA + `"}],"id_big":1234567890123456789,"tiny":0.0000001}`)
	out := MaskResponseBody(cfg, body)
	if !strings.Contains(string(out), `1234567890123456789`) {
		t.Fatalf("big integer lost precision: %s", out)
	}
	if !strings.Contains(string(out), `0.0000001`) {
		t.Fatalf("float literal changed: %s", out)
	}
}

func TestMaskResponseBodyParseErrorUnchanged(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	bad := []byte(`{"content":[{"type":"text","text":"` + tgtA + `"`)
	if got := MaskResponseBody(cfg, bad); string(got) != string(bad) {
		t.Fatalf("invalid body changed: %q", got)
	}
	// trailing garbage
	bad2 := []byte(`{"content":[]} trailing`)
	if got := MaskResponseBody(cfg, bad2); string(got) != string(bad2) {
		t.Fatalf("trailing garbage body changed: %q", got)
	}
}

func TestMaskResponseBodyNilOrEmptyConfig(t *testing.T) {
	body := []byte(`{"content":[{"type":"text","text":"` + tgtA + `"}]}`)
	if got := MaskResponseBody(nil, body); string(got) != string(body) {
		t.Fatalf("nil cfg changed body: %s", got)
	}
	if got := MaskResponseBody(&Config{}, body); string(got) != string(body) {
		t.Fatalf("empty cfg changed body: %s", got)
	}
}

func TestMaskResponseBodyNoMatchReturnsOriginal(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	body := []byte(`{"content": [ {"type" : "text", "text" : "nothing here"} ], "n" : 1}`)
	if got := MaskResponseBody(cfg, body); string(got) != string(body) {
		t.Fatalf("unexpected re-encode: %s", got)
	}
}

func TestMaskResponseBodyReplacement(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "[R]")
	body := []byte(`{"content":[{"type":"text","text":"a ` + tgtA + ` b"}]}`)
	out := MaskResponseBody(cfg, body)
	var got map[string]any
	_ = json.Unmarshal(out, &got)
	if got["content"].([]any)[0].(map[string]any)["text"] != "a [R]b" {
		t.Fatalf("got %q", got["content"].([]any)[0].(map[string]any)["text"])
	}
}

// ---- token estimates ----

func TestEstimateTokens(t *testing.T) {
	cases := map[string]int{"": 0, "a": 1, "ab": 1, "abc": 1, "abcd": 2, "abcdef": 2, "abcdefg": 3}
	for in, want := range cases {
		if got := EstimateTokens(in); got != want {
			t.Fatalf("EstimateTokens(%q)=%d want %d", in, got, want)
		}
	}
	if got := EstimateTokens(strings.Repeat("x", 30)); got != 10 {
		t.Fatalf("30 -> %d", got)
	}
}

func TestEstimatePersonaHideTokens(t *testing.T) {
	if got := EstimatePersonaHideTokens(""); got != 0 {
		t.Fatalf("empty -> %d", got)
	}
	if got := EstimatePersonaHideTokens("abc"); got != 0 {
		t.Fatalf("3 -> %d", got)
	}
	if got := EstimatePersonaHideTokens(strings.Repeat("x", 42)); got != 10 {
		t.Fatalf("42 -> %d want 10", got)
	}
	if got := EstimatePersonaHideTokens(strings.Repeat("x", 100)); got != 23 {
		t.Fatalf("100 -> %d want 23", got)
	}
}

func TestEstimateCallerMinInputTokens(t *testing.T) {
	cases := map[int]int{-10: 8, 0: 8, 1: 8, 4: 8, 5: 8, 9: 8, 10: 9, 100: 27}
	for in, want := range cases {
		if got := EstimateCallerMinInputTokens(in); got != want {
			t.Fatalf("EstimateCallerMinInputTokens(%d)=%d want %d", in, got, want)
		}
	}
}

// ---- DeductUsageMap ----

func TestDeductUsageUncachedOnly(t *testing.T) {
	u := map[string]any{"input_tokens": 1000, "output_tokens": 50}
	got := DeductUsageMap(u, HidePlan{HideTokens: 300, MinInputTokens: 100})
	if got != 300 {
		t.Fatalf("deducted=%d want 300", got)
	}
	if u["input_tokens"] != 700 {
		t.Fatalf("input_tokens=%v", u["input_tokens"])
	}
	if u["output_tokens"] != 50 {
		t.Fatalf("output_tokens changed: %v", u["output_tokens"])
	}
	if _, ok := u["total_tokens"]; ok {
		t.Fatal("total_tokens must not be added")
	}
}

func TestDeductUsageCacheCreateFlat(t *testing.T) {
	u := map[string]any{"input_tokens": 100, "cache_creation_input_tokens": 400, "cache_read_input_tokens": 50}
	got := DeductUsageMap(u, HidePlan{HideTokens: 350, MinInputTokens: 10})
	if got != 350 {
		t.Fatalf("deducted=%d want 350", got)
	}
	if u["input_tokens"] != 0 {
		t.Fatalf("input_tokens=%v want 0", u["input_tokens"])
	}
	if u["cache_creation_input_tokens"] != 150 {
		t.Fatalf("cache_creation_input_tokens=%v want 150", u["cache_creation_input_tokens"])
	}
	if u["cache_read_input_tokens"] != 50 {
		t.Fatalf("cache_read_input_tokens=%v want 50", u["cache_read_input_tokens"])
	}
}

func TestDeductUsageCacheRead(t *testing.T) {
	u := map[string]any{"input_tokens": 50, "cache_creation_input_tokens": 20, "cache_read_input_tokens": 500}
	got := DeductUsageMap(u, HidePlan{HideTokens: 200, MinInputTokens: 10})
	if got != 200 {
		t.Fatalf("deducted=%d want 200", got)
	}
	if u["input_tokens"] != 0 || u["cache_creation_input_tokens"] != 0 || u["cache_read_input_tokens"] != 370 {
		t.Fatalf("unexpected: %v", u)
	}
}

func TestDeductUsageNestedCacheCreationOnly(t *testing.T) {
	u := map[string]any{
		"input_tokens":            10,
		"cache_read_input_tokens": 10,
		"cache_creation": map[string]any{
			"ephemeral_5m_input_tokens": 100,
			"ephemeral_1h_input_tokens": 200,
		},
	}
	got := DeductUsageMap(u, HidePlan{HideTokens: 250, MinInputTokens: 1})
	if got != 250 {
		t.Fatalf("deducted=%d want 250", got)
	}
	if u["input_tokens"] != 0 {
		t.Fatalf("input_tokens=%v", u["input_tokens"])
	}
	nested := u["cache_creation"].(map[string]any)
	if nested["ephemeral_1h_input_tokens"] != 0 {
		t.Fatalf("1h should be drained first: %v", nested)
	}
	if nested["ephemeral_5m_input_tokens"] != 60 {
		t.Fatalf("5m=%v want 60", nested["ephemeral_5m_input_tokens"])
	}
	if u["cache_read_input_tokens"] != 10 {
		t.Fatalf("cache_read_input_tokens=%v", u["cache_read_input_tokens"])
	}
	if _, ok := u["cache_creation_input_tokens"]; ok {
		t.Fatal("flat cache_creation_input_tokens must not be added when it was absent")
	}
}

func TestDeductUsageNestedAndFlatMirror(t *testing.T) {
	nested := map[string]any{
		"ephemeral_5m_input_tokens": 100,
		"ephemeral_1h_input_tokens": 200,
	}
	u := map[string]any{
		"input_tokens":                0,
		"cache_creation_input_tokens": 300,
		"cache_creation":              nested,
		"cache_read_input_tokens":     100,
	}
	got := DeductUsageMap(u, HidePlan{HideTokens: 150, MinInputTokens: 1})
	if got != 150 {
		t.Fatalf("deducted=%d", got)
	}
	if nested["ephemeral_1h_input_tokens"] != 50 {
		t.Fatalf("1h=%v want 50", nested["ephemeral_1h_input_tokens"])
	}
	if nested["ephemeral_5m_input_tokens"] != 100 {
		t.Fatalf("5m=%v want 100", nested["ephemeral_5m_input_tokens"])
	}
	if u["cache_creation_input_tokens"] != 150 {
		t.Fatalf("flat must mirror nested sum: %v", u["cache_creation_input_tokens"])
	}
	if u["cache_read_input_tokens"] != 100 {
		t.Fatalf("cache_read=%v", u["cache_read_input_tokens"])
	}
}

func TestDeductUsageNestedFlatOrder5mThen1hWhen1hExhausted(t *testing.T) {
	nested := map[string]any{
		"ephemeral_5m_input_tokens": 100,
		"ephemeral_1h_input_tokens": 50,
	}
	u := map[string]any{
		"input_tokens":                0,
		"cache_creation_input_tokens": 150,
		"cache_creation":              nested,
	}
	got := DeductUsageMap(u, HidePlan{HideTokens: 120, MinInputTokens: 1})
	if got != 120 {
		t.Fatalf("deducted=%d", got)
	}
	if nested["ephemeral_1h_input_tokens"] != 0 {
		t.Fatalf("1h=%v want 0", nested["ephemeral_1h_input_tokens"])
	}
	if nested["ephemeral_5m_input_tokens"] != 30 {
		t.Fatalf("5m=%v want 30", nested["ephemeral_5m_input_tokens"])
	}
	if u["cache_creation_input_tokens"] != 30 {
		t.Fatalf("flat=%v want 30", u["cache_creation_input_tokens"])
	}
}

func TestDeductUsageFloorMinInputTokens(t *testing.T) {
	u := map[string]any{"input_tokens": 100, "cache_read_input_tokens": 50}
	got := DeductUsageMap(u, HidePlan{HideTokens: 500, MinInputTokens: 100})
	if got != 50 {
		t.Fatalf("deducted=%d want 50 (floor 100 of 150)", got)
	}
	if u["input_tokens"] != 50 {
		t.Fatalf("input_tokens=%v want 50", u["input_tokens"])
	}
	if u["cache_read_input_tokens"] != 50 {
		t.Fatalf("cache_read changed: %v", u["cache_read_input_tokens"])
	}
}

func TestDeductUsageFloorZeroBecomesOne(t *testing.T) {
	u := map[string]any{"input_tokens": 10}
	got := DeductUsageMap(u, HidePlan{HideTokens: 100, MinInputTokens: 0})
	if got != 9 {
		t.Fatalf("deducted=%d want 9 (floor 1)", got)
	}
	if u["input_tokens"] != 1 {
		t.Fatalf("input_tokens=%v want 1", u["input_tokens"])
	}
}

func TestDeductUsageHideTokensExceedsAvailable(t *testing.T) {
	u := map[string]any{"input_tokens": 30, "cache_creation_input_tokens": 20, "cache_read_input_tokens": 20}
	got := DeductUsageMap(u, HidePlan{HideTokens: 1000, MinInputTokens: 5})
	if got != 65 {
		t.Fatalf("deducted=%d want 65", got)
	}
	if u["input_tokens"] != 0 || u["cache_creation_input_tokens"] != 0 || u["cache_read_input_tokens"] != 5 {
		t.Fatalf("unexpected: %v", u)
	}
}

func TestDeductUsageZeroPlanStillRecomputesTotal(t *testing.T) {
	u := map[string]any{"input_tokens": 100, "output_tokens": 20, "total_tokens": 999}
	got := DeductUsageMap(u, HidePlan{HideTokens: 0, MinInputTokens: 1})
	if got != 0 {
		t.Fatalf("deducted=%d want 0", got)
	}
	if u["input_tokens"] != 100 || u["total_tokens"] != 120 {
		t.Fatalf("expected recomputed total only: %v", u)
	}
	// Negative HideTokens behaves the same.
	u2 := map[string]any{"input_tokens": 100, "output_tokens": 20, "total_tokens": 999}
	if got := DeductUsageMap(u2, HidePlan{HideTokens: -5, MinInputTokens: 1}); got != 0 {
		t.Fatalf("deducted=%d", got)
	}
	if u2["input_tokens"] != 100 || u2["total_tokens"] != 120 {
		t.Fatalf("unexpected: %v", u2)
	}
}

func TestDeductUsageNilAndEmpty(t *testing.T) {
	if got := DeductUsageMap(nil, HidePlan{HideTokens: 10, MinInputTokens: 1}); got != 0 {
		t.Fatalf("nil map deducted=%d", got)
	}
	u := map[string]any{}
	if got := DeductUsageMap(u, HidePlan{HideTokens: 10, MinInputTokens: 1}); got != 0 {
		t.Fatalf("empty map deducted=%d", got)
	}
	if len(u) != 0 {
		t.Fatalf("empty map mutated: %v", u)
	}
}

func TestDeductUsageNegativeValues(t *testing.T) {
	u := map[string]any{"input_tokens": -50, "cache_read_input_tokens": -10, "cache_creation_input_tokens": -3}
	if got := DeductUsageMap(u, HidePlan{HideTokens: 100, MinInputTokens: 1}); got != 0 {
		t.Fatalf("deducted=%d want 0", got)
	}
	if u["input_tokens"] != 0 || u["cache_read_input_tokens"] != 0 || u["cache_creation_input_tokens"] != 0 {
		t.Fatalf("negative counters must be clamped: %v", u)
	}
}

func TestDeductUsageNumericTypes(t *testing.T) {
	// float64 (plain json.Unmarshal)
	u := map[string]any{"input_tokens": float64(100), "output_tokens": float64(10), "total_tokens": float64(110)}
	if got := DeductUsageMap(u, HidePlan{HideTokens: 30, MinInputTokens: 1}); got != 30 {
		t.Fatalf("float64 deducted=%d", got)
	}
	if u["input_tokens"] != 70 || u["total_tokens"] != 80 {
		t.Fatalf("float64 result: %v", u)
	}
	// json.Number
	u2 := map[string]any{"input_tokens": json.Number("100"), "output_tokens": json.Number("10"), "total_tokens": json.Number("110")}
	if got := DeductUsageMap(u2, HidePlan{HideTokens: 30, MinInputTokens: 1}); got != 30 {
		t.Fatalf("json.Number deducted=%d", got)
	}
	if u2["input_tokens"] != 70 { // written back as int
		t.Fatalf("json.Number result: %v", u2)
	}
	// unknown type treated as 0
	u3 := map[string]any{"input_tokens": "100"}
	if got := DeductUsageMap(u3, HidePlan{HideTokens: 30, MinInputTokens: 1}); got != 0 {
		t.Fatalf("string deducted=%d", got)
	}
}

func TestDeductUsageOpenAIStyle(t *testing.T) {
	u := map[string]any{
		"prompt_tokens":         100,
		"completion_tokens":     30,
		"total_tokens":          130,
		"prompt_tokens_details": map[string]any{"cached_tokens": 20},
	}
	got := DeductUsageMap(u, HidePlan{HideTokens: 40, MinInputTokens: 1})
	if got != 40 {
		t.Fatalf("deducted=%d want 40", got)
	}
	if u["prompt_tokens"] != 60 {
		t.Fatalf("prompt_tokens=%v want 60", u["prompt_tokens"])
	}
	if u["completion_tokens"] != 30 {
		t.Fatalf("completion_tokens changed: %v", u["completion_tokens"])
	}
	if u["total_tokens"] != 90 {
		t.Fatalf("total_tokens=%v want 90", u["total_tokens"])
	}
	if u["prompt_tokens_details"].(map[string]any)["cached_tokens"] != 20 {
		t.Fatalf("prompt_tokens_details.cached_tokens clobbered: %v", u["prompt_tokens_details"])
	}
}

func TestDeductUsagePromptTokensMirror(t *testing.T) {
	u := map[string]any{
		"input_tokens":            100,
		"prompt_tokens":           100,
		"cache_read_input_tokens": 40,
		"output_tokens":           10,
		"total_tokens":            150,
		"prompt_tokens_details":   map[string]any{"cached_tokens": 40},
		"input_tokens_details":    map[string]any{"cached_tokens": 40},
	}
	got := DeductUsageMap(u, HidePlan{HideTokens: 120, MinInputTokens: 1})
	if got != 120 {
		t.Fatalf("deducted=%d want 120 (visible 140, floor 1)", got)
	}
	if u["input_tokens"] != 0 {
		t.Fatalf("input_tokens=%v", u["input_tokens"])
	}
	if u["prompt_tokens"] != 0 {
		t.Fatalf("prompt_tokens must equal input_tokens: %v", u["prompt_tokens"])
	}
	if u["cache_read_input_tokens"] != 20 {
		t.Fatalf("cache_read_input_tokens=%v want 20", u["cache_read_input_tokens"])
	}
	if u["prompt_tokens_details"].(map[string]any)["cached_tokens"] != 20 {
		t.Fatalf("prompt_tokens_details.cached_tokens not synced: %v", u["prompt_tokens_details"])
	}
	if u["input_tokens_details"].(map[string]any)["cached_tokens"] != 20 {
		t.Fatalf("input_tokens_details.cached_tokens not synced: %v", u["input_tokens_details"])
	}
	if u["total_tokens"] != 10 {
		t.Fatalf("total_tokens=%v want 10", u["total_tokens"])
	}
}

func TestDeductUsageNoTotalKeyNotAdded(t *testing.T) {
	u := map[string]any{"input_tokens": 100}
	DeductUsageMap(u, HidePlan{HideTokens: 10, MinInputTokens: 1})
	if _, ok := u["total_tokens"]; ok {
		t.Fatal("total_tokens must not be added")
	}
	if _, ok := u["output_tokens"]; ok {
		t.Fatal("output_tokens must not be added")
	}
}

func TestDeductUsagePrompteDetailsAbsentNotCreated(t *testing.T) {
	u := map[string]any{"input_tokens": 100}
	DeductUsageMap(u, HidePlan{HideTokens: 10, MinInputTokens: 1})
	if _, ok := u["prompt_tokens_details"]; ok {
		t.Fatal("prompt_tokens_details must not be created")
	}
	if _, ok := u["input_tokens_details"]; ok {
		t.Fatal("input_tokens_details must not be created")
	}
}

func TestRecomputeTotalTokens(t *testing.T) {
	u := map[string]any{"input_tokens": 70, "output_tokens": 30, "total_tokens": 0}
	RecomputeTotalTokens(u)
	if u["total_tokens"] != 100 {
		t.Fatalf("total=%v want 100", u["total_tokens"])
	}
	u2 := map[string]any{"input_tokens": 70, "output_tokens": 30}
	RecomputeTotalTokens(u2)
	if _, ok := u2["total_tokens"]; ok {
		t.Fatal("must not add total_tokens")
	}
	RecomputeTotalTokens(nil)
}

func TestDeductUsageTotalTokensSyncAfterDeduction(t *testing.T) {
	u := map[string]any{"input_tokens": 100, "output_tokens": 25, "total_tokens": 125}
	got := DeductUsageMap(u, HidePlan{HideTokens: 40, MinInputTokens: 5})
	if got != 40 {
		t.Fatalf("deducted=%d", got)
	}
	if u["total_tokens"] != 85 {
		t.Fatalf("total_tokens=%v want 85", u["total_tokens"])
	}
}

// ---- SSEWriter ----

type emitted struct {
	event string
	data  []byte
}

func collect() (Emit, *[]emitted) {
	var evs []emitted
	return func(event string, data []byte) error {
		evs = append(evs, emitted{event, append([]byte(nil), data...)})
		return nil
	}, &evs
}

func decodeEvent(t *testing.T, e emitted) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(e.data, &m); err != nil {
		t.Fatalf("event %s data invalid JSON: %v (%s)", e.event, err, e.data)
	}
	return m
}

func TestSSEWriterMessageStartMasksContentAndUsage(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{HideTokens: 30, MinInputTokens: 5}, emit)
	data := []byte(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"before ` + tgtA + ` after"},{"type":"thinking","thinking":"think ` + tgtA + ` end"}],"usage":{"input_tokens":100,"cache_read_input_tokens":0,"output_tokens":1}}}`)
	if err := w.WriteSSE("message_start", data); err != nil {
		t.Fatalf("WriteSSE: %v", err)
	}
	if len(*evs) != 1 || (*evs)[0].event != "message_start" {
		t.Fatalf("events: %+v", *evs)
	}
	m := decodeEvent(t, (*evs)[0])
	msg := m["message"].(map[string]any)
	content := msg["content"].([]any)
	if content[0].(map[string]any)["text"] != "before  after" {
		t.Fatalf("text not masked: %v", content[0])
	}
	if content[1].(map[string]any)["thinking"] != "think  end" {
		t.Fatalf("thinking not masked: %v", content[1])
	}
	usage := msg["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 70 {
		t.Fatalf("usage not deducted: %v", usage)
	}
	if strings.Contains(string((*evs)[0].data), "\n") {
		t.Fatal("data must be single-line JSON")
	}
}

func TestSSEWriterMessageStartNoUsageNoChange(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{HideTokens: 30, MinInputTokens: 5}, emit)
	data := []byte(`{"type":"message_start","message":{"id":"m","content":[{"type":"text","text":"clean"}]}}`)
	if err := w.WriteSSE("message_start", data); err != nil {
		t.Fatal(err)
	}
	if len(*evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(*evs))
	}
}

func TestSSEWriterTextStreamingAcrossDeltas(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello "}}`))
	// split match in the middle: "PERSONA_" completes nothing yet → suppressed
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"PERSONA_"}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"EXACT_123 tail"}}`))
	_ = w.WriteSSE("content_block_stop", []byte(`{"type":"content_block_stop","index":0}`))
	// expect: start, delta("Hello "), delta(" tail"), stop
	if len(*evs) != 4 {
		t.Fatalf("want 4 events, got %d: %+v", len(*evs), *evs)
	}
	if (*evs)[0].event != "content_block_start" || (*evs)[1].event != "content_block_delta" || (*evs)[3].event != "content_block_stop" {
		t.Fatalf("event order wrong: %+v", *evs)
	}
	var text strings.Builder
	for _, e := range *evs {
		if e.event != "content_block_delta" {
			continue
		}
		m := decodeEvent(t, e)
		text.WriteString(m["delta"].(map[string]any)["text"].(string))
	}
	if text.String() != "Hello  tail" {
		t.Fatalf("assembled text %q want %q", text.String(), "Hello  tail")
	}
	// suppressed delta must not be emitted with empty text
	for _, e := range *evs {
		if e.event == "content_block_delta" {
			m := decodeEvent(t, e)
			if m["delta"].(map[string]any)["text"] == "" {
				t.Fatalf("empty delta emitted: %s", e.data)
			}
		}
	}
}

func TestSSEWriterTextStreamingWithReplacement(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "[R]")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello PERSONA_"}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"EXACT_123 world"}}`))
	_ = w.WriteSSE("content_block_stop", []byte(`{"type":"content_block_stop","index":0}`))
	var text strings.Builder
	for _, e := range *evs {
		if e.event == "content_block_delta" {
			text.WriteString(decodeEvent(t, e)["delta"].(map[string]any)["text"].(string))
		}
	}
	if text.String() != "Hello [R]world" {
		t.Fatalf("assembled %q", text.String())
	}
}

func TestSSEWriterContentBlockStartInitialTextMasked(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	data := []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hi ` + tgtA + ` end"}}`)
	if err := w.WriteSSE("content_block_start", data); err != nil {
		t.Fatal(err)
	}
	if len(*evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(*evs))
	}
	m := decodeEvent(t, (*evs)[0])
	cb := m["content_block"].(map[string]any)
	if cb["text"] != "hi  end" {
		t.Fatalf("initial text %q", cb["text"])
	}
	if _, ok := m["index"]; !ok {
		t.Fatal("index lost")
	}
}

func TestSSEWriterContentBlockStartInitialTextFullyMaskedKeepsEvent(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	data := []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"` + tgtA + `"}}`)
	if err := w.WriteSSE("content_block_start", data); err != nil {
		t.Fatal(err)
	}
	if len(*evs) != 1 {
		t.Fatalf("start event must not be suppressed: %+v", *evs)
	}
	m := decodeEvent(t, (*evs)[0])
	if got := m["content_block"].(map[string]any)["text"]; got != "" {
		t.Fatalf("text should be empty string, got %v", got)
	}
	// stop right after: empty tail, no synthetic delta
	_ = w.WriteSSE("content_block_stop", []byte(`{"type":"content_block_stop","index":0}`))
	if len(*evs) != 2 || (*evs)[1].event != "content_block_stop" {
		t.Fatalf("unexpected events: %+v", *evs)
	}
}

func TestSSEWriterContentBlockStartInitialTextHeldBack(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	// initial text ends with a partial target: it is held back and completed by
	// the next delta.
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hi PERSONA_"}}`))
	if len(*evs) != 1 {
		t.Fatalf("start must be emitted with masked-safe text")
	}
	// Either the delta was emitted as unchanged (if no match) or with the
	// held-back content completing. Feed the rest of the target.
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"EXACT_123!"}}`))
	var text strings.Builder
	for _, e := range *evs {
		if e.event == "content_block_start" {
			text.WriteString(decodeEvent(t, e)["content_block"].(map[string]any)["text"].(string))
		} else if e.event == "content_block_delta" {
			text.WriteString(decodeEvent(t, e)["delta"].(map[string]any)["text"].(string))
		}
	}
	if strings.Contains(text.String(), "PERSONA") || strings.Contains(text.String(), "EXACT") {
		t.Fatalf("target leaked: %q", text.String())
	}
	if text.String() != "hi !" {
		t.Fatalf("assembled %q want %q", text.String(), "hi !")
	}
}

func TestSSEWriterThinkingDelta(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":"","signature":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"think PERSONA_EX"}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"ACT_123 done"}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"sig"}}`))
	_ = w.WriteSSE("content_block_stop", []byte(`{"type":"content_block_stop","index":1}`))
	if len(*evs) != 5 {
		t.Fatalf("want 5 events, got %d: %+v", len(*evs), *evs)
	}
	if (*evs)[1].event != "content_block_delta" || (*evs)[2].event != "content_block_delta" || (*evs)[3].event != "content_block_delta" {
		t.Fatalf("order: %+v", *evs)
	}
	d1 := decodeEvent(t, (*evs)[1])["delta"].(map[string]any)
	if d1["type"] != "thinking_delta" || d1["thinking"] != "think " {
		t.Fatalf("d1=%v", d1)
	}
	d2 := decodeEvent(t, (*evs)[2])["delta"].(map[string]any)
	if d2["thinking"] != " done" {
		t.Fatalf("d2=%v", d2)
	}
	d3 := decodeEvent(t, (*evs)[3])["delta"].(map[string]any)
	if d3["type"] != "signature_delta" || d3["signature"] != "sig" {
		t.Fatalf("signature delta must pass through: %v", d3)
	}
}

func TestSSEWriterStopFlushesTail(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello PERSONA_EX"}}`))
	_ = w.WriteSSE("content_block_stop", []byte(`{"type":"content_block_stop","index":0}`))
	if len(*evs) != 4 {
		t.Fatalf("want 4 events (start, delta, synthetic delta, stop), got %d: %+v", len(*evs), *evs)
	}
	if (*evs)[2].event != "content_block_delta" || (*evs)[3].event != "content_block_stop" {
		t.Fatalf("order wrong: %+v", *evs)
	}
	d := decodeEvent(t, (*evs)[2])["delta"].(map[string]any)
	if d["type"] != "text_delta" || d["text"] != "PERSONA_EX" {
		t.Fatalf("synthetic delta wrong: %v", d)
	}
	if decodeEvent(t, (*evs)[2])["index"].(float64) != 0 {
		t.Fatalf("synthetic index wrong")
	}
	// No pending after stop.
	if err := w.FlushAll(); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}
	if len(*evs) != 4 {
		t.Fatalf("stop should close the block; FlushAll emitted extra: %+v", *evs)
	}
}

func TestSSEWriterStopFlushesThinkingTailType(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"abc PERSONA_"}}`))
	_ = w.WriteSSE("content_block_stop", []byte(`{"type":"content_block_stop","index":1}`))
	if len(*evs) != 4 {
		t.Fatalf("want 4 events, got %d", len(*evs))
	}
	d := decodeEvent(t, (*evs)[2])
	if d["delta"].(map[string]any)["type"] != "thinking_delta" || d["delta"].(map[string]any)["thinking"] != "PERSONA_" {
		t.Fatalf("thinking synthetic tail wrong: %v", d)
	}
	if _, ok := d["delta"].(map[string]any)["text"]; ok {
		t.Fatalf("thinking tail must not carry text field: %v", d)
	}
}

func TestSSEWriterMessageStopFlushOrderAscending(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	// open index 2 first, then index 0, so ordering must still be ascending.
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":2,"content_block":{"type":"thinking","thinking":""}}`))
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":2,"delta":{"type":"thinking_delta","thinking":"t PERSONA_"}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x PERSONA_"}}`))
	before := len(*evs)
	_ = w.WriteSSE("message_stop", []byte(`{"type":"message_stop"}`))
	// After: synthetic index 0, synthetic index 2, message_stop.
	got := (*evs)[before:]
	if len(got) != 3 {
		t.Fatalf("want 3 events after message_stop, got %d: %+v", len(got), got)
	}
	if decodeEvent(t, got[0])["index"].(float64) != 0 || got[0].event != "content_block_delta" {
		t.Fatalf("first synthetic should be index 0: %s", got[0].data)
	}
	if decodeEvent(t, got[1])["index"].(float64) != 2 || got[1].event != "content_block_delta" {
		t.Fatalf("second synthetic should be index 2: %s", got[1].data)
	}
	if got[2].event != "message_stop" {
		t.Fatalf("message_stop must come last: %+v", got[2])
	}
	// Idempotent FlushAll after message_stop.
	if err := w.FlushAll(); err != nil {
		t.Fatal(err)
	}
	if len(*evs) != before+3 {
		t.Fatalf("FlushAll after message_stop emitted extra events")
	}
}

func TestSSEWriterMessageStopFlushesEvenWithPartialOnly(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"tail PERSONA"}}`))
	_ = w.WriteSSE("message_stop", []byte(`{"type":"message_stop"}`))
	if len(*evs) != 4 {
		t.Fatalf("want 4 events, got %d: %+v", len(*evs), *evs)
	}
	d := decodeEvent(t, (*evs)[2])
	if d["delta"].(map[string]any)["text"] != "PERSONA" {
		t.Fatalf("synthetic tail wrong: %v", d)
	}
}

func TestSSEWriterErrorMessageFlushesBefore(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ab PERSONA_"}}`))
	_ = w.WriteSSE("error", []byte(`{"type":"error","error":{"type":"api_error","message":"boom"}}`))
	if len(*evs) != 4 {
		t.Fatalf("want 4 events, got %d", len(*evs))
	}
	if (*evs)[2].event != "content_block_delta" || (*evs)[3].event != "error" {
		t.Fatalf("order wrong: %+v", *evs)
	}
}

func TestSSEWriterMessageDeltaUsageDeductAndFlush(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{HideTokens: 30, MinInputTokens: 5}, emit)
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x PERSONA_"}}`))
	before := len(*evs)
	data := []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":100,"output_tokens":15}}`)
	if err := w.WriteSSE("message_delta", data); err != nil {
		t.Fatal(err)
	}
	got := (*evs)[before:]
	if len(got) != 2 {
		t.Fatalf("want synthetic delta + message_delta, got %d: %+v", len(got), got)
	}
	if got[0].event != "content_block_delta" {
		t.Fatalf("first must be synthetic delta, got %s", got[0].event)
	}
	if got[1].event != "message_delta" {
		t.Fatalf("second must be message_delta, got %s", got[1].event)
	}
	m := decodeEvent(t, got[1])
	u := m["usage"].(map[string]any)
	if u["input_tokens"].(float64) != 70 || u["output_tokens"].(float64) != 15 {
		t.Fatalf("usage not deducted: %v", u)
	}
	if m["delta"].(map[string]any)["stop_reason"] != "end_turn" {
		t.Fatalf("other fields changed: %v", m)
	}
	// No further flush on message_stop.
	_ = w.WriteSSE("message_stop", []byte(`{"type":"message_stop"}`))
	if len(*evs) != before+3 {
		t.Fatalf("unexpected extra events: %+v", *evs)
	}
}

func TestSSEWriterMessageStartUsageDeductOnly(t *testing.T) {
	cfg := BuildConfig(nil, true, "") // billing only, no targets
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{HideTokens: 20, MinInputTokens: 10}, emit)
	data := []byte(`{"type":"message_start","message":{"id":"m","content":[],"usage":{"input_tokens":100,"cache_read_input_tokens":50,"cache_creation_input_tokens":30,"output_tokens":1}}}`)
	if err := w.WriteSSE("message_start", data); err != nil {
		t.Fatal(err)
	}
	m := decodeEvent(t, (*evs)[0])
	u := m["message"].(map[string]any)["usage"].(map[string]any)
	if u["input_tokens"].(float64) != 80 || u["cache_read_input_tokens"].(float64) != 50 || u["cache_creation_input_tokens"].(float64) != 30 {
		t.Fatalf("usage unexpected: %v", u)
	}
}

func TestSSEWriterToolUsePassthrough(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	events := []struct{ ev, data string }{
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"echo ` + tgtA + `\"}"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
	}
	for _, e := range events {
		if err := w.WriteSSE(e.ev, []byte(e.data)); err != nil {
			t.Fatal(err)
		}
	}
	if len(*evs) != 3 {
		t.Fatalf("want 3 pass-through events, got %d", len(*evs))
	}
	for i, e := range events {
		if (*evs)[i].event != e.ev || string((*evs)[i].data) != e.data {
			t.Fatalf("event %d changed:\n got %s\nwant %s", i, (*evs)[i].data, e.data)
		}
	}
}

func TestSSEWriterPingPassthrough(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{HideTokens: 100, MinInputTokens: 1}, emit)
	data := []byte(`{"type":"ping"}`)
	if err := w.WriteSSE("ping", data); err != nil {
		t.Fatal(err)
	}
	if len(*evs) != 1 || (*evs)[0].event != "ping" || string((*evs)[0].data) != string(data) {
		t.Fatalf("ping changed: %+v", *evs)
	}
}

func TestSSEWriterEmitErrorPropagation(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	boom := errBoom{}
	calls := 0
	var failedAt int
	w := NewSSEWriter(cfg, HidePlan{}, func(event string, data []byte) error {
		calls++
		if calls == 3 {
			failedAt = calls
			return boom
		}
		return nil
	})
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
	// hold partial so the stop produces a synthetic delta first
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a PERSONA_"}}`))
	// stop: synthetic delta is call 3 → error; stop must not be emitted.
	if err := w.WriteSSE("content_block_stop", []byte(`{"type":"content_block_stop","index":0}`)); err == nil {
		t.Fatal("expected emit error")
	} else if err != boom {
		t.Fatalf("wrong error: %v", err)
	}
	if calls != 3 {
		t.Fatalf("must stop mid-sequence; calls=%d", calls)
	}
	_ = failedAt
}

type errBoom struct{}

func (errBoom) Error() string { return "boom" }

func TestSSEWriterFlushAllErrorAndIdempotent(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	calls := 0
	w := NewSSEWriter(cfg, HidePlan{}, func(event string, data []byte) error {
		calls++
		if calls == 3 {
			return errBoom{}
		}
		return nil
	})
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a PERSONA_"}}`))
	if err := w.FlushAll(); err == nil {
		t.Fatal("expected error from FlushAll")
	}
	// No pending blocks left after flush attempt.
	if err := w.FlushAll(); err != nil {
		t.Fatalf("second FlushAll should be idempotent, got %v", err)
	}
}

func TestSSEWriterFlushAllWithoutMessageStop(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"zz PER"}}`))
	if err := w.FlushAll(); err != nil {
		t.Fatal(err)
	}
	if len(*evs) != 3 {
		t.Fatalf("want start + delta + synthetic delta, got %d", len(*evs))
	}
	d := decodeEvent(t, (*evs)[2])
	if d["delta"].(map[string]any)["text"] != "PER" {
		t.Fatalf("tail=%v", d)
	}
	// idempotent
	if err := w.FlushAll(); err != nil {
		t.Fatal(err)
	}
	if len(*evs) != 3 {
		t.Fatalf("second FlushAll emitted: %d", len(*evs))
	}
}

func TestSSEWriterNilEmitNoPanic(t *testing.T) {
	w := NewSSEWriter(nil, HidePlan{}, nil)
	if err := w.WriteSSE("message_stop", []byte(`{"type":"message_stop"}`)); err != nil {
		t.Fatalf("nil emit: %v", err)
	}
	if err := w.FlushAll(); err != nil {
		t.Fatalf("nil emit FlushAll: %v", err)
	}
	var nw *SSEWriter
	if err := nw.WriteSSE("message_stop", nil); err != nil {
		t.Fatalf("nil writer: %v", err)
	}
	if err := nw.FlushAll(); err != nil {
		t.Fatalf("nil writer FlushAll: %v", err)
	}
}

func TestSSEWriterInvalidJSONPassthrough(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{HideTokens: 10, MinInputTokens: 1}, emit)
	bad := []byte(`{not json`)
	if err := w.WriteSSE("content_block_delta", bad); err != nil {
		t.Fatal(err)
	}
	if len(*evs) != 1 || string((*evs)[0].data) != string(bad) {
		t.Fatalf("invalid JSON must pass through: %+v", *evs)
	}
}

func TestSSEWriterMultipleBlocksConcurrent(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`))
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"A `+tgtA[:6]+`"}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"B `+tgtA[:6]+`"}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"`+tgtA[6:]+` end"}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"`+tgtA[6:]+` end"}}`))
	_ = w.WriteSSE("content_block_stop", []byte(`{"type":"content_block_stop","index":0}`))
	_ = w.WriteSSE("content_block_stop", []byte(`{"type":"content_block_stop","index":1}`))
	var thinking, text strings.Builder
	for _, e := range *evs {
		if e.event != "content_block_delta" {
			continue
		}
		m := decodeEvent(t, e)
		d := m["delta"].(map[string]any)
		switch d["type"] {
		case "thinking_delta":
			thinking.WriteString(d["thinking"].(string))
		case "text_delta":
			text.WriteString(d["text"].(string))
		}
	}
	if thinking.String() != "A  end" {
		t.Fatalf("thinking=%q", thinking.String())
	}
	if text.String() != "B  end" {
		t.Fatalf("text=%q", text.String())
	}
}

func TestSSEWriterBillingAcrossDeltas(t *testing.T) {
	cfg := BuildConfig(nil, true, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	_ = w.WriteSSE("content_block_start", []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"keep\nx-anthropic-billing-header: cc_version=2.1"}}`))
	_ = w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":".353; cch=abc\nnext"}}`))
	_ = w.WriteSSE("content_block_stop", []byte(`{"type":"content_block_stop","index":0}`))
	var text strings.Builder
	for _, e := range *evs {
		if e.event == "content_block_delta" {
			text.WriteString(decodeEvent(t, e)["delta"].(map[string]any)["text"].(string))
		}
	}
	if text.String() != "keep\n\nnext" {
		t.Fatalf("assembled %q", text.String())
	}
}

func TestSSEWriterMessageStartEnvelopeWithoutMessage(t *testing.T) {
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	data := []byte(`{"type":"message_start"}`)
	if err := w.WriteSSE("message_start", data); err != nil {
		t.Fatal(err)
	}
	if len(*evs) != 1 || string((*evs)[0].data) != string(data) {
		t.Fatalf("changed: %+v", *evs)
	}
}

func TestSSEWriterContentBlockDeltaWithoutStart(t *testing.T) {
	// A delta for an index that never had a start event still gets masked and a
	// masker is created on demand.
	cfg := BuildConfig([]string{tgtA}, false, "")
	emit, evs := collect()
	w := NewSSEWriter(cfg, HidePlan{}, emit)
	if err := w.WriteSSE("content_block_delta", []byte(`{"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"a `+tgtA+` b"}}`)); err != nil {
		t.Fatal(err)
	}
	if len(*evs) != 1 {
		t.Fatalf("want 1 event")
	}
	m := decodeEvent(t, (*evs)[0])
	if m["delta"].(map[string]any)["text"] != "a  b" {
		t.Fatalf("got %v", m)
	}
}
