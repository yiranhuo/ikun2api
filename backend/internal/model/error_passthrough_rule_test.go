package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAllPlatformsIncludesEveryConcretePlatform(t *testing.T) {
	require.ElementsMatch(t, []string{
		"anthropic",
		"openai",
		"gemini",
		"antigravity",
		"grok",
		"kimi",
		"zhipu",
		"deepseek",
		"minimax",
		"opencode_go",
		"typesafe",
		// 后加的两个平台：openai_bps（OpenAI 批量接口）与 command_code / cline。
		"openai_bps",
		"command_code",
		"cline",
	}, AllPlatforms())
}
