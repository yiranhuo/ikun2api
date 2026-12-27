package slotkernel

import (
	"time"

	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateSlotKernelSettings_Defaults(t *testing.T) {
	s, err := ValidateSlotKernelSettings(nil)
	require.NoError(t, err)
	require.False(t, s.Enabled)
	require.Equal(t, "2.1.353", s.Version)
	require.Equal(t, "slot", s.DefaultMode)
	require.Equal(t, "none", s.Process.Tools)
	require.Equal(t, 2, s.Process.MaxProcs)
	require.Equal(t, []int{1, 2, 4, 8, 16}, s.Process.RestartBackoff)
	require.False(t, s.HTTPFallback.Mimic)
	require.Contains(t, s.Telemetry.BlockedPaths, "/api/event_logging/v2/batch")
	require.Equal(t, "off", s.Telemetry.Profile)
	require.Equal(t, 0.1, s.Wire.SampleRate)
	require.True(t, s.Egress.RequireBoundProxy)
}

func TestValidateSlotKernelSettings_RejectsUnknownKey(t *testing.T) {
	raw := []byte(`{"enabled":true,"unknown_field":1}`)
	_, err := ValidateSlotKernelSettings(raw)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown_field")

	// 嵌套未知键同样拒绝
	raw = []byte(`{"process":{"cli_path":"/bin/echo","required_version":"2.1.353","args":[],"nope":true}}`)
	_, err = ValidateSlotKernelSettings(raw)
	require.Error(t, err)
	require.Contains(t, err.Error(), "nope")
}

func TestValidateSlotKernelSettings_PartialJSONFillsDefaults(t *testing.T) {
	raw := []byte(`{"enabled":true,"version":"2.1.353","process":{"cli_path":"/usr/local/bin/claude"}}`)
	s, err := ValidateSlotKernelSettings(raw)
	require.NoError(t, err)
	require.True(t, s.Enabled)
	require.Equal(t, "/usr/local/bin/claude", s.Process.CLIPath)
	// 未写的字段保留默认值，而不是 Go 零值
	require.Equal(t, "2.1.353", s.Process.RequiredVersion)
	require.Equal(t, 2, s.Process.MaxProcs)
	require.Equal(t, "off", s.Telemetry.Profile)
	require.Contains(t, s.Telemetry.BlockedPaths, "/api/eval/")
}

func TestValidateSlotKernelSettings_RejectsUnknownArgs(t *testing.T) {
	cases := []string{
		`{"process":{"cli_path":"c","required_version":"2.1.353","args":["--dangerously-skip-permissions"]}}`,
		`{"process":{"cli_path":"c","required_version":"2.1.353","args":["--model"]}}`,
		`{"process":{"cli_path":"c","required_version":"2.1.353","args":["--model","--verbose"]}}`,
		`{"process":{"cli_path":"c","required_version":"2.1.353","args":["stream-json"]}}`,
	}
	for _, raw := range cases {
		_, err := ValidateSlotKernelSettings([]byte(raw))
		require.Error(t, err, raw)
	}
	// 合法 args 通过
	ok := []byte(`{"process":{"cli_path":"c","required_version":"2.1.353","args":["--input-format","stream-json","--output-format","stream-json","--include-partial-messages","--verbose","--permission-mode","bypassPermissions","--tools",""]}}`)
	_, err := ValidateSlotKernelSettings(ok)
	require.NoError(t, err)
}

func TestValidateSlotKernelSettings_RequiresBlockedPaths(t *testing.T) {
	full := DefaultSlotKernelSettings()
	for _, required := range RequiredBlockedPaths {
		paths := []string{}
		for _, p := range full.Telemetry.BlockedPaths {
			if p != required {
				paths = append(paths, p)
			}
		}
		raw, _ := json.Marshal(map[string]any{
			"telemetry": map[string]any{"profile": "off", "egress_block": true, "blocked_hosts": full.Telemetry.BlockedHosts, "blocked_paths": paths},
		})
		_, err := ValidateSlotKernelSettings(raw)
		require.Error(t, err, "missing %s should fail", required)
		require.True(t, strings.Contains(err.Error(), "blocked_paths"), err.Error())
	}
}

func TestValidateSlotKernelSettings_RangeChecks(t *testing.T) {
	bad := []string{
		`{"default_mode":"bogus"}`,
		`{"process":{"cli_path":"c","required_version":"2.1.353","args":[],"max_procs":0}}`,
		`{"process":{"cli_path":"c","required_version":"2.1.353","args":[],"max_procs":17}}`,
		`{"process":{"cli_path":"c","required_version":"2.1.353","args":[],"tools":"all"}}`,
		`{"process":{"cli_path":"c","required_version":"2.1.353","args":[],"required_version":"2.1"}}`,
		`{"capacity":{"max_slots":0,"max_slots_per_account":1,"queue_timeout_seconds":1}}`,
		`{"capacity":{"max_slots":5,"max_slots_per_account":0,"queue_timeout_seconds":1}}`,
		`{"telemetry":{"profile":"paranoid","egress_block":true,"blocked_paths":["/api/event_logging/v2/batch","/api/eval/","/api/claude_code/metrics","/api/claude_code/organizations/metrics_enabled"]}}`,
		`{"wire":{"capture_enabled":true,"sample_rate":1.5,"ring_size":100,"drift_alert_threshold":3}}`,
		`{"wire":{"capture_enabled":true,"sample_rate":0.1,"ring_size":5,"drift_alert_threshold":3}}`,
		`{"wire":{"capture_enabled":true,"sample_rate":0.1,"ring_size":100,"drift_alert_threshold":0}}`,
		`{"http_fallback":{"enabled":true,"on":["no_capacity"],"mimic":true}}`,
		`{"egress":{"require_bound_proxy":true,"proxy_health_interval_seconds":0}}`,
		`{"observability":{"metrics_prefix":"","debug_file_enabled":false}}`,
	}
	for _, raw := range bad {
		_, err := ValidateSlotKernelSettings([]byte(raw))
		require.Error(t, err, raw)
	}
}

func TestValidateSlotKernelSettings_RejectsTrailingData(t *testing.T) {
	_, err := ValidateSlotKernelSettings([]byte(`{"enabled":true} {"enabled":false}`))
	require.Error(t, err)
}

func TestMerge_AccountOverridesGroupOnlyGivenFields(t *testing.T) {
	global := DefaultSlotKernelSettings()
	global.Enabled = true

	group := []byte(`{"telemetry":{"profile":"minimal"},"capacity":{"max_slots":4}}`)
	account := []byte(`{"mode":"http","profile_id":"2.1.353","capacity":{"max_slots":2}}`)
	cfg, err := MergeSlotKernelSettings(global, group, account)
	require.NoError(t, err)
	require.Equal(t, "account", cfg.Source)
	require.Equal(t, "http", cfg.DefaultMode)
	require.Equal(t, "minimal", cfg.Telemetry.Profile)
	require.Equal(t, 2, cfg.Capacity.MaxSlots)
	require.Equal(t, 2, cfg.Process.MaxProcs) // 未触及的字段继承
	require.True(t, cfg.Egress.RequireBoundProxy)
	require.True(t, cfg.Enabled)
	// group override 保留原 Telemetry 的其它字段（blocked_paths）
	require.Contains(t, cfg.Telemetry.BlockedPaths, "/api/event_logging/v2/batch")
}

func TestMerge_GroupOnlyAndUnknownKeys(t *testing.T) {
	global := DefaultSlotKernelSettings()
	global.Enabled = true

	cfg, err := MergeSlotKernelSettings(global, []byte(`{"capacity":{"max_slots":3}}`), nil)
	require.NoError(t, err)
	require.Equal(t, "group", cfg.Source)
	require.Equal(t, 3, cfg.Capacity.MaxSlots)
	require.Equal(t, "slot", cfg.DefaultMode)

	// 未知键拒绝
	_, err = MergeSlotKernelSettings(global, []byte(`{"capacity":{"max_slots":3,"bogus":1}}`), nil)
	require.Error(t, err)
	_, err = MergeSlotKernelSettings(global, nil, []byte(`{"bogus":true}`))
	require.Error(t, err)
	// 别名与正式名同时出现 → 拒绝
	_, err = MergeSlotKernelSettings(global, nil, []byte(`{"mode":"slot","default_mode":"slot"}`))
	require.Error(t, err)
	// 合并结果违反校验规则 → 拒绝
	_, err = MergeSlotKernelSettings(global, []byte(`{"capacity":{"max_slots":0}}`), nil)
	require.Error(t, err)
}

func TestValidateSlotKernelSettings_CragPromptFields(t *testing.T) {
	base := `{"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"persona_preset":"custom","custom_blocks":[{"type":"text","text":"You are a terse assistant."}],"caller_system_policy":"replace","turn_timeout_seconds":45}}`
	s, err := ValidateSlotKernelSettings([]byte(base))
	require.NoError(t, err)
	require.Equal(t, "custom", s.Crag.PersonaPreset)
	require.Len(t, s.Crag.CustomBlocks, 1)
	require.Equal(t, "You are a terse assistant.", s.Crag.CustomBlocks[0].Text)
	require.Equal(t, "replace", s.Crag.CallerSystemPolicy)
	require.Equal(t, 45, s.Crag.TurnTimeoutSeconds)

	// custom preset with zero blocks is rejected.
	_, err = ValidateSlotKernelSettings([]byte(`{"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"persona_preset":"custom"}}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "custom_blocks")

	// bad policy rejected.
	_, err = ValidateSlotKernelSettings([]byte(`{"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"caller_system_policy":"relocate_user"}}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "caller_system_policy")

	// too many blocks rejected.
	var many string
	for i := 0; i < 65; i++ {
		if i > 0 {
			many += ","
		}
		many += `{"type":"text","text":"x"}`
	}
	_, err = ValidateSlotKernelSettings([]byte(`{"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"custom_blocks":[` + many + `]}}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "max 64")
}

func TestValidateSlotKernelSettings_CragNativeToolsMode(t *testing.T) {
	for _, mode := range []string{"", "caller", "preserve_native", "merge_native"} {
		raw := `{"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"native_tools_mode":"` + mode + `"}}`
		s, err := ValidateSlotKernelSettings([]byte(raw))
		require.NoError(t, err, mode)
		require.Equal(t, mode, s.Crag.NativeToolsMode)
	}
	_, err := ValidateSlotKernelSettings([]byte(`{"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"native_tools_mode":"native"}}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "native_tools_mode")
}

func TestG13_TurnTimeoutSplit(t *testing.T) {
	base := DefaultSlotKernelSettings()
	// Legacy: only QueueTimeoutSeconds set → turn deadline follows it (dual-use compat).
	base.Capacity.QueueTimeoutSeconds = 60
	base.Capacity.TurnTimeoutSeconds = 0
	require.Equal(t, 60*time.Second, base.Capacity.EffectiveTurnTimeout())
	base.Capacity.TurnTimeoutSeconds = 240
	require.Equal(t, 240*time.Second, base.Capacity.EffectiveTurnTimeout())
	require.Equal(t, 60, base.Capacity.QueueTimeoutSeconds, "queue field must stay untouched")
	// Floor 15s, and zero-value settings fall back to 120s.
	base.Capacity.TurnTimeoutSeconds = 3
	require.Equal(t, 15*time.Second, base.Capacity.EffectiveTurnTimeout())
	require.Equal(t, 120*time.Second, (SlotCapacity{}).EffectiveTurnTimeout())
	// Negative values are rejected; legacy JSON without the new key still parses.
	_, err := ValidateSlotKernelSettings([]byte(`{"capacity":{"turn_timeout_seconds":-1}}`))
	require.Error(t, err)
	s, err := ValidateSlotKernelSettings([]byte(`{"capacity":{"queue_timeout_seconds":45}}`))
	require.NoError(t, err)
	require.Equal(t, 45*time.Second, s.Capacity.EffectiveTurnTimeout())
	// Group override sets turn timeout; account override wins over group.
	cfg, err := MergeSlotKernelSettings(base, []byte(`{"capacity":{"turn_timeout_seconds":300}}`), []byte(`{"capacity":{"turn_timeout_seconds":180}}`))
	require.NoError(t, err)
	require.Equal(t, 180*time.Second, cfg.Capacity.EffectiveTurnTimeout())
	require.Equal(t, 60, cfg.Capacity.QueueTimeoutSeconds)
	cfg, err = MergeSlotKernelSettings(base, []byte(`{"capacity":{"turn_timeout_seconds":300}}`), nil)
	require.NoError(t, err)
	require.Equal(t, 300*time.Second, cfg.Capacity.EffectiveTurnTimeout())
}

func TestValidateSlotKernelSettings_CragPersonaHidePresets(t *testing.T) {
	raw := `{"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"persona_preset":"official_full","persona_hide_presets":{"official_full":false,"official":true,"zero":false,"custom":true}}}`
	s, err := ValidateSlotKernelSettings([]byte(raw))
	require.NoError(t, err)
	require.False(t, s.Crag.PersonaHidePresets["official_full"])
	require.True(t, s.Crag.PersonaHidePresets["official"])
	require.False(t, s.Crag.PersonaHidePresets["zero"])
	require.True(t, s.Crag.PersonaHidePresets["custom"])

	// Unknown preset name is rejected, mirroring usage_passthrough_presets.
	_, err = ValidateSlotKernelSettings([]byte(`{"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"persona_hide_presets":{"bogus":false}}}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "persona_hide_presets")
	require.Contains(t, err.Error(), "bogus")

	// Empty key rejected.
	_, err = ValidateSlotKernelSettings([]byte(`{"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"persona_hide_presets":{"":false}}}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "persona_hide_presets")

	// Per-account / per-group override path also merges the new map.
	global, err := ValidateSlotKernelSettings([]byte(`{"enabled":true,"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"persona_preset":"official_full","persona_hide_presets":{"official_full":true}}}`))
	require.NoError(t, err)
	eff, err := MergeSlotKernelSettings(global, nil, []byte(`{"crag":{"persona_hide_presets":{"official_full":false}}}`))
	require.NoError(t, err)
	require.NotNil(t, eff.Crag)
	require.False(t, eff.Crag.PersonaHidePresets["official_full"])
	// Legacy field is untouched by the new one.
	_, err = MergeSlotKernelSettings(global, nil, []byte(`{"crag":{"persona_hide_presets":{"nope":true}}}`))
	require.Error(t, err)
}

func TestValidateSlotKernelSettings_CragPersonaEnvPresets(t *testing.T) {
	// Valid map accepted; absent map keeps the default (official_full on).
	s, err := ValidateSlotKernelSettings([]byte(`{"enabled":true,"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"persona_preset":"official_full","persona_env_presets":{"official_full":true,"official":false}}}`))
	require.NoError(t, err)
	require.True(t, s.Crag.PersonaEnvPresets["official_full"])
	require.False(t, s.Crag.PersonaEnvPresets["official"])

	// Unknown preset names are rejected, mirroring persona_hide_presets.
	_, err = ValidateSlotKernelSettings([]byte(`{"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"persona_env_presets":{"bogus":false}}}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "persona_env_presets")
	require.Contains(t, err.Error(), "bogus")

	// Empty key rejected.
	_, err = ValidateSlotKernelSettings([]byte(`{"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"persona_env_presets":{"":false}}}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "persona_env_presets")

	// Per-account override merges and wins for that account only.
	global, err := ValidateSlotKernelSettings([]byte(`{"enabled":true,"process":{"cli_path":"/bin/claude"},"crag":{"enabled":true,"persona_preset":"official_full","persona_env_presets":{"official_full":true}}}`))
	require.NoError(t, err)
	merged, err := MergeSlotKernelSettings(global, nil, []byte(`{"crag":{"persona_env_presets":{"official_full":false}}}`))
	require.NoError(t, err)
	require.False(t, merged.Crag.PersonaEnvPresets["official_full"])
	require.True(t, global.Crag.PersonaEnvPresets["official_full"], "global settings must not be mutated")
}
