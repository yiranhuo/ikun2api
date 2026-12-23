package slotkernel

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// ---- MCP 桥测试辅助 ----

// mcpTestFrame 是 control_request / control_response 帧的共同信封。
type mcpTestFrame struct {
	Type      string          `json:"type"`
	RequestID string          `json:"request_id"`
	Request   json.RawMessage `json:"request"`
	Response  struct {
		Subtype   string          `json:"subtype"`
		RequestID string          `json:"request_id"`
		Response  json.RawMessage `json:"response"`
		Error     string          `json:"error"`
	} `json:"response"`
}

func mcpTestDecodeFrame(t *testing.T, raw []byte) mcpTestFrame {
	t.Helper()
	var f mcpTestFrame
	require.NoError(t, json.Unmarshal(raw, &f), "invalid frame JSON: %s", raw)
	return f
}

// mcpTestNestedRPC 取出 control_response.response.response.mcp_response
// （外层 control 成功信封 + 内层 JSON-RPC 2.0 信封）。
func mcpTestNestedRPC(t *testing.T, f mcpTestFrame) map[string]json.RawMessage {
	t.Helper()
	require.Equal(t, "control_response", f.Type)
	require.Equal(t, "success", f.Response.Subtype)
	var inner map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(f.Response.Response, &inner), "response.response is not an object: %s", f.Response.Response)
	raw, ok := inner["mcp_response"]
	require.True(t, ok, "response.response has no mcp_response: %s", f.Response.Response)
	var rpc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &rpc), "mcp_response is not an object: %s", raw)
	return rpc
}

func mcpTestRawString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	require.NoError(t, json.Unmarshal(raw, &s), "raw value is not a JSON string: %s", raw)
	return s
}

// mcpTestControlRequest 走真实入口 ParseControlRequest 构造 ControlRequest。
func mcpTestControlRequest(t *testing.T, requestID string, request map[string]any) ControlRequest {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type":       "control_request",
		"request_id": requestID,
		"request":    request,
	})
	require.NoError(t, err)
	req, ok := ParseControlRequest(raw)
	require.True(t, ok, "ParseControlRequest rejected: %s", raw)
	return req
}

func mcpTestTurn(t *testing.T, body string) *SlotTurn {
	t.Helper()
	turn, err := ParseSlotTurn([]byte(body))
	require.NoError(t, err, "ParseSlotTurn(%s)", body)
	require.NotNil(t, turn)
	return turn
}

func mcpTestIntPtr(v int) *int { return &v }

func mcpTestPendingCall(t *testing.T, controlRequestID string, rpcID any) *PendingCall {
	t.Helper()
	req := mcpTestControlRequest(t, controlRequestID, map[string]any{
		"subtype":     "mcp_message",
		"server_name": "client",
		"message": map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcID,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "get_weather",
				"arguments": map[string]any{"city": "Shanghai"},
				"_meta":     map[string]any{"claudecode/toolUseId": "toolu_abc"},
			},
		},
	})
	frames, pending, err := HandleControlRequest(req, newSlotMCP())
	require.NoError(t, err)
	require.Empty(t, frames)
	require.NotNil(t, pending)
	return pending
}

// ---- ParseSlotTurn ----

func TestParseSlotTurn(t *testing.T) {
	t.Run("string content", func(t *testing.T) {
		turn := mcpTestTurn(t, `{"model":"claude-opus-4-5","max_tokens":64,"system":"be brief","messages":[{"role":"assistant","content":"history"},{"role":"user","content":"hello world"}]}`)
		require.Equal(t, "claude-opus-4-5", turn.Model)
		require.True(t, turn.HasText)
		require.Equal(t, "hello world", turn.Text)
		require.Empty(t, turn.ToolResults)
		require.Equal(t, []string{"be brief"}, turn.SystemBlocks)
		require.Empty(t, turn.Tools)
		require.Equal(t, "", turn.ThinkingType)
		require.Nil(t, turn.ThinkingMax)
		require.NotEmpty(t, turn.Hash)
		require.Equal(t, "", turn.ThinkingKey())
	})

	t.Run("array content joins text blocks with newline", func(t *testing.T) {
		turn := mcpTestTurn(t, `{"model":"claude-opus-4-5","messages":[{"role":"user","content":"first turn"},{"role":"assistant","content":"ok"},{"role":"user","content":[{"type":"text","text":"line1"},{"type":"text","text":"line2"},{"type":"text","text":"line3"}]}]}`)
		require.True(t, turn.HasText)
		require.Equal(t, "line1\nline2\nline3", turn.Text)
		require.Empty(t, turn.ToolResults)
	})

	t.Run("tool_result blocks are parsed and flattened", func(t *testing.T) {
		turn := mcpTestTurn(t, `{"model":"claude-opus-4-5","messages":[{"role":"user","content":[{"type":"text","text":"continue"},{"type":"tool_result","tool_use_id":"toolu_str","content":"plain string"},{"type":"tool_result","tool_use_id":"toolu_blocks","content":[{"type":"text","text":"part-a"},{"type":"text","text":"part-b"}],"is_error":true},{"type":"tool_result","tool_use_id":"toolu_mixed","content":[{"type":"text","text":"ok"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},{"type":"tool_result","tool_use_id":"toolu_empty"}]}]}`)
		require.True(t, turn.HasText)
		require.Equal(t, "continue", turn.Text)
		require.Equal(t, []SlotToolResult{
			{ToolUseID: "toolu_str", Content: "plain string", IsError: false},
			{ToolUseID: "toolu_blocks", Content: "part-a\npart-b", IsError: true},
			{ToolUseID: "toolu_mixed", Content: "ok\n(non-text content)", IsError: false},
			{ToolUseID: "toolu_empty", Content: "", IsError: false},
		}, turn.ToolResults)
	})

	t.Run("tool_result only content has no text", func(t *testing.T) {
		turn := mcpTestTurn(t, `{"model":"claude-opus-4-5","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_only","content":"only result","is_error":false}]}]}`)
		require.False(t, turn.HasText)
		require.Equal(t, "", turn.Text)
		require.Equal(t, []SlotToolResult{{ToolUseID: "toolu_only", Content: "only result", IsError: false}}, turn.ToolResults)
	})

	t.Run("system string and array drop billing header", func(t *testing.T) {
		plain := mcpTestTurn(t, `{"model":"m","system":"be helpful","messages":[{"role":"user","content":"hi"}]}`)
		require.Equal(t, []string{"be helpful"}, plain.SystemBlocks)

		billingOnly := mcpTestTurn(t, `{"model":"m","system":"x-anthropic-billing-header: cc_version=2.1.337; cc_entrypoint=sdk-cli;","messages":[{"role":"user","content":"hi"}]}`)
		require.Empty(t, billingOnly.SystemBlocks)

		billingPadded := mcpTestTurn(t, `{"model":"m","system":"  x-anthropic-billing-header: cc_version=2.1.337;","messages":[{"role":"user","content":"hi"}]}`)
		require.Empty(t, billingPadded.SystemBlocks)

		array := mcpTestTurn(t, `{"model":"m","system":[{"type":"text","text":"alpha"},{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.337; cc_entrypoint=sdk-cli;"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},{"type":"text","text":"   "},{"type":"text","text":"beta"}],"messages":[{"role":"user","content":"hi"}]}`)
		require.Equal(t, []string{"alpha", "beta"}, array.SystemBlocks)

		missing := mcpTestTurn(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
		require.Nil(t, missing.SystemBlocks)
	})

	t.Run("tools map input_schema and fill missing schema", func(t *testing.T) {
		turn := mcpTestTurn(t, `{"model":"m","tools":[{"name":"get_weather","description":"Get weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}},{"name":"missing_schema"},{"name":"null_schema","input_schema":null},{"name":"empty_object_schema","input_schema":{}},{"name":"   ","description":"blank name skipped"}],"messages":[{"role":"user","content":"hi"}]}`)
		require.Len(t, turn.Tools, 4)
		require.Equal(t, "get_weather", turn.Tools[0].Name)
		require.Equal(t, "Get weather", turn.Tools[0].Description)
		require.JSONEq(t, `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`, string(turn.Tools[0].InputSchema))
		require.Equal(t, "missing_schema", turn.Tools[1].Name)
		require.Equal(t, "", turn.Tools[1].Description)
		require.JSONEq(t, `{"type":"object"}`, string(turn.Tools[1].InputSchema))
		require.Equal(t, "null_schema", turn.Tools[2].Name)
		require.JSONEq(t, `{"type":"object"}`, string(turn.Tools[2].InputSchema))
		// 已存在的空对象 schema 原样保留，只有缺失或 null 才补默认值。
		require.Equal(t, "empty_object_schema", turn.Tools[3].Name)
		require.JSONEq(t, `{}`, string(turn.Tools[3].InputSchema))
	})

	t.Run("thinking mapping", func(t *testing.T) {
		cases := []struct {
			name     string
			extra    string
			wantType string
			wantMax  *int
		}{
			{name: "absent", extra: "", wantType: "", wantMax: nil},
			{name: "disabled", extra: `,"thinking":{"type":"disabled"}`, wantType: "disabled", wantMax: mcpTestIntPtr(0)},
			{name: "enabled with budget", extra: `,"thinking":{"type":"enabled","budget_tokens":1024}`, wantType: "enabled", wantMax: mcpTestIntPtr(1024)},
			{name: "enabled without budget", extra: `,"thinking":{"type":"enabled"}`, wantType: "enabled", wantMax: mcpTestIntPtr(31999)},
			{name: "enabled with zero budget", extra: `,"thinking":{"type":"enabled","budget_tokens":0}`, wantType: "enabled", wantMax: mcpTestIntPtr(31999)},
			{name: "adaptive", extra: `,"thinking":{"type":"adaptive"}`, wantType: "adaptive", wantMax: nil},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				body := `{"model":"claude-opus-4-5"` + tc.extra + `,"messages":[{"role":"user","content":"hi"}]}`
				turn := mcpTestTurn(t, body)
				require.Equal(t, tc.wantType, turn.ThinkingType)
				if tc.wantMax == nil {
					require.Nil(t, turn.ThinkingMax)
				} else {
					require.NotNil(t, turn.ThinkingMax)
					require.Equal(t, *tc.wantMax, *turn.ThinkingMax)
				}
			})
		}
	})

	t.Run("rejects unsupported or malformed requests", func(t *testing.T) {
		cases := []struct {
			name    string
			body    string
			wantErr string
		}{
			{name: "invalid JSON", body: `{"model":`, wantErr: "invalid request body"},
			{name: "JSON null body", body: `null`, wantErr: "not a JSON object"},
			{name: "missing messages", body: `{"model":"m"}`, wantErr: "no messages"},
			{name: "empty messages", body: `{"model":"m","messages":[]}`, wantErr: "no messages"},
			{name: "messages is not array", body: `{"model":"m","messages":"hi"}`, wantErr: "no messages"},
			{name: "last message assistant", body: `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hi"}]}`, wantErr: "last message role must be"},
			{name: "last message missing role", body: `{"model":"m","messages":[{"content":"hi"}]}`, wantErr: "last message role must be"},
			{name: "image block", body: `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`, wantErr: "non_text_content"},
			{name: "only image block", body: `{"model":"m","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`, wantErr: "non_text_content"},
			{name: "unknown block type", body: `{"model":"m","messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","data":"AAAA"}}]}]}`, wantErr: "non_text_content"},
			{name: "empty content array", body: `{"model":"m","messages":[{"role":"user","content":[]}]}`, wantErr: "non_text_content"},
			{name: "empty string content", body: `{"model":"m","messages":[{"role":"user","content":""}]}`, wantErr: "non_text_content"},
			{name: "null content", body: `{"model":"m","messages":[{"role":"user","content":null}]}`, wantErr: "non_text_content"},
			{name: "number content", body: `{"model":"m","messages":[{"role":"user","content":42}]}`, wantErr: "non_text_content"},
			{name: "tools not array", body: `{"model":"m","tools":{},"messages":[{"role":"user","content":"hi"}]}`, wantErr: "unsupported for slot v1: tools"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				turn, err := ParseSlotTurn([]byte(tc.body))
				require.Error(t, err)
				require.Nil(t, turn)
				require.Contains(t, err.Error(), tc.wantErr)
			})
		}
	})

	t.Run("hash is stable and tracks system, tools and model", func(t *testing.T) {
		base := `"model":"m1","system":"sys","tools":[{"name":"t1","description":"d1","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]`
		a := mcpTestTurn(t, "{"+base+"}")
		b := mcpTestTurn(t, "{"+base+"}")
		require.Equal(t, a.Hash, b.Hash)
		require.Len(t, a.Hash, 32) // sha256 前 16 字节的 hex

		changedModel := mcpTestTurn(t, "{"+strings.Replace(base, `"model":"m1"`, `"model":"m2"`, 1)+"}")
		require.NotEqual(t, a.Hash, changedModel.Hash)

		changedSystem := mcpTestTurn(t, "{"+strings.Replace(base, `"system":"sys"`, `"system":"sys2"`, 1)+"}")
		require.NotEqual(t, a.Hash, changedSystem.Hash)

		changedTools := mcpTestTurn(t, "{"+strings.Replace(base, `"description":"d1"`, `"description":"d2"`, 1)+"}")
		require.NotEqual(t, a.Hash, changedTools.Hash)

		changedMessages := mcpTestTurn(t, "{"+strings.Replace(base, `"content":"hi"`, `"content":"hello"`, 1)+"}")
		require.Equal(t, a.Hash, changedMessages.Hash)
	})
}

func TestParseSlotTurnThinkingKey(t *testing.T) {
	zero, budget := 0, 1024
	cases := []struct {
		name string
		turn *SlotTurn
		want string
	}{
		{name: "nil turn", turn: nil, want: ""},
		{name: "nil ThinkingMax (adaptive or unspecified)", turn: &SlotTurn{}, want: ""},
		{name: "zero (disabled)", turn: &SlotTurn{ThinkingMax: &zero}, want: "0"},
		{name: "positive budget", turn: &SlotTurn{ThinkingMax: &budget}, want: "1024"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.turn.ThinkingKey())
		})
	}
}

func TestParseSlotTurnToolResultFor(t *testing.T) {
	turn := &SlotTurn{ToolResults: []SlotToolResult{
		{ToolUseID: "toolu_1", Content: "first"},
		{ToolUseID: "toolu_2", Content: "second", IsError: true},
	}}

	got, ok := turn.ToolResultFor("toolu_1")
	require.True(t, ok)
	require.Equal(t, SlotToolResult{ToolUseID: "toolu_1", Content: "first"}, got)

	got, ok = turn.ToolResultFor("toolu_2")
	require.True(t, ok)
	require.Equal(t, "second", got.Content)
	require.True(t, got.IsError)

	got, ok = turn.ToolResultFor("toolu_missing")
	require.False(t, ok)
	require.Equal(t, SlotToolResult{}, got)

	empty := &SlotTurn{}
	_, ok = empty.ToolResultFor("toolu_1")
	require.False(t, ok)
}

// ---- 控制帧构造 ----

func TestBuildInitializeFrame(t *testing.T) {
	t.Run("with system blocks", func(t *testing.T) {
		turn := &SlotTurn{
			SystemBlocks: []string{"alpha", "beta"},
			Tools:        []MCPTool{{Name: "get_weather", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		}
		frame, err := BuildInitializeFrame("req-init-1", turn, nil)
		require.NoError(t, err)
		require.NotEmpty(t, frame)

		f := mcpTestDecodeFrame(t, frame)
		require.Equal(t, "control_request", f.Type)
		require.Equal(t, "req-init-1", f.RequestID)

		var req map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(f.Request, &req))
		require.Equal(t, "initialize", mcpTestRawString(t, req["subtype"]))
		require.JSONEq(t, `["client"]`, string(req["sdkMcpServers"]))

		var configs map[string]struct {
			Timeout int `json:"timeout"`
		}
		require.NoError(t, json.Unmarshal(req["sdkMcpServerConfigs"], &configs))
		require.Contains(t, configs, "client")
		require.Equal(t, 600000, configs["client"].Timeout)

		var sys []string
		require.NoError(t, json.Unmarshal(req["systemPrompt"], &sys))
		require.Equal(t, []string{"alpha", "beta"}, sys)
		require.Equal(t, "", mcpTestRawString(t, req["appendSystemPrompt"]))
		require.JSONEq(t, `{}`, string(req["hooks"]))

		require.JSONEq(t, `{
			"type": "control_request",
			"request_id": "req-init-1",
			"request": {
				"subtype": "initialize",
				"hooks": {},
				"sdkMcpServers": ["client"],
				"sdkMcpServerConfigs": {"client": {"timeout": 600000}},
				"systemPrompt": ["alpha", "beta"],
				"appendSystemPrompt": ""
			}
		}`, string(frame))
	})

	t.Run("empty system blocks encode as empty array", func(t *testing.T) {
		frame, err := BuildInitializeFrame("req-init-2", &SlotTurn{}, nil)
		require.NoError(t, err)
		f := mcpTestDecodeFrame(t, frame)
		require.Equal(t, "req-init-2", f.RequestID)

		var req map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(f.Request, &req))
		require.Equal(t, "[]", strings.TrimSpace(string(req["systemPrompt"])))
		var sys []string
		require.NoError(t, json.Unmarshal(req["systemPrompt"], &sys))
		require.NotNil(t, sys)
		require.Empty(t, sys)
		require.Equal(t, "", mcpTestRawString(t, req["appendSystemPrompt"]))
		require.JSONEq(t, `["client"]`, string(req["sdkMcpServers"]))
	})
}

func TestBuildSetThinkingFrame(t *testing.T) {
	t.Run("nil turn yields nil frame", func(t *testing.T) {
		frame, err := BuildSetThinkingFrame("req-think-nil", nil)
		require.NoError(t, err)
		require.Nil(t, frame)
	})

	t.Run("nil ThinkingMax yields nil frame", func(t *testing.T) {
		frame, err := BuildSetThinkingFrame("req-think-nil", &SlotTurn{})
		require.NoError(t, err)
		require.Nil(t, frame)
	})

	t.Run("adaptive thinking yields nil frame", func(t *testing.T) {
		frame, err := BuildSetThinkingFrame("req-think-adaptive", &SlotTurn{ThinkingType: "adaptive"})
		require.NoError(t, err)
		require.Nil(t, frame)
	})

	cases := []struct {
		name string
		max  int
	}{
		{name: "disabled 0", max: 0},
		{name: "enabled 1024", max: 1024},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			max := tc.max
			requestID := "req-think-" + tc.name
			frame, err := BuildSetThinkingFrame(requestID, &SlotTurn{ThinkingMax: &max})
			require.NoError(t, err)
			require.NotNil(t, frame)

			var got struct {
				Type      string `json:"type"`
				RequestID string `json:"request_id"`
				Request   struct {
					Subtype           string `json:"subtype"`
					MaxThinkingTokens *int   `json:"max_thinking_tokens"`
				} `json:"request"`
			}
			require.NoError(t, json.Unmarshal(frame, &got))
			require.Equal(t, "control_request", got.Type)
			require.Equal(t, requestID, got.RequestID)
			require.Equal(t, "set_max_thinking_tokens", got.Request.Subtype)
			require.NotNil(t, got.Request.MaxThinkingTokens, "max_thinking_tokens must be present (0 is not omitted)")
			require.Equal(t, tc.max, *got.Request.MaxThinkingTokens)
		})
	}
}

func TestBuildResetThinkingFrame(t *testing.T) {
	frame, err := BuildResetThinkingFrame("req-reset-1")
	require.NoError(t, err)
	require.NotEmpty(t, frame)

	f := mcpTestDecodeFrame(t, frame)
	require.Equal(t, "control_request", f.Type)
	require.Equal(t, "req-reset-1", f.RequestID)

	var req map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(f.Request, &req))
	require.Equal(t, "set_max_thinking_tokens", mcpTestRawString(t, req["subtype"]))
	raw, ok := req["max_thinking_tokens"]
	require.True(t, ok, "max_thinking_tokens key must be present")
	require.Equal(t, "null", strings.TrimSpace(string(raw)))

	require.JSONEq(t, `{
		"type": "control_request",
		"request_id": "req-reset-1",
		"request": {
			"subtype": "set_max_thinking_tokens",
			"max_thinking_tokens": null
		}
	}`, string(frame))
}

func TestBuildUserFrame(t *testing.T) {
	t.Run("plain text", func(t *testing.T) {
		frame, err := BuildUserFrame("sess-1", "hello world", nil)
		require.NoError(t, err)
		require.JSONEq(t, `{
			"type": "user",
			"session_id": "sess-1",
			"message": {"role": "user", "content": "hello world"}
		}`, string(frame))
	})

	t.Run("empty tool result slice falls back to text", func(t *testing.T) {
		frame, err := BuildUserFrame("sess-empty", "still text", []SlotToolResult{})
		require.NoError(t, err)
		require.JSONEq(t, `{
			"type": "user",
			"session_id": "sess-empty",
			"message": {"role": "user", "content": "still text"}
		}`, string(frame))
	})

	t.Run("tool results become tool_result blocks", func(t *testing.T) {
		frame, err := BuildUserFrame("sess-2", "ignored when tool results exist", []SlotToolResult{
			{ToolUseID: "toolu_1", Content: "sunny", IsError: false},
			{ToolUseID: "toolu_2", Content: "boom", IsError: true},
		})
		require.NoError(t, err)
		require.JSONEq(t, `{
			"type": "user",
			"session_id": "sess-2",
			"message": {
				"role": "user",
				"content": [
					{"type": "tool_result", "tool_use_id": "toolu_1", "content": "sunny", "is_error": false},
					{"type": "tool_result", "tool_use_id": "toolu_2", "content": "boom", "is_error": true}
				]
			}
		}`, string(frame))
	})
}

// ---- HandleControlRequest ----

func TestHandleControlRequest(t *testing.T) {
	t.Run("can_use_tool allows and echoes input", func(t *testing.T) {
		req := mcpTestControlRequest(t, "req-allow-1", map[string]any{
			"subtype":   "can_use_tool",
			"tool_name": "get_weather",
			"input":     map[string]any{"city": "Shanghai", "days": 3},
		})
		frames, pending, err := HandleControlRequest(req, newSlotMCP())
		require.NoError(t, err)
		require.Nil(t, pending)
		require.Len(t, frames, 1)

		f := mcpTestDecodeFrame(t, frames[0])
		require.Equal(t, "control_response", f.Type)
		require.Equal(t, "success", f.Response.Subtype)
		require.Equal(t, "req-allow-1", f.Response.RequestID)

		var payload map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(f.Response.Response, &payload))
		require.Equal(t, "allow", mcpTestRawString(t, payload["behavior"]))
		require.JSONEq(t, `{"city":"Shanghai","days":3}`, string(payload["updatedInput"]))
	})

	t.Run("can_use_tool empty input becomes empty object", func(t *testing.T) {
		cases := []struct {
			name    string
			request map[string]any
		}{
			{name: "missing input", request: map[string]any{"subtype": "can_use_tool", "tool_name": "ping"}},
			{name: "null input", request: map[string]any{"subtype": "can_use_tool", "tool_name": "ping", "input": nil}},
			{name: "empty object input", request: map[string]any{"subtype": "can_use_tool", "tool_name": "ping", "input": map[string]any{}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				frames, pending, err := HandleControlRequest(mcpTestControlRequest(t, "req-allow-empty", tc.request), newSlotMCP())
				require.NoError(t, err)
				require.Nil(t, pending)
				require.Len(t, frames, 1)

				f := mcpTestDecodeFrame(t, frames[0])
				require.Equal(t, "success", f.Response.Subtype)
				var payload map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(f.Response.Response, &payload))
				require.Equal(t, "allow", mcpTestRawString(t, payload["behavior"]))
				require.JSONEq(t, `{}`, string(payload["updatedInput"]))
			})
		}
	})

	t.Run("mcp_message initialize returns JSON-RPC result", func(t *testing.T) {
		req := mcpTestControlRequest(t, "req-mcp-init", map[string]any{
			"subtype":     "mcp_message",
			"server_name": "client",
			"message": map[string]any{
				"jsonrpc": "2.0",
				"id":      7,
				"method":  "initialize",
				"params": map[string]any{
					"protocolVersion": "2025-06-18",
					"capabilities":    map[string]any{},
					"clientInfo":      map[string]any{"name": "claude-code", "version": "2.1.337"},
				},
			},
		})
		frames, pending, err := HandleControlRequest(req, newSlotMCP())
		require.NoError(t, err)
		require.Nil(t, pending)
		require.Len(t, frames, 1)

		f := mcpTestDecodeFrame(t, frames[0])
		require.Equal(t, "control_response", f.Type)
		require.Equal(t, "req-mcp-init", f.Response.RequestID)
		rpc := mcpTestNestedRPC(t, f)
		require.Equal(t, "2.0", mcpTestRawString(t, rpc["jsonrpc"]))
		require.Equal(t, "7", strings.TrimSpace(string(rpc["id"])))
		_, hasError := rpc["error"]
		require.False(t, hasError)

		var result map[string]any
		require.NoError(t, json.Unmarshal(rpc["result"], &result))
		require.Equal(t, map[string]any{
			"protocolVersion": "2025-11-25",
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "client", "version": "1.0.0"},
		}, result)
	})

	t.Run("mcp_message notifications/initialized returns empty result", func(t *testing.T) {
		req := mcpTestControlRequest(t, "req-mcp-inited", map[string]any{
			"subtype":     "mcp_message",
			"server_name": "client",
			"message": map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/initialized",
			},
		})
		frames, pending, err := HandleControlRequest(req, newSlotMCP())
		require.NoError(t, err)
		require.Nil(t, pending)
		require.Len(t, frames, 1)

		f := mcpTestDecodeFrame(t, frames[0])
		require.Equal(t, "control_response", f.Type)
		require.Equal(t, "req-mcp-inited", f.Response.RequestID)
		rpc := mcpTestNestedRPC(t, f)
		require.Equal(t, "2.0", mcpTestRawString(t, rpc["jsonrpc"]))
		rawResult, ok := rpc["result"]
		require.True(t, ok, "result key must be present")
		require.JSONEq(t, `{}`, string(rawResult))
		_, hasError := rpc["error"]
		require.False(t, hasError)
	})

	t.Run("mcp_message tools/list returns registered tools", func(t *testing.T) {
		mcp := newSlotMCP()
		tools := []MCPTool{
			{Name: "get_weather", Description: "Get weather", InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)},
			{Name: "ping", InputSchema: json.RawMessage(`{"type":"object"}`)},
		}
		mcp.MarkInitialized("hash-tools", tools)

		req := mcpTestControlRequest(t, "req-tools-list", map[string]any{
			"subtype":     "mcp_message",
			"server_name": "client",
			"message":     map[string]any{"jsonrpc": "2.0", "id": 11, "method": "tools/list"},
		})
		frames, pending, err := HandleControlRequest(req, mcp)
		require.NoError(t, err)
		require.Nil(t, pending)
		require.Len(t, frames, 1)

		f := mcpTestDecodeFrame(t, frames[0])
		require.Equal(t, "req-tools-list", f.Response.RequestID)
		rpc := mcpTestNestedRPC(t, f)
		require.Equal(t, "2.0", mcpTestRawString(t, rpc["jsonrpc"]))
		require.Equal(t, "11", strings.TrimSpace(string(rpc["id"])))

		want, err := json.Marshal(map[string]any{"tools": mcp.ToolList()})
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(rpc["result"]))
	})

	t.Run("mcp_message tools/list before initialization returns empty array", func(t *testing.T) {
		req := mcpTestControlRequest(t, "req-tools-list-empty", map[string]any{
			"subtype":     "mcp_message",
			"server_name": "client",
			"message":     map[string]any{"jsonrpc": "2.0", "id": 12, "method": "tools/list"},
		})
		frames, pending, err := HandleControlRequest(req, newSlotMCP())
		require.NoError(t, err)
		require.Nil(t, pending)
		require.Len(t, frames, 1)

		f := mcpTestDecodeFrame(t, frames[0])
		rpc := mcpTestNestedRPC(t, f)
		require.JSONEq(t, `{"tools":[]}`, string(rpc["result"]))
	})

	t.Run("mcp_message tools/call returns pending call", func(t *testing.T) {
		cases := []struct {
			name    string
			id      any
			wantRaw string
		}{
			{name: "numeric id", id: 42, wantRaw: "42"},
			{name: "string id", id: "rpc-7", wantRaw: `"rpc-7"`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := mcpTestControlRequest(t, "req-call-1", map[string]any{
					"subtype":     "mcp_message",
					"server_name": "client",
					"message": map[string]any{
						"jsonrpc": "2.0",
						"id":      tc.id,
						"method":  "tools/call",
						"params": map[string]any{
							"name":      "get_weather",
							"arguments": map[string]any{"city": "Shanghai", "days": 3},
							"_meta":     map[string]any{"claudecode/toolUseId": "toolu_abc"},
						},
					},
				})
				frames, pending, err := HandleControlRequest(req, newSlotMCP())
				require.NoError(t, err)
				require.Empty(t, frames)
				require.NotNil(t, pending)
				require.Equal(t, "req-call-1", pending.ControlRequestID)
				require.Equal(t, "toolu_abc", pending.ToolUseID)
				require.Equal(t, "get_weather", pending.ToolName)
				require.JSONEq(t, `{"city":"Shanghai","days":3}`, string(pending.Arguments))
				// JSONRPCID 必须原样保留（数字 42 不能被改写成 42.0 或字符串）。
				require.Equal(t, tc.wantRaw, strings.TrimSpace(string(pending.JSONRPCID)))
			})
		}
	})

	t.Run("mcp_message tools/call missing toolUseId returns JSON-RPC -32602", func(t *testing.T) {
		cases := []struct {
			name   string
			params map[string]any
		}{
			{name: "missing _meta", params: map[string]any{"name": "get_weather", "arguments": map[string]any{}}},
			{name: "missing key in _meta", params: map[string]any{"name": "get_weather", "arguments": map[string]any{}, "_meta": map[string]any{"progressToken": 1}}},
			{name: "empty toolUseId", params: map[string]any{"name": "get_weather", "arguments": map[string]any{}, "_meta": map[string]any{"claudecode/toolUseId": ""}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := mcpTestControlRequest(t, "req-call-missing", map[string]any{
					"subtype":     "mcp_message",
					"server_name": "client",
					"message": map[string]any{
						"jsonrpc": "2.0",
						"id":      42,
						"method":  "tools/call",
						"params":  tc.params,
					},
				})
				frames, pending, err := HandleControlRequest(req, newSlotMCP())
				require.NoError(t, err)
				require.Nil(t, pending)
				require.Len(t, frames, 1)

				f := mcpTestDecodeFrame(t, frames[0])
				require.Equal(t, "control_response", f.Type)
				require.Equal(t, "success", f.Response.Subtype)
				require.Equal(t, "req-call-missing", f.Response.RequestID)
				rpc := mcpTestNestedRPC(t, f)
				require.Equal(t, "2.0", mcpTestRawString(t, rpc["jsonrpc"]))
				require.Equal(t, "42", strings.TrimSpace(string(rpc["id"])))
				var rpcErr struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}
				require.NoError(t, json.Unmarshal(rpc["error"], &rpcErr))
				require.Equal(t, -32602, rpcErr.Code)
				require.Equal(t, `missing _meta["claudecode/toolUseId"]`, rpcErr.Message)
				_, hasResult := rpc["result"]
				require.False(t, hasResult)
			})
		}
	})

	t.Run("mcp_message unknown method returns JSON-RPC -32601", func(t *testing.T) {
		req := mcpTestControlRequest(t, "req-mcp-unknown", map[string]any{
			"subtype":     "mcp_message",
			"server_name": "client",
			"message":     map[string]any{"jsonrpc": "2.0", "id": 9, "method": "resources/list"},
		})
		frames, pending, err := HandleControlRequest(req, newSlotMCP())
		require.NoError(t, err)
		require.Nil(t, pending)
		require.Len(t, frames, 1)

		f := mcpTestDecodeFrame(t, frames[0])
		require.Equal(t, "req-mcp-unknown", f.Response.RequestID)
		rpc := mcpTestNestedRPC(t, f)
		require.Equal(t, "2.0", mcpTestRawString(t, rpc["jsonrpc"]))
		require.Equal(t, "9", strings.TrimSpace(string(rpc["id"])))
		var rpcErr struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		require.NoError(t, json.Unmarshal(rpc["error"], &rpcErr))
		require.Equal(t, -32601, rpcErr.Code)
		require.Equal(t, "method not found: resources/list", rpcErr.Message)
		_, hasResult := rpc["result"]
		require.False(t, hasResult)
	})

	t.Run("unknown subtype returns control_response error", func(t *testing.T) {
		req := mcpTestControlRequest(t, "req-unknown-sub", map[string]any{"subtype": "hook_callback"})
		frames, pending, err := HandleControlRequest(req, newSlotMCP())
		require.NoError(t, err)
		require.Nil(t, pending)
		require.Len(t, frames, 1)

		f := mcpTestDecodeFrame(t, frames[0])
		require.Equal(t, "control_response", f.Type)
		require.Equal(t, "error", f.Response.Subtype)
		require.Equal(t, "req-unknown-sub", f.Response.RequestID)
		require.Equal(t, "unsupported control request: hook_callback", f.Response.Error)
		require.Empty(t, f.Response.Response)
	})

	t.Run("mcp_message with malformed message returns error", func(t *testing.T) {
		req := mcpTestControlRequest(t, "req-bad-msg", map[string]any{
			"subtype":     "mcp_message",
			"server_name": "client",
			"message":     "not-an-object",
		})
		frames, pending, err := HandleControlRequest(req, newSlotMCP())
		require.Error(t, err)
		require.Nil(t, frames)
		require.Nil(t, pending)
		require.Contains(t, err.Error(), "bad mcp message")
	})
}

// ---- MCPToolCallReply / MCPToolCallErrorReply ----

func TestMCPToolCallReply(t *testing.T) {
	t.Run("success result nested in control_response", func(t *testing.T) {
		p := mcpTestPendingCall(t, "req-call-reply", 42)
		frame, err := MCPToolCallReply(p, SlotToolResult{ToolUseID: p.ToolUseID, Content: "sunny, 25C", IsError: false})
		require.NoError(t, err)

		f := mcpTestDecodeFrame(t, frame)
		require.Equal(t, "control_response", f.Type)
		require.Equal(t, "req-call-reply", f.Response.RequestID)
		rpc := mcpTestNestedRPC(t, f)
		require.Equal(t, "2.0", mcpTestRawString(t, rpc["jsonrpc"]))
		require.Equal(t, "42", strings.TrimSpace(string(rpc["id"])))
		require.NotContains(t, rpc, "error")

		var result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		}
		require.NoError(t, json.Unmarshal(rpc["result"], &result))
		require.Len(t, result.Content, 1)
		require.Equal(t, "text", result.Content[0].Type)
		require.Equal(t, "sunny, 25C", result.Content[0].Text)
		require.False(t, result.IsError)

		var resultFields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rpc["result"], &resultFields))
		_, hasIsError := resultFields["isError"]
		require.True(t, hasIsError, "isError must be present even when false")
	})

	t.Run("isError true and string id round trip", func(t *testing.T) {
		p := mcpTestPendingCall(t, "req-call-reply-err", "rpc-77")
		frame, err := MCPToolCallReply(p, SlotToolResult{ToolUseID: p.ToolUseID, Content: "boom", IsError: true})
		require.NoError(t, err)

		f := mcpTestDecodeFrame(t, frame)
		require.Equal(t, "req-call-reply-err", f.Response.RequestID)
		rpc := mcpTestNestedRPC(t, f)
		require.Equal(t, "2.0", mcpTestRawString(t, rpc["jsonrpc"]))
		require.Equal(t, `"rpc-77"`, strings.TrimSpace(string(rpc["id"])))

		var result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		}
		require.NoError(t, json.Unmarshal(rpc["result"], &result))
		require.Len(t, result.Content, 1)
		require.Equal(t, "text", result.Content[0].Type)
		require.Equal(t, "boom", result.Content[0].Text)
		require.True(t, result.IsError)
	})

	t.Run("nil pending call", func(t *testing.T) {
		frame, err := MCPToolCallReply(nil, SlotToolResult{ToolUseID: "toolu_abc", Content: "x"})
		require.Error(t, err)
		require.Nil(t, frame)
		require.Contains(t, err.Error(), "nil pending call")
	})
}

func TestMCPToolCallErrorReply(t *testing.T) {
	p := mcpTestPendingCall(t, "req-call-rpc-err", 99)
	frame, err := MCPToolCallErrorReply(p, -32000, "missing tool result for toolu_abc")
	require.NoError(t, err)

	f := mcpTestDecodeFrame(t, frame)
	require.Equal(t, "control_response", f.Type)
	require.Equal(t, "req-call-rpc-err", f.Response.RequestID)
	rpc := mcpTestNestedRPC(t, f)
	require.Equal(t, "2.0", mcpTestRawString(t, rpc["jsonrpc"]))
	require.Equal(t, "99", strings.TrimSpace(string(rpc["id"])))
	var rpcErr struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal(rpc["error"], &rpcErr))
	require.Equal(t, -32000, rpcErr.Code)
	require.Equal(t, "missing tool result for toolu_abc", rpcErr.Message)
	_, hasResult := rpc["result"]
	require.False(t, hasResult)

	nilFrame, err := MCPToolCallErrorReply(nil, -32603, "internal")
	require.Error(t, err)
	require.Nil(t, nilFrame)
	require.Contains(t, err.Error(), "nil pending call")
}

// ---- SlotMCP 状态方法 ----

func TestSlotMCPState(t *testing.T) {
	t.Run("nil receiver is safe", func(t *testing.T) {
		var m *SlotMCP
		require.Equal(t, "", m.InitializedHash())
		require.Nil(t, m.ToolList())
		require.Equal(t, "", m.ThinkingKey())
		require.Nil(t, m.Pending())
		require.False(t, m.HasPending())
		m.MarkInitialized("hash", []MCPTool{{Name: "t", InputSchema: json.RawMessage(`{}`)}})
		m.SetThinkingKey("0")
		m.AddPending(&PendingCall{ControlRequestID: "ctrl"})
		m.DropPending("ctrl")
		m.Reset()
		require.Equal(t, "", m.InitializedHash())
		require.Nil(t, m.ToolList())
		require.Equal(t, "", m.ThinkingKey())
		require.Nil(t, m.Pending())
		require.False(t, m.HasPending())
	})

	t.Run("MarkInitialized stores a copy and ToolList returns a copy", func(t *testing.T) {
		m := newSlotMCP()
		require.Equal(t, "", m.InitializedHash())
		require.Nil(t, m.ToolList())

		tools := []MCPTool{
			{Name: "a", Description: "A", InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`)},
			{Name: "b", Description: "B", InputSchema: json.RawMessage(`{"type":"object"}`)},
		}
		m.MarkInitialized("hash-1", tools)
		require.Equal(t, "hash-1", m.InitializedHash())
		require.Equal(t, tools, m.ToolList())

		// 改动调用方传入的切片/元素不影响已登记的工具表。
		tools[0].Name = "mutated"
		tools[1].Description = "mutated"
		tools = append(tools, MCPTool{Name: "c", InputSchema: json.RawMessage(`{}`)})
		require.Len(t, tools, 3)
		got := m.ToolList()
		require.Equal(t, []MCPTool{
			{Name: "a", Description: "A", InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`)},
			{Name: "b", Description: "B", InputSchema: json.RawMessage(`{"type":"object"}`)},
		}, got)

		// 改动 ToolList 返回的快照不影响内部状态。
		got[0].Name = "snapped"
		got = append(got, MCPTool{Name: "d", InputSchema: json.RawMessage(`{}`)})
		require.Len(t, got, 3)
		again := m.ToolList()
		require.Len(t, again, 2)
		require.Equal(t, "a", again[0].Name)
		require.Equal(t, "b", again[1].Name)

		// 再次 MarkInitialized 替换 hash 与工具表。
		m.MarkInitialized("hash-2", []MCPTool{{Name: "z", InputSchema: json.RawMessage(`{}`)}})
		require.Equal(t, "hash-2", m.InitializedHash())
		require.Equal(t, []MCPTool{{Name: "z", InputSchema: json.RawMessage(`{}`)}}, m.ToolList())
	})

	t.Run("SetThinkingKey and ThinkingKey", func(t *testing.T) {
		m := newSlotMCP()
		require.Equal(t, "", m.ThinkingKey())
		m.SetThinkingKey("0")
		require.Equal(t, "0", m.ThinkingKey())
		m.SetThinkingKey("1024")
		require.Equal(t, "1024", m.ThinkingKey())
		m.SetThinkingKey("")
		require.Equal(t, "", m.ThinkingKey())
	})

	t.Run("AddPending, Pending snapshot and DropPending", func(t *testing.T) {
		m := newSlotMCP()
		require.False(t, m.HasPending())
		require.Empty(t, m.Pending())

		m.AddPending(nil) // nil 是 no-op
		require.False(t, m.HasPending())

		p1 := &PendingCall{ControlRequestID: "ctrl-1", ToolUseID: "toolu_1", ToolName: "a"}
		p2 := &PendingCall{ControlRequestID: "ctrl-2", ToolUseID: "toolu_2", ToolName: "b"}
		p3 := &PendingCall{ControlRequestID: "ctrl-3", ToolUseID: "toolu_3", ToolName: "c"}
		m.AddPending(p1)
		m.AddPending(p2)
		m.AddPending(p3)
		require.True(t, m.HasPending())
		require.Equal(t, []*PendingCall{p1, p2, p3}, m.Pending())

		// 改快照切片不影响内部列表。
		snap := m.Pending()
		snap[0] = nil
		snap = append(snap[:1], p3)
		require.Len(t, snap, 2)
		require.Equal(t, []*PendingCall{p1, p2, p3}, m.Pending())

		m.DropPending("ctrl-2")
		require.Equal(t, []*PendingCall{p1, p3}, m.Pending())
		m.DropPending("does-not-exist")
		require.Equal(t, []*PendingCall{p1, p3}, m.Pending())
		m.DropPending("ctrl-1")
		require.Equal(t, []*PendingCall{p3}, m.Pending())
		m.DropPending("ctrl-3")
		require.False(t, m.HasPending())
		require.Empty(t, m.Pending())
		m.DropPending("ctrl-3") // 幂等
		require.False(t, m.HasPending())
	})

	t.Run("DropPending removes all entries with matching control request id", func(t *testing.T) {
		m := newSlotMCP()
		keep := &PendingCall{ControlRequestID: "keep", ToolUseID: "toolu_keep"}
		m.AddPending(&PendingCall{ControlRequestID: "dup", ToolUseID: "toolu_dup_1"})
		m.AddPending(keep)
		m.AddPending(&PendingCall{ControlRequestID: "dup", ToolUseID: "toolu_dup_2"})
		m.DropPending("dup")
		require.Equal(t, []*PendingCall{keep}, m.Pending())
	})

	t.Run("Reset clears all state and allows reuse", func(t *testing.T) {
		m := newSlotMCP()
		m.MarkInitialized("hash-1", []MCPTool{{Name: "a", InputSchema: json.RawMessage(`{}`)}})
		m.SetThinkingKey("1024")
		m.AddPending(&PendingCall{ControlRequestID: "ctrl-1", ToolUseID: "toolu_1"})
		require.True(t, m.HasPending())

		m.Reset()
		require.Equal(t, "", m.InitializedHash())
		require.Nil(t, m.ToolList())
		require.Equal(t, "", m.ThinkingKey())
		require.Empty(t, m.Pending())
		require.False(t, m.HasPending())

		// 复位后可重新初始化。
		m.MarkInitialized("hash-2", []MCPTool{{Name: "b", InputSchema: json.RawMessage(`{}`)}})
		require.Equal(t, "hash-2", m.InitializedHash())
		require.Len(t, m.ToolList(), 1)
		require.Equal(t, "b", m.ToolList()[0].Name)
	})
}

// ---- BridgeState 非流式 tool_use 聚合 ----

type mcpTestNSContent struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type mcpTestNSResponse struct {
	ID           string             `json:"id"`
	Type         string             `json:"type"`
	Role         string             `json:"role"`
	Model        string             `json:"model"`
	Content      []mcpTestNSContent `json:"content"`
	StopReason   string             `json:"stop_reason"`
	StopSequence *string            `json:"stop_sequence"`
	Usage        mcpTestNSUsage     `json:"usage"`
}

type mcpTestNSUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreation            struct {
		Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
		Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

func mcpTestAssistantEvent(t *testing.T, raw string) StreamEvent {
	t.Helper()
	ev := parseStreamEvent([]byte(raw))
	require.Equal(t, "assistant", ev.Type, "helper expects an assistant event")
	return ev
}

func mcpTestDecodeNonStreaming(t *testing.T, body []byte) mcpTestNSResponse {
	t.Helper()
	var got mcpTestNSResponse
	require.NoError(t, json.Unmarshal(body, &got), "invalid non-streaming body: %s", body)
	return got
}

func mcpTestAssertToolUse(t *testing.T, block mcpTestNSContent, id, name, wantInput string) {
	t.Helper()
	require.Equal(t, "tool_use", block.Type)
	require.Equal(t, id, block.ID)
	require.Equal(t, name, block.Name)
	require.NotEmpty(t, block.Input, "tool_use input must not be omitted")
	require.JSONEq(t, wantInput, string(block.Input))
}

func TestBridgeAggregateToolUse(t *testing.T) {
	t.Run("aggregates text and tool_use then dedups by id", func(t *testing.T) {
		state := &BridgeState{}
		state.AggregateCollect(mcpTestAssistantEvent(t, `{"type":"assistant","message":{"id":"msg_test_1","type":"message","role":"assistant","content":[{"type":"text","text":"Let me check the weather."},{"type":"tool_use","id":"toolu_weather","name":"get_weather","input":{"city":"Shanghai","unit":"celsius"}},{"type":"tool_use","id":"toolu_search","name":"web_search","input":null}],"model":"claude-opus-4-5","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":120,"output_tokens":34,"cache_creation_input_tokens":5,"cache_read_input_tokens":7,"cache_creation":{"ephemeral_5m_input_tokens":3,"ephemeral_1h_input_tokens":2}}}}`))

		require.Equal(t, "Let me check the weather.", state.Text.String())
		require.Equal(t, "claude-opus-4-5", state.Model)
		require.Equal(t, "", state.StopReason)
		require.True(t, state.SawStreamEvent == false)
		require.Len(t, state.ToolUses, 2)
		require.Equal(t, "toolu_weather", state.ToolUses[0].ID)
		require.Equal(t, "get_weather", state.ToolUses[0].Name)
		require.JSONEq(t, `{"city":"Shanghai","unit":"celsius"}`, string(state.ToolUses[0].Input))
		require.Equal(t, "toolu_search", state.ToolUses[1].ID)
		require.Equal(t, "web_search", state.ToolUses[1].Name)
		require.Equal(t, "{}", strings.TrimSpace(string(state.ToolUses[1].Input)))
		require.Equal(t, 120, state.InputTokens)
		require.Equal(t, 34, state.OutputTokens)
		require.Equal(t, 5, state.CacheCreationInputTokens)
		require.Equal(t, 7, state.CacheReadInputTokens)
		require.Equal(t, 3, state.CacheCreation5mTokens)
		require.Equal(t, 2, state.CacheCreation1hTokens)

		body, err := state.NonStreamingResponse("claude-opus-4-5")
		require.NoError(t, err)
		got := mcpTestDecodeNonStreaming(t, body)
		require.True(t, strings.HasPrefix(got.ID, "msg_"))
		require.Equal(t, "message", got.Type)
		require.Equal(t, "assistant", got.Role)
		require.Equal(t, "claude-opus-4-5", got.Model)
		require.Equal(t, "tool_use", got.StopReason)
		require.Nil(t, got.StopSequence)
		require.Len(t, got.Content, 3)
		require.Equal(t, "text", got.Content[0].Type)
		require.Equal(t, "Let me check the weather.", got.Content[0].Text)
		mcpTestAssertToolUse(t, got.Content[1], "toolu_weather", "get_weather", `{"city":"Shanghai","unit":"celsius"}`)
		mcpTestAssertToolUse(t, got.Content[2], "toolu_search", "web_search", `{}`)
		require.Equal(t, 120, got.Usage.InputTokens)
		require.Equal(t, 34, got.Usage.OutputTokens)
		require.Equal(t, 5, got.Usage.CacheCreationInputTokens)
		require.Equal(t, 7, got.Usage.CacheReadInputTokens)
		require.Equal(t, 3, got.Usage.CacheCreation.Ephemeral5mInputTokens)
		require.Equal(t, 2, got.Usage.CacheCreation.Ephemeral1hInputTokens)

		// 第二个 assistant 事件：重复 id 不追加、不覆盖；新的 tool_use 追加；usage 只覆盖出现的字段。
		state.AggregateCollect(mcpTestAssistantEvent(t, `{"type":"assistant","message":{"id":"msg_test_2","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_weather","name":"get_weather_duplicate","input":{"city":"Beijing"}},{"type":"text","text":"Second text."},{"type":"tool_use","id":"toolu_time","name":"get_time","input":{}}],"model":"claude-opus-4-5","stop_reason":null,"usage":{"output_tokens":17}}}`))

		require.Equal(t, "Let me check the weather.\nSecond text.", state.Text.String())
		require.Equal(t, 17, state.OutputTokens)
		require.Equal(t, 120, state.InputTokens)
		require.Equal(t, 7, state.CacheReadInputTokens)
		require.Len(t, state.ToolUses, 3)
		require.Equal(t, "toolu_weather", state.ToolUses[0].ID)
		require.Equal(t, "get_weather", state.ToolUses[0].Name, "duplicate id must not overwrite the first block")
		require.JSONEq(t, `{"city":"Shanghai","unit":"celsius"}`, string(state.ToolUses[0].Input))
		require.Equal(t, "toolu_search", state.ToolUses[1].ID)
		require.Equal(t, "toolu_time", state.ToolUses[2].ID)
		require.Equal(t, "get_time", state.ToolUses[2].Name)

		body2, err := state.NonStreamingResponse("claude-opus-4-5")
		require.NoError(t, err)
		got2 := mcpTestDecodeNonStreaming(t, body2)
		require.NotEqual(t, got.ID, got2.ID)
		require.Equal(t, "tool_use", got2.StopReason)
		require.Len(t, got2.Content, 4)
		require.Equal(t, "text", got2.Content[0].Type)
		require.Equal(t, "Let me check the weather.\nSecond text.", got2.Content[0].Text)
		weatherCount := 0
		for _, c := range got2.Content {
			if c.Type == "tool_use" && c.ID == "toolu_weather" {
				weatherCount++
			}
		}
		require.Equal(t, 1, weatherCount, "duplicate tool_use id must appear once")
		mcpTestAssertToolUse(t, got2.Content[1], "toolu_weather", "get_weather", `{"city":"Shanghai","unit":"celsius"}`)
		mcpTestAssertToolUse(t, got2.Content[2], "toolu_search", "web_search", `{}`)
		mcpTestAssertToolUse(t, got2.Content[3], "toolu_time", "get_time", `{}`)
		require.Equal(t, 120, got2.Usage.InputTokens)
		require.Equal(t, 17, got2.Usage.OutputTokens)
		require.Equal(t, 5, got2.Usage.CacheCreationInputTokens)
		require.Equal(t, 7, got2.Usage.CacheReadInputTokens)
		require.Equal(t, 3, got2.Usage.CacheCreation.Ephemeral5mInputTokens)
		require.Equal(t, 2, got2.Usage.CacheCreation.Ephemeral1hInputTokens)
	})

	t.Run("tool_use only response has no empty text block", func(t *testing.T) {
		state := &BridgeState{}
		state.AggregateCollect(mcpTestAssistantEvent(t, `{"type":"assistant","message":{"model":"claude-opus-4-5","content":[{"type":"tool_use","id":"toolu_only","name":"ping","input":{"x":1}}],"usage":{"input_tokens":1,"output_tokens":2}}}`))
		require.Equal(t, "", state.Text.String())

		body, err := state.NonStreamingResponse("claude-opus-4-5")
		require.NoError(t, err)
		got := mcpTestDecodeNonStreaming(t, body)
		require.Equal(t, "tool_use", got.StopReason)
		require.Len(t, got.Content, 1)
		mcpTestAssertToolUse(t, got.Content[0], "toolu_only", "ping", `{"x":1}`)
		require.Equal(t, 1, got.Usage.InputTokens)
		require.Equal(t, 2, got.Usage.OutputTokens)
	})

	t.Run("explicit StopReason is not overridden by tool_use fallback", func(t *testing.T) {
		state := &BridgeState{StopReason: "max_tokens"}
		state.AggregateCollect(mcpTestAssistantEvent(t, `{"type":"assistant","message":{"model":"claude-opus-4-5","content":[{"type":"tool_use","id":"toolu_explicit","name":"t","input":{"a":1}}]}}`))

		body, err := state.NonStreamingResponse("")
		require.NoError(t, err)
		got := mcpTestDecodeNonStreaming(t, body)
		require.Equal(t, "claude-opus-4-5", got.Model)
		require.Equal(t, "max_tokens", got.StopReason)
		require.Len(t, got.Content, 1)
		mcpTestAssertToolUse(t, got.Content[0], "toolu_explicit", "t", `{"a":1}`)
	})

	t.Run("empty id skipped and null or missing input filled with empty object", func(t *testing.T) {
		state := &BridgeState{}
		state.AggregateCollect(mcpTestAssistantEvent(t, `{"type":"assistant","message":{"model":"claude-opus-4-5","content":[{"type":"tool_use","id":"","name":"no_id","input":{}},{"type":"tool_use","name":"missing_id","input":{}},{"type":"tool_use","id":"toolu_null","name":"null_input","input":null},{"type":"tool_use","id":"toolu_absent","name":"absent_input"}],"usage":{"input_tokens":2,"output_tokens":3}}}`))

		require.Len(t, state.ToolUses, 2)
		require.Equal(t, "toolu_null", state.ToolUses[0].ID)
		require.Equal(t, "null_input", state.ToolUses[0].Name)
		require.Equal(t, "{}", strings.TrimSpace(string(state.ToolUses[0].Input)))
		require.Equal(t, "toolu_absent", state.ToolUses[1].ID)
		require.Equal(t, "absent_input", state.ToolUses[1].Name)
		require.Equal(t, "{}", strings.TrimSpace(string(state.ToolUses[1].Input)))

		body, err := state.NonStreamingResponse("claude-opus-4-5")
		require.NoError(t, err)
		got := mcpTestDecodeNonStreaming(t, body)
		require.Equal(t, "tool_use", got.StopReason)
		require.Len(t, got.Content, 2)
		mcpTestAssertToolUse(t, got.Content[0], "toolu_null", "null_input", `{}`)
		mcpTestAssertToolUse(t, got.Content[1], "toolu_absent", "absent_input", `{}`)
	})
}

// ---- ParseControlRequest / NewControlRequestID ----

func TestMCPParseControlRequest(t *testing.T) {
	req, ok := ParseControlRequest([]byte(`{"type":"control_request","request_id":"r1","request":{"subtype":"can_use_tool","tool_name":"get_weather","input":{"city":"Shanghai"}}}`))
	require.True(t, ok)
	require.Equal(t, "r1", req.RequestID)
	require.Equal(t, "can_use_tool", req.Request.Subtype)
	require.Equal(t, "get_weather", req.Request.ToolName)
	require.JSONEq(t, `{"city":"Shanghai"}`, string(req.Request.Input))

	req, ok = ParseControlRequest([]byte(`{"type":"control_request","request_id":"r2","request":{"subtype":"mcp_message","server_name":"client","message":{"jsonrpc":"2.0","id":5,"method":"tools/list"}}}`))
	require.True(t, ok)
	require.Equal(t, "r2", req.RequestID)
	require.Equal(t, "mcp_message", req.Request.Subtype)
	require.Equal(t, "client", req.Request.ServerName)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":5,"method":"tools/list"}`, string(req.Request.Message))

	cases := []struct {
		name string
		raw  string
	}{
		{name: "not JSON", raw: `not json`},
		{name: "not control_request type", raw: `{"type":"assistant","request_id":"r","request":{"subtype":"initialize"}}`},
		{name: "missing subtype", raw: `{"type":"control_request","request_id":"r","request":{}}`},
		{name: "request is not an object", raw: `{"type":"control_request","request_id":"r","request":"oops"}`},
		{name: "JSON array", raw: `[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := ParseControlRequest([]byte(tc.raw))
			require.False(t, ok)
		})
	}
}

func TestMCPNewControlRequestID(t *testing.T) {
	first := NewControlRequestID("init")
	require.True(t, strings.HasPrefix(first, "slot-init-"), "got %q", first)
	require.Len(t, first, len("slot-init-")+16)

	second := NewControlRequestID("init")
	require.NotEqual(t, first, second)

	think := NewControlRequestID("think")
	require.True(t, strings.HasPrefix(think, "slot-think-"), "got %q", think)
	require.Len(t, think, len("slot-think-")+16)
}

// 回归：JSON-RPC 数字 id 超过 2^53 时不得被 float64 改写（rawJSONID 透传）。
func TestMCPJSONRPCID_LargeIntegerPreserved(t *testing.T) {
	huge := json.RawMessage("9007199254740993")
	pending := &PendingCall{ControlRequestID: "slot-call-1", JSONRPCID: huge, ToolUseID: "toolu_1", ToolName: "t", Arguments: json.RawMessage(`{}`)}
	frame, err := MCPToolCallReply(pending, SlotToolResult{ToolUseID: "toolu_1", Content: "42"})
	require.NoError(t, err)
	require.Contains(t, string(frame), `"id":9007199254740993`)
	require.NotContains(t, string(frame), `"id":9007199254740992`)

	eframe, err := MCPToolCallErrorReply(pending, -32000, "boom")
	require.NoError(t, err)
	require.Contains(t, string(eframe), `"id":9007199254740993`)
	require.NotContains(t, string(eframe), `"id":9007199254740992`)
}

// 回归：空文本块数组与空字符串一致 → non_text_content。
func TestParseSlotTurn_EmptyTextBlockArrayRejected(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":""}]}]}`
	turn, err := ParseSlotTurn([]byte(body))
	require.Error(t, err)
	require.Nil(t, turn)
	require.Contains(t, err.Error(), "non_text_content")

	// 非空文本块仍正常解析
	turn2, err2 := ParseSlotTurn([]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`))
	require.NoError(t, err2)
	require.True(t, turn2.HasText)
	require.Equal(t, "hi", turn2.Text)

	// 空 text 块 + 有效 tool_result 仍可解析（tool_result 驱动）
	turn3, err3 := ParseSlotTurn([]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":""},{"type":"tool_result","tool_use_id":"toolu_9","content":"ok"}]}]}`))
	require.NoError(t, err3)
	require.False(t, turn3.HasText)
	require.Len(t, turn3.ToolResults, 1)
}
