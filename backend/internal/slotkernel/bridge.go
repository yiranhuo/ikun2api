package slotkernel

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ---- Anthropic Messages 请求体 → CC stream-json stdin 帧（P1-08）----

// SlotIncompatibleReason 返回该 Anthropic Messages 请求体「不能走槽内核 v1」的稳定短原因；
// 返回 "" 表示可走槽路径。v1 边界：tools（非空）/ tool_choice / mcp_servers / thinking /
// system（任意）/ stop_sequences / container / context_management / output_config / output_format，
// 以及最后一条消息不是纯文本（content 只能是 string 或 [{type:"text",text:...}]）。
// 其它元数据字段（metadata、temperature、top_p 等）不影响判定。
func SlotIncompatibleReason(body []byte) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return "invalid_body"
	}
	// tools：空数组等价于没有 tools（CC 端 --tools "" 已保证请求 tools:[]）。
	if v, ok := presentRaw(fields, "tools"); ok {
		var tools []json.RawMessage
		if err := json.Unmarshal(v, &tools); err != nil || len(tools) > 0 {
			return "tools"
		}
	}
	for _, key := range []string{
		"tool_choice", "mcp_servers", "thinking", "system", "stop_sequences",
		"container", "context_management", "output_config", "output_format",
	} {
		if _, ok := presentRaw(fields, key); ok {
			return key
		}
	}
	_, reason := lastUserText(fields)
	return reason
}

// presentRaw：字段存在且值不是 JSON null。
func presentRaw(fields map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	v, ok := fields[key]
	if !ok {
		return nil, false
	}
	trimmed := bytes.TrimSpace(v)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	return trimmed, true
}

type anthropicMessage struct {
	Role    json.RawMessage `json:"role"`
	Content json.RawMessage `json:"content"`
}

// lastUserText 从最后一条消息里抽取纯文本；第二返回值非空表示不可用。
// 多条 text block 用 "\n" 连接。空文本同样视为不可用（non_text_content）。
func lastUserText(fields map[string]json.RawMessage) (string, string) {
	rawMsgs, ok := fields["messages"]
	if !ok {
		return "", "messages"
	}
	var msgs []anthropicMessage
	if err := json.Unmarshal(rawMsgs, &msgs); err != nil || len(msgs) == 0 {
		return "", "messages"
	}
	last := msgs[len(msgs)-1]
	var role string
	if len(last.Role) == 0 || json.Unmarshal(last.Role, &role) != nil {
		return "", "last_message_not_user"
	}
	if role != "user" {
		return "", "last_message_not_user"
	}
	trimmed := bytes.TrimSpace(last.Content)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", "non_text_content"
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil || text == "" {
			return "", "non_text_content"
		}
		return text, ""
	case '[':
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &blocks); err != nil || len(blocks) == 0 {
			return "", "non_text_content"
		}
		parts := make([]string, 0, len(blocks))
		for _, b := range blocks {
			if b.Type != "text" {
				return "", "non_text_content"
			}
			parts = append(parts, b.Text)
		}
		text := strings.Join(parts, "\n")
		if text == "" {
			return "", "non_text_content"
		}
		return text, ""
	default:
		return "", "non_text_content"
	}
}

type ccUserFrame struct {
	Type      string        `json:"type"`
	Message   ccUserMessage `json:"message"`
	SessionID string        `json:"session_id,omitempty"`
}

type ccUserMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// AnthropicBodyToStdinFrames 把 Anthropic Messages API 请求体转成喂给 CC 进程的 stream-json
// stdin 帧。只有最后一条 user 消息成为本轮输入；历史消息不上送（槽内 CC 自带会话）。
// 请求体不可用于槽路径时返回错误：缺少 messages、最后一条不是 user、内容不是纯文本
// （non_text_content），或命中 SlotIncompatibleReason 的 v1 边界（unsupported for slot v1）。
func AnthropicBodyToStdinFrames(body []byte, sessionID string) ([][]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("slotkernel: invalid request body: %w", err)
	}
	if fields == nil {
		return nil, errors.New("slotkernel: request body is not a JSON object")
	}
	rawMsgs, ok := fields["messages"]
	if !ok {
		return nil, errors.New("slotkernel: request has no messages")
	}
	var msgs []anthropicMessage
	if err := json.Unmarshal(rawMsgs, &msgs); err != nil {
		return nil, fmt.Errorf("slotkernel: messages is not a valid array: %w", err)
	}
	if len(msgs) == 0 {
		return nil, errors.New("slotkernel: request has no messages")
	}
	var role string
	if len(msgs[len(msgs)-1].Role) == 0 || json.Unmarshal(msgs[len(msgs)-1].Role, &role) != nil || role != "user" {
		return nil, errors.New("slotkernel: last message role must be \"user\"")
	}
	text, reason := lastUserText(fields)
	if reason == "non_text_content" {
		return nil, errors.New("slotkernel: unsupported for slot v1: non_text_content")
	}
	if reason != "" {
		return nil, fmt.Errorf("slotkernel: unsupported for slot v1: %s", reason)
	}
	// tools（非空）/ tool_choice / system / thinking 等 v1 边界字段：命中即拒绝。
	if r := SlotIncompatibleReason(body); r != "" {
		return nil, fmt.Errorf("slotkernel: unsupported for slot v1: %s", r)
	}
	frame := ccUserFrame{
		Type:      "user",
		Message:   ccUserMessage{Role: "user", Content: text},
		SessionID: sessionID,
	}
	data, err := marshalJSONNoEscape(frame)
	if err != nil {
		return nil, fmt.Errorf("slotkernel: encode stdin frame: %w", err)
	}
	return [][]byte{data}, nil
}

// marshalJSONNoEscape 编码为单行 JSON（不转义 <、>、&），不带结尾换行。
func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// ---- Bridge：stream-json 事件 → Anthropic SSE / 聚合响应 ----

// BridgeState 是单次请求跨多次 Bridge 调用的事件累积状态。
type BridgeState struct {
	SessionID                string
	SawStreamEvent           bool // 至少转发过一条 stream_event
	SawMessageStop           bool // 已转发（或补发）过 message_stop
	Started                  bool // 调用方是否已写响应头（Bridge 不读不写）
	Model                    string
	InputTokens              int
	OutputTokens             int
	CacheCreationInputTokens int
	CacheReadInputTokens     int
	CacheCreation5mTokens    int
	CacheCreation1hTokens    int
	StopReason               string
	IsError                  bool
	ErrorSubtype             string
	ErrorMessage             string
	ResultText               string
	Usage                    json.RawMessage // result.usage 原文
	// G6: presence tracking. usageFields records which token counters were
	// actually reported by the provider (never guessed as 0). usageComplete is
	// set when the provider reported a terminal result carrying usage.
	usageFields   map[string]bool
	usageComplete bool

	// BridgeAggregate 承载非流式（stream=false）聚合文本（s.Text）。
	BridgeAggregate

	sawResultError bool
	apiErrorStatus json.RawMessage // result.api_error_status 原文（用于非流式错误类型映射）
}

// BridgeToolUse 是非流式聚合时收集到的一条 tool_use 块。
type BridgeToolUse struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// BridgeAggregate 收集 assistant 输出文本与 tool_use 块，供非流式聚合响应使用。
type BridgeAggregate struct {
	Text     strings.Builder
	ToolUses []BridgeToolUse
}

// ccUsage 是 stream-json 里各处 usage 对象的并集（字段可缺省：SSE 的 message_delta
// 只带 output_tokens，缺省字段不能把已记录的值清零）。
type ccUsage struct {
	InputTokens              *int `json:"input_tokens"`
	OutputTokens             *int `json:"output_tokens"`
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
	CacheCreation            *struct {
		Ephemeral5mInputTokens *int `json:"ephemeral_5m_input_tokens"`
		Ephemeral1hInputTokens *int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

// applyUsage 只更新 usage 中实际出现的字段。
func applyUsage(s *BridgeState, u *ccUsage) {
	if s == nil || u == nil {
		return
	}
	if s.usageFields == nil {
		s.usageFields = map[string]bool{}
	}
	if u.InputTokens != nil {
		s.InputTokens = *u.InputTokens
		s.usageFields["input_tokens"] = true
	}
	if u.OutputTokens != nil {
		s.OutputTokens = *u.OutputTokens
		s.usageFields["output_tokens"] = true
	}
	if u.CacheCreationInputTokens != nil {
		s.CacheCreationInputTokens = *u.CacheCreationInputTokens
		s.usageFields["cache_creation_input_tokens"] = true
	}
	if u.CacheReadInputTokens != nil {
		s.CacheReadInputTokens = *u.CacheReadInputTokens
		s.usageFields["cache_read_input_tokens"] = true
	}
	if u.CacheCreation != nil {
		if u.CacheCreation.Ephemeral5mInputTokens != nil {
			s.CacheCreation5mTokens = *u.CacheCreation.Ephemeral5mInputTokens
			s.usageFields["cache_creation.ephemeral_5m_input_tokens"] = true
		}
		if u.CacheCreation.Ephemeral1hInputTokens != nil {
			s.CacheCreation1hTokens = *u.CacheCreation.Ephemeral1hInputTokens
			s.usageFields["cache_creation.ephemeral_1h_input_tokens"] = true
		}
	}
}

// UsageFieldPresent reports whether the provider actually reported the given
// token counter (G6). A zero value with present=false is "missing", not "0".
func (s *BridgeState) UsageFieldPresent(field string) bool {
	if s == nil {
		return false
	}
	return s.usageFields[field]
}

// UsageComplete reports whether the provider delivered a terminal result that
// carried usage (G6). When false the aggregates are partial and must not be
// recorded as a complete bill.
func (s *BridgeState) UsageComplete() bool {
	return s != nil && s.usageComplete
}

// UsageMissingFields lists the required counters the provider did not report.
func (s *BridgeState) UsageMissingFields() []string {
	if s == nil {
		return nil
	}
	required := []string{"input_tokens", "output_tokens"}
	var missing []string
	for _, f := range required {
		if !s.UsageFieldPresent(f) {
			missing = append(missing, f)
		}
	}
	return missing
}

type streamEventEnvelope struct {
	Type      string          `json:"type"`
	Event     json.RawMessage `json:"event"`
	SessionID string          `json:"session_id"`
}

type nestedStreamEvent struct {
	Type    string `json:"type"`
	Message *struct {
		Model string   `json:"model"`
		Usage *ccUsage `json:"usage"`
	} `json:"message"`
	Delta *struct {
		StopReason string `json:"stop_reason"`
	} `json:"delta"`
	Usage *ccUsage `json:"usage"`
}

type ccAssistantContentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type ccAssistantPayload struct {
	Message *struct {
		Model      string                    `json:"model"`
		Content    []ccAssistantContentBlock `json:"content"`
		StopReason string                    `json:"stop_reason"`
		Usage      *ccUsage                  `json:"usage"`
	} `json:"message"`
}

// collectToolUses 把 assistant 消息里的 tool_use 块按 id 去重后追加到聚合状态。
func (s *BridgeState) collectToolUses(blocks []ccAssistantContentBlock) {
	for _, b := range blocks {
		if b.Type != "tool_use" || b.ID == "" {
			continue
		}
		dup := false
		for _, u := range s.ToolUses {
			if u.ID == b.ID {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		in := b.Input
		if len(bytes.TrimSpace(in)) == 0 || string(bytes.TrimSpace(in)) == "null" {
			in = json.RawMessage(`{}`)
		}
		s.ToolUses = append(s.ToolUses, BridgeToolUse{ID: b.ID, Name: b.Name, Input: in})
	}
}

type ccResultPayload struct {
	Subtype        string          `json:"subtype"`
	IsError        bool            `json:"is_error"`
	Result         string          `json:"result"`
	StopReason     string          `json:"stop_reason"`
	SessionID      string          `json:"session_id"`
	Usage          json.RawMessage `json:"usage"`
	APIErrorStatus json.RawMessage `json:"api_error_status"`
	Errors         json.RawMessage `json:"errors"`
}

// Bridge 把一行 stream-json 事件翻译成 0..N 次 SSE 写出并更新 state。
//   - system/init：记录 SessionID，无输出；其它 system/*：无输出
//   - stream_event：原样转发嵌套 event（`event: <type>\ndata: <raw event>\n\n`），
//     并从 message_start / message_delta 读取 model、usage、stop_reason；message_stop 置位
//   - assistant：永不产生 SSE 输出，只做状态兜底（ResultText / Model）
//   - user：无输出
//   - result：解析 usage / is_error / subtype / result；成功且此前从未见过 message_stop
//     时补发一条 message_stop；错误时发 error 事件（529/429 → overloaded_error，其余 api_error）
//
// 只有 WriteSSE 失败（写客户端 io 错误）才返回非 nil error。
func Bridge(ev StreamEvent, w SSEWriter, state *BridgeState) error {
	if state == nil {
		return errors.New("slotkernel: nil bridge state")
	}
	if w == nil {
		return errors.New("slotkernel: nil sse writer")
	}
	if state.SessionID == "" && ev.SessionID != "" {
		state.SessionID = ev.SessionID
	}
	switch ev.Type {
	case "system":
		if ev.Subtype == "init" {
			var p struct {
				SessionID string `json:"session_id"`
			}
			if len(ev.Raw) > 0 && json.Unmarshal(ev.Raw, &p) == nil && p.SessionID != "" {
				state.SessionID = p.SessionID
			}
		}
		return nil
	case "stream_event":
		return bridgeStreamEvent(ev, w, state)
	case "assistant":
		bridgeAssistantState(ev, state)
		return nil
	case "result":
		return bridgeResult(ev, w, state)
	default:
		// user 以及未知类型：无输出。
		return nil
	}
}

func bridgeStreamEvent(ev StreamEvent, w SSEWriter, state *BridgeState) error {
	if len(ev.Raw) == 0 {
		return nil
	}
	var env streamEventEnvelope
	if err := json.Unmarshal(ev.Raw, &env); err != nil {
		return nil
	}
	if env.SessionID != "" && state.SessionID == "" {
		state.SessionID = env.SessionID
	}
	if len(env.Event) == 0 || string(bytes.TrimSpace(env.Event)) == "null" {
		return nil
	}
	var probe nestedStreamEvent
	if err := json.Unmarshal(env.Event, &probe); err != nil || probe.Type == "" {
		return nil
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, env.Event); err != nil {
		return nil
	}
	if err := w.WriteSSE(probe.Type, compact.Bytes()); err != nil {
		return err
	}
	state.SawStreamEvent = true
	switch probe.Type {
	case "message_start":
		if probe.Message != nil {
			if probe.Message.Model != "" {
				state.Model = probe.Message.Model
			}
			applyUsage(state, probe.Message.Usage)
		}
	case "message_delta":
		if probe.Delta != nil && probe.Delta.StopReason != "" {
			state.StopReason = probe.Delta.StopReason
		}
		applyUsage(state, probe.Usage)
	case "message_stop":
		state.SawMessageStop = true
	}
	return nil
}

// bridgeAssistantState：assistant 行只补状态，不写 SSE。
func bridgeAssistantState(ev StreamEvent, state *BridgeState) {
	if len(ev.Raw) == 0 {
		return
	}
	var p ccAssistantPayload
	if err := json.Unmarshal(ev.Raw, &p); err != nil || p.Message == nil {
		return
	}
	if state.Model == "" && p.Message.Model != "" {
		state.Model = p.Message.Model
	}
	if state.ResultText != "" {
		return
	}
	var texts []string
	for _, b := range p.Message.Content {
		if b.Type == "text" && b.Text != "" {
			texts = append(texts, b.Text)
		}
	}
	if len(texts) > 0 {
		state.ResultText = strings.Join(texts, "\n")
	}
}

// applyResult 把 result 行写入 state，并返回解析后的载荷。
func (s *BridgeState) applyResult(ev StreamEvent) ccResultPayload {
	var p ccResultPayload
	if len(ev.Raw) > 0 {
		_ = json.Unmarshal(ev.Raw, &p)
	}
	if p.Subtype == "" {
		p.Subtype = ev.Subtype
	}
	if !p.IsError {
		p.IsError = ev.IsError
	}
	if p.Result == "" {
		p.Result = ev.Result
	}
	if p.SessionID == "" {
		p.SessionID = ev.SessionID
	}
	if p.SessionID != "" {
		s.SessionID = p.SessionID
	}
	isErr := p.IsError || (p.Subtype != "" && p.Subtype != "success")
	s.IsError = isErr
	s.ErrorSubtype = p.Subtype
	s.apiErrorStatus = append(json.RawMessage(nil), p.APIErrorStatus...)
	if len(p.Usage) > 0 && string(bytes.TrimSpace(p.Usage)) != "null" {
		s.Usage = append(json.RawMessage(nil), p.Usage...)
		var u ccUsage
		if err := json.Unmarshal(p.Usage, &u); err == nil {
			applyUsage(s, &u)
		}
	}
	// G6: a terminal result event has been delivered. Usage is "complete" only
	// when that result actually carried a usage object.
	s.usageComplete = len(p.Usage) > 0 && string(bytes.TrimSpace(p.Usage)) != "null"
	if p.StopReason != "" {
		s.StopReason = p.StopReason
	}
	if p.Result != "" {
		s.ResultText = p.Result
	}
	if isErr {
		msg := p.Result
		if msg == "" && len(p.Errors) > 0 && string(bytes.TrimSpace(p.Errors)) != "null" {
			msg = string(bytes.TrimSpace(p.Errors))
		}
		if msg == "" {
			sub := p.Subtype
			if sub == "" {
				sub = "unknown"
			}
			msg = fmt.Sprintf("slot kernel: claude code reported an error (subtype=%s)", sub)
		}
		s.ErrorMessage = msg
	}
	return p
}

// mapResultErrorType：错误文案或 api_error_status 提到 529/429 → overloaded_error，其余 api_error。
func mapResultErrorType(message string, apiStatus json.RawMessage) string {
	statusText := string(bytes.TrimSpace(apiStatus))
	for _, hay := range []string{message, statusText} {
		if strings.Contains(hay, "529") || strings.Contains(hay, "429") {
			return "overloaded_error"
		}
	}
	return "api_error"
}

type sseErrorPayload struct {
	Type  string         `json:"type"`
	Error sseErrorDetail `json:"error"`
}

type sseErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func bridgeResult(ev StreamEvent, w SSEWriter, state *BridgeState) error {
	p := state.applyResult(ev)
	if state.IsError {
		if state.sawResultError {
			return nil
		}
		errType := mapResultErrorType(state.ErrorMessage, p.APIErrorStatus)
		data, err := marshalJSONNoEscape(sseErrorPayload{
			Type:  "error",
			Error: sseErrorDetail{Type: errType, Message: state.ErrorMessage},
		})
		if err != nil {
			return nil
		}
		if err := w.WriteSSE("error", data); err != nil {
			return err
		}
		state.sawResultError = true
		return nil
	}
	if state.SawMessageStop {
		return nil
	}
	if err := w.WriteSSE("message_stop", []byte(`{"type":"message_stop"}`)); err != nil {
		return err
	}
	state.SawMessageStop = true
	return nil
}

// AggregateCollect 是非流式（stream=false）路径的事件收集器：累积 assistant 文本，
// 并用 result 的 usage / stop_reason / is_error 覆盖最终状态。stream_event 与 user 忽略。
func (s *BridgeState) AggregateCollect(ev StreamEvent) {
	if s == nil {
		return
	}
	if s.SessionID == "" && ev.SessionID != "" {
		s.SessionID = ev.SessionID
	}
	switch ev.Type {
	case "system":
		if ev.Subtype == "init" {
			var p struct {
				SessionID string `json:"session_id"`
			}
			if len(ev.Raw) > 0 && json.Unmarshal(ev.Raw, &p) == nil && p.SessionID != "" {
				s.SessionID = p.SessionID
			}
		}
	case "assistant":
		if len(ev.Raw) == 0 {
			return
		}
		var p ccAssistantPayload
		if err := json.Unmarshal(ev.Raw, &p); err != nil || p.Message == nil {
			return
		}
		if p.Message.Model != "" && s.Model == "" {
			s.Model = p.Message.Model
		}
		if p.Message.StopReason != "" {
			s.StopReason = p.Message.StopReason
		}
		applyUsage(s, p.Message.Usage)
		for _, b := range p.Message.Content {
			if b.Type == "tool_use" {
				s.collectToolUses([]ccAssistantContentBlock{b})
				continue
			}
			if b.Type != "text" || b.Text == "" {
				continue
			}
			if s.Text.Len() > 0 {
				s.Text.WriteString("\n")
			}
			s.Text.WriteString(b.Text)
		}
	case "result":
		s.applyResult(ev)
	}
}

// SlotResultError 表示这条 result 是错误结果（is_error=true 或 subtype!=success）。
type SlotResultError struct {
	Type           string // 映射后的 SSE 错误类型：overloaded_error / api_error
	Subtype        string
	Message        string
	APIErrorStatus json.RawMessage
}

func (e *SlotResultError) Error() string {
	return fmt.Sprintf("slotkernel: result error (%s/%s): %s", e.Type, e.Subtype, e.Message)
}

type nonStreamingMessage struct {
	ID           string                `json:"id"`
	Type         string                `json:"type"`
	Role         string                `json:"role"`
	Model        string                `json:"model"`
	Content      []nonStreamingContent `json:"content"`
	StopReason   string                `json:"stop_reason"`
	StopSequence *string               `json:"stop_sequence"`
	Usage        nonStreamingUsage     `json:"usage"`
}

type nonStreamingContent struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

type nonStreamingUsage struct {
	InputTokens              int                       `json:"input_tokens"`
	OutputTokens             int                       `json:"output_tokens"`
	CacheCreationInputTokens int                       `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int                       `json:"cache_read_input_tokens"`
	CacheCreation            nonStreamingCacheCreation `json:"cache_creation"`
}

type nonStreamingCacheCreation struct {
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
}

func newMessageID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("msg_%d", time.Now().UnixNano())
	}
	return "msg_" + hex.EncodeToString(b[:])
}

// NonStreamingResponse 生成完整的 Anthropic Messages 非流式响应体：
//
//	{"id":"msg_...","type":"message","role":"assistant","model":...,
//	 "content":[{"type":"text","text":...}],"stop_reason":"end_turn",
//	 "stop_sequence":null,"usage":{...}}
//
// model 参数非空优先，否则用事件里记录的 model。错误结果返回 *SlotResultError。
func (s *BridgeState) NonStreamingResponse(model string) ([]byte, error) {
	if s == nil {
		return nil, errors.New("slotkernel: nil bridge state")
	}
	if s.IsError || (s.ErrorSubtype != "" && s.ErrorSubtype != "success") {
		msg := s.ErrorMessage
		if msg == "" {
			msg = fmt.Sprintf("slot kernel: claude code reported an error (subtype=%s)", s.ErrorSubtype)
		}
		return nil, &SlotResultError{
			Type:           mapResultErrorType(msg, s.apiErrorStatus),
			Subtype:        s.ErrorSubtype,
			Message:        msg,
			APIErrorStatus: append(json.RawMessage(nil), s.apiErrorStatus...),
		}
	}
	if model == "" {
		model = s.Model
	}
	text := s.Text.String()
	if text == "" {
		text = s.ResultText
	}
	stopReason := s.StopReason
	if stopReason == "" {
		if len(s.ToolUses) > 0 {
			stopReason = "tool_use"
		} else {
			stopReason = "end_turn"
		}
	}
	content := make([]nonStreamingContent, 0, len(s.ToolUses)+1)
	if len(s.ToolUses) == 0 || text != "" {
		content = append(content, nonStreamingContent{Type: "text", Text: text})
	}
	for _, u := range s.ToolUses {
		content = append(content, nonStreamingContent{Type: "tool_use", ID: u.ID, Name: u.Name, Input: u.Input})
	}
	msg := nonStreamingMessage{
		ID:           newMessageID(),
		Type:         "message",
		Role:         "assistant",
		Model:        model,
		Content:      content,
		StopReason:   stopReason,
		StopSequence: nil,
		Usage: nonStreamingUsage{
			InputTokens:              s.InputTokens,
			OutputTokens:             s.OutputTokens,
			CacheCreationInputTokens: s.CacheCreationInputTokens,
			CacheReadInputTokens:     s.CacheReadInputTokens,
			CacheCreation: nonStreamingCacheCreation{
				Ephemeral5mInputTokens: s.CacheCreation5mTokens,
				Ephemeral1hInputTokens: s.CacheCreation1hTokens,
			},
		},
	}
	data, err := marshalJSONNoEscape(msg)
	if err != nil {
		return nil, fmt.Errorf("slotkernel: encode non-streaming response: %w", err)
	}
	return data, nil
}
