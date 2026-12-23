package slotkernel

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// ---- 测试辅助 ----

type recordedSSE struct {
	Event string
	Data  []byte
}

// collectSSE 返回一个 SSEWriter，把每次写出追加到切片并保留原始缓冲。
func collectSSE(out *[]recordedSSE) SSEWriter {
	return SSEWriterFunc(func(event string, data []byte) error {
		*out = append(*out, recordedSSE{Event: event, Data: append([]byte(nil), data...)})
		return nil
	})
}

// loadFixtureEvents 读 ndjson 夹具，每行用 parseStreamEvent 解析（与 process.go 的
// readStdout 走同一条解析路径）。
// streamjsonFixtures 把 testdata/streamjson 下的抓包夹具编进测试二进制：
// 正常 `go test` 与把编译好的测试二进制拷到别处（43 服务器验收）都能读到，
// 不依赖 cwd 或源码路径。
//
//go:embed testdata/streamjson/*.ndjson
var streamjsonFixtures embed.FS

func loadFixtureEvents(t *testing.T, name string) []StreamEvent {
	t.Helper()
	path := "testdata/streamjson/" + name
	data, err := streamjsonFixtures.ReadFile(path)
	require.NoError(t, err, "read embedded fixture %s", path)
	var events []StreamEvent
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 1024*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		events = append(events, parseStreamEvent(append([]byte(nil), line...)))
	}
	require.NoError(t, sc.Err())
	require.NotEmpty(t, events)
	return events
}

func eventNames(list []recordedSSE) []string {
	names := make([]string, 0, len(list))
	for _, r := range list {
		names = append(names, r.Event)
	}
	return names
}

// ---- Bridge 测试 ----

func TestBridge_TextFixtureProducesSSEEventSequence(t *testing.T) {
	events := loadFixtureEvents(t, "c1_text_blank_tools.ndjson")
	const wantSession = "4ec86c0a-e1ad-450a-afb9-3c4c766a86ae"

	var out []recordedSSE
	state := &BridgeState{}
	for _, ev := range events {
		require.NoError(t, Bridge(ev, collectSSE(&out), state))
	}

	// 顺序与数量：message_stop 恰好一条（result 后不重复）。
	require.Equal(t, []string{
		"message_start", "content_block_start", "content_block_delta",
		"content_block_stop", "message_delta", "message_stop",
	}, eventNames(out))

	// 每条 data 是合法 JSON 且 type 与 event 名一致。
	for i, r := range out {
		var payload struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(r.Data, &payload), "recorded[%d] not JSON: %q", i, r.Data)
		require.Equal(t, r.Event, payload.Type, "recorded[%d] type mismatch", i)
	}
	// content_block_delta 的原始内容原样透传。
	require.Contains(t, string(out[2].Data), `"text":"ok"`)

	require.Equal(t, wantSession, state.SessionID, "session id captured from system/init")
	require.True(t, state.SawStreamEvent)
	require.True(t, state.SawMessageStop)
	require.Equal(t, "claude-opus-4-5", state.Model)
	require.Equal(t, 12, state.InputTokens)
	require.Equal(t, 3, state.OutputTokens)
	require.Equal(t, 0, state.CacheCreationInputTokens)
	require.Equal(t, 0, state.CacheReadInputTokens)
	require.Equal(t, "end_turn", state.StopReason)
	require.False(t, state.IsError)
	require.Equal(t, "ok", state.ResultText)
	require.NotEmpty(t, state.Usage)
	var usage map[string]any
	require.NoError(t, json.Unmarshal(state.Usage, &usage))
	require.EqualValues(t, 12, usage["input_tokens"])
	require.EqualValues(t, 3, usage["output_tokens"])

	// assistant 行不产生额外 SSE：6 条恰好覆盖 6 个 stream_event。
	require.Len(t, out, 6)
}

func TestBridge_AssistantLineNeverEmitsSSE(t *testing.T) {
	events := loadFixtureEvents(t, "c1_text_blank_tools.ndjson")
	var out []recordedSSE
	state := &BridgeState{}
	// 只喂 assistant 行：没有 stream_event 也不输出任何 SSE，只补状态。
	for _, ev := range events {
		if ev.Type != "assistant" {
			continue
		}
		require.NoError(t, Bridge(ev, collectSSE(&out), state))
	}
	require.Empty(t, out)
	require.False(t, state.SawStreamEvent)
	require.Equal(t, "claude-opus-4-5", state.Model)
	require.Equal(t, "ok", state.ResultText)
}

func TestBridge_UserLineIgnored(t *testing.T) {
	events := loadFixtureEvents(t, "c6_tool_use_bash_denied.ndjson")
	var out []recordedSSE
	state := &BridgeState{}
	sawUser := false
	for _, ev := range events {
		if ev.Type == "user" {
			sawUser = true
			require.NoError(t, Bridge(ev, collectSSE(&out), state))
		}
	}
	require.True(t, sawUser, "c6 fixture should contain a user tool_result line")
	require.Empty(t, out)
}

// c6/c7：上游幻出 tool_use 后 CC 本地多轮，SSE 仍按原始 stream_event 顺序透传；
// 两轮之间的 message_stop 只出现两次（每轮一次），result 成功不再补发。
func TestBridge_MultiTurnFixtureStillEmitsOneMessageStopPerTurn(t *testing.T) {
	for _, name := range []string{"c6_tool_use_bash_denied.ndjson", "c7_tool_use_no_such_tool.ndjson"} {
		t.Run(name, func(t *testing.T) {
			events := loadFixtureEvents(t, name)
			var out []recordedSSE
			state := &BridgeState{}
			for _, ev := range events {
				require.NoError(t, Bridge(ev, collectSSE(&out), state))
			}
			stops := 0
			for _, r := range out {
				if r.Event == "message_stop" {
					stops++
				}
			}
			require.Equal(t, 2, stops, "two CC turns -> two message_stop, result adds none")
			require.True(t, state.SawMessageStop)
			require.False(t, state.IsError)
			require.Equal(t, 24, state.InputTokens)
			require.Equal(t, 15, state.OutputTokens)
			require.Equal(t, "end_turn", state.StopReason)
			require.Equal(t, "ok", state.ResultText)
			require.NotEmpty(t, state.SessionID)
		})
	}
}

func resultEvent(t *testing.T, payload map[string]any) StreamEvent {
	t.Helper()
	payload["type"] = "result"
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return StreamEvent{Type: "result", Subtype: strOf(payload, "subtype"), IsError: payload["is_error"] == true, Result: strOf(payload, "result"), Raw: raw}
}

func strOf(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func TestBridge_ErrorResultEmitsErrorEvent(t *testing.T) {
	cases := []struct {
		name        string
		subtype     string
		message     string
		apiStatus   any
		wantErrType string
	}{
		{name: "529 in message", subtype: "error", message: "API Error: 529 Overloaded", wantErrType: "overloaded_error"},
		{name: "429 in message", subtype: "error", message: "API Error: 429 Too Many Requests", wantErrType: "overloaded_error"},
		{name: "500 in message", subtype: "error", message: "API Error: 500 Internal Server Error", wantErrType: "api_error"},
		{name: "529 in api_error_status", subtype: "error_during_execution", message: "upstream failed", apiStatus: 529, wantErrType: "overloaded_error"},
		{name: "429 in api_error_status", subtype: "error_during_execution", message: "upstream failed", apiStatus: 429, wantErrType: "overloaded_error"},
		{name: "500 in api_error_status", subtype: "error_during_execution", message: "upstream failed", apiStatus: 500, wantErrType: "api_error"},
		{name: "no status at all", subtype: "error", message: "something broke", wantErrType: "api_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{
				"subtype":    tc.subtype,
				"is_error":   true,
				"result":     tc.message,
				"session_id": "sess-err",
				"usage":      map[string]any{"input_tokens": 5, "output_tokens": 1},
			}
			if tc.apiStatus != nil {
				payload["api_error_status"] = tc.apiStatus
			}
			ev := resultEvent(t, payload)
			var out []recordedSSE
			state := &BridgeState{}
			require.NoError(t, Bridge(ev, collectSSE(&out), state))

			require.Len(t, out, 1, "only the error event, no message_stop")
			require.Equal(t, "error", out[0].Event)
			var got sseErrorPayload
			require.NoError(t, json.Unmarshal(out[0].Data, &got))
			require.Equal(t, "error", got.Type)
			require.Equal(t, tc.wantErrType, got.Error.Type)
			require.Equal(t, tc.message, got.Error.Message)

			require.True(t, state.IsError)
			require.Equal(t, tc.subtype, state.ErrorSubtype)
			require.Equal(t, tc.message, state.ErrorMessage)
			require.False(t, state.SawMessageStop)
			require.Equal(t, "sess-err", state.SessionID)
			require.Equal(t, 5, state.InputTokens)

			// 非流式路径对错误 result 返回 *SlotResultError。
			_, err := state.NonStreamingResponse("")
			var se *SlotResultError
			require.ErrorAs(t, err, &se)
			require.Equal(t, tc.wantErrType, se.Type)
		})
	}
}

func TestBridge_ResultWithoutMessageStopAppendsMessageStop(t *testing.T) {
	ev := resultEvent(t, map[string]any{
		"subtype":  "success",
		"is_error": false,
		"result":   "ok",
		"usage":    map[string]any{"input_tokens": 12, "output_tokens": 3, "cache_read_input_tokens": 7, "cache_creation": map[string]any{"ephemeral_5m_input_tokens": 2, "ephemeral_1h_input_tokens": 1}},
	})
	var out []recordedSSE
	state := &BridgeState{}
	require.NoError(t, Bridge(ev, collectSSE(&out), state))
	require.Equal(t, []string{"message_stop"}, eventNames(out))
	require.Equal(t, `{"type":"message_stop"}`, string(out[0].Data))
	require.True(t, state.SawMessageStop)
	require.Equal(t, 12, state.InputTokens)
	require.Equal(t, 3, state.OutputTokens)
	require.Equal(t, 7, state.CacheReadInputTokens)
	require.Equal(t, 2, state.CacheCreation5mTokens)
	require.Equal(t, 1, state.CacheCreation1hTokens)
}

func TestBridge_WriteErrorPropagates(t *testing.T) {
	boom := errors.New("client gone")
	w := SSEWriterFunc(func(event string, data []byte) error { return boom })

	// stream_event 写出失败。
	ev := parseStreamEvent([]byte(`{"type":"stream_event","event":{"type":"message_start","message":{"model":"m","usage":{"input_tokens":1}}},"session_id":"s"}`))
	require.ErrorIs(t, Bridge(ev, w, &BridgeState{}), boom)

	// result 补发 message_stop 失败。
	require.ErrorIs(t, Bridge(resultEvent(t, map[string]any{"subtype": "success", "is_error": false, "result": "ok"}), w, &BridgeState{}), boom)

	// result error 写出失败。
	require.ErrorIs(t, Bridge(resultEvent(t, map[string]any{"subtype": "error", "is_error": true, "result": "API Error: 529"}), w, &BridgeState{}), boom)
}

// ---- AnthropicBodyToStdinFrames 测试 ----

func TestAnthropicBodyToStdinFrames_TextOnlyLastUser(t *testing.T) {
	body := []byte(`{"model":"claude-opus-4-5","max_tokens":1000,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":[{"type":"text","text":"again"}]}]}`)
	frames, err := AnthropicBodyToStdinFrames(body, "sess-1")
	require.NoError(t, err)
	require.Len(t, frames, 1)
	requireJSONEqual(t, `{"type":"user","message":{"role":"user","content":"again"},"session_id":"sess-1"}`, frames[0])
	// 单行帧，无结尾换行（调用方自己加 '\n'）。
	require.False(t, bytes.ContainsAny(frames[0], "\r\n"))

	// 空 sessionID 时不出现在帧里。
	frames, err = AnthropicBodyToStdinFrames(body, "")
	require.NoError(t, err)
	require.Len(t, frames, 1)
	requireJSONEqual(t, `{"type":"user","message":{"role":"user","content":"again"}}`, frames[0])
}

func TestAnthropicBodyToStdinFrames_ContentShapes(t *testing.T) {
	cases := []struct {
		name     string
		content  string
		wantText string
		wantErr  string
	}{
		{name: "string", content: `"hello"`, wantText: "hello"},
		{name: "single text block", content: `[{"type":"text","text":"again"}]`, wantText: "again"},
		{name: "multi text blocks joined by newline", content: `[{"type":"text","text":"line1"},{"type":"text","text":"line2"}]`, wantText: "line1\nline2"},
		{name: "image block", content: `[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]`, wantErr: "non_text_content"},
		{name: "document block", content: `[{"type":"document","source":{"type":"base64","data":"AAAA"}}]`, wantErr: "non_text_content"},
		{name: "tool_result block", content: `[{"type":"tool_result","tool_use_id":"t1","content":"x"}]`, wantErr: "non_text_content"},
		{name: "empty array", content: `[]`, wantErr: "non_text_content"},
		{name: "empty string", content: `""`, wantErr: "non_text_content"},
		{name: "null content", content: `null`, wantErr: "non_text_content"},
		{name: "number content", content: `42`, wantErr: "non_text_content"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"claude-opus-4-5","max_tokens":16,"messages":[{"role":"user","content":` + tc.content + `}]}`)
			frames, err := AnthropicBodyToStdinFrames(body, "")
			if tc.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), "unsupported for slot v1")
				require.Nil(t, frames)
				require.Equal(t, tc.wantErr, SlotIncompatibleReason(body))
				return
			}
			require.NoError(t, err)
			require.Len(t, frames, 1)
			var frame ccUserFrame
			require.NoError(t, json.Unmarshal(frames[0], &frame))
			require.Equal(t, "user", frame.Type)
			require.Equal(t, "user", frame.Message.Role)
			require.Equal(t, tc.wantText, frame.Message.Content)
		})
	}
}

func TestAnthropicBodyToStdinFrames_Rejects(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{name: "last message assistant", body: `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hi"}]}`, wantErr: "last message role"},
		{name: "missing messages", body: `{"model":"m","max_tokens":10}`, wantErr: "no messages"},
		{name: "empty messages", body: `{"model":"m","messages":[]}`, wantErr: "no messages"},
		{name: "invalid json", body: `{"model":`, wantErr: "invalid request body"},
		{name: "non-object json", body: `null`, wantErr: "not a JSON object"},
		{name: "tools present", body: `{"model":"m","tools":[{"name":"bash","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`, wantErr: "unsupported for slot v1: tools"},
		{name: "system present", body: `{"model":"m","system":"be nice","messages":[{"role":"user","content":"hi"}]}`, wantErr: "unsupported for slot v1: system"},
		{name: "thinking present", body: `{"model":"m","thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`, wantErr: "unsupported for slot v1: thinking"},
		{name: "image in last user", body: `{"model":"m","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"AAAA"}}]}]}`, wantErr: "unsupported for slot v1: non_text_content"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frames, err := AnthropicBodyToStdinFrames([]byte(tc.body), "s")
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
			require.Nil(t, frames)
		})
	}

	// 空 tools 数组合法，且不进入请求帧。
	frames, err := AnthropicBodyToStdinFrames([]byte(`{"model":"m","tools":[],"messages":[{"role":"user","content":"hi"}]}`), "")
	require.NoError(t, err)
	require.Len(t, frames, 1)
	requireJSONEqual(t, `{"type":"user","message":{"role":"user","content":"hi"}}`, frames[0])
}

func requireJSONEqual(t *testing.T, want string, got []byte) {
	t.Helper()
	var w, g any
	require.NoError(t, json.Unmarshal([]byte(want), &w))
	require.NoError(t, json.Unmarshal(got, &g), "got invalid JSON: %s", got)
	require.Equal(t, w, g)
}

// ---- SlotIncompatibleReason 测试 ----

func TestSlotIncompatibleReason(t *testing.T) {
	base := `"model":"claude-opus-4-5","max_tokens":1000,"messages":[{"role":"user","content":"hi"}]`
	cases := []struct {
		name string
		body string
		want string
		// wantEligible 仅用于可读性：want=="" 即可用。
	}{
		{name: "tools non-empty", body: `{` + base + `,"tools":[{"name":"bash","input_schema":{"type":"object"}}]}`, want: "tools"},
		{name: "tools empty array eligible", body: `{` + base + `,"tools":[]}`, want: ""},
		{name: "tools null eligible", body: `{` + base + `,"tools":null}`, want: ""},
		{name: "system string", body: `{` + base + `,"system":"you are helpful"}`, want: "system"},
		{name: "system array", body: `{` + base + `,"system":[{"type":"text","text":"x"}]}`, want: "system"},
		{name: "thinking object", body: `{` + base + `,"thinking":{"type":"enabled","budget_tokens":1024}}`, want: "thinking"},
		{name: "thinking disabled still incompatible", body: `{` + base + `,"thinking":{"type":"disabled"}}`, want: "thinking"},
		{name: "tool_choice", body: `{` + base + `,"tool_choice":{"type":"auto"}}`, want: "tool_choice"},
		{name: "mcp_servers", body: `{` + base + `,"mcp_servers":[{"type":"url","url":"https://example.invalid","name":"x"}]}`, want: "mcp_servers"},
		{name: "stop_sequences", body: `{` + base + `,"stop_sequences":["END"]}`, want: "stop_sequences"},
		{name: "output_config", body: `{` + base + `,"output_config":{"effort":"high"}}`, want: "output_config"},
		{name: "output_format", body: `{` + base + `,"output_format":{"type":"json_schema","schema":{}}}`, want: "output_format"},
		{name: "container", body: `{` + base + `,"container":{"id":"c1"}}`, want: "container"},
		{name: "context_management", body: `{` + base + `,"context_management":{"edits":[]}}`, want: "context_management"},
		{name: "image block in last user", body: `{"model":"m","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"AAAA"}}]}]}`, want: "non_text_content"},
		{name: "tool_result block in last user", body: `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"x"}]}]}`, want: "non_text_content"},
		{name: "last message assistant", body: `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hi"}]}`, want: "last_message_not_user"},
		{name: "missing messages", body: `{"model":"m"}`, want: "messages"},
		{name: "plain text with metadata", body: `{` + base + `,"metadata":{"user_id":"u-1"},"temperature":0.2,"top_p":0.9,"stream":true}`, want: ""},
		{name: "text blocks eligible", body: `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}`, want: ""},
		{name: "invalid json", body: `{`, want: "invalid_body"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, SlotIncompatibleReason([]byte(tc.body)))
		})
	}
}

// ---- 非流式聚合测试 ----

func TestNonStreamingResponse(t *testing.T) {
	events := loadFixtureEvents(t, "c1_text_blank_tools.ndjson")
	state := &BridgeState{}
	for _, ev := range events {
		state.AggregateCollect(ev)
	}
	require.Equal(t, "ok", state.Text.String())
	require.False(t, state.IsError)

	body, err := state.NonStreamingResponse("claude-opus-4-5")
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal(body, &got))
	require.Equal(t, "message", got["type"])
	require.Equal(t, "assistant", got["role"])
	require.Equal(t, "claude-opus-4-5", got["model"])
	require.Equal(t, "end_turn", got["stop_reason"])
	require.Contains(t, got, "stop_sequence")
	require.Nil(t, got["stop_sequence"])
	require.True(t, strings.HasPrefix(got["id"].(string), "msg_"))

	content, ok := got["content"].([]any)
	require.True(t, ok)
	require.Len(t, content, 1)
	first := content[0].(map[string]any)
	require.Equal(t, "text", first["type"])
	require.Equal(t, "ok", first["text"])

	usage := got["usage"].(map[string]any)
	require.EqualValues(t, 12, usage["input_tokens"])
	require.EqualValues(t, 3, usage["output_tokens"])
	require.EqualValues(t, 0, usage["cache_creation_input_tokens"])
	require.EqualValues(t, 0, usage["cache_read_input_tokens"])

	// 空 model 参数回落到事件里记录的 model；多次调用 id 不复用。
	state2 := &BridgeState{}
	for _, ev := range events {
		state2.AggregateCollect(ev)
	}
	body2, err := state2.NonStreamingResponse("")
	require.NoError(t, err)
	var got2 map[string]any
	require.NoError(t, json.Unmarshal(body2, &got2))
	require.Equal(t, "claude-opus-4-5", got2["model"])
	require.NotEqual(t, got["id"], got2["id"])
}

func TestNonStreamingResponse_MultiTextBlocks(t *testing.T) {
	state := &BridgeState{}
	mk := func(content string) StreamEvent {
		raw := []byte(`{"type":"assistant","message":{"id":"msg_1","type":"message","role":"assistant","content":` + content + `,"model":"claude-opus-4-5","stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":4}}}`)
		return StreamEvent{Type: "assistant", Raw: raw}
	}
	state.AggregateCollect(mk(`[{"type":"text","text":"part1"},{"type":"text","text":"part2"}]`))
	body, err := state.NonStreamingResponse("claude-opus-4-5")
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(body, &got))
	require.Equal(t, "part1\npart2", got["content"].([]any)[0].(map[string]any)["text"])
	require.EqualValues(t, 10, got["usage"].(map[string]any)["input_tokens"])
	require.EqualValues(t, 4, got["usage"].(map[string]any)["output_tokens"])

	// result 覆盖 usage 与文本（result 为最终答案）。
	state.AggregateCollect(resultEvent(t, map[string]any{
		"subtype": "success", "is_error": false, "result": "final",
		"usage": map[string]any{"input_tokens": 20, "output_tokens": 8, "cache_read_input_tokens": 5, "cache_creation_input_tokens": 2,
			"cache_creation": map[string]any{"ephemeral_5m_input_tokens": 1, "ephemeral_1h_input_tokens": 1}},
	}))
	body, err = state.NonStreamingResponse("claude-opus-4-5")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &got))
	require.Equal(t, "part1\npart2", got["content"].([]any)[0].(map[string]any)["text"])
	usage := got["usage"].(map[string]any)
	require.EqualValues(t, 20, usage["input_tokens"])
	require.EqualValues(t, 8, usage["output_tokens"])
	require.EqualValues(t, 5, usage["cache_read_input_tokens"])
	require.EqualValues(t, 2, usage["cache_creation_input_tokens"])
	require.Equal(t, "final", state.ResultText)
}

// ---- sse.go 测试 ----

func TestSSEFormatAndWrite(t *testing.T) {
	frame := FormatSSE("message_stop", []byte(`{"type":"message_stop"}`))
	require.Equal(t, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", string(frame))

	var buf bytes.Buffer
	require.NoError(t, WriteSSETo(&buf, "content_block_delta", []byte(`{"type":"content_block_delta","index":0}`)))
	require.Equal(t, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0}\n\n", buf.String())

	// 多行 data 逐行加前缀，空行丢弃。
	buf.Reset()
	require.NoError(t, WriteSSETo(&buf, "error", []byte("line1\n\nline2\r\n")))
	require.Equal(t, "event: error\ndata: line1\ndata: line2\n\n", buf.String())

	// 空 data：只留 event 与空 data 行。
	buf.Reset()
	require.NoError(t, WriteSSETo(&buf, "ping", nil))
	require.Equal(t, "event: ping\ndata: \n\n", buf.String())

	// 写入失败向上传播；nil writer 报错。
	require.ErrorContains(t, WriteSSETo(nil, "ping", []byte("x")), "nil SSE writer")
	require.ErrorIs(t, WriteSSETo(errWriter{}, "ping", []byte("x")), errWriteBoom)

	// SSEWriterFunc 满足 SSEWriter。
	var gotEvent string
	var gotData []byte
	var w SSEWriter = SSEWriterFunc(func(event string, data []byte) error {
		gotEvent, gotData = event, data
		return nil
	})
	require.NoError(t, w.WriteSSE("message_start", []byte("{}")))
	require.Equal(t, "message_start", gotEvent)
	require.Equal(t, "{}", string(gotData))
}

var errWriteBoom = errors.New("boom")

type errWriter struct{}

func (errWriter) Write(p []byte) (int, error) { return 0, errWriteBoom }
