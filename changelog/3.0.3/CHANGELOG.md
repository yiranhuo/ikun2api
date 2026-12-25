# IKUN2api 3.0.3

本次将上游 1812095643/ikun2api 3.0.2 的全部反代更新合入本分支（CRAG 原生内核 / 隐藏注入 / 协议层修复线），版本号取三者较大值后进一位 patch：本仓库此前为 2.0.16，上游为 3.0.2，故发布 3.0.3。

## 合入的上游能力（反代相关）

- **Claude OAuth 429 滚动防护**（`internal/service/claude_oauth_protection.go`）：按账号统计窗口内 429 次数（默认 5 分钟内 2 次触发冷却，默认冷却 5 分钟，阈值/窗口/冷却可由管理员设置并限幅），Fable 5.1 命中 credits 需求时单独暂停 30 分钟；暂停中的模型在发起上游请求前即被拦截，不再消耗账号。429 记录按客户端请求 ID 去重（不信任外部 `X-Request-ID`），缓存不可用时回落进程内 4096 条上限的 map。
- **Claude OAuth 400 分类与 `x-should-retry` 语义**（`internal/service/gateway_claude_oauth_failure.go`）：区分 `claude_account_rejected`、`policy_rejected`、`history_format`、`incompatible_parameter`、`bad_request` 五类失败作用域；上游返回 `x-should-retry: false` 时不再重试；`UpstreamRetryAfter` 读取上游窗口/重试头。
- **Claude safeguard / 网络安全策略错误检测**（`internal/service/claude_safeguard.go`、`internal/handler/gateway_claude_safeguard.go`）：识别上游/流内的安全策略拦截，记录账号级 safeguard 观测，并在 SSE 已提交时以帧形式回写错误而非直接断流；Responses 入口对被会话级封禁的非池分组同样返回隔离后的错误。
- **粘性绑定失败回滚**：消息请求在失败转其他账号后回滚会话绑定，避免账号恢复后请求继续落到次优账号（`TestGatewayMessagesStickyRollbackOnFailure`）。
- **按实际发送计 RPM**：`gateway_claude_code_headers.go` 在 `doClaudeUpstreamRequest` 发出请求处按真实目标账号累加 RPM，不再按尝试次数重复计。
- **模型 5.6**：Opus 5.6 / Sonnet 5.6 的模型 ID、拒采样参数列表（`RejectsTemperature`）与 effort 目录接入模型策略层。
- **AI 助理 / 工单助手 / 模型元数据**：`internal/adminassistant`、`internal/agenttools`、`internal/setupassistant` 与前端助理、记忆、备份等页面；国产模型默认价与千问透传（`CNAPIKeyPassthroughExtraKey` 保留）；Codewhisperer/Codex OAuth 侧的 `prompt_cache_breakpoint` / `max_tool_calls` 清理；sticky binding 回滚、OpenAI 容量冷却细分等随上游合入。
- 新增数据库迁移 314–322（管理员助理执行账本、返利充值费率等），与本分支 `314_slot_kernel_tables.sql` 同号段但文件不同名；迁移执行器按文件名排序逐文件执行，无需人工合并 SQL。

## 保留的本分支改动（v2.0.15 / v2.0.16）

- OpenAI 桥两跳丢参修复：`stop`（字符串/数组）、`top_k`、`parallel_tool_calls:false`（写为 `disable_parallel_tool_use`）、`service_tier` 在 Chat/Responses → Anthropic 转换中透传。
- 400/429/529 错误形状统一：400 均为 `invalid_request_error`；429 均为 `rate_limit_error` 且透传 `Retry-After`；529 均为 `503 overloaded_error`；count_tokens 保留上游 5xx 状态码。
- OAuth HTTP-mimic 路径出站由网关补齐最小官方归因（billing 块 + 身份句，位于隐私过滤之后，含 `cc_entrypoint=cli`，不写 `cch`），`enable_claude_oauth_system_prompt_injection=true` 时仍走原有扩展块。
- 官方客户端判定收紧为四闸（UA + `anthropic-version` + `X-App`/`anthropic-beta` + 非 OpenAI function 形工具；正式 messages 还需身份行/计费块与可解析的 `metadata.user_id`）。
- CRAG 冷启动历史导入（G1）、服务端工具误桥 400（G2）、`crag.timezone`/`crag.locale` 生效（G3）、会话快照 `account_id` 与 handoff `OriginAccountID` 跨账号隔离（G8）。
- 合入后的测试适配：`claude_code_detection_test.go`、`gateway_cli_version_runtime_test.go`、`gateway_billing_header_test.go`、`gateway_request_encoding_test.go` 四个旧断言更新为新语义（网关归因块、四闸校验、Unicode 字节保真前缀允许）。

## 升级说明

- 升级前备份 PostgreSQL、配置与持久化目录（`DATA_DIR/slotkernel/crag/sessions.json`、`ledger.json` 兼容旧格式）。
- 本版本含上游新增迁移 314–322，首次启动会自动执行；如管理员曾自定义 `enable_claude_oauth_system_prompt_injection`，其取值继续生效。
- 记录中的已知预存在失败（与本合并无关、合入前 m0 分支同样失败）：`internal/service` 下 15 个用例（Gemini 流分隔、订阅窗口桥接、若干 OAuth mock 场景等），以及 `internal/handler` 的 2 个用例（`TestCompositePoolMessagesDelegatedReadErrorAfterContent`、`TestUsageUnrestrictedIncludesWeeklyWindowStart`）；CI 中对应步骤如受影响会单独说明。

## 验证

- 后端：`CGO_ENABLED=0 go build ./...` 成功；`go vet -tags unit` 对 `internal/service`、`internal/handler`、`internal/pkg/apicompat` 无输出。
- 单元测试：`internal/pkg/apicompat`、`internal/slotkernel`、`internal/cragkernel`、`internal/adminassistant`、`internal/agenttools`、`internal/setupassistant`、`internal/server` 全量通过；`internal/service` 的 ClaudeCodeValidator / ForwardViaCrag / Crag / GatewayService_AnthropicOAuth / GatewayContextManagement / EnforceCacheControlLimit 及上游新增的 ClaudeOAuth 429/400/safeguard/sticky 回滚用例通过；`internal/handler` 除上述 2 个预存在失败外全部通过。
- 前端：`pnpm@9 install --frozen-lockfile`、`vue-tsc --noEmit`、相关 `vitest`（SettingsView 62 项等）与 `vite build` 通过。
