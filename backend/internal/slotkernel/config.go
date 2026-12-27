// Package slotkernel 是原生 Claude Code 槽内核（M1 骨架）。
//
// 设计依据：
//   - docs/reports/方案-S级ClaudeCode反代-ikun2api深度改造与配置管理-20261222.md §5.2（配置 schema）
//   - docs/reports/实施计划-S级ClaudeCode反代-ikun2api-M0到M4-20261222.md §4（P1-01..P1-07）
//   - docs/SLOT_KERNEL.md
//
// 本包不含任何网络转发逻辑：M1 只负责「能在一个 Go 进程里拉起真的 claude 进程，
// 用 stream-json 喂一句话、拿到回话、杀掉不留孤儿」，以及配置校验、三层合并、
// 遥测环境变量策略、身份胶囊装载、槽状态机、出口代理绑定。
package slotkernel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// SettingKeySlotKernelSettings 是 SettingService 中保存槽内核配置的键。
const SettingKeySlotKernelSettings = "slot_kernel_settings"

// ErrSettingMissing 表示配置键尚未落库。
var ErrSettingMissing = errors.New("slotkernel: setting not found")

// ---- 结构体（字段名与 slot_kernel_settings JSON 逐字对齐，方案 §5.2） ----

type SlotKernelSettings struct {
	Enabled           bool                `json:"enabled"`
	Version           string              `json:"version"`
	Profiles          map[string]string   `json:"profiles"`
	DefaultMode       string              `json:"default_mode"`
	Modes             map[string][]string `json:"modes"`
	HTTPFallback      HTTPFallback        `json:"http_fallback"`
	Process           SlotProcess         `json:"process"`
	Capacity          SlotCapacity        `json:"capacity"`
	Telemetry         SlotTelemetry       `json:"telemetry"`
	Wire              SlotWire            `json:"wire"`
	Drift             SlotDrift           `json:"drift"`
	Egress            SlotEgress          `json:"egress"`
	Session           SlotSession         `json:"session"`
	Observability     SlotObservability   `json:"observability"`
	NativePassthrough bool                `json:"native_passthrough"`
	Crag              *SlotCrag           `json:"crag,omitempty"`
}

// SlotCrag 是逐轮原生 CC 内核（crag）的开关与提示词个性化配置。
// 它与 default_mode 正交：crag.enabled=true 时槽路径改用 cragkernel
// （每轮独立原生进程 + prompt_spec + native_handoff 续接账本），
// 否则保持 M1 的按会话热进程行为。
type SlotCrag struct {
	Enabled                bool   `json:"enabled"`
	PersonaPreset          string `json:"persona_preset"`
	ContinuationTTLSeconds int    `json:"continuation_ttl_seconds"`
	// TurnTimeoutSeconds bounds one native turn (0 -> capacity.queue_timeout_seconds).
	TurnTimeoutSeconds int `json:"turn_timeout_seconds,omitempty"`
	// CustomBlocks replaces the harness-owned prompt blocks when
	// persona_preset == "custom". Bounded to 64 blocks.
	CustomBlocks []SlotCragPromptBlock `json:"custom_blocks,omitempty"`
	// CallerSystemPolicy overrides prompt_spec.caller_system.policy:
	// "" (preserve) keeps caller system blocks appended after the synthesized
	// blocks; "replace" drops caller system blocks so the spec owns the prompt.
	CallerSystemPolicy string `json:"caller_system_policy,omitempty"`
	// NativeToolsMode mirrors vm2api prompt_spec.native_tools_mode:
	//   ""/"caller"     (default) CLI builtin tools disabled (--tools ""), caller
	//                   tools bridged as SDK MCP client tools → native_handoff.
	//   "preserve_native" CLI builtin tools active, caller tools NOT bridged; the
	//                   inner native CC executes its own builtin tools and returns
	//                   the final text (no handoff).
	//   "merge_native"  CLI builtin tools active AND caller tools bridged; builtin
	//                   tool_use runs inside the native process, caller tool_use
	//                   still hands off through the ledger.
	NativeToolsMode string `json:"native_tools_mode,omitempty"`
	// WorkingDir is the stable, neutral working directory the per-turn native CLI
	// runs in. Every turn of every account otherwise runs inside
	// <base>/acct-N/turn-<uuid>/home, which CC echoes upstream as "Primary
	// working directory" / <env>Working directory</env> and stores in the
	// transcript (anti-ban: no gateway-internal paths upstream). Empty → the
	// kernel default "/home/user/work" (auto-created when writable, falling back
	// to the per-turn home on hosts where it cannot be created).
	WorkingDir string `json:"working_dir,omitempty"`
	// Timezone is the IANA timezone name rendered into the synthesized
	// <env> block (G3) and exported to the native process as TZ. Empty keeps
	// the historical UTC default.
	Timezone string `json:"timezone,omitempty"`
	// Locale is the optional locale tag rendered into the <env> block (G3).
	// Empty omits the Locale line.
	Locale string `json:"locale,omitempty"`
	// UsagePassthroughPresets controls hidden injection (usage deduction +
	// response text/SSE masking of the injected persona prompt) per preset.
	// Hidden injection is ON by default: an absent map / absent preset entry
	// hides; {"official_full": false} explicitly opts that preset out (raw
	// passthrough). Official Claude Code clients (four-gate detection) are
	// always exempt and never deducted or masked.
	UsagePassthroughPresets map[string]bool `json:"usage_passthrough_presets,omitempty"`
	// PersonaHidePresets is the independent per-preset switch for hidden
	// persona injection (masking injected system text out of responses and
	// deducting injected tokens from usage). Preset names are the same four
	// as the CRAG persona presets (official / official_full / zero / custom).
	// Absent preset = default on (hidden), true = hide, false = pass through
	// verbatim. It applies to the CRAG persona as well as the HTTP-mimic
	// fallback (preset key "official_full", the mimic's full persona shape).
	// The legacy slot path (M1) never injects gateway-side persona text, so
	// there is nothing to hide there. When both maps mention a preset,
	// PersonaHidePresets wins.
	PersonaHidePresets map[string]bool `json:"persona_hide_presets,omitempty"`
	// PersonaEnvPresets controls, per preset, whether the harness supplies the
	// <env> environment section for the turn. Absent → default: enabled for
	// official_full, disabled for the other presets. When enabled the env is
	// delivered in the official 2.1.353 layout: it is NOT emitted as a top-level
	// system block (which duplicates the CLI's own turn-start environment
	// reminder); instead the kernel relies on the native CLI reminder and the
	// configured TZ exported to the process. persona_env_presets[<preset>]=false
	// turns the harness env off entirely for that preset (no TZ export, no
	// placeholders in the system prompt).
	PersonaEnvPresets map[string]bool `json:"persona_env_presets,omitempty"`
}

// SlotCragPromptBlock is one operator-supplied prompt block (crag custom preset).
type SlotCragPromptBlock struct {
	Type string `json:"type,omitempty"`
	Text string `json:"text"`
}

type HTTPFallback struct {
	Enabled bool     `json:"enabled"`
	On      []string `json:"on"`
	Mimic   bool     `json:"mimic"`
}

type SlotProcess struct {
	CLIPath             string   `json:"cli_path"`
	RequiredVersion     string   `json:"required_version"`
	Args                []string `json:"args"`
	Tools               string   `json:"tools"`
	MaxProcs            int      `json:"max_procs"`
	EnvAllow            []string `json:"env_allow"`
	StartTimeoutSeconds int      `json:"start_timeout_seconds"`
	IdleTTLSeconds      int      `json:"idle_ttl_seconds"`
	RestartBackoff      []int    `json:"restart_backoff"`
	MaxRestartsPer5Min  int      `json:"max_restarts_per_5min"`
}

type SlotCapacity struct {
	MaxSlots            int `json:"max_slots"`
	MaxSlotsPerAccount  int `json:"max_slots_per_account"`
	QueueTimeoutSeconds int `json:"queue_timeout_seconds"`
	// TurnTimeoutSeconds is the G13 independent per-turn deadline (CRAG native
	// turn / slot event wait). 0 means legacy compatibility: fall back to
	// QueueTimeoutSeconds (the historical dual use). The effective value is
	// clamped to a 15s floor by EffectiveTurnTimeout.
	TurnTimeoutSeconds int `json:"turn_timeout_seconds,omitempty"`
}

// EffectiveTurnTimeout resolves the per-turn deadline: Capacity.TurnTimeoutSeconds
// when set, else the legacy QueueTimeoutSeconds, else 120s; clamped to >= 15s.
// crag.SlotCrag.TurnTimeoutSeconds (if > 0) is applied on top by the caller.
func (c SlotCapacity) EffectiveTurnTimeout() time.Duration {
	raw := c.TurnTimeoutSeconds
	if raw <= 0 {
		raw = c.QueueTimeoutSeconds
	}
	if raw <= 0 {
		raw = 120
	}
	d := time.Duration(raw) * time.Second
	if d < 15*time.Second {
		d = 15 * time.Second
	}
	return d
}

type SlotTelemetry struct {
	Profile      string   `json:"profile"`
	EgressBlock  bool     `json:"egress_block"`
	BlockedHosts []string `json:"blocked_hosts"`
	BlockedPaths []string `json:"blocked_paths"`
}

type SlotWire struct {
	CaptureEnabled      bool    `json:"capture_enabled"`
	SampleRate          float64 `json:"sample_rate"`
	RingSize            int     `json:"ring_size"`
	DriftAlertThreshold int     `json:"drift_alert_threshold"`
}

type SlotDrift struct {
	CCHVerify    bool `json:"cch_verify"`
	FP3Verify    bool `json:"fp3_verify"`
	BillingParse bool `json:"billing_parse"`
}

type SlotEgress struct {
	RequireBoundProxy          bool `json:"require_bound_proxy"`
	ProxyHealthIntervalSeconds int  `json:"proxy_health_interval_seconds"`
	// RequireSafetyReport (C4) gates new native turns on the preflight
	// SafetyReport: when true and any of the 6 checks fails (or the report is
	// missing/expired/config-mismatched) the turn is rejected with 503
	// slot_safety_report_unmet. Default false so enabling the flag never breaks
	// traffic until the operator opts in.
	RequireSafetyReport bool `json:"require_safety_report,omitempty"`
}

type SlotSession struct {
	ResumeEnabled   bool `json:"resume_enabled"`
	MaxResumeChains int  `json:"max_resume_chains"`
}

type SlotObservability struct {
	MetricsPrefix    string `json:"metrics_prefix"`
	DebugFileEnabled bool   `json:"debug_file_enabled"`
}

// RequiredBlockedPaths 是 telemetry.blocked_paths 必须包含的强制项（P1-01）。
var RequiredBlockedPaths = []string{
	"/api/event_logging/v2/batch",
	"/api/eval/",
	"/api/claude_code/metrics",
	"/api/claude_code/organizations/metrics_enabled",
}

// allowedProcessArgs 是 process.args 允许出现的 flag（P1-01）。
var processArgFlags = map[string]bool{
	"-p":                         false, // print 模式（stream-json 必需）
	"--input-format":             true,  // 取值
	"--output-format":            true,  // 取值
	"--include-partial-messages": false,
	"--verbose":                  false,
	"--permission-mode":          true, // 取值
	"--session-id":               true, // 取值
	"--model":                    true, // 取值
	"--max-procs":                true, // 取值
	"--single-process-subagents": false,
	"--debug-file":               true, // 取值
	"--tools":                    true, // 取值（可为空串）
	"--continuous-tool-loop":     false,
	"--disallowedTools":          true, // 取值
}

var requiredVersionRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// DefaultSlotKernelSettings 返回方案 §5.2 草案里的默认值。
// 注意：M1 还未接线到网关，enabled 默认 false（只有显式开启才会在后续阶段生效）。
func DefaultSlotKernelSettings() *SlotKernelSettings {
	return &SlotKernelSettings{
		Enabled:     false,
		Version:     "2.1.353",
		Profiles:    map[string]string{"cli": "profiles/2.1.353.json", "sdk-cli": "profiles/2.1.353.json", "sdk-ts": "profiles/2.1.353.json"},
		DefaultMode: "slot",
		Modes:       map[string][]string{"slot": {"anthropic-oauth"}},
		HTTPFallback: HTTPFallback{
			Enabled: true,
			On:      []string{"no_capacity", "slot_busy_timeout"},
			Mimic:   false,
		},
		Process: SlotProcess{
			CLIPath:             "claude",
			RequiredVersion:     "2.1.353",
			Args:                []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--include-partial-messages", "--verbose", "--permission-mode", "bypassPermissions"},
			Tools:               "none",
			MaxProcs:            2,
			EnvAllow:            []string{"PATH", "HOME", "CLAUDE_CONFIG_DIR", "TMPDIR", "TZ", "TERM", "HTTPS_PROXY", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE"},
			StartTimeoutSeconds: 30,
			IdleTTLSeconds:      900,
			RestartBackoff:      []int{1, 2, 4, 8, 16},
			MaxRestartsPer5Min:  5,
		},
		Capacity: SlotCapacity{
			MaxSlots:            8,
			MaxSlotsPerAccount:  1,
			QueueTimeoutSeconds: 120,
		},
		Telemetry: SlotTelemetry{
			Profile:     "off",
			EgressBlock: true,
			BlockedHosts: []string{
				"http-intake.logs.us5.datadoghq.com",
				"statsig.anthropic.com",
				"sentry.io",
				"cdn.growthbook.io",
			},
			BlockedPaths: []string{
				"/api/event_logging/v2/batch",
				"/api/eval/",
				"/api/claude_code/metrics",
				"/api/claude_code/organizations/metrics_enabled",
				"/api/directory/",
			},
		},
		Wire: SlotWire{
			CaptureEnabled:      true,
			SampleRate:          0.1,
			RingSize:            100,
			DriftAlertThreshold: 3,
		},
		Drift: SlotDrift{
			CCHVerify:    true,
			FP3Verify:    true,
			BillingParse: true,
		},
		Egress: SlotEgress{
			RequireBoundProxy:          true,
			ProxyHealthIntervalSeconds: 30,
		},
		Session: SlotSession{
			ResumeEnabled:   true,
			MaxResumeChains: 200,
		},
		Observability: SlotObservability{
			MetricsPrefix:    "slotkernel_",
			DebugFileEnabled: false,
		},
		NativePassthrough: false,
	}
}

// DecodeStrict 用 DisallowUnknownFields 解码并拒绝尾部多余内容（单个 JSON 值）。
func DecodeStrict(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("slotkernel: trailing data after JSON value")
	}
	return nil
}

// ValidateSlotKernelSettings 严格解码 + 逐项规则校验；未知键 / 非法 args /
// blocked_paths 缺强制项 / 越界数值都返回 error。
// 缺省字段取 DefaultSlotKernelSettings() 的默认值（即「只写要改的字段」也合法）。
func ValidateSlotKernelSettings(raw []byte) (*SlotKernelSettings, error) {
	settings := DefaultSlotKernelSettings()
	if len(bytes.TrimSpace(raw)) == 0 {
		return settings, nil
	}
	if err := DecodeStrict(raw, settings); err != nil {
		return nil, fmt.Errorf("slotkernel: decode settings: %w", err)
	}
	if err := ValidateSlotKernelSettingsStruct(settings); err != nil {
		return nil, err
	}
	return settings, nil
}

// ValidateSlotKernelSettingsStruct 校验已解码的结构体（Validate 与 Merge 共用）。
func ValidateSlotKernelSettingsStruct(s *SlotKernelSettings) error {
	if s == nil {
		return errors.New("slotkernel: settings is nil")
	}
	if s.DefaultMode != "slot" && s.DefaultMode != "http" {
		return fmt.Errorf("slotkernel: default_mode %q must be slot or http", s.DefaultMode)
	}
	if s.Crag != nil {
		switch s.Crag.PersonaPreset {
		case "", "official", "official_full", "zero", "custom":
		default:
			return fmt.Errorf("slotkernel: crag.persona_preset %q must be official, official_full, zero or custom", s.Crag.PersonaPreset)
		}
		if s.Crag.Enabled && s.Crag.ContinuationTTLSeconds < 0 {
			return errors.New("slotkernel: crag.continuation_ttl_seconds must be >= 0")
		}
		if s.Crag.TurnTimeoutSeconds < 0 {
			return errors.New("slotkernel: crag.turn_timeout_seconds must be >= 0")
		}
		if len(s.Crag.CustomBlocks) > 64 {
			return fmt.Errorf("slotkernel: crag.custom_blocks has %d blocks (max 64)", len(s.Crag.CustomBlocks))
		}
		switch s.Crag.CallerSystemPolicy {
		case "", "preserve", "replace":
		default:
			return fmt.Errorf("slotkernel: crag.caller_system_policy %q must be preserve or replace", s.Crag.CallerSystemPolicy)
		}
		if s.Crag.PersonaPreset == "custom" && len(s.Crag.CustomBlocks) == 0 {
			return errors.New("slotkernel: crag.persona_preset custom requires at least one crag.custom_blocks entry")
		}
		switch s.Crag.NativeToolsMode {
		case "", "caller", "preserve_native", "merge_native":
		default:
			return fmt.Errorf("slotkernel: crag.native_tools_mode %q must be caller, preserve_native or merge_native", s.Crag.NativeToolsMode)
		}
		if wd := strings.TrimSpace(s.Crag.WorkingDir); wd != "" && !filepath.IsAbs(wd) {
			return fmt.Errorf("slotkernel: crag.working_dir %q must be an absolute path", s.Crag.WorkingDir)
		}
		if tz := strings.TrimSpace(s.Crag.Timezone); tz != "" {
			if _, err := time.LoadLocation(tz); err != nil {
				return fmt.Errorf("slotkernel: crag.timezone %q is not a valid IANA timezone", s.Crag.Timezone)
			}
		}
		for name := range s.Crag.PersonaHidePresets {
			switch name {
			case "official", "official_full", "zero", "custom":
			default:
				return fmt.Errorf("slotkernel: crag.persona_hide_presets has unknown preset %q (must be official, official_full, zero or custom)", name)
			}
		}
		for name := range s.Crag.PersonaEnvPresets {
			switch name {
			case "official", "official_full", "zero", "custom":
			default:
				return fmt.Errorf("slotkernel: crag.persona_env_presets has unknown preset %q (must be official, official_full, zero or custom)", name)
			}
		}
		for name := range s.Crag.UsagePassthroughPresets {
			switch name {
			case "official", "official_full", "zero", "custom":
			default:
				return fmt.Errorf("slotkernel: crag.usage_passthrough_presets has unknown preset %q (must be official, official_full, zero or custom)", name)
			}
		}
	}
	for _, mode := range []string{"slot", "http"} {
		for _, platform := range s.Modes[mode] {
			if strings.TrimSpace(platform) == "" {
				return fmt.Errorf("slotkernel: modes.%s contains empty platform", mode)
			}
		}
	}
	if s.HTTPFallback.Mimic && s.HTTPFallback.Enabled {
		return errors.New("slotkernel: http_fallback.mimic must stay false (M0: mimic default disabled)")
	}
	if strings.TrimSpace(s.Process.CLIPath) == "" {
		return errors.New("slotkernel: process.cli_path is empty")
	}
	if !requiredVersionRe.MatchString(s.Process.RequiredVersion) {
		return fmt.Errorf("slotkernel: process.required_version %q must match ^\\d+\\.\\d+\\.\\d+$", s.Process.RequiredVersion)
	}
	if err := validateProcessArgs(s.Process.Args); err != nil {
		return err
	}
	if s.Process.MaxProcs < 1 || s.Process.MaxProcs > 16 {
		return fmt.Errorf("slotkernel: process.max_procs %d out of range [1,16]", s.Process.MaxProcs)
	}
	switch s.Process.Tools {
	case "none", "default":
	default:
		return fmt.Errorf("slotkernel: process.tools %q must be none or default", s.Process.Tools)
	}
	if s.Process.StartTimeoutSeconds < 1 {
		return fmt.Errorf("slotkernel: process.start_timeout_seconds must be >= 1")
	}
	if s.Process.IdleTTLSeconds < 1 {
		return fmt.Errorf("slotkernel: process.idle_ttl_seconds must be >= 1")
	}
	if s.Process.MaxRestartsPer5Min < 0 {
		return fmt.Errorf("slotkernel: process.max_restarts_per_5min must be >= 0")
	}
	for _, b := range s.Process.RestartBackoff {
		if b < 0 {
			return fmt.Errorf("slotkernel: process.restart_backoff contains negative value")
		}
	}
	maxSlotsLimit := runtime.NumCPU() * 4
	if s.Capacity.MaxSlots < 1 || s.Capacity.MaxSlots > maxSlotsLimit {
		return fmt.Errorf("slotkernel: capacity.max_slots %d out of range [1,%d]", s.Capacity.MaxSlots, maxSlotsLimit)
	}
	if s.Capacity.MaxSlotsPerAccount < 1 {
		return fmt.Errorf("slotkernel: capacity.max_slots_per_account must be >= 1")
	}
	if s.Capacity.QueueTimeoutSeconds < 1 {
		return fmt.Errorf("slotkernel: capacity.queue_timeout_seconds must be >= 1")
	}
	if s.Capacity.TurnTimeoutSeconds < 0 {
		return fmt.Errorf("slotkernel: capacity.turn_timeout_seconds must be >= 0")
	}
	switch s.Telemetry.Profile {
	case "off", "minimal", "default":
	default:
		return fmt.Errorf("slotkernel: telemetry.profile %q must be off, minimal or default", s.Telemetry.Profile)
	}
	for _, required := range RequiredBlockedPaths {
		found := false
		for _, p := range s.Telemetry.BlockedPaths {
			if p == required {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("slotkernel: telemetry.blocked_paths missing required entry %q", required)
		}
	}
	if s.Wire.SampleRate < 0 || s.Wire.SampleRate > 1 {
		return fmt.Errorf("slotkernel: wire.sample_rate %v out of range [0,1]", s.Wire.SampleRate)
	}
	if s.Wire.RingSize < 10 || s.Wire.RingSize > 1000 {
		return fmt.Errorf("slotkernel: wire.ring_size %d out of range [10,1000]", s.Wire.RingSize)
	}
	if s.Wire.DriftAlertThreshold < 1 {
		return fmt.Errorf("slotkernel: wire.drift_alert_threshold must be >= 1")
	}
	if s.Egress.ProxyHealthIntervalSeconds < 1 {
		return fmt.Errorf("slotkernel: egress.proxy_health_interval_seconds must be >= 1")
	}
	if s.Session.MaxResumeChains < 0 {
		return fmt.Errorf("slotkernel: session.max_resume_chains must be >= 0")
	}
	if strings.TrimSpace(s.Observability.MetricsPrefix) == "" {
		return fmt.Errorf("slotkernel: observability.metrics_prefix is empty")
	}
	return nil
}

// validateProcessArgs 逐个 token 校验：--flag 必须白名单；取值 flag 的下一个 token 是值。
func validateProcessArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if !strings.HasPrefix(tok, "-") {
			return fmt.Errorf("slotkernel: process.args[%d] %q is not a flag", i, tok)
		}
		takesValue, ok := processArgFlags[tok]
		if !ok {
			return fmt.Errorf("slotkernel: process.args[%d] %q is not whitelisted", i, tok)
		}
		if takesValue {
			if i+1 >= len(args) {
				return fmt.Errorf("slotkernel: process.args[%d] %q requires a value", i, tok)
			}
			val := args[i+1]
			if strings.HasPrefix(val, "--") {
				return fmt.Errorf("slotkernel: process.args[%d] %q requires a value, got flag %q", i, tok, val)
			}
			i++
		}
	}
	return nil
}

// SlotKernelResponse 是管理员读取槽内核配置时返回的形态：解析后的设置 + 版本号
// （用于乐观并发控制的 if_match）。
type SlotKernelResponse struct {
	Settings *SlotKernelSettings `json:"settings"`
	Revision int64               `json:"revision"`
}

// ErrRevisionMismatch 表示 if_match 与库里当前更新时间不一致（并发修改冲突）。
var ErrRevisionMismatch = errors.New("slotkernel: revision mismatch")

// ---- 三层合并（全局 → 组覆盖 → 账号覆盖） ----

// EffectiveSlotConfig 是合并后的不可变生效配置（调度时使用）。
type EffectiveSlotConfig struct {
	SlotKernelSettings
	AccountID int64
	GroupID   *int64
	Source    string // "global" | "group" | "account"
}

// MergeSlotKernelSettings 把全局配置与组/账号 JSON 覆盖叠加：
// 只覆盖出现的子树，其余字段继承上一层。
// 组覆盖键名与 slot_kernel_settings 同名（Group.Extra["slot_kernel_override"]）；
// 账号覆盖（Account.Extra["slot_kernel"]）额外接受 "mode"→default_mode、"profile_id"→version。
func MergeSlotKernelSettings(global *SlotKernelSettings, groupOverride, accountOverride []byte) (*EffectiveSlotConfig, error) {
	if global == nil {
		global = DefaultSlotKernelSettings()
	}
	if err := ValidateSlotKernelSettingsStruct(global); err != nil {
		return nil, fmt.Errorf("slotkernel: invalid global settings: %w", err)
	}
	merged := map[string]any{}
	globalRaw, err := json.Marshal(global)
	if err != nil {
		return nil, fmt.Errorf("slotkernel: marshal global: %w", err)
	}
	if err := json.Unmarshal(globalRaw, &merged); err != nil {
		return nil, fmt.Errorf("slotkernel: unmarshal global: %w", err)
	}

	source := "global"
	if len(bytes.TrimSpace(groupOverride)) > 0 {
		var ov map[string]any
		if err := decodeJSONMapStrict(groupOverride, &ov, nil); err != nil {
			return nil, fmt.Errorf("slotkernel: group override: %w", err)
		}
		merged = mergeMaps(merged, ov)
		source = "group"
	}
	if len(bytes.TrimSpace(accountOverride)) > 0 {
		var ov map[string]any
		if err := decodeJSONMapStrict(accountOverride, &ov, map[string]string{"mode": "default_mode", "profile_id": "version"}); err != nil {
			return nil, fmt.Errorf("slotkernel: account override: %w", err)
		}
		merged = mergeMaps(merged, ov)
		source = "account"
	}

	mergedRaw, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("slotkernel: marshal merged: %w", err)
	}
	settings, err := ValidateSlotKernelSettings(mergedRaw)
	if err != nil {
		return nil, err
	}
	cfg := &EffectiveSlotConfig{
		SlotKernelSettings: *settings,
		Source:             source,
	}
	return cfg, nil
}

// decodeJSONMapStrict 严格解码覆盖对象（拒绝未知键），可把别名键改成正式名。
func decodeJSONMapStrict(raw []byte, dst *map[string]any, aliases map[string]string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data after JSON value")
	}
	if len(aliases) > 0 && *dst != nil {
		for alias, canonical := range aliases {
			if v, ok := (*dst)[alias]; ok {
				if _, exists := (*dst)[canonical]; exists {
					return fmt.Errorf("both %q and %q provided", alias, canonical)
				}
				(*dst)[canonical] = v
				delete(*dst, alias)
			}
		}
	}
	// 递归检查：覆盖子树里的键必须在默认结构体里存在（未知键拒绝）。
	var probe SlotKernelSettings
	probeRaw, err := json.Marshal(*dst)
	if err != nil {
		return err
	}
	probeDec := json.NewDecoder(bytes.NewReader(probeRaw))
	probeDec.DisallowUnknownFields()
	if err := probeDec.Decode(&probe); err != nil {
		return err
	}
	return nil
}

// mergeMaps 递归合并：map 值递归，其余（标量/数组）由 override 覆盖。
func mergeMaps(base, override map[string]any) map[string]any {
	out := make(map[string]any, len(base))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		if bm, ok := out[k].(map[string]any); ok {
			if om, ok2 := v.(map[string]any); ok2 {
				out[k] = mergeMaps(bm, om)
				continue
			}
		}
		out[k] = v
	}
	return out
}

var _ = reflect.TypeOf
var _ = os.Getenv
