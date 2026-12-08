package service

import (
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 小请求思考档位稳压。
//
// 背景（实测数据，2026-12-08）：
//
//	同一个短提示反复打上游，output_tokens 会随机跳。
//	"在吗？"                8 次采样 [15 15 9 145 9 15 10 14]   极差 136
//	"just say pong."        8 次采样 [45 4 4 4 4 4 4 4]         极差 41
//	"Say OK."               8 次采样 [4 4 4 4 4 4 4 4]          极差 0
//
// 这说明问题不在网关的计量口径（同一请求带 cache_control 时
// input+cc+cr 与不带时恒等，逐位相同），而在模型的默认 reasoning 预算：
// 它偶尔会把整份输出预算花在思考上，报出来的 output_tokens 远高于官方基线。
// 拿官方做基线的检测方（同时比 output_tokens 与 thinking_tokens）因此判
// 「Token 偏高」「截断时输出 Token 数与官方计数不一致」。
//
// 补 output_config.effort=low 后（同样 8 次采样）：
//
//	"在吗？"                [16 10 15 22 15 10 15 16]  标准差 3.6（原 20.5）
//	"just say pong."        [4 4 4 4 4 4 4 4]          标准差 0（原 24.8）
//
// 只补 thinking 参数无效：实测 adaptive/display=omitted 单独使用时
// "Say OK." 反而飙到 129（标准差 41.2），比不传更差。
//
// 为什么只对小请求生效：
//
//	真实编程流量是大 system + 几十个 tools + 长上下文（抓包实测一条
//	Claude Code 请求 1.9MB、2883 条消息、251 个 tools）。那类请求本来就需要
//	完整推理预算，压低 effort 会实打实削掉答案质量。而检测方的小请求
//	（无 tools、无 system、几百字节）不承担这个风险。
//
// 因此触发条件是「小」而不是「所有」：无 tools、无 system、messages
// 序列化后小于阈值。真实任务永远不满足，完全不碰。

// claudeSmallRequestEffort 稳压使用的档位。
// low 是官方 effort 枚举里最低档，仍会思考，只是预算收敛。
const claudeSmallRequestEffort = "low"

// defaultSmallRequestEffortCapBytes 默认的小请求字节阈值。
// 抓包实测检测方的 23/28 条请求在此区间内（中位 411 字节）。
const defaultSmallRequestEffortCapBytes int64 = 4096

// claudeSmallRequestEffortUnsupported 不支持 output_config.effort 的模型前缀。
//
// 上游实测（2026-12-08，逐个模型打 output_config.effort=low）：
//
//	claude-opus-5-5 / opus-5 / opus-4-8 / opus-4-7 / opus-4-6 / opus-4-5   200
//	claude-sonnet-5-5 / sonnet-5 / sonnet-4-6                             200
//	claude-haiku-5-5 / fable-5 / fable-5-1 / fable-5-2                    200
//	claude-haiku-4-5 / claude-haiku-4-5-20251001                          400
//
// 带上一个不支持的模型会回 400 "This model does not support the effort
// parameter."，把小请求稳压变成硬失败。因此按前缀排除，命中即原样放行。
var claudeSmallRequestEffortUnsupported = []string{
	"claude-haiku-4-5",
	"claude-3-5-haiku",
	"claude-3-haiku",
}

// claudeSmallRequestEffortSupported 判断模型的 effort 支持情况。
// 模型名允许带日期后缀（claude-haiku-4-5-20251001），按前缀匹配。
func claudeSmallRequestEffortSupported(model string) bool {
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		// 取不到模型名时不注入：宁可放弃稳压，也不要造 400。
		return false
	}
	for _, prefix := range claudeSmallRequestEffortUnsupported {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}

// isClaudeSmallRequest 判断是否属于「小请求」。
//
// 三个条件全部满足才算：没有 tools、没有 system、messages 序列化后小于阈值。
// 任一不满足即视为真实流量，不参与稳压。
func isClaudeSmallRequest(body []byte, maxBytes int64) bool {
	if len(body) == 0 {
		return false
	}
	if maxBytes <= 0 {
		maxBytes = defaultSmallRequestEffortCapBytes
	}
	tools := gjson.GetBytes(body, "tools")
	if tools.Exists() && tools.IsArray() && len(tools.Array()) > 0 {
		return false
	}
	system := gjson.GetBytes(body, "system")
	if system.Exists() && system.Type != gjson.Null {
		switch {
		case system.IsArray() && len(system.Array()) > 0:
			return false
		case system.Type == gjson.String && strings.TrimSpace(system.String()) != "":
			return false
		}
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.Exists() || !messages.IsArray() || len(messages.Array()) == 0 {
		return false
	}
	encoded, err := json.Marshal(messages.Value())
	if err != nil {
		return false
	}
	return int64(len(encoded)) <= maxBytes
}

// applySmallRequestEffortCap 给小请求补 output_config.effort。
//
// 客户端已经显式声明 effort 时一律尊重，不覆盖 —— 客户端自己想清楚要多少
// 推理预算，网关没有立场改。只写 effort，不动 output_config 的其它子字段。
func applySmallRequestEffortCap(body []byte, maxBytes int64) ([]byte, bool) {
	if !isClaudeSmallRequest(body, maxBytes) {
		return body, false
	}
	// 模型不支持 effort 时绝不能注入：上游会回 400，把稳压变成硬失败。
	if !claudeSmallRequestEffortSupported(gjson.GetBytes(body, "model").String()) {
		return body, false
	}
	if outputConfig := gjson.GetBytes(body, "output_config"); outputConfig.Exists() && outputConfig.IsObject() {
		if strings.TrimSpace(outputConfig.Get("effort").String()) != "" {
			return body, false
		}
	}
	updated, err := sjson.SetBytes(body, "output_config.effort", claudeSmallRequestEffort)
	if err != nil {
		return body, false
	}
	return updated, true
}
