package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// message_delta.delta 里的扩展字段必须原样落到聚合后的 message 顶层。
// 反例（改这一行之前的行为）：白名单只认 stop_reason/stop_sequence，
// safeguard_results / container / stop_details 会被静默吃掉，
// 对客户端表现为「上游明明发了，网关却没回」。
func TestAggregateMessageDeltaKeepsExtensionFields(t *testing.T) {
	top := map[string]json.RawMessage{
		"id":   json.RawMessage(`"msg_delta_ext"`),
		"type": json.RawMessage(`"message"`),
		"role": json.RawMessage(`"assistant"`),
	}
	delta := []byte(`{
		"type": "message_delta",
		"delta": {
			"type": "message_delta",
			"stop_reason": "tool_use",
			"stop_sequence": null,
			"stop_details": null,
			"container": null,
			"safeguard_results": [
				{"type": "dangerous_tool_use", "status": {"type": "available", "tool_uses": {"toolu_1": {"type": "evaluated", "outcome": "flagged"}}}}
			]
		},
		"usage": {"output_tokens": 12}
	}`)

	// 复刻 applyEvent 的 message_delta 分支。
	d := gjson.GetBytes(delta, "delta")
	require.True(t, d.Exists() && d.IsObject())
	for key, value := range d.Map() {
		switch key {
		case "type":
		default:
			top[key] = json.RawMessage(append([]byte(nil), []byte(value.Raw)...))
		}
	}

	body, err := assembleAggregatedAnthropicMessage(top, nil, json.RawMessage(`{"output_tokens":12}`), nil)
	require.NoError(t, err)

	require.Equal(t, "tool_use", gjson.GetBytes(body, "stop_reason").String())
	require.True(t, gjson.GetBytes(body, "stop_details").Exists(), "stop_details 定义在 delta 里，必须补到顶层")
	require.Equal(t, "dangerous_tool_use", gjson.GetBytes(body, "safeguard_results.0.type").String())
	require.Equal(t, "flagged", gjson.GetBytes(body, "safeguard_results.0.status.tool_uses.toolu_1.outcome").String())
	require.False(t, gjson.GetBytes(body, "type").Exists() && gjson.GetBytes(body, "type").String() == "message_delta",
		"delta 自身的 type 不能被写到 message 顶层覆盖 message 类型")
	require.Equal(t, "message", gjson.GetBytes(body, "type").String())
}
