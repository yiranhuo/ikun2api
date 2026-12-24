# IKUN2api 2.0.12

## CRAG 逐轮原生内核（OAuth 订阅账号）

- 新增 Go 原生 CRAG 内核 `internal/cragkernel`：每轮由独立原生 Claude Code 进程服务，`prompt_spec v1` 模板合成、`native_handoff` 状态机、续接账本（tool_result 绑定 / 防重放 / TTL / 跨账号租户隔离），账本与会话快照落盘持久化，重启后已消费的 tool_use 重放仍 409。
- 槽内核设置新增 `crag` 段（`enabled`、`persona_preset`、`native_tools_mode`、`working_dir`、`caller_system_policy`、`custom_blocks`、`usage_passthrough_presets` 等）；OAuth 账号在 `default_mode=slot` 且 `crag.enabled=true` 时走原生内核。
- 采样与控制参数透传：`temperature`、`top_p`、`top_k`、`tool_choice`、`stop_sequences`、`service_tier` 经 `CLAUDE_CODE_EXTRA_BODY` 下发，不再回退 HTTP；非文本内容、不支持的顶层参数按显式策略回退。
- 多工具批次、真 Claude Code 客户端工具闭环、跨账号续接、三档 `native_tools_mode`（caller / preserve_native / merge_native）。

## 隐藏注入（对第三方调用方）

- 注入与擦除分离：上游仍使用原生 Claude Code 进程；对第三方调用方按 `usage_passthrough_presets` 对响应文本、流式 SSE、thinking 文本做精确擦除，并从 `usage` 中扣减注入 persona 的估算 token（含 cache 桶）；官方 Claude Code 形态请求豁免。
- `zero` 预设身份改为写入 billing header（`prompt=<identity>`），`zero` 只保留调用方 system 与 billing 行。

## 防封与运维

- 每账号设备身份稳定、中性工作目录 `/home/user/work`、出站 wire 漂移观测、计费/限流漂移监控（`service_tier`、`unified-status` 告警）。
- 原生路径（crag 与 M1 槽）响应回写到 `RateLimitService`：429/529 冷却、5h 会话窗、7d 被动用量；M1 槽代理带账号标记。
- 模拟模板灰度：`GET/POST /api/v1/admin/slot-kernel/canary`，按 `accountID % 100` 分桶，任一计费告警自动 trip 并持久化，直到人工 reset。
- 前端 `SlotKernelSettings` 补齐 `crag` 类型；API 契约测试同步当前默认值。

## 升级说明

- 升级前备份 PostgreSQL、配置与持久化目录。
- `crag.enabled=true` 需要网关主机存在真实 Claude Code CLI 2.1.353（`process.cli_path`），并重启一次网关闭让 TelemetryGate 启动；`telemetry.egress_block=true` 时回写与 wire 观测才生效。
- `usage_passthrough_presets` 默认关闭；本版隐藏注入为精确字符串擦除，上游仍收到原生 CC 身份与 Environment 块。
