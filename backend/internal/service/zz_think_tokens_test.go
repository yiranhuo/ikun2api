package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestThinkingTokensPresentZeroVsMissing(t *testing.T) {
	u := parseClaudeUsageFromResponseBody([]byte(`{"type":"message","usage":{"input_tokens":8,"output_tokens":14,"output_tokens_details":{"thinking_tokens":0}}}`))
	require.True(t, u.thinkingTokensPresent)
	require.Equal(t, 0, u.thinkingTokens)

	u2 := parseClaudeUsageFromResponseBody([]byte(`{"type":"message","usage":{"input_tokens":8,"output_tokens":14}}`))
	require.False(t, u2.thinkingTokensPresent)

	u3 := parseClaudeUsageFromResponseBody([]byte(`{"type":"message","usage":{"input_tokens":8,"output_tokens":243,"output_tokens_details":{"thinking_tokens":53}}}`))
	require.True(t, u3.thinkingTokensPresent)
	require.Equal(t, 53, u3.thinkingTokens)

	// 回填：已存在则不动
	body := []byte(`{"type":"message","usage":{"output_tokens":5,"output_tokens_details":{"thinking_tokens":7}}}`)
	out := ensureAnthropicOutputTokensDetails(body, u3)
	require.Equal(t, 7, int(gjson.GetBytes(out, "usage.output_tokens_details.thinking_tokens").Int()))
}
