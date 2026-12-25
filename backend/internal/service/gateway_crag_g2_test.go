//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/stretchr/testify/require"
)

// G2: provider-managed tools (web_search_20250305, code_execution_20250522,
// bash_20250124, ...) and tools without an input_schema must NOT be bridged to
// the native CLI as client MCP functions with a fabricated empty object schema.
// The CRAG path rejects them with 400 invalid_request_error and never spawns.
func TestForwardViaCrag_RejectsNonBridgeableTools(t *testing.T) {
	svc, dir := newCragForwardTestService(t)
	ctx := context.Background()
	cases := []struct {
		name, tools, wantName string
	}{
		{name: "web_search server tool", tools: `[{"type":"web_search_20250305","name":"web_search","max_uses":5}]`, wantName: "web_search"},
		{name: "code_execution server tool", tools: `[{"type":"code_execution_20250522","name":"code_execution"}]`, wantName: "code_execution"},
		{name: "bash server tool", tools: `[{"type":"bash_20250124","name":"bash"}]`, wantName: "bash"},
		{name: "missing input_schema", tools: `[{"name":"get_weather","description":"no schema"}]`, wantName: "get_weather"},
		{name: "null input_schema", tools: `[{"name":"get_weather","input_schema":null}]`, wantName: "get_weather"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"tools":` + tc.tools + `,"messages":[{"role":"user","content":"hi"}]}`
			parsed := cragForwardParsed(t, body)
			settings := svc.slotKernelSettings(ctx)
			require.NotNil(t, settings)
			turn, terr := slotkernel.ParseSlotTurn([]byte(body))
			require.NoError(t, terr)
			rec := httptest.NewRecorder()
			handled, _, _ := svc.tryCragForward(ctx, slotForwardTestContext(rec, ctx), newAnthropicOAuthAccountForPartialUsageTest(), parsed, settings, turn, parsed.Body.Bytes())
			require.True(t, handled, "non-bridgeable tools must be handled in the crag path (no HTTP fallback)")
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			rbody := rec.Body.String()
			require.Contains(t, rbody, "invalid_request_error")
			require.Contains(t, rbody, "tools not bridgeable through native transport")
			require.Contains(t, rbody, tc.wantName)
		})
	}
	_, serr := os.Stat(filepath.Join(dir, "pids.txt"))
	require.True(t, os.IsNotExist(serr), "rejections must not spawn a native process")
}

// A normal custom tool with an explicit input_schema keeps working.
func TestForwardViaCrag_CustomToolsStillBridge(t *testing.T) {
	svc, _ := newCragForwardTestService(t)
	ctx := context.Background()
	parsed := cragForwardParsed(t, cragBodyTurn1)
	settings := svc.slotKernelSettings(ctx)
	require.NotNil(t, settings)
	turn, terr := slotkernel.ParseSlotTurn([]byte(cragBodyTurn1))
	require.NoError(t, terr)
	rec := httptest.NewRecorder()
	handled, _, err := svc.tryCragForward(ctx, slotForwardTestContext(rec, ctx), newAnthropicOAuthAccountForPartialUsageTest(), parsed, settings, turn, parsed.Body.Bytes())
	require.True(t, handled)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "toolu_crag0001")
}
