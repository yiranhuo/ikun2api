# 2.0.15

## 本仓库（yiranhuo/ikun2api）

本次为协议层审计后的兼容性修复版本：修复 OpenAI 兼容入口的参数丢失与错误形状不一致，并收紧官方客户端判定、补齐 OAuth HTTP 回退出站的最小官方身份归因。
- `/v1/chat/completions` 与 `/v1/responses` 不再静默丢弃调用方参数：
  - `stop`（字符串或数组）映射为 Anthropic `stop_sequences`；
  - `top_k` 透传到上游；
  - `parallel_tool_calls: false` 映射为 `tool_choice.disable_parallel_tool_use: true`（`true` 不强制启用并行）；`tool_choice` 为 `none` 时不加该字段。
- `service_tier` 随请求透传到 Anthropic 上游。
- 以上映射对 adaptive 模型（Opus/Sonnet/Haiku 5.5、Fable/Mythos 5.2）同样生效，不再因策略分支提前返回而丢失。
- 新增单元测试覆盖两跳转换与 adaptive 分支。
- 400/413/422 在四个入口统一返回 `invalid_request_error`（此前 chat 标 `server_error`、responses 标 `server_error`、count_tokens 标 `upstream_error`）。
- 429 在 chat/completions 与 responses 入口统一返回 `rate_limit_error` 与可操作的重试文案；上游 `Retry-After`（含 429 响应头或错误体中的字段，上限 300 秒）现在会透传到四个入口的响应头，包括 `/v1/messages` 的 HTTP 回退路径。
- 529 统一返回 HTTP 503 + `overloaded_error`（此前 chat 透传非标准 HTTP 529 + `server_error`、responses 透传 529 + `server_error`、count_tokens 透传 529 + `upstream_error`）。
- 4xx/5xx 透传状态保持原语义：count_tokens 的其它上游错误仍保留上游状态码与 `upstream_error` 类型。
- 对于 OAuth 账号经 HTTP 伪装路径出站的请求（`/v1/chat/completions`、`/v1/responses`、`/v1/messages/count_tokens`，以及 `/v1/messages` 因不支持的字段回退到 HTTP 时），在不启用完整 system prompt 注入开关的默认配置下，也会在隐私过滤之后补齐最小官方身份归因：计费块（`x-anthropic-billing-header: cc_version=<CLI 版本>.<fp>; cc_entrypoint=cli;`）与官方身份句（`You are Claude Code, Anthropic's official CLI for Claude.`）。
- 客户端自带的计费/遥测行仍由隐私过滤剥除；网关写入的归因块对已含计费块或身份句的请求不重复写入（幂等）。
- native passthrough 请求、官方客户端请求（判定通过时）不再被改写；完整 system prompt 注入开关（`enable_claude_oauth_system_prompt_injection`）仍控制是否附加扩展提示与调用方 system 迁移，默认保持关闭。
- 同步更新相关单测，并新增归因块幂等与三种 system 形态（字符串/数组/缺失）的覆盖。
- 原判定对非 messages 路径与 `count_tokens` 仅看 `User-Agent` 即予官方豁免，可被 `claude-cli/x.y.z` 伪造 UA 冒用。现改为四闸：
  1. `User-Agent` 匹配 `claude-cli/x.y.z`；
  2. 协议头齐备（`anthropic-version` 必带，messages 路径另需 `X-App` 与 `anthropic-beta`；非 messages 路径需 `X-App` 或 `anthropic-beta` 之一）；
  3. 工具声明不是 OpenAI function 形（`tools[].type=function` 或 `tool_choice.type=function` 视为第三方）；
  4. messages 路径必须具备官方身份归因（身份句/计费块）与可解析的 `metadata.user_id`；`count_tokens` 二者任一即可；`max_tokens=1` 探测请求按 `metadata.user_id` 判定。
- 已通过服务端验票的 Bridge 请求保持免查身份元数据。
- 网关自身经 CRAG 注入的计费块（`cc_entrypoint=sdk-cli`）仍可被识别为官方形态。
- 影响提示：仅伪造 UA 的第三方客户端不再拿到官方豁免（将被注入官方身份并计入隐藏注入配额），使用官方 CLI/官方 SDK 的客户端不受影响。
- 单元测试：`internal/pkg/apicompat`、`internal/handler`（`-tags unit`）、`internal/service`（`-tags unit`）相关用例通过；新增 `TestCompatFailoverErrorShape`、`TestCountTokensErrorShape`、`TestResponsesToAnthropicRequest_ParallelToolCalls`、`TestResponsesToAnthropicRequest_StopTopKServiceTier`、`TestChatCompletionsToResponses_ForwardsStopTopK`、`TestApplyClaudeCodeOAuthIdentityAttribution_*`、`TestClaudeCodeValidator_*` 扩充用例。
- 实验机 E2E（mock Anthropic 上游，真实 Claude Code 2.1.353 客户端）：参数矩阵（21 项修复前后对照）、400/429/529 × 四入口 × 流式/非流式错误形状、SSE 事件顺序、隐藏注入与计费扣减、429/529 状态写回与恢复、模型漂移与计费告警回归全部通过。
- 升级前备份 PostgreSQL、配置与持久化目录。
- 无新增必填配置；无破坏性 schema 变更。

## 上游（1812095643/ikun2api）

- 邀请返利页将邀请海报和推广文案放到「复制邀请码」旁。新版纸飞机海报展示站点标识、首充优惠、邀请码和二维码，可下载 1200 × 1600 的 PNG 图片。
- 恢复全站聚光灯式新手引导，按可见菜单生成步骤。可以从任意页面开始，或从账户菜单重播。
- 创建和编辑 API 密钥时直接选择厂商、分组并核对可用模型，支持搜索、管理员自定义推荐标签与智能路由。
- 接入助手复用密钥向导，支持按站点配置客户端及通过 CC Switch、Magpie 导入。
- 模型元数据页面支持设置系统默认计费价，保存前需确认。保留渠道、分组已有的独立定价。
- 更新国产及海外模型资料和默认价格，补充长上下文、缓存及部分模型的峰谷计费。国产模型按人民币报价的数值设置美元计费单价，不作汇率换算。
- 千问账号补齐请求透传、上游模型同步和倍率配置。邀请返利区分首充与续充结算。
- 运维中心新增磁盘空间、网络带宽及进出流量统计。缺少采样数据的时段不按零流量处理。
- AI 助理支持在系统设置中启停内置模式，扩充管理工具和工单图片处理能力，独立 Worker 仍可选用。
- 优化邮件模板，使用站点 Logo 和用户昵称，适配明暗主题，保留已有自定义模板。
- 本版含数据库迁移。升级前请备份 PostgreSQL、配置和持久化数据目录；使用 AI 助理的站点请一并保留其本地数据库。
- 使用系统默认价格的站点，请在升级前核对新价及倍率，升级后在「渠道管理 → 模型元数据」确认实际设置。
