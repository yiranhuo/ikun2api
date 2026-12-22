package slotkernel

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTelemetryOffEnvHasElevenKeysAndNoEnableSwitch(t *testing.T) {
	env := TelemetryOffEnv
	require.Len(t, env, 11)
	require.Equal(t, "1", env["CLAUDE_CODE_DISABLE_TELEMETRY"])
	require.Equal(t, "1", env["DISABLE_TELEMETRY"])
	require.Equal(t, "1", env["DO_NOT_TRACK"])
	require.Equal(t, "1", env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"])
	require.Equal(t, "1", env["DISABLE_ERROR_REPORTING"])
	require.Equal(t, "1", env["DISABLE_GROWTHBOOK"])
	require.Equal(t, "1", env["CLAUDE_CODE_DISABLE_GIT_INSTRUCTIONS"])
	require.Equal(t, "true", env["OTEL_SDK_DISABLED"])
	require.Equal(t, "none", env["OTEL_METRICS_EXPORTER"])
	require.Equal(t, "none", env["OTEL_LOGS_EXPORTER"])
	require.Equal(t, "none", env["OTEL_TRACES_EXPORTER"])
	_, hasEnable := env["CLAUDE_CODE_ENABLE_TELEMETRY"]
	require.False(t, hasEnable, "must never enable OTel")
	_, hasAttribution := env["CLAUDE_CODE_ATTRIBUTION_HEADER"]
	require.False(t, hasAttribution, "must never disable attribution header")
	require.NoError(t, ValidateTelemetryEnv(env))
}

func TestTelemetryEnvProfiles(t *testing.T) {
	off := TelemetryEnv("off")
	require.Len(t, off, 11)
	require.NoError(t, ValidateTelemetryEnv(off))

	minimal := TelemetryEnv("minimal")
	require.Equal(t, TelemetryMinimalEnv, minimal)
	require.Len(t, minimal, 1)
	require.Equal(t, "1", minimal["CLAUDE_CODE_DISABLE_TELEMETRY"])
	_, hasOTel := minimal["OTEL_SDK_DISABLED"]
	require.False(t, hasOTel, "minimal must not pretend to disable OTel (DISABLE_TELEMETRY does not)")

	def := TelemetryEnv("default")
	require.Empty(t, def)
	require.Empty(t, TelemetryEnv(""))

	// 修改返回值不影响全局常量
	off["DISABLE_TELEMETRY"] = "0"
	require.Equal(t, "1", TelemetryOffEnv["DISABLE_TELEMETRY"])
}

func TestValidateTelemetryEnvRejectsForbiddenKeys(t *testing.T) {
	for _, k := range []string{
		"CLAUDE_CODE_ENABLE_TELEMETRY",
		"CLAUDE_CODE_ATTRIBUTION_HEADER",
		"CLAUDE_CODE_ENHANCED_TELEMETRY_BETA",
		"OTEL_LOG_USER_PROMPTS",
		"OTEL_LOG_RAW_API_BODIES",
		"OTEL_LOG_SYSTEM_PROMPTS",
	} {
		err := ValidateTelemetryEnv(map[string]string{k: "1"})
		require.Error(t, err, k)
	}
}
