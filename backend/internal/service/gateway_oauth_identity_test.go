package service

import (
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/claude"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestApplyClaudeCodeOAuthIdentityAttribution_PrependsBillingAndIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"string system", `{"model":"claude-sonnet-4-5","system":"Caller system prompt","messages":[{"role":"user","content":"hi"}]}`},
		{"array system", `{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"Caller system prompt"}],"messages":[{"role":"user","content":"hi"}]}`},
		{"no system", `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := applyClaudeCodeOAuthIdentityAttribution([]byte(tc.body), claude.EffectiveCLIVersion())
			system := gjson.GetBytes(out, "system")
			require.True(t, system.IsArray())
			arr := system.Array()
			require.GreaterOrEqual(t, len(arr), 2)
			require.Contains(t, arr[0].Get("text").String(), "x-anthropic-billing-header: cc_version="+claude.EffectiveCLIVersion()+".")
			require.Contains(t, arr[0].Get("text").String(), "cc_entrypoint=cli;")
			require.Equal(t, claudeCodeSystemPrompt, arr[1].Get("text").String())
			require.Equal(t, 1, strings.Count(string(out), "x-anthropic-billing-header:"), "billing must appear exactly once")
			if tc.name != "no system" {
				require.Equal(t, "Caller system prompt", arr[len(arr)-1].Get("text").String())
			}
		})
	}
}

func TestApplyClaudeCodeOAuthIdentityAttribution_Idempotent(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.353.abc; cc_entrypoint=sdk-cli;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"caller"}],"messages":[{"role":"user","content":"hi"}]}`)
	out := applyClaudeCodeOAuthIdentityAttribution(body, "2.1.353")
	require.JSONEq(t, string(body), string(out), "already-attributed system must not be rewritten or duplicated")
}

func TestApplyClaudeCodeOAuthIdentityAttribution_InvalidJSONUnchanged(t *testing.T) {
	body := []byte(`{"model":`)
	require.Equal(t, body, applyClaudeCodeOAuthIdentityAttribution(body, "2.1.353"))
}
