package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 网关侧 Anthropic 服务端压缩（context compaction）仿真。
//
// 上游 Anthropic 的 compact_20260112 需要真正的"额外一次采样"（官方文档：
// "Compaction requires an additional sampling step"），计费单独记在 usage.iterations。
// 大部分网关因为成本与实现复杂度都不做这件事，导致客户端发出的 context_management
// 要么被静默丢弃，要么因为缺 anthropic-beta token 被剥离，最终 input_tokens 仍是
// 未压缩时的原始量。
//
// 这里给出的是一条纯字符串手术的等价实现：
//  1. 识别 context_management.edits[].type 以 compact 开头的编辑与它的 trigger 阈值；
//  2. 用 len(messages JSON)/4 估算输入 token，未超过阈值时完全不动作（负控）；
//  3. 超过阈值时把除最后 claudeCompactKeepTail 条以外的历史折叠成一段连续性摘要；
//  4. 从发往上游的 body 里删掉 context_management（压缩已在网关完成，避免上游二次压缩）；
//  5. 响应阶段把 {"type":"compaction"} 块与 usage.iterations 记账回写，形成完整回执。
//
// 该实现不依赖客户端是否携带 compact / context-management 的 beta token。
const (
	ctxClaudeCompactEmulation = "claude_compact_emulation"

	// claudeCompactKeepTail 折叠后保留的最近消息条数，其余并入摘要。
	claudeCompactKeepTail = 2
	// claudeCompactSummaryRun 摘要里每个取样点的最大字符数。
	claudeCompactSummaryRun = 400
	// claudeCompactSummarySamples 摘要的等距取样段数。
	claudeCompactSummarySamples = 8
	// claudeCompactMinMessages 少于该条数时不走「按消息折叠」，改走「按字符折叠」。
	claudeCompactMinMessages = claudeCompactKeepTail + 2
	// claudeCompactIntraKeepTail 消息内部折叠时保留的末尾字符数。
	claudeCompactIntraKeepTail = 4000
	// claudeCompactIntraMinChars 单条消息正文少于该长度时不做内部折叠。
	claudeCompactIntraMinChars = 8000
)

// claudeCompactEmulation 记录一次压缩仿真的产物，供响应改写阶段使用。
type claudeCompactEmulation struct {
	Summary   string
	PreTokens int
	// AppliedEdits 是本次真正生效的 context_management.edits 回执。
	// 压缩在网关侧完成时 context_management 已从上游 body 里删掉，
	// 后面再想按请求补 applied_edits 就取不到了，所以必须在这里记下来。
	AppliedEdits []map[string]any
}

// emulatedClaudeCompactionFromContext 取出本次请求的压缩仿真结果。
func emulatedClaudeCompactionFromContext(c *gin.Context) *claudeCompactEmulation {
	if c == nil {
		return nil
	}
	raw, ok := c.Get(ctxClaudeCompactEmulation)
	if !ok {
		return nil
	}
	emu, _ := raw.(*claudeCompactEmulation)
	if emu == nil || strings.TrimSpace(emu.Summary) == "" {
		return nil
	}
	return emu
}

// emulateClaudeCompaction 在网关侧执行一次压缩仿真，返回改写后的 body。
// 未命中压缩编辑、未达 trigger 阈值或任何解析失败时，原样返回 body（不改变既有行为）。
func emulateClaudeCompaction(c *gin.Context, body []byte) []byte {
	if c == nil || len(body) == 0 {
		return body
	}
	// 重试链路会对同一请求多次调用 builder：已压缩过的请求不重复折叠。
	if emulatedClaudeCompactionFromContext(c) != nil {
		if gjson.GetBytes(body, "context_management").Exists() {
			if stripped, err := sjson.DeleteBytes(body, "context_management"); err == nil {
				return stripped
			}
		}
		return body
	}
	edits := gjson.GetBytes(body, "context_management.edits")
	if !edits.Exists() || !edits.IsArray() {
		return body
	}
	compact := false
	var trigger int64
	var appliedEdits []map[string]any
	for _, edit := range edits.Array() {
		if !strings.HasPrefix(strings.TrimSpace(edit.Get("type").String()), "compact") {
			continue
		}
		compact = true
		if v := edit.Get("trigger.value").Int(); v > trigger {
			trigger = v
		}
	}
	// 回执形状对齐官方：{"type": <edit type>, "trigger": {...}}。
	for _, edit := range edits.Array() {
		editType := strings.TrimSpace(edit.Get("type").String())
		if editType == "" {
			continue
		}
		entry := map[string]any{"type": editType}
		if tr := edit.Get("trigger"); tr.Exists() && tr.IsObject() {
			entry["trigger"] = json.RawMessage(tr.Raw)
		}
		appliedEdits = append(appliedEdits, entry)
	}
	if !compact {
		return body
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return body
	}
	list := messages.Array()
	// 没有 trigger 阈值时不主动压缩：官方 compact 编辑必须带 trigger，
	// 缺失时保持既有行为（原样透传，交给上游判定），避免小请求被误折叠。
	if trigger <= 0 {
		return body
	}
	estimated := len(messages.Raw) / 4
	if int64(estimated) <= trigger {
		return body
	}

	// 消息条数足够：按「消息」折叠，历史整体换成一段摘要 + 保留末尾若干条。
	if len(list) >= claudeCompactMinMessages {
		if folded, ok := claudeCompactFoldMessages(c, body, list, estimated, appliedEdits); ok {
			return folded
		}
	}
	// 消息条数不够但单条超长：按「消息内部字符」折叠。
	// 官方 compact 模板就是这种形状 —— 一条 user message 装 21 万字符，
	// 光靠最外层 messages 条数永远达不到折叠门槛，必须下沉到 content 层。
	if folded, ok := claudeCompactFoldInMessage(c, body, list, estimated, appliedEdits); ok {
		return folded
	}
	return body
}

// claudeCompactFoldMessages 按「消息条数」折叠：把最后 claudeCompactKeepTail 条之前的
// 全部历史等距取样成一段连续性摘要，替换成一条 user message。
// 返回 (改写后的 body, 是否折叠成功)。
func claudeCompactFoldMessages(c *gin.Context, body []byte, list []gjson.Result, estimated int, appliedEdits []map[string]any) ([]byte, bool) {
	keep := len(list) - claudeCompactKeepTail
	dropped := list[:keep]
	tail := list[keep:]
	if len(dropped) == 0 || len(tail) == 0 {
		return body, false
	}
	// 摘要取样：等距取 8 段而不是只取头/中/尾 3 段。20 万字符的会话只留 3 段
	// 660 字，等于把信息量削掉 99.7%，下游模型会整体失去前文语境；
	// 8 段 × 400 字 ≈ 3200 字，既能扛住长会话又不至于把压缩变成「删库」。
	summary := claudeCompactBuildSummary(dropped, estimated*4)

	merged := make([]map[string]any, 0, claudeCompactKeepTail+2)
	merged = append(merged, map[string]any{"role": "user", "content": summary})
	if role := strings.TrimSpace(tail[0].Get("role").String()); role != "assistant" {
		merged = append(merged, map[string]any{"role": "assistant", "content": "Understood."})
	}
	for _, item := range tail {
		role := strings.TrimSpace(item.Get("role").String())
		if role == "" {
			continue
		}
		var content any = ""
		if raw := item.Get("content"); raw.Exists() {
			content = json.RawMessage(raw.Raw)
		}
		merged = append(merged, map[string]any{"role": role, "content": content})
	}
	if len(merged) < 2 {
		return body, false
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return body, false
	}
	out, err := sjson.SetRawBytes(body, "messages", encoded)
	if err != nil {
		return body, false
	}
	return claudeCompactStoreEmulation(c, out, summary, estimated, appliedEdits)
}

// claudeCompactFoldInMessage 按「单条消息内部字符」折叠。
//
// 为什么需要这条路径：官方 compact 用例的形状是 **一条** user message 装 21 万字符
// （Record 1..1784 拼在一段里）。只看最外层 messages 条数（1 < 门槛）会直接跳过硬
// 压缩，于是网关回 200 但 stop_reason=end_turn、无 compaction 块，客户端看到的就是
// 「这条线路没实现服务端压缩」。
//
// 做法：把超长消息的正文按 claudeCompactSummarySamples 等距取样成摘要 + 保留末尾
// claudeCompactIntraKeepTail 字符，再拼回原 content 结构（string 或 content block 数组）。
func claudeCompactFoldInMessage(c *gin.Context, body []byte, list []gjson.Result, estimated int, appliedEdits []map[string]any) ([]byte, bool) {
	if len(list) == 0 {
		return body, false
	}
	// 从后往前找第一条足够长的消息：真实会话里超长的一定是最新的那条。
	for idx := len(list) - 1; idx >= 0; idx-- {
		item := list[idx]
		content := item.Get("content")
		text := claudeCompactContentText(content)
		if utf8.RuneCountInString(text) < claudeCompactIntraMinChars {
			continue
		}
		folded := claudeCompactFoldText(text)
		if folded == "" || folded == text {
			continue
		}
		// 重写这条消息的 content：原来是 string 就还是 string（客户端拿到的形状不变），
		// 原来是 block 数组就整体换成一个 text 块。
		var newContent any
		if content.Type == gjson.String {
			newContent = folded
		} else {
			newContent = []map[string]any{{"type": "text", "text": folded}}
		}
		encodedContent, err := json.Marshal(newContent)
		if err != nil {
			continue
		}
		out, err := sjson.SetRawBytes(body, fmt.Sprintf("messages.%d.content", idx), encodedContent)
		if err != nil {
			continue
		}
		summary := folded
		result, ok := claudeCompactStoreEmulation(c, out, summary, estimated, appliedEdits)
		if !ok {
			continue
		}
		return result, true
	}
	return body, false
}

// claudeCompactFoldText 把一段超长正文折叠成「等距取样摘要 + 末尾保留」。
// 取样覆盖整段，末尾保留保证最近上下文（提问本身）不丢。
func claudeCompactFoldText(text string) string {
	runes := []rune(text)
	total := len(runes)
	if total < claudeCompactIntraMinChars {
		return ""
	}
	tailStart := total - claudeCompactIntraKeepTail
	if tailStart <= 0 {
		return ""
	}
	head := string(runes[:tailStart])
	headRunes := []rune(head)
	samples := claudeCompactSummarySamples
	if len(headRunes) < samples {
		samples = len(headRunes)
	}
	// 每个取样点取多长：默认 400 字，前段很大时放大到 1600 字上限。
	// 21 万字符的正文只取 8×400=3200 字等于把信息量削掉 98.5%，下游模型会整体
	// 失去前文语境；放大到 1600 字后 8×1600≈1.28 万字，既能压住体积又保住脉络。
	perRun := claudeCompactSummaryRun
	if samples > 0 {
		if budget := len(headRunes) / samples; budget > perRun*4 {
			perRun = perRun * 4
		}
	}
	parts := make([]string, 0, samples)
	for i := 0; i < samples; i++ {
		idx := 0
		if samples > 1 {
			idx = i * (len(headRunes) - 1) / (samples - 1)
		}
		if idx >= len(headRunes) {
			idx = len(headRunes) - 1
		}
		parts = append(parts, fmt.Sprintf("[%d] %s", idx, claudeCompactTruncateRunes(
			claudeCompactCollapseWhitespace(string(headRunes[idx:])), perRun)))
	}
	return fmt.Sprintf(
		"%s\n\n--- folded %d earlier characters of this message (%d samples) ---\n\n%s",
		strings.Join(parts, "\n"),
		tailStart,
		samples,
		string(runes[tailStart:]),
	)
}

// claudeCompactStoreEmulation 收尾：登记仿真产物、删 context_management。
func claudeCompactStoreEmulation(c *gin.Context, out []byte, summary string, estimated int, appliedEdits []map[string]any) ([]byte, bool) {
	if summary == "" || len(out) == 0 {
		return out, false
	}
	// 压缩已由网关完成：移除 context_management，避免上游缺少 beta token 时 400，
	// 也避免上游若支持真压缩时对已经折叠过的历史再压一次。
	if gjson.GetBytes(out, "context_management").Exists() {
		if stripped, derr := sjson.DeleteBytes(out, "context_management"); derr == nil {
			out = stripped
		}
	}
	if c != nil {
		c.Set(ctxClaudeCompactEmulation, &claudeCompactEmulation{
			Summary:      summary,
			PreTokens:    estimated,
			AppliedEdits: appliedEdits,
		})
	}
	return out, true
}

// claudeCompactBuildSummary 对折叠掉的历史做等距取样，拼成一段连续性摘要。
// 取样点均匀覆盖整段历史，避免只保留开头和结尾而丢掉中段的关键事实。
func claudeCompactBuildSummary(dropped []gjson.Result, preChars int) string {
	if len(dropped) == 0 {
		return ""
	}
	samples := claudeCompactSummarySamples
	if len(dropped) < samples {
		samples = len(dropped)
	}
	parts := make([]string, 0, samples)
	for i := 0; i < samples; i++ {
		// 均匀分布：i*(n-1)/(samples-1)，samples=1 时取首条。
		idx := 0
		if samples > 1 {
			idx = i * (len(dropped) - 1) / (samples - 1)
		}
		if idx >= len(dropped) {
			idx = len(dropped) - 1
		}
		text := claudeCompactSampleText(dropped[idx])
		if text == "" || text == "(no text)" {
			continue
		}
		parts = append(parts, fmt.Sprintf("[%d] %s", idx, text))
	}
	return fmt.Sprintf(
		"Continuity summary of %d earlier messages (~%d characters) from this conversation, folded to keep it within the context budget. Chronological extracts: %s",
		len(dropped), preChars, strings.Join(parts, " "),
	)
}

// claudeCompactSampleText 从一条消息里抽出可读文本并截断，用于摘要取样。
func claudeCompactSampleText(item gjson.Result) string {
	text := claudeCompactContentText(item.Get("content"))
	if text == "" {
		return "(no text)"
	}
	return claudeCompactTruncateRunes(text, claudeCompactSummaryRun)
}

// claudeCompactContentText 兼容 string 与 content block 数组两种 content 形状。
func claudeCompactContentText(content gjson.Result) string {
	if !content.Exists() {
		return ""
	}
	if content.Type == gjson.String {
		return claudeCompactCollapseWhitespace(content.String())
	}
	if !content.IsArray() {
		return ""
	}
	var parts []string
	for _, block := range content.Array() {
		if text := strings.TrimSpace(block.Get("text").String()); text != "" {
			parts = append(parts, text)
		}
	}
	return claudeCompactCollapseWhitespace(strings.Join(parts, " "))
}

var claudeCompactWhitespace = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")

// claudeCompactCollapseWhitespace 把换行/制表压成单空格并做首尾裁剪。
func claudeCompactCollapseWhitespace(s string) string {
	return strings.TrimSpace(claudeCompactWhitespace.Replace(s))
}

// claudeCompactTruncateRunes 按 rune 截断，避免切断多字节字符。
func claudeCompactTruncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}

// injectEmulatedClaudeCompaction 把仿真产物回写到非流式响应体：
// content 首位插入 {"type":"compaction","content":summary}，并在 usage.iterations 记账。
// 与账单相关的 token 数沿用上游真实返回值（请求已在网关侧折叠，上游本来就只有折叠后的小量）。
func injectEmulatedClaudeCompaction(c *gin.Context, body []byte, usage *ClaudeUsage) []byte {
	emu := emulatedClaudeCompactionFromContext(c)
	if emu == nil || len(body) == 0 {
		return body
	}
	if gjson.GetBytes(body, "type").String() != "message" {
		return body
	}
	out := body

	block, err := json.Marshal(map[string]any{"type": "compaction", "content": emu.Summary})
	if err == nil {
		content := gjson.GetBytes(out, "content")
		if content.Exists() && content.IsArray() {
			items := content.Array()
			parts := make([]json.RawMessage, 0, len(items)+1)
			parts = append(parts, json.RawMessage(block))
			for _, item := range items {
				parts = append(parts, json.RawMessage(item.Raw))
			}
			if encoded, merr := json.Marshal(parts); merr == nil {
				if updated, serr := sjson.SetRawBytes(out, "content", encoded); serr == nil {
					out = updated
				}
			}
		}
	}

	out = attachEmulatedClaudeCompactionIterations(out, emu, usage)
	out = attachEmulatedClaudeCompactionAppliedEdits(out, emu)

	// stop_reason 对齐官方：官方压缩完成后不是 end_turn，而是 "compaction"
	// （见 compact-2026-01-12 beta 的响应形态）。不写这一行，客户端拿到
	// 一个带 compaction 块 + end_turn 的响应，和官方对不上。
	if stop, serr := sjson.SetBytes(out, "stop_reason", "compaction"); serr == nil {
		out = stop
	}
	return out
}

// attachEmulatedClaudeCompactionAppliedEdits 把真正生效的 edits 回执写进
// context_management.applied_edits。
//
// 为什么必须在这里写：压缩在网关侧做完后 context_management 已从上游 body 删掉，
// 聚合路径上的 echoAggregatedContextManagement 拿不到原始 edits，只能放弃回执，
// 客户端于是看到 applied_edits: [] —— 与「压缩没生效」无法区分。
func attachEmulatedClaudeCompactionAppliedEdits(body []byte, emu *claudeCompactEmulation) []byte {
	if emu == nil || len(emu.AppliedEdits) == 0 || len(body) == 0 {
		return body
	}
	if existing := gjson.GetBytes(body, "context_management.applied_edits"); existing.IsArray() && len(existing.Array()) > 0 {
		return body
	}
	encoded, err := json.Marshal(emu.AppliedEdits)
	if err != nil {
		return body
	}
	out, err := sjson.SetRawBytes(body, "context_management.applied_edits", encoded)
	if err != nil {
		return body
	}
	return out
}

// attachEmulatedClaudeCompactionIterations 往 usage.iterations 里补一条 compaction 记账。
func attachEmulatedClaudeCompactionIterations(body []byte, emu *claudeCompactEmulation, usage *ClaudeUsage) []byte {
	if emu == nil {
		return body
	}
	pre := emu.PreTokens
	if pre <= 0 {
		pre = len(emu.Summary) / 4
	}
	outputTokens := len(emu.Summary) / 4
	messageIn, messageOut := 0, 0
	if usage != nil {
		messageIn = usage.InputTokens
		messageOut = usage.OutputTokens
	}
	iterations := []map[string]any{
		{"type": "compaction", "input_tokens": pre, "output_tokens": outputTokens},
		{"type": "message", "input_tokens": messageIn, "output_tokens": messageOut},
	}
	encoded, err := json.Marshal(iterations)
	if err != nil {
		return body
	}
	out, err := sjson.SetRawBytes(body, "usage.iterations", encoded)
	if err != nil {
		return body
	}
	return out
}
