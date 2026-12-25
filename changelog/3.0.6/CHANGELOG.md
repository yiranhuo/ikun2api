# IKUN2API 3.0.6

## 重建：只保留 Claude 反代能力（撤销 3.0.2 全量上游合并）

本版基于 v2.0.16（`cafee4dae`）+ v3.0.5 的 TelemetryGate 按账号代理修复（`db2078003`）重建，**不再包含**上游 1812095643/ikun2api 3.0.2 合入中与 Claude 无关的改动（上游的 agent assistant / agent tools / setup assistant / 管理助手 / System One(TypeSafe) / 视频读取桥接 / 上游 sticky 回滚与利润准入改版 / 模型列表过滤改造 / 大量纯 UI 重构等），只移植 Claude（Anthropic）反代相关能力。

### 纳入本版的 Claude 反代能力

- **Claude OAuth 429 / 保护策略**（`internal/service/claude_oauth_protection.go`、`ratelimit_service.go`）：
  - 普通 429 滚动冷却默认关闭（账号 `extra.claude_429_cooldown_enabled` 开启才按阈值/窗口/冷却计数），关闭时按上游 `retry-after` 或 5 秒兜底，不换号。
  - 5h / 7d 额度窗口耗尽按上游重置时间处理；Fable 5.1 额外额度 → 全站 Claude OAuth 仅暂停该模型 30 分钟；`claude_oauth_limit_cache` 持久化。
  - Claude OAuth 账号不再按普通账号递增 RPM 计数；400 参数错误不换号、不参与普通 failover。
- **Claude OAuth 失败分类与重试提示**（`gateway_claude_oauth_failure.go`、handler 三入口）：400 分类（account_rejected / policy_rejected / history_format / incompatible_parameter / bad_request）、429/5xx 的 `Retry-After` 与 `x-should-retry` 提示写回客户端；failover 预算对 Claude OAuth 账号收紧。
- **Claude Safeguard / 安全拒答治理链**（`claude_safeguard.go`、`openai_cyber_policy.go`、`openai_cyber_session_block.go`、`content_moderation_input.go`、`gateway_usage_billing.go`、handler `gateway_claude_safeguard.go`）：识别 Claude 风控错误与安全拒答，标记 `claude_safeguard` / `refusal`，记录风控日志、会话屏蔽（按配置开关与白名单）、`request_type=cyber` 用量行与 ops 错误日志；Messages / ChatCompletions / Responses 三入口统一接入。
- **Anthropic 流式/兼容链路**（`gateway_upstream_response.go`、`gateway_forward*.go`、`gateway_anthropic_passthrough.go`、`gateway_forward_compat_stream.go`、`gateway_count_tokens.go`）：中断流已观测 usage 回传、流错误事件形状、count_tokens 错误形状、Claude OAuth body 处理与 code headers 调整。
- **模型目录与采样**（`pkg/claude/{constants,effort_catalog,sampling}.go`、`pkg/apicompat/*`、`pkg/anthropicfp/dateline.go`）：Claude Opus 5.6 / Sonnet 5.6 模型 ID、effort 家族与 thinking 签名兼容判定、拒绝 temperature、Anthropic↔Responses/Chat 转换与 tool search 适配。
- **前端**：`ClaudeRateControls.vue` / `claudeRateControls.ts` / `useClaudeSessionLimit.ts`，账户创建/编辑弹窗接入 Claude 限流与会话数量控制（含「普通 429 滚动冷却」默认关开关）；中英文案。
- **上版修复继续保留**：`internal/slotkernel/gate.go` TelemetryGate 按账号绑定代理出站（v3.0.5）。

### 明确不包含（相对 v3.0.5）

- 上游 agent assistant / agent tools / setup assistant 及其前后端页面与路由。
- System One / TypeSafe 账号能力、`GetConfiguredAllowedModels` 模型列表改造。
- 视频读取桥接、上游 sticky 会话回滚/利润准入改版、`BindStickySessionAfterProfitAdmissionStatus` 等。
- 上游各种与 Claude 无关的 UI/文案/管理面重构、迁移脚本、依赖升级。
- 数据库迁移：保留 v2.0.16 既有迁移集，无新增迁移。

## 测试

- 后端：`CGO_ENABLED=0 go build ./...` 通过；`go vet -tags unit ./internal/handler ./internal/service ./internal/repository ./internal/pkg/...` 无输出。
- `go test -tags unit ./internal/service/ -run 'TestClaudeOAuth|TestClaudeSafeguard|TestClaudeCode|TestClaudeWeb|TestClaude55|TestClaude56'` 通过；`./internal/pkg/apicompat/`、`./internal/pkg/claude/`、`./internal/repository/ -run ClaudeOAuth` 通过；`./internal/slotkernel/` 与 `./internal/cragkernel/` 通过。
- `./internal/handler/` 全量仅 2 个预存在失败（`TestCompositePoolMessagesDelegatedReadErrorAfterContent`、`TestUsageUnrestrictedIncludesWeeklyWindowStart`），在 v3.0.5 主树上同样失败，非本版回归。
- 前端：`vitest run` 账户弹窗两个 spec（103 + 79 通过）、i18n key 完整性（5 通过）；`vue-tsc --noEmit` 通过；eslint 改动文件通过。
