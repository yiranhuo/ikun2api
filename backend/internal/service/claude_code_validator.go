package service

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
)

// ClaudeCodeValidator 验证请求是否来自 Claude Code 客户端
// 完全学习自 claude-relay-service 项目的验证逻辑
type ClaudeCodeValidator struct{}

var (
	// User-Agent 匹配: claude-cli/x.x.x (仅支持官方 CLI，大小写不敏感)
	claudeCodeUAPattern = regexp.MustCompile(`(?i)^claude-cli/\d+\.\d+\.\d+`)

	// 带捕获组的版本提取正则
	claudeCodeUAVersionPattern = regexp.MustCompile(`(?i)^claude-cli/(\d+\.\d+\.\d+)`)

	// System prompt 相似度阈值（默认 0.5，和 claude-relay-service 一致）
	systemPromptThreshold = 0.5
)

// Claude Code 官方 System Prompt 模板
// 从 claude-relay-service/src/utils/contents.js 提取
var claudeCodeSystemPrompts = []string{
	// claudeOtherSystemPrompt1 - Primary
	"You are Claude Code, Anthropic's official CLI for Claude.",

	// claudeOtherSystemPrompt3 - Agent SDK
	"You are a Claude agent, built on Anthropic's Claude Agent SDK.",

	// claudeOtherSystemPrompt4 - Compact Agent SDK
	"You are Claude Code, Anthropic's official CLI for Claude, running within the Claude Agent SDK.",

	// exploreAgentSystemPrompt
	"You are a file search specialist for Claude Code, Anthropic's official CLI for Claude.",

	// claudeOtherSystemPromptCompact - Compact (用于对话摘要)
	"You are a helpful AI assistant tasked with summarizing conversations.",

	// claudeOtherSystemPrompt2 - Secondary (长提示词的关键部分)
	"You are an interactive CLI tool that helps users",
}

const (
	// These markers identify Claude Code's official security-monitor classifier
	// request without coupling validation to every wording change in the prompt.
	claudeCodeSecurityMonitorPromptPrefix = "You are a security monitor for autonomous AI coding agents."
	claudeCodeSecurityMonitorPromptMinLen = 10_000

	// claudeCodeBillingHeaderPrefix 是 Claude Code 在 system 数组首块注入的计费归因块前缀。
	// 大多数真实 CLI 请求（含部分无身份 prose 的子请求）会携带该块；不携带该块的
	// 固定官方辅助请求由独立规则识别。该格式比身份 prose 更稳定。
	// 生成见 gateway_billing_block.go；同类识别见 pkg/apicompat/anthropic_to_responses.go。
	claudeCodeBillingHeaderPrefix = "x-anthropic-billing-header"
	// claudeCodeEntrypointMarker 标识计费块携带入口归因字段。不绑定具体入口值
	// （cli / claude-vscode / jetbrains / sdk 等都是真实入口）：入口值会随新增 IDE 漂移，
	// 且伪造者同样可填任意值、不构成防伪边界，故仅要求该字段存在即可。
	claudeCodeEntrypointMarker = "cc_entrypoint="
)

// NewClaudeCodeValidator 创建验证器实例
func NewClaudeCodeValidator() *ClaudeCodeValidator {
	return &ClaudeCodeValidator{}
}

// Validate 验证请求是否来自 Claude Code CLI。
//
// 四闸判定（与 vm2api 的 isOfficialClaudeCodeTraffic 对齐）：
//
//	闸 1 User-Agent：必须是 claude-cli/x.y.z（所有路径）。
//	闸 2 协议头：X-App、anthropic-beta、anthropic-version 均不得为空（所有路径）。
//	闸 3 工具形态：tools / tool_choice 不得是 OpenAI function 形（第三方 SDK 特征）。
//	闸 4 身份归因：messages 路径的 system 必须带官方身份句或计费归因块
//	      （x-anthropic-billing-header + cc_entrypoint=）；max_tokens=1 探测请求
//	      按请求体豁免闸 4，但仍须过闸 1/2/3 与 metadata.user_id。
//
// metadata.user_id 必须是可解析的官方形态（legacy 或 JSON device_id/session_id），
// 这是与"仅看 UA"的旧行为最大的区别：伪造 UA 不再足以拿到官方客户端豁免。
// 已通过服务端验票的 Bridge 请求仍免查 metadata（Bridge 会删客户端身份元数据），
// 但闸 1/2/3/4 的其余部分保持原规则。
func (v *ClaudeCodeValidator) Validate(r *http.Request, body map[string]any) bool {
	if r == nil {
		return false
	}
	// 闸 1: User-Agent 检查
	ua := r.Header.Get("User-Agent")
	if !claudeCodeUAPattern.MatchString(ua) {
		return false
	}

	// 闸 2: 协议头检查（官方 CLI 在所有路径上都会带齐）
	xApp := r.Header.Get("X-App")
	anthropicBeta := r.Header.Get("anthropic-beta")
	anthropicVersion := r.Header.Get("anthropic-version")
	if anthropicVersion == "" {
		return false
	}

	// 闸 3: OpenAI function 形工具声明不是官方 Claude Code 客户端
	if hasOpenAIShapedTools(body) {
		return false
	}

	path := r.URL.Path
	// 非 messages 路径（模型列表等）没有 body 与 system 身份块，只按闸 1/2/3 判定：
	// 至少还要带 X-App 或 anthropic-beta 之一，纯 UA 伪造不再放行。
	if !strings.Contains(path, "messages") {
		return xApp != "" || anthropicBeta != ""
	}
	if xApp == "" || anthropicBeta == "" {
		return false
	}

	// Bridge 会删除客户端身份元数据；仅在服务端已经验票通过后免查身份字段。
	if HasValidBridgePass(r.Context()) {
		return true
	}

	metadataValid := hasValidClaudeCodeMetadataUserID(body)
	identity := v.hasClaudeCodeSystemPrompt(body)

	// max_tokens=1 的连通性探测不携带 system，按 metadata.user_id 判定。
	if isMaxTokensOneProbe(r, body) {
		return metadataValid
	}
	// count_tokens 可能不携带完整 system prompt：身份块或 metadata 任一即可。
	if isMessagesCountTokensPath(path) {
		return identity || metadataValid
	}
	// 闸 4: 正式 messages 请求必须同时具备官方身份归因（system 身份句/计费块）
	// 与可解析的官方 metadata.user_id。
	return identity && metadataValid
}

// isMaxTokensOneProbe 判断是否为 max_tokens=1 的轻量探测请求。
func isMaxTokensOneProbe(r *http.Request, body map[string]any) bool {
	if r != nil {
		if probe, ok := IsMaxTokensOneHaikuRequestFromContext(r.Context()); ok && probe {
			return true
		}
	}
	return isMaxTokensOneBody(body)
}

// hasOpenAIShapedTools 判断 body 的 tools / tool_choice 是否呈 OpenAI 协议形态。
// Anthropic 的原生工具声明是 {"name","description","input_schema"} 或 {"type":"custom",...}，
// 不会出现 type=function——这是第三方 SDK 经 OpenAI 兼容层转入的稳定特征。
func hasOpenAIShapedTools(body map[string]any) bool {
	if body == nil {
		return false
	}
	if tools, ok := body["tools"].([]any); ok {
		for _, raw := range tools {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if typ, _ := m["type"].(string); strings.EqualFold(typ, "function") {
				return true
			}
		}
	}
	if toolChoice, ok := body["tool_choice"].(map[string]any); ok {
		if typ, _ := toolChoice["type"].(string); strings.EqualFold(typ, "function") {
			return true
		}
	}
	return false
}

// hasValidClaudeCodeMetadataUserID 判断 metadata.user_id 是否为可解析的官方形态。
func hasValidClaudeCodeMetadataUserID(body map[string]any) bool {
	if body == nil {
		return false
	}
	metadata, ok := body["metadata"].(map[string]any)
	if !ok {
		return false
	}
	userID, ok := metadata["user_id"].(string)
	if !ok || userID == "" {
		return false
	}
	return ParseMetadataUserID(userID) != nil
}

func isMessagesCountTokensPath(path string) bool {
	return strings.HasSuffix(path, "/messages/count_tokens")
}

// isMaxTokensOneBody 判断请求体是否显式声明 max_tokens=1。
// 兼容 JSON 反序列化出的 float64 与 ParsedRequest 复用时的 int。
func isMaxTokensOneBody(body map[string]any) bool {
	if body == nil {
		return false
	}
	switch v := body["max_tokens"].(type) {
	case float64:
		return v == 1
	case int:
		return v == 1
	case int64:
		return v == 1
	default:
		return false
	}
}

// hasClaudeCodeSystemPrompt 检查请求是否包含 Claude Code 系统提示词
// 使用字符串相似度匹配（Dice coefficient）
func (v *ClaudeCodeValidator) hasClaudeCodeSystemPrompt(body map[string]any) bool {
	if body == nil {
		return false
	}

	// 检查 model 字段
	if _, ok := body["model"].(string); !ok {
		return false
	}

	// 获取 system 字段
	systemEntries, ok := body["system"].([]any)
	if !ok {
		return false
	}

	if isClaudeCodeSecurityMonitorPrompt(systemEntries) {
		return true
	}

	// 检查每个 system entry
	for _, entry := range systemEntries {
		entryMap, ok := entry.(map[string]any)
		if !ok {
			continue
		}

		text, ok := entryMap["text"].(string)
		if !ok || text == "" {
			continue
		}

		// 计费归因块识别（WHY 见 claudeCodeBillingHeaderPrefix 注释）。先于 Dice 检查，
		// 大小写敏感：该块由 gateway_billing_block.go 固定小写生成。
		if strings.HasPrefix(text, claudeCodeBillingHeaderPrefix) &&
			strings.Contains(text, claudeCodeEntrypointMarker) {
			return true
		}

		// 计算与所有模板的最佳相似度
		bestScore := v.bestSimilarityScore(text)
		if bestScore >= systemPromptThreshold {
			return true
		}
	}

	return false
}

// claudeCodeSecurityMonitorMarkers 与固定前缀、长度下限共同构成分类器提示词的
// 判别条件，须全部命中。
var claudeCodeSecurityMonitorMarkers = []string{
	"## Threat Model",
	"- `<transcript>`:",
	"## HARD BLOCK",
	"## SOFT BLOCK",
	"## Classification Process",
	"## Output Format",
	"<block>yes</block>",
	"<block>no</block>",
}

// isClaudeCodeSecurityMonitorPrompt 识别 Claude Code auto 模式安全监视器分类器请求。
// 真实 CLI（实测 2.1.220）会在监视器提示词之外追加独立的会话上下文 system 块，
// entry 数量不受服务端控制，故逐 entry 查找匹配项而非限定恰好一个 entry。
func isClaudeCodeSecurityMonitorPrompt(systemEntries []any) bool {
	for _, raw := range systemEntries {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}

		entryType, ok := entry["type"].(string)
		if !ok || entryType != "text" {
			continue
		}

		text, ok := entry["text"].(string)
		if !ok || len(text) < claudeCodeSecurityMonitorPromptMinLen ||
			!strings.HasPrefix(text, claudeCodeSecurityMonitorPromptPrefix) {
			continue
		}

		if hasAllClaudeCodeSecurityMonitorMarkers(text) {
			return true
		}
	}

	return false
}

func hasAllClaudeCodeSecurityMonitorMarkers(text string) bool {
	for _, marker := range claudeCodeSecurityMonitorMarkers {
		if !strings.Contains(text, marker) {
			return false
		}
	}
	return true
}

// bestSimilarityScore 计算文本与所有 Claude Code 模板的最佳相似度
func (v *ClaudeCodeValidator) bestSimilarityScore(text string) float64 {
	normalizedText := normalizePrompt(text)
	bestScore := 0.0

	for _, template := range claudeCodeSystemPrompts {
		normalizedTemplate := normalizePrompt(template)
		score := diceCoefficient(normalizedText, normalizedTemplate)
		if score > bestScore {
			bestScore = score
		}
	}

	return bestScore
}

// normalizePrompt 标准化提示词文本（去除多余空白）
func normalizePrompt(text string) string {
	// 将所有空白字符替换为单个空格，并去除首尾空白
	return strings.Join(strings.Fields(text), " ")
}

// diceCoefficient 计算两个字符串的 Dice 系数（Sørensen–Dice coefficient）
// 这是 string-similarity 库使用的算法
// 公式: 2 * |intersection| / (|bigrams(a)| + |bigrams(b)|)
func diceCoefficient(a, b string) float64 {
	if a == b {
		return 1.0
	}

	if len(a) < 2 || len(b) < 2 {
		return 0.0
	}

	// 生成 bigrams
	bigramsA := getBigrams(a)
	bigramsB := getBigrams(b)

	if len(bigramsA) == 0 || len(bigramsB) == 0 {
		return 0.0
	}

	// 计算交集大小
	intersection := 0
	for bigram, countA := range bigramsA {
		if countB, exists := bigramsB[bigram]; exists {
			if countA < countB {
				intersection += countA
			} else {
				intersection += countB
			}
		}
	}

	// 计算总 bigram 数量
	totalA := 0
	for _, count := range bigramsA {
		totalA += count
	}
	totalB := 0
	for _, count := range bigramsB {
		totalB += count
	}

	return float64(2*intersection) / float64(totalA+totalB)
}

// getBigrams 获取字符串的所有 bigrams（相邻字符对）
func getBigrams(s string) map[string]int {
	bigrams := make(map[string]int)
	runes := []rune(strings.ToLower(s))

	for i := 0; i < len(runes)-1; i++ {
		bigram := string(runes[i : i+2])
		bigrams[bigram]++
	}

	return bigrams
}

// ValidateUserAgent 仅验证 User-Agent（用于不需要解析请求体的场景）
func (v *ClaudeCodeValidator) ValidateUserAgent(ua string) bool {
	return claudeCodeUAPattern.MatchString(ua)
}

// IncludesClaudeCodeSystemPrompt 检查请求体是否包含 Claude Code 系统提示词
// 只要存在匹配的系统提示词就返回 true（用于宽松检测）
func (v *ClaudeCodeValidator) IncludesClaudeCodeSystemPrompt(body map[string]any) bool {
	return v.hasClaudeCodeSystemPrompt(body)
}

// IsClaudeCodeClient 从 context 中获取 Claude Code 客户端标识
func IsClaudeCodeClient(ctx context.Context) bool {
	if v, ok := ctx.Value(ctxkey.IsClaudeCodeClient).(bool); ok {
		return v
	}
	return false
}

// SetClaudeCodeClient 将 Claude Code 客户端标识设置到 context 中
func SetClaudeCodeClient(ctx context.Context, isClaudeCode bool) context.Context {
	return context.WithValue(ctx, ctxkey.IsClaudeCodeClient, isClaudeCode)
}

// ExtractVersion 从 User-Agent 中提取 Claude Code 版本号
// 返回 "2.1.22" 形式的版本号，如果不匹配返回空字符串
func (v *ClaudeCodeValidator) ExtractVersion(ua string) string {
	return ExtractCLIVersion(ua)
}

// SetClaudeCodeVersion 将 Claude Code 版本号设置到 context 中
func SetClaudeCodeVersion(ctx context.Context, version string) context.Context {
	return context.WithValue(ctx, ctxkey.ClaudeCodeVersion, version)
}

// GetClaudeCodeVersion 从 context 中获取 Claude Code 版本号
func GetClaudeCodeVersion(ctx context.Context) string {
	if v, ok := ctx.Value(ctxkey.ClaudeCodeVersion).(string); ok {
		return v
	}
	return ""
}

// CompareVersions 比较两个 semver 版本号
// 返回: -1 (a < b), 0 (a == b), 1 (a > b)
func CompareVersions(a, b string) int {
	aParts := parseSemver(a)
	bParts := parseSemver(b)
	for i := 0; i < 3; i++ {
		if aParts[i] < bParts[i] {
			return -1
		}
		if aParts[i] > bParts[i] {
			return 1
		}
	}
	return 0
}

// parseSemver 解析 semver 版本号为 [major, minor, patch]
func parseSemver(v string) [3]int {
	v = strings.TrimPrefix(v, "v")
	parts := strings.Split(v, ".")
	result := [3]int{0, 0, 0}
	for i := 0; i < len(parts) && i < 3; i++ {
		if parsed, err := strconv.Atoi(parts[i]); err == nil {
			result[i] = parsed
		}
	}
	return result
}
