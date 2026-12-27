package slotkernel

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/MACOS-DO/sub4api/internal/pkg/claude"
)

// rawJSONID 把 JSON-RPC id 以原始字节透传出去（不经 float64，避免 >2^53 的整数被改写）。
func rawJSONID(id json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(id)
	if len(trimmed) == 0 {
		return json.RawMessage("null")
	}
	return json.RawMessage(append([]byte(nil), trimmed...))
}

// ---- SDK MCP 桥（P1-16）：客户端 tools 经官方 SDK MCP 通道交给真 CC 进程 ----
//
// 真 CC 进程以 `--tools ""` 启动（不带 CLI 内置工具）；客户端 tools 由网关在
// initialize 控制帧里以 `sdkMcpServers:["client"]` 声明，CLI 通过
// `control_request{subtype:"mcp_message",server_name:"client"}` 发 tools/list、
// tools/call 回来。进程环境带 CLAUDE_AGENT_SDK_MCP_NO_PREFIX=1，工具名保持原名。

const (
	slotMCPServerName  = "client"
	slotMCPProtoVer    = "2025-11-25"
	slotMCPInitVersion = "1.0.0"
	// slotMCPToolTimeoutMS 给 SDK MCP 工具调用一个足够长的等待窗口（客户端可能在
	// 两轮 HTTP 请求之间停留任意时间；网关自己用请求超时/租约回收兜底）。
	slotMCPToolTimeoutMS = 600000
)

// MCPTool 是发给 CLI 的 MCP 工具定义（tools/list 的 result.tools 元素）。
type MCPTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
	// CacheControl 透传调用方 tools[].cache_control 断点（G15）。SDK MCP 的
	// tools/list 允许附加字段；CLI 是否把它带到上游请求未在本仓库内验证，
	// 网关层不再主动丢弃调用方断点。
	CacheControl json.RawMessage `json:"cache_control,omitempty"`
}

// SlotToolResult 是客户端在下一轮请求里回传的一个 tool_result。
type SlotToolResult struct {
	ToolUseID string `json:"tool_use_id"`
	Content   string `json:"content"`
	IsError   bool   `json:"is_error,omitempty"`
}

// SlotTurn 是从一次 Anthropic /v1/messages 请求体里解出来的「槽需要的东西」。
type SlotTurn struct {
	SessionID    string
	Text         string // 最后一条 user 消息里的文本块（"\n" 连接）
	HasText      bool
	ToolResults  []SlotToolResult
	SystemBlocks []string // 过滤掉 billing 行后的客户端 system 文本块
	Tools        []MCPTool
	ThinkingType string // ""|"adaptive"|"enabled"|"disabled"
	ThinkingMax  *int   // nil=不改；0=disabled；>0=enabled budget
	Model        string
	Hash         string // system+tools+model 的指纹（变了要重建槽进程）

	// ToolResultNonText is true when at least one tool_result block carried a
	// non-text content block (e.g. image) that flattenToolResultContent would
	// have replaced with the "(non-text content)" placeholder. The M1 slot path
	// keeps its legacy flatten behaviour; the crag kernel must NOT silently
	// drop such content and falls back to the HTTP upstream instead.
	ToolResultNonText bool
	// SystemNonText is true when the caller's system field carried a non-text
	// block (e.g. image) which parseSystemBlocks drops. Same crag contract:
	// explicit HTTP fallback rather than silent loss.
	SystemNonText bool

	// History holds every caller message before the trigger message (role +
	// raw content, text / tool_use / tool_result blocks as sent by the client).
	// The CRAG kernel seeds its transcript from it on cold start (G1).
	History []SlotMessage
	// HistoryNonText is true when a prior history message carried a block the
	// text-only seed cannot represent (image/document). Same contract as
	// SystemNonText: the CRAG path falls back to HTTP rather than dropping it.
	HistoryNonText bool

	// NonBridgeableTools lists caller tools the SDK MCP bridge cannot honour:
	// provider-managed tool types (web_search_*, code_execution_*, bash_*, ...)
	// or tools without an input_schema. The legacy M1 slot keeps its historical
	// "fill {"type":"object"}" behaviour; the CRAG path rejects the request
	// with 400 invalid_request_error instead of bridging a server tool as a
	// client function.
	NonBridgeableTools []string
}

type anthropicToolDef struct {
	Name         string          `json:"name"`
	Type         string          `json:"type,omitempty"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema"`
	CacheControl json.RawMessage `json:"cache_control,omitempty"`
}

// SlotMessage is one prior caller message (role + raw content) carried for
// cold-start history import (G1). The trigger message is not included: it is
// delivered through SlotTurn.Text/ToolResults as before.
type SlotMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// ParseSlotTurn 解析请求体；不能桥接的内容（图像等）返回错误（调用方回退 HTTP）。
func ParseSlotTurn(body []byte) (*SlotTurn, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("slotkernel: invalid request body: %w", err)
	}
	if fields == nil {
		return nil, errors.New("slotkernel: request body is not a JSON object")
	}
	t := &SlotTurn{}
	if m, ok := fields["model"]; ok {
		_ = json.Unmarshal(m, &t.Model)
	}
	if raw, ok := presentRaw(fields, "system"); ok {
		t.SystemBlocks, t.SystemNonText = parseSystemBlocksFlagged(raw)
	}
	if raw, ok := presentRaw(fields, "tools"); ok {
		var defs []anthropicToolDef
		if err := json.Unmarshal(raw, &defs); err != nil {
			return nil, errors.New("slotkernel: unsupported for slot v1: tools")
		}
		for _, d := range defs {
			if strings.TrimSpace(d.Name) == "" {
				continue
			}
			schema := bytes.TrimSpace(d.InputSchema)
			isCustomType := d.Type == "" || d.Type == "custom"
			if !isCustomType || len(schema) == 0 || bytes.Equal(schema, []byte("null")) {
				t.NonBridgeableTools = append(t.NonBridgeableTools, d.Name)
			}
			if len(schema) == 0 || bytes.Equal(schema, []byte("null")) {
				schema = json.RawMessage(`{"type":"object"}`)
			}
			t.Tools = append(t.Tools, MCPTool{Name: d.Name, Description: d.Description, InputSchema: schema, CacheControl: d.CacheControl})
		}
	}
	// thinking: per-model shaping (pkg/claude.ModelPolicy). Haiku 4.5 and
	// earlier reject adaptive → enabled + budget; Claude 5.5+ is adaptive-only
	// → enabled is rewritten to adaptive; omitted thinking on Claude 5 /
	// Opus 4.7+ selects adaptive. Unknown models keep the historical parse.
	var thType, thDisplay string
	var thBudget *int
	if raw, ok := presentRaw(fields, "thinking"); ok {
		var th struct {
			Type         string `json:"type"`
			BudgetTokens *int   `json:"budget_tokens"`
			Display      string `json:"display"`
		}
		if json.Unmarshal(raw, &th) == nil {
			thType, thBudget, thDisplay = th.Type, th.BudgetTokens, th.Display
		}
	}
	var effortHint string
	if raw, ok := presentRaw(fields, "output_config"); ok {
		var oc struct {
			Effort string `json:"effort"`
		}
		if json.Unmarshal(raw, &oc) == nil {
			effortHint = oc.Effort
		}
	}
	shaped := claude.ShapeThinking(t.Model, thType, thBudget, thDisplay, effortHint, 0)
	t.ThinkingType = shaped.Type
	t.ThinkingMax = shaped.Budget
	rawMsgs, ok := fields["messages"]
	if !ok {
		return nil, errors.New("slotkernel: request has no messages")
	}
	var msgs []anthropicMessage
	if err := json.Unmarshal(rawMsgs, &msgs); err != nil || len(msgs) == 0 {
		return nil, errors.New("slotkernel: request has no messages")
	}
	last := msgs[len(msgs)-1]
	var role string
	if json.Unmarshal(last.Role, &role) != nil || role != "user" {
		return nil, errors.New("slotkernel: last message role must be \"user\"")
	}
	for _, m := range msgs[:len(msgs)-1] {
		var r string
		if json.Unmarshal(m.Role, &r) != nil {
			continue
		}
		if r != "user" && r != "assistant" && r != "system" && r != "developer" {
			continue
		}
		t.History = append(t.History, SlotMessage{Role: r, Content: append(json.RawMessage(nil), m.Content...)})
		if historyHasNonTextBlocks(m.Content) {
			t.HistoryNonText = true
		}
	}
	content := bytes.TrimSpace(last.Content)
	if len(content) == 0 || bytes.Equal(content, []byte("null")) {
		return nil, errors.New("slotkernel: unsupported for slot v1: non_text_content")
	}
	switch content[0] {
	case '"':
		var s string
		if err := json.Unmarshal(content, &s); err != nil || s == "" {
			return nil, errors.New("slotkernel: unsupported for slot v1: non_text_content")
		}
		t.Text = s
		t.HasText = true
	case '[':
		var blocks []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			ToolUseID string          `json:"tool_use_id"`
			Content   json.RawMessage `json:"content"`
			IsError   bool            `json:"is_error"`
		}
		if err := json.Unmarshal(content, &blocks); err != nil || len(blocks) == 0 {
			return nil, errors.New("slotkernel: unsupported for slot v1: non_text_content")
		}
		var texts []string
		for _, b := range blocks {
			switch b.Type {
			case "text":
				texts = append(texts, b.Text)
			case "tool_result":
				content, nonText := flattenToolResultContentFlagged(b.Content)
				if nonText {
					t.ToolResultNonText = true
				}
				t.ToolResults = append(t.ToolResults, SlotToolResult{
					ToolUseID: b.ToolUseID,
					Content:   content,
					IsError:   b.IsError,
				})
			default:
				return nil, errors.New("slotkernel: unsupported for slot v1: non_text_content")
			}
		}
		if len(texts) > 0 {
			// 空白文本块不算“有文本”：全部为空时等同空字符串 content（无 tool_result 则报错），
			// 但同帧带有效 tool_result 时仍按纯工具结果驱动。
			if joined := strings.Join(texts, "\n"); joined != "" {
				t.Text = joined
				t.HasText = true
			}
		}
		if !t.HasText && len(t.ToolResults) == 0 {
			return nil, errors.New("slotkernel: unsupported for slot v1: non_text_content")
		}
	default:
		return nil, errors.New("slotkernel: unsupported for slot v1: non_text_content")
	}
	t.Hash = turnHash(t)
	return t, nil
}

// parseSystemBlocks 把 system 字段归一成文本块列表，丢弃 billing 归因行。
func parseSystemBlocks(raw json.RawMessage) []string {
	out, _ := parseSystemBlocksFlagged(raw)
	return out
}

// parseSystemBlocksFlagged 同 parseSystemBlocks，并报告是否存在被丢弃的非文本
// 块（如 image）。crag 看到非文本 system 块时回退 HTTP，避免静默丢内容。
func parseSystemBlocksFlagged(raw json.RawMessage) ([]string, bool) {
	trimmed := bytes.TrimSpace(raw)
	var out []string
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil && !isBillingSystemText(s) {
			out = append(out, s)
		}
		return out, false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) != nil {
		return nil, false
	}
	nonText := false
	for _, b := range blocks {
		if b.Type != "text" {
			nonText = true
			continue
		}
		if strings.TrimSpace(b.Text) == "" {
			continue
		}
		if isBillingSystemText(b.Text) {
			continue
		}
		out = append(out, b.Text)
	}
	return out, nonText
}

func isBillingSystemText(s string) bool {
	return strings.HasPrefix(strings.TrimSpace(s), "x-anthropic-billing-header:")
}

// flattenToolResultContent 把 Anthropic tool_result.content（字符串或块数组）压成文本。
func flattenToolResultContent(raw json.RawMessage) string {
	s, _ := flattenToolResultContentFlagged(raw)
	return s
}

// flattenToolResultContentFlagged 同 flattenToolResultContent，并报告是否存在
// 被占位符替换掉的非文本块（image/document 等）。crag 用它做显式 HTTP 回退判定。
func flattenToolResultContentFlagged(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s, false
		}
		return string(trimmed), false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) == nil {
		parts := make([]string, 0, len(blocks))
		nonText := false
		for _, b := range blocks {
			if b.Type == "text" {
				parts = append(parts, b.Text)
			} else {
				nonText = true
				parts = append(parts, "(non-text content)")
			}
		}
		return strings.Join(parts, "\n"), nonText
	}
	return string(trimmed), false
}

// turnHash 计算 system + tools + model 的指纹。
func turnHash(t *SlotTurn) string {
	type hp struct {
		System []string  `json:"system"`
		Tools  []MCPTool `json:"tools"`
		Model  string    `json:"model"`
	}
	b, _ := json.Marshal(hp{System: t.SystemBlocks, Tools: t.Tools, Model: t.Model})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:16])
}

// ToolResultFor 按 tool_use_id 找客户端回传的结果。
func (t *SlotTurn) ToolResultFor(toolUseID string) (SlotToolResult, bool) {
	for _, r := range t.ToolResults {
		if r.ToolUseID == toolUseID {
			return r, true
		}
	}
	return SlotToolResult{}, false
}

// ---- 控制帧 ----

type mcpJSONRPC struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// ControlRequest 是 CLI→gateway 的一条 control_request（stdout 帧）。
type ControlRequest struct {
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype    string          `json:"subtype"`
		ServerName string          `json:"server_name"`
		Message    json.RawMessage `json:"message"`
		ToolName   string          `json:"tool_name"`
		Input      json.RawMessage `json:"input"`
	} `json:"request"`
}

// PendingCall 是一条已收到、但还没答复的 tools/call（等客户端下一轮回传 tool_result）。
type PendingCall struct {
	ControlRequestID string
	JSONRPCID        json.RawMessage
	ToolUseID        string
	ToolName         string
	Arguments        json.RawMessage
}

// SlotMCP 是挂在 Slot 上的 SDK MCP 桥状态（跨租约存活）。
type SlotMCP struct {
	mu          sync.Mutex
	initialized bool
	initHash    string
	tools       []MCPTool
	thinkingKey string // "" = 未设；"0" = disabled；"<n>" = enabled budget
	pending     []*PendingCall
}

func newSlotMCP() *SlotMCP { return &SlotMCP{} }

// InitializedHash 返回 initialize 时记录的 turn hash；"" 表示还没 initialize。
func (m *SlotMCP) InitializedHash() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.initHash
}

// MarkInitialized 记录本进程的 initialize 已发出（tools/system 指纹 + 工具表）。
func (m *SlotMCP) MarkInitialized(hash string, tools []MCPTool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.initialized = true
	m.initHash = hash
	m.tools = append([]MCPTool(nil), tools...)
}

// ToolList 返回 initialize 时登记的工具表（tools/list 应答用）。
func (m *SlotMCP) ToolList() []MCPTool {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]MCPTool(nil), m.tools...)
}

// ThinkingKey 返回最近一次 set_max_thinking_tokens 的取值键。
func (m *SlotMCP) ThinkingKey() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.thinkingKey
}

// SetThinkingKey 记录最近一次 set_max_thinking_tokens 的取值键。
func (m *SlotMCP) SetThinkingKey(key string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.thinkingKey = key
}

// Pending 返回尚未答复的 tools/call 列表（快照）。
func (m *SlotMCP) Pending() []*PendingCall {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*PendingCall, len(m.pending))
	copy(out, m.pending)
	return out
}

// HasPending 是否还有未答复的 tools/call。
func (m *SlotMCP) HasPending() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pending) > 0
}

// AddPending 登记一条待客户端回传的 tools/call。
func (m *SlotMCP) AddPending(p *PendingCall) {
	if m == nil || p == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending = append(m.pending, p)
}

// DropPending 移除一条已答复的 tools/call。
func (m *SlotMCP) DropPending(controlRequestID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.pending[:0]
	for _, p := range m.pending {
		if p.ControlRequestID != controlRequestID {
			out = append(out, p)
		}
	}
	m.pending = out
}

// Reset 清空桥状态（进程重建时用）。
func (m *SlotMCP) Reset() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.initialized = false
	m.initHash = ""
	m.tools = nil
	m.thinkingKey = ""
	m.pending = nil
}

// ParseControlRequest 尝试把一行 stdout 解析成 control_request；不是则 ok=false。
func ParseControlRequest(raw []byte) (ControlRequest, bool) {
	var probe struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal(raw, &probe) != nil || probe.Type != "control_request" {
		return ControlRequest{}, false
	}
	var req ControlRequest
	if json.Unmarshal(raw, &req) != nil {
		return ControlRequest{}, false
	}
	if req.Request.Subtype == "" {
		return ControlRequest{}, false
	}
	return req, true
}

// newControlID 生成网关发起的 control_request id。
func newControlID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "slot-" + prefix + "-" + hex.EncodeToString(b[:])
}

// controlSuccessFrame 构造成功的 control_response。
func controlSuccessFrame(requestID string, payload any) ([]byte, error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	return marshalJSONNoEscape(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response":   raw,
		},
	})
}

// controlErrorFrame 构造失败的 control_response。
func controlErrorFrame(requestID, message string) ([]byte, error) {
	return marshalJSONNoEscape(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "error",
			"request_id": requestID,
			"error":      message,
		},
	})
}

// mcpReplyFrame 构造带 mcp_response 的 control_response。rpc 是完整 JSON-RPC 2.0 信封。
func mcpReplyFrame(requestID string, rpc any) ([]byte, error) {
	b, err := json.Marshal(rpc)
	if err != nil {
		return nil, err
	}
	return controlSuccessFrame(requestID, map[string]json.RawMessage{"mcp_response": b})
}

// jsonRPCResult 构造 {"jsonrpc":"2.0","id":<id>,"result":<result>}（id 可为 null）。
func jsonRPCResult(id json.RawMessage, result any) (map[string]any, error) {
	rb, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return map[string]any{"jsonrpc": "2.0", "id": rawJSONID(id), "result": json.RawMessage(rb)}, nil
}

// jsonRPCError 构造 {"jsonrpc":"2.0","id":<id>,"error":{"code":...,"message":...}}。
func jsonRPCError(id json.RawMessage, code int, message string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": rawJSONID(id), "error": map[string]any{"code": code, "message": message}}
}

// BuildInitializeFrame 构造 gateway→CLI 的 initialize control_request。
func BuildInitializeFrame(requestID string, t *SlotTurn, tools []MCPTool) ([]byte, error) {
	sys := t.SystemBlocks
	if sys == nil {
		sys = []string{}
	}
	if tools == nil {
		tools = t.Tools
	}
	req := map[string]any{
		"subtype":             "initialize",
		"hooks":               map[string]any{},
		"sdkMcpServers":       []string{slotMCPServerName},
		"sdkMcpServerConfigs": map[string]any{slotMCPServerName: map[string]any{"timeout": slotMCPToolTimeoutMS}},
		"systemPrompt":        sys,
		"appendSystemPrompt":  "",
	}
	return marshalJSONNoEscape(map[string]any{
		"type":       "control_request",
		"request_id": requestID,
		"request":    req,
	})
}

// BuildSetThinkingFrame 构造 set_max_thinking_tokens control_request；t.ThinkingMax 为 nil 时返回 nil。
func BuildSetThinkingFrame(requestID string, t *SlotTurn) ([]byte, error) {
	if t == nil || t.ThinkingMax == nil {
		return nil, nil
	}
	return marshalJSONNoEscape(map[string]any{
		"type":       "control_request",
		"request_id": requestID,
		"request": map[string]any{
			"subtype":             "set_max_thinking_tokens",
			"max_thinking_tokens": *t.ThinkingMax,
		},
	})
}

// BuildResetThinkingFrame 构造把 thinking 复位为 adaptive（max_thinking_tokens:null）的
// control_request。2.1.337 源码 BMr(null) → adaptive；用于上一轮设过 enabled/disabled
// 而本轮请求回到 adaptive/未指定的情况。
func BuildResetThinkingFrame(requestID string) ([]byte, error) {
	return marshalJSONNoEscape(map[string]any{
		"type":       "control_request",
		"request_id": requestID,
		"request": map[string]any{
			"subtype":             "set_max_thinking_tokens",
			"max_thinking_tokens": nil,
		},
	})
}

// ThinkingKey 返回一次请求的 thinking 状态键（""=未指定/adaptive，不发送控制帧）。
func (t *SlotTurn) ThinkingKey() string {
	if t == nil || t.ThinkingMax == nil {
		return ""
	}
	if *t.ThinkingMax == 0 {
		return "0"
	}
	return fmt.Sprintf("%d", *t.ThinkingMax)
}

// BuildUserFrame 构造一条 user 消息帧（文本或 tool_result 块）。
func BuildUserFrame(sessionID string, text string, toolResults []SlotToolResult) ([]byte, error) {
	var content any = text
	if len(toolResults) > 0 {
		blocks := make([]map[string]any, 0, len(toolResults))
		for _, r := range toolResults {
			blocks = append(blocks, map[string]any{
				"type":        "tool_result",
				"tool_use_id": r.ToolUseID,
				"content":     r.Content,
				"is_error":    r.IsError,
			})
		}
		content = blocks
	}
	return marshalJSONNoEscape(map[string]any{
		"type":       "user",
		"session_id": sessionID,
		"message": map[string]any{
			"role":    "user",
			"content": content,
		},
	})
}

// MCPToolCallReply 把一条 pending tools/call 用客户端的 tool_result 答复出去。
func MCPToolCallReply(p *PendingCall, r SlotToolResult) ([]byte, error) {
	if p == nil {
		return nil, errors.New("slotkernel: nil pending call")
	}
	result := map[string]any{
		"content": []map[string]any{{"type": "text", "text": r.Content}},
		"isError": r.IsError,
	}
	rpc := map[string]any{
		"jsonrpc": "2.0",
		"id":      rawJSONID(p.JSONRPCID),
		"result":  result,
	}
	return mcpReplyFrame(p.ControlRequestID, rpc)
}

// MCPToolCallErrorReply 用 JSON-RPC error 答复一条 pending tools/call。
func MCPToolCallErrorReply(p *PendingCall, code int, message string) ([]byte, error) {
	if p == nil {
		return nil, errors.New("slotkernel: nil pending call")
	}
	return mcpReplyFrame(p.ControlRequestID, map[string]any{
		"jsonrpc": "2.0",
		"id":      rawJSONID(p.JSONRPCID),
		"error":   map[string]any{"code": code, "message": message},
	})
}

// HandleControlRequest 处理 CLI→gateway 的 control_request，返回要回写的帧。
// 返回值：frames 要发送的帧；pending 非 nil 表示这是一条 tools/call（调用方决定挂起/答复）。
func HandleControlRequest(req ControlRequest, mcp *SlotMCP) (frames [][]byte, pending *PendingCall, err error) {
	switch req.Request.Subtype {
	case "can_use_tool":
		// SDK MCP 工具（网关桥接的客户端工具）直接放行。updatedInput 必须回显。
		var input json.RawMessage = req.Request.Input
		if len(bytes.TrimSpace(input)) == 0 || bytes.Equal(bytes.TrimSpace(input), []byte("null")) {
			input = json.RawMessage(`{}`)
		}
		f, e := controlSuccessFrame(req.RequestID, map[string]any{
			"behavior":     "allow",
			"updatedInput": input,
		})
		if e != nil {
			return nil, nil, e
		}
		return [][]byte{f}, nil, nil
	case "mcp_message":
		var msg mcpJSONRPC
		if e := json.Unmarshal(req.Request.Message, &msg); e != nil {
			return nil, nil, fmt.Errorf("slotkernel: bad mcp message: %w", e)
		}
		switch msg.Method {
		case "initialize":
			rpc, e := jsonRPCResult(msg.ID, map[string]any{
				"protocolVersion": slotMCPProtoVer,
				"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
				"serverInfo":      map[string]any{"name": slotMCPServerName, "version": slotMCPInitVersion},
			})
			if e != nil {
				return nil, nil, e
			}
			f, e := mcpReplyFrame(req.RequestID, rpc)
			if e != nil {
				return nil, nil, e
			}
			return [][]byte{f}, nil, nil
		case "notifications/initialized":
			rpc, e := jsonRPCResult(msg.ID, map[string]any{})
			if e != nil {
				return nil, nil, e
			}
			f, e := mcpReplyFrame(req.RequestID, rpc)
			if e != nil {
				return nil, nil, e
			}
			return [][]byte{f}, nil, nil
		case "tools/list":
			tools := mcp.ToolList()
			if tools == nil {
				tools = []MCPTool{}
			}
			rpc, e := jsonRPCResult(msg.ID, map[string]any{"tools": tools})
			if e != nil {
				return nil, nil, e
			}
			f, e := mcpReplyFrame(req.RequestID, rpc)
			if e != nil {
				return nil, nil, e
			}
			return [][]byte{f}, nil, nil
		case "tools/call":
			var params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
				Meta      struct {
					ToolUseID string `json:"claudecode/toolUseId"`
				} `json:"_meta"`
			}
			_ = json.Unmarshal(msg.Params, &params)
			if params.Meta.ToolUseID == "" {
				rpc := jsonRPCError(msg.ID, -32602, "missing _meta[\"claudecode/toolUseId\"]")
				f, e := mcpReplyFrame(req.RequestID, rpc)
				if e != nil {
					return nil, nil, e
				}
				return [][]byte{f}, nil, nil
			}
			pending = &PendingCall{
				ControlRequestID: req.RequestID,
				JSONRPCID:        msg.ID,
				ToolUseID:        params.Meta.ToolUseID,
				ToolName:         params.Name,
				Arguments:        params.Arguments,
			}
			return nil, pending, nil
		default:
			rpc := jsonRPCError(msg.ID, -32601, "method not found: "+msg.Method)
			f, e := mcpReplyFrame(req.RequestID, rpc)
			if e != nil {
				return nil, nil, e
			}
			return [][]byte{f}, nil, nil
		}
	default:
		f, e := controlErrorFrame(req.RequestID, "unsupported control request: "+req.Request.Subtype)
		if e != nil {
			return nil, nil, e
		}
		return [][]byte{f}, nil, nil
	}
}

// NewControlRequestID 暴露给 service 层生成 control_request id。
func NewControlRequestID(prefix string) string { return newControlID(prefix) }

// historyHasNonTextBlocks reports whether an Anthropic message content carries
// a block outside the text / tool_use / tool_result set the text-only seed can
// represent (image, document, audio, ...). thinking blocks are intentionally
// ignored: they are never imported from the caller.
func historyHasNonTextBlocks(content json.RawMessage) bool {
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return false
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(trimmed, &blocks) != nil {
		return false
	}
	for _, b := range blocks {
		switch b.Type {
		case "text", "tool_use", "tool_result", "thinking", "redacted_thinking":
		default:
			return true
		}
	}
	return false
}
