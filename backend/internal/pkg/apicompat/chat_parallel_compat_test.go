package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResponsesToAnthropicRequest_ParallelToolCalls covers the regression where
// parallel_tool_calls from either OpenAI-compatible entrypoint was silently
// dropped by the Responses→Anthropic hop.
func TestResponsesToAnthropicRequest_ParallelToolCalls(t *testing.T) {
	tests := []struct {
		name           string
		req            *ResponsesRequest
		wantToolChoice string // empty means ToolChoice must be empty
	}{
		{
			name: "false_without_tool_choice_synthesizes_auto",
			req: &ResponsesRequest{
				Model:             "claude-sonnet-4-20250514",
				Input:             json.RawMessage(`[{"role":"user","content":"hi"}]`),
				ParallelToolCalls: compatBoolPtr(false),
			},
			wantToolChoice: `{"type":"auto","disable_parallel_tool_use":true}`,
		},
		{
			name: "false_with_named_tool_choice",
			req: &ResponsesRequest{
				Model:             "claude-sonnet-4-20250514",
				Input:             json.RawMessage(`[{"role":"user","content":"hi"}]`),
				ParallelToolCalls: compatBoolPtr(false),
				ToolChoice:        json.RawMessage(`{"type":"function","name":"t1"}`),
			},
			wantToolChoice: `{"type":"tool","disable_parallel_tool_use":true,"name":"t1"}`,
		},
		{
			name: "true_leaves_tool_choice_untouched",
			req: &ResponsesRequest{
				Model:             "claude-sonnet-4-20250514",
				Input:             json.RawMessage(`[{"role":"user","content":"hi"}]`),
				ParallelToolCalls: compatBoolPtr(true),
				ToolChoice:        json.RawMessage(`"auto"`),
			},
			wantToolChoice: `{"type":"auto"}`,
		},
		{
			name: "false_with_none_stays_none",
			req: &ResponsesRequest{
				Model:             "claude-sonnet-4-20250514",
				Input:             json.RawMessage(`[{"role":"user","content":"hi"}]`),
				ParallelToolCalls: compatBoolPtr(false),
				ToolChoice:        json.RawMessage(`"none"`),
			},
			wantToolChoice: `{"type":"none"}`,
		},
		{
			name: "unset_leaves_tool_choice_untouched",
			req: &ResponsesRequest{
				Model:      "claude-sonnet-4-20250514",
				Input:      json.RawMessage(`[{"role":"user","content":"hi"}]`),
				ToolChoice: json.RawMessage(`"auto"`),
			},
			wantToolChoice: `{"type":"auto"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ResponsesToAnthropicRequest(tt.req)
			require.NoError(t, err)
			if tt.wantToolChoice == "" {
				assert.Empty(t, out.ToolChoice)
				return
			}
			assert.JSONEq(t, tt.wantToolChoice, string(out.ToolChoice))
		})
	}
}

// TestResponsesToAnthropicRequest_StopTopKServiceTier covers the lost
// parameters on both the plain and the adaptive-model paths.
func TestResponsesToAnthropicRequest_StopTopKServiceTier(t *testing.T) {
	for _, model := range []string{"claude-sonnet-4-20250514", "claude-opus-5-5"} {
		t.Run(model, func(t *testing.T) {
			req := &ResponsesRequest{
				Model:       model,
				Input:       json.RawMessage(`[{"role":"user","content":"hi"}]`),
				Stop:        json.RawMessage(`["STOP_X","END_Y"]`),
				TopK:        compatIntPtr(20),
				ServiceTier: "auto",
			}
			out, err := ResponsesToAnthropicRequest(req)
			require.NoError(t, err)
			assert.Equal(t, []string{"STOP_X", "END_Y"}, out.StopSeqs)
			require.NotNil(t, out.TopK)
			assert.Equal(t, 20, *out.TopK)
			assert.Equal(t, "auto", out.ServiceTier)
		})
	}

	t.Run("single_string_stop", func(t *testing.T) {
		out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
			Model: "claude-sonnet-4-20250514",
			Input: json.RawMessage(`[{"role":"user","content":"hi"}]`),
			Stop:  json.RawMessage(`"STOP_STR_X"`),
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"STOP_STR_X"}, out.StopSeqs)
	})

	t.Run("null_stop_and_nil_fields_omitted", func(t *testing.T) {
		out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
			Model: "claude-sonnet-4-20250514",
			Input: json.RawMessage(`[{"role":"user","content":"hi"}]`),
			Stop:  json.RawMessage(`null`),
		})
		require.NoError(t, err)
		assert.Empty(t, out.StopSeqs)
		assert.Nil(t, out.TopK)
		assert.Empty(t, out.ServiceTier)
		raw, err := json.Marshal(out)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), `"stop_sequences"`)
		assert.NotContains(t, string(raw), `"top_k"`)
		assert.NotContains(t, string(raw), `"service_tier"`)
	})
}

// TestChatCompletionsToResponses_ForwardsStopTopK verifies the first hop of the
// Chat→Responses→Anthropic bridge no longer drops stop/top_k.
func TestChatCompletionsToResponses_ForwardsStopTopK(t *testing.T) {
	stop := json.RawMessage(`["S1","S2"]`)
	topK := 40
	resp, err := ChatCompletionsToResponses(&ChatCompletionsRequest{
		Model:             "claude-sonnet-4-20250514",
		Messages:          []ChatMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}},
		Stop:              stop,
		TopK:              &topK,
		ParallelToolCalls: compatBoolPtr(false),
	})
	require.NoError(t, err)
	assert.JSONEq(t, `["S1","S2"]`, string(resp.Stop))
	require.NotNil(t, resp.TopK)
	assert.Equal(t, 40, *resp.TopK)
	// The second hop must carry them to the Anthropic wire body.
	anth, err := ResponsesToAnthropicRequest(resp)
	require.NoError(t, err)
	assert.Equal(t, []string{"S1", "S2"}, anth.StopSeqs)
	require.NotNil(t, anth.TopK)
	assert.Equal(t, 40, *anth.TopK)
	assert.JSONEq(t, `{"type":"auto","disable_parallel_tool_use":true}`, string(anth.ToolChoice))
}

func compatBoolPtr(b bool) *bool { return &b }
func compatIntPtr(i int) *int    { return &i }
