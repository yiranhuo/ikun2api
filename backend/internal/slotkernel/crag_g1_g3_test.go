package slotkernel

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseSlotTurn_History(t *testing.T) {
	body := `{"model":"m","messages":[
		{"role":"user","content":"My name is Bob."},
		{"role":"assistant","content":[{"type":"text","text":"Hi Bob."},{"type":"tool_use","id":"toolu_1","name":"t1","input":{"x":1}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"42","is_error":false}]},
		{"role":"user","content":"What is my name?"}]}`
	turn, err := ParseSlotTurn([]byte(body))
	require.NoError(t, err)
	require.Len(t, turn.History, 3, "all prior messages must be captured")
	require.Equal(t, "user", turn.History[0].Role)
	require.Equal(t, "assistant", turn.History[1].Role)
	require.Contains(t, string(turn.History[1].Content), "toolu_1")
	require.Equal(t, "What is my name?", turn.Text)
	require.False(t, turn.HistoryNonText, "text/tool_use/tool_result history is seedable")
}

func TestParseSlotTurn_HistoryNonTextFlag(t *testing.T) {
	body := `{"model":"m","messages":[
		{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},
		{"role":"assistant","content":"ok"},
		{"role":"user","content":"again"}]}`
	turn, err := ParseSlotTurn([]byte(body))
	require.NoError(t, err)
	require.True(t, turn.HistoryNonText, "an image in prior history must be flagged for HTTP fallback")
}

func TestParseSlotTurn_NonBridgeableTools(t *testing.T) {
	body := `{"model":"m","tools":[
		{"type":"web_search_20250305","name":"web_search","max_uses":5},
		{"type":"bash_20250124","name":"bash"},
		{"name":"missing_schema"},
		{"name":"t1","input_schema":{"type":"object"}},
		{"type":"custom","name":"t2","input_schema":{"type":"object"}}],
		"messages":[{"role":"user","content":"hi"}]}`
	turn, err := ParseSlotTurn([]byte(body))
	require.NoError(t, err)
	require.Contains(t, turn.NonBridgeableTools, "web_search")
	require.Contains(t, turn.NonBridgeableTools, "bash")
	require.Contains(t, turn.NonBridgeableTools, "missing_schema")
	require.NotContains(t, turn.NonBridgeableTools, "t1")
	require.NotContains(t, turn.NonBridgeableTools, "t2")
	// Legacy M1 behaviour is unchanged: tools still get a filled schema.
	require.Len(t, turn.Tools, 5)
}

func TestSlotKernelSettings_CragTimezoneLocale(t *testing.T) {
	raw := []byte(`{"enabled":true,"crag":{"enabled":true,"persona_preset":"official_full","timezone":"Asia/Shanghai","locale":"zh-CN"}}`)
	s, err := ValidateSlotKernelSettings(raw)
	require.NoError(t, err)
	require.Equal(t, "Asia/Shanghai", s.Crag.Timezone)
	require.Equal(t, "zh-CN", s.Crag.Locale)
	// The JSON round trip keeps them.
	out, err := json.Marshal(s.Crag)
	require.NoError(t, err)
	require.Contains(t, string(out), `"timezone":"Asia/Shanghai"`)
	require.Contains(t, string(out), `"locale":"zh-CN"`)

	bad := []byte(`{"enabled":true,"crag":{"enabled":true,"persona_preset":"official_full","timezone":"Mars/Olympus"}}`)
	_, err = ValidateSlotKernelSettings(bad)
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "timezone"))
}
