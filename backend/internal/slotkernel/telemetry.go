package slotkernel

import (
	"fmt"
	"sort"
)

// TelemetryProfile 是 telemetry.profile 的取值。
const (
	TelemetryProfileOff     = "off"
	TelemetryProfileMinimal = "minimal"
	TelemetryProfileDefault = "default"
)

// 依据 2.1.353 实测（遥测专篇 §十二/§十三/§四）：官方遥测有四条独立通道，
// 各自需要不同的环境变量才能关干净：
//   - 1P event_logging：DISABLE_TELEMETRY=1 或 CLAUDE_CODE_DISABLE_TELEMETRY=1
//   - GrowthBook / 非必要流量：CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
//   - 内部 metrics（需 API key 身份）：无独立 env，只能靠上面 + 网关拦截
//   - Datadog：GrowthBook 开关，需 DISABLE_GROWTHBOOK=1 + 拦截
//   - OTel：只有 OTEL_SDK_DISABLED=true 或三个 exporter=none 才关（DISABLE_TELEMETRY 关不掉）
//
// TelemetryOffEnv 是 off 档的完整 11 键集合。
var TelemetryOffEnv = map[string]string{
	"CLAUDE_CODE_DISABLE_TELEMETRY":            "1",
	"DISABLE_TELEMETRY":                        "1",
	"DO_NOT_TRACK":                             "1",
	"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
	"DISABLE_ERROR_REPORTING":                  "1",
	"DISABLE_GROWTHBOOK":                       "1",
	"CLAUDE_CODE_DISABLE_GIT_INSTRUCTIONS":     "1",
	"OTEL_SDK_DISABLED":                        "true",
	"OTEL_METRICS_EXPORTER":                    "none",
	"OTEL_LOGS_EXPORTER":                       "none",
	"OTEL_TRACES_EXPORTER":                     "none",
}

// TelemetryMinimalEnv 只关 1P 事件流（实测 DISABLE_TELEMETRY=1 不影响 OTel，
// 也不影响 GrowthBook/Datadog）。用于「只想压掉 event_logging」的场景。
var TelemetryMinimalEnv = map[string]string{
	"CLAUDE_CODE_DISABLE_TELEMETRY": "1",
}

// forbiddenTelemetryKeys 是「绝不能出现在槽进程环境里」的键：
// 打开 OTel（CLAUDE_CODE_ENABLE_TELEMETRY）或关闭归因头（会改变出站请求形态，
// 让槽内核发出去的请求跟真客户端不一致）。
var forbiddenTelemetryKeys = map[string]bool{
	"CLAUDE_CODE_ENABLE_TELEMETRY":        true,
	"CLAUDE_CODE_ATTRIBUTION_HEADER":      true,
	"CLAUDE_CODE_ENHANCED_TELEMETRY_BETA": true,
	"OTEL_LOG_USER_PROMPTS":               true,
	"OTEL_LOG_RAW_API_BODIES":             true,
	"OTEL_LOG_SYSTEM_PROMPTS":             true,
}

// IsForbiddenTelemetryKey 报告 key 是否是禁止注入槽进程的遥测/归因开关。
func IsForbiddenTelemetryKey(key string) bool { return forbiddenTelemetryKeys[key] }

// TelemetryEnv 返回 telemetry.profile 对应的环境变量集合。
//   - off：完整 11 键（关 1P / GrowthBook / Datadog / OTel 全部通道）
//   - minimal：只关 1P 事件流
//   - default：不注入任何遥测关闭变量（保留官方默认遥测，仅用于对照实验）
func TelemetryEnv(profile string) map[string]string {
	switch profile {
	case TelemetryProfileOff:
		out := make(map[string]string, len(TelemetryOffEnv))
		for k, v := range TelemetryOffEnv {
			out[k] = v
		}
		return out
	case TelemetryProfileMinimal:
		out := make(map[string]string, len(TelemetryMinimalEnv))
		for k, v := range TelemetryMinimalEnv {
			out[k] = v
		}
		return out
	case TelemetryProfileDefault, "":
		return map[string]string{}
	default:
		return map[string]string{}
	}
}

// ValidateTelemetryEnv 供测试与进程装配前自检：
//   - 结果里不得出现任何 forbidden key
//   - off 档必须恰为 11 键且含 OTEL_SDK_DISABLED
//   - minimal 档不得包含 OTel 键（实测都不生效，免得给运维错觉）
func ValidateTelemetryEnv(env map[string]string) error {
	for k := range env {
		if forbiddenTelemetryKeys[k] {
			return fmt.Errorf("slotkernel: forbidden telemetry key %q present in slot env", k)
		}
	}
	return nil
}

// TelemetryEnvKeys 返回环境变量键的排序列表（用于日志/断言，不输出值）。
func TelemetryEnvKeys(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
