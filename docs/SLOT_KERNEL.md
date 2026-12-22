# 原生 Claude Code 透传与槽内核（M0）

> 状态：M0 已合入（分支 `m0-native-passthrough`，基于 v2.0.11 / `c9bab1a79`）。
> 依据：Claude Code 2.1.353→2.1.355 抓包与 AOT 逆向结论（见研究仓 `docs/reports/调研报告-CCMax反代遥测全量逆向-2.1.353-20261221.md` §44–§50）。

## 1. 目标

默认路径不再把真实 Claude Code CLI 请求"伪装"成第三方客户端：

1. **默认关闭** OAuth mimic 的 system prompt 注入（`claude_oauth_system_prompt_injection` 默认 `false`）。
2. 新增开关 `native_claude_code_passthrough`（默认 `false`）：对**真实 Claude Code 客户端**（OAuth 账号）开启后，
   网关不再改写 body、不再剥 billing 归因块/身份头、不再重排 `anthropic-beta`、不再打指纹头，
   只做必要的账号鉴权与头覆盖。
3. 保真度入口校验（entranceStrict 等）与 thinking/缓存等"修复"类改写对 native 请求全部旁路。

## 2. 开关

| 键 | 默认 | 说明 |
|---|---|---|
| `native_claude_code_passthrough` | `false` | 原生 Claude Code 透传。仅对 `PlatformAnthropic` 且 OAuth/SetupToken 账号生效，且请求须被识别为真实 CC 客户端 |
| `claude_oauth_system_prompt_injection` | `false`（M0 前为 `true`） | OAuth 非 CC 请求的 mimic system 注入（3-block）；本 M0 起默认关闭 |
| `gateway_fidelity_settings.enabled` | 未改动 | native 请求一律不进入保真度改写/入口校验 |

### 2.1 客户端识别（`NativeClaudePassthroughEnabled`）

按顺序判定，任一命中即视为真实 CC：

1. `IsClaudeCodeClient(ctx)`（入站 CLI 请求上下文）
2. `isClaudeCodeClient(User-Agent, metadata.user_id)`：UA 前缀 `claude-cli/<x.y.z>`（大小写不敏感）
3. `metadata.user_id` 非空 且 body 的 `system` 里含 billing 归因块（`x-anthropic-billing-header` + `cc_entrypoint=`）

前置条件：开关开启、`account != nil`、`account.Platform == PlatformAnthropic`、`account.IsOAuth()`（OAuth 或 SetupToken）。

### 2.2 模型映射对 native 的影响

- `mappingSource == "prefix"`（短名 → 带日期全名，如 `claude-opus-4-5` → `claude-opus-4-5-20251101`）：**不**关闭 native。
- `mappingSource == "account"` / `"vertex"`（真正改了模型名）：关闭本次请求的 native（`ctx` 标志翻回 `false`），回到旧路径（隐私过滤等）。

## 3. 代码位置

| 文件 | 变更 |
|---|---|
| `backend/internal/pkg/ctxkey/ctxkey.go` | 新增 `NativeClaudePassthrough Key = "ctx_native_claude_passthrough"` |
| `backend/internal/service/claude_native_passthrough.go` | 新增：`NativeClaudePassthroughEnabled(ctx, c, account, parsed, body, settingEnabled) bool`；入口层 `SkipClaudePrivacyIngressForNativeClaudeCode(c, body, settingEnabled) bool` |
| `backend/internal/handler/gateway_handler.go` (`Messages`) | 入口 `SanitizeClaudePrivacySafeguards` 前先判 `SkipClaudePrivacyIngressForNativeClaudeCode`：开关开 + 请求带真 CC 特征（UA `claude-cli/X.Y.Z` + 可解析 `metadata.user_id`，或 `metadata.user_id` 非空 + `system` 带 billing 归因块）时跳过入口辅助脱敏，避免把 `diagnostics.previous_message_id:null` 删成 `diagnostics:{}`（43 实测 49111 → 49085 字节不一致） |
| `backend/internal/service/gateway_forward.go` | Forward 头部计算 `nativePass` 并写 ctx；native 时跳过 fidelity 改写、beta policy、`prepareClaudeToolText`、mimic、dateline、`enforceCacheControlLimit`、TTL1h 注入、全部 thinking/缓存预过滤、`forceUpstreamStream`；模型映射后用 `mappingSource` 决定是否翻回 |
| `backend/internal/service/gateway_upstream_request.go` | `buildUpstreamRequest` 顶部读 `nativePass`：跳过 `sanitizeClaudePrivacyBody`、`stripDeferredToolCacheControl`、compaction/thinkingBinding 仿真、指纹/Metadata 解算、beta 重算与裁剪；头改为整头复制（剔除 hop-by-hop、`authorization`、`x-api-key`，保留原始键名大小写）；跳过 `ApplyFingerprint`、`filterSonnet55ToolsetBetaHeader`；隐私头过滤走 `sanitizeClaudePrivacyHeadersForAccountMode(..., nativePass)`；debug 快照加 `native_passthrough` |
| `backend/internal/service/claude_privacy.go` | 新增 `isHopByHopHeader`、`sanitizeClaudePrivacyHeadersForAccountMode(headers, account, native)`（native=true 直接放行；旧签名转调 false） |
| `backend/internal/service/gateway_service.go` | `allowedHeaders` 增补 `x-claude-1p-request-class`、`x-claude-code-wiggly-dove`、`x-claude-code-sandy-plover`（旧路径仍由 `isClaudePrivacyBlockedHeader` 硬封） |
| `backend/internal/pkg/claude/constants.go` | 新增 `SlotKernelTargetVersion = "2.1.353"`（不动 `CLICurrentVersion`、`DefaultProfileVersion`） |
| `backend/internal/claudewire/` | 新增：billing / cch / fp3 校验器（P0-07），与实测抓包 420 份逐字节对拍 |
| 设置链路 | `settings_view.go`、`domain_constants.go`、`setting_parse.go`、`setting_update.go`、`setting_gateway_runtime.go`、`handler/dto/settings.go`、`handler/admin/setting_handler*.go`、`frontend` 5 文件 |

## 4. 验收（DoD）

```bash
cd backend
CGO_ENABLED=0 go build ./...
CGO_ENABLED=0 go test -tags unit ./internal/claudewire/ -count=1
CGO_ENABLED=0 go test -tags unit ./internal/service/ \
  -run 'TestNativePassthrough|TestNativeClaudePassthroughEnabledGateTable|TestSanitizeClaudePrivacyHeadersForAccountModeNative' -count=1
../scripts/compare-test-baseline.sh          # 对比 scripts/test-baseline.txt（15 个预存 FAIL）
```

- `internal/claudewire` 15 个测试全 PASS；全量抓包对拍与独立 Python 实现一致（420 份 / 410 带 cch / 410 命中 / 0 mismatch）。
- `TestNativePassthrough_KeepsBillingIdentityBetaAndBodyBytes`：native 开 → body 字节相等、billing 块/`previous_message_id`/deferred `cache_control`/身份头/`anthropic-beta` 原样；账号鉴权头被替换；客户端 `x-api-key`、hop-by-hop 头被剔除。
- `TestNativePassthrough_OffKeepsLegacyPrivacyBehavior`：native 关 → 旧行为（billing 块与头被剥、deferred `cache_control` 被删、body 被改写）。
- 43 服务器隔离实例实测（mock TLS 上游，2.1.353 sdk-cli 真实抓包 replay）：开关 off → 上游收到伪造 UA `claude-cli/2.1.299 (external, cli)`、无 billing、body 48799 B；开关 on → UA `claude-cli/2.1.353 (external, sdk-cli)`、billing/身份头/anthropic-beta/大小写原样、authorization 换为账号 token、body 与客户端抓包字节相等（49111 B）。
- 基线比对无新增 FAIL。`scripts/test-baseline.txt` 16 项 = 15 项预存失败 + `TestOpenAIForwardRetriesTransportConnectionResetBeforeResponseHeaders`（时间相关 flaky：仅 `turn_id` UUIDv7 时间戳差 1ms，已在基线 commit `c9bab1a79` 独立 worktree 复现 FAIL；`TestOpenAIForwardRetriesConnectionResetBeforeOutputOnSameAccount` 同样 flaky，时过时不过）。

### 4.1 native 路径下的 `safeguards` 取舍

真实 Claude Code 在某些入口（实测 2.1.354 `local-agent`）会在 body 顶层带 `safeguards`（本地权限判断上下文：cwd、home、git state、rule roots 等）。旧路径在入口整块丢弃；native 开启后入口不再改写，`safeguards` 会随请求原样发往上游——这与客户端直连 Anthropic 时发出的内容一致，但不再满足旧路径"入口无条件剥离"的口径。关闭 native 开关即恢复剥离。审计/计费记录也使用入口处理后的同一份 body。

## 4.2 43 服务器实测记录（2026-12-22）

- 被测二进制：GitHub Actions run `51080931852`（head `f18fb7319`，all steps success）的 artifact `ikun2api-linux-amd64`，解包 207282602 B，sha256 `a9444d4f8984454d8ca0a5609958c723c6cfe9e038c229683532ddd2461eafdf`；服务器 `root@43.131.251.155` 上 `/root/m0-verify/ikun2api` 哈希与之一致。
- 隔离环境：`/root/m0-verify/`，独立库 `ikun2api_m0verify`（容器 ikun2api-postgres），redis db6，实例监听 `127.0.0.1:18095`，mock 上游 `127.0.0.1:18901` + TLS mock 代理 `127.0.0.1:18910`（不带任何真实 Anthropic 请求）；admin（隔离库内完成 compliance ack）、group 2 `m0-verify-anthropic`、OAuth 账号 1 `m0-mock-oauth`（`custom_base_url=http://127.0.0.1:18901`，access/refresh token 均为 mock 值）、API key id 1。
- replay 输入：`body353.raw`（2.1.353 `sdk-cli` 真实抓包，49111 B，sha256 `9420d33ac67c7ea836b6122fe93553c34fbaf4c63b70900e4b79b43c68b8a955`；billing 行 `cc_version=2.1.353.05d; cc_entrypoint=sdk-cli; cch=16eb6; cc_prompt_id=…; cc_turn_origin=sdk`，`diagnostics.previous_message_id=null`）与 `headers353.json`（26 头）。
- `native_claude_code_passthrough=false`（off 状态，`seq 7`）：上游收到 body 48799 B，sha256 `6171f5f7374b814f74f2cc1cbbda33a340678dda593dc1ad0b55fa47d5d0c8db`；相对原抓包 8 处差异：`diagnostics.previous_message_id` 被删、`system` 4 块→3 块（billing 块被剥、第二块被重塑并加 `cache_control.effective scope`、第三块 `scope` 被删）、`messages[1].content[0].text` 的 environment 段被改写；HTTP 头被改成伪造 UA `claude-cli/2.1.299 (external, cli)`、`anthropic-beta` 14 token（`oauth-2025-04-20` 被插入）、缺 `x-claude-code-prompt-id` / `x-claude-code-sandy-plover`、`x-stainless-*` 被重写、`x-app` 与 `x-claude-code-session-id` 仍在。
- `native_claude_code_passthrough=true`（on 状态，`seq 8`）：上游收到 body 49111 B，sha256 `9420d33ac67c7ea836b6122fe93553c34fbaf4c63b70900e4b79b43c68b8a955`，与客户端抓包**字节相等**（`cmp` 无差异，语义 diff 0 处）；25 个上游头中 24 个与客户端原头逐字节相同（唯一变化是 `authorization` 换为账号 mock token，客户端 `x-api-key` 不出现在上游），`x-stainless-os: MacOS` / `arm64` / `v26.12.1` 原样、`anthropic-beta` 13 token 原样、`x-claude-1p-request-class: main`、`x-claude-code-sandy-plover: []`、`x-claude-code-prompt-id`、`x-app: cli` 均在。
- 证据副本（工作区 `evidence/m0-verify-43-20261222/`）：`client_body353.raw`、`on_body.raw`、`off_body.raw`、`headers353.json`、`upstream_headers_off_on.json`。
- 备注：`/root/m0-verify` 的 `data/`、旧二进制（`ikun2api.prev`）与 mock 进程保留在服务器上供复查；验证完成后可 `kill $(cat server.pid)` 并删除 `/root/m0-verify` 与 `ikun2api_m0verify` 库。

## 5. 已知缺口 / 后续

- **P0-01b**：`gateway_count_tokens.go` 的 `buildCountTokensRequest` 未接入 native（count_tokens / Vertex 分支留待 M1）。
- **P0-05b**：2.1.353 Linux 抓包样本未入库（仅 macOS / Linux 混合的历史抓包），`internal/claudewire` 的 fp3 对照中有 3 份旧样本 fp3 不匹配（已记录为已知）。
- **M1+**：真实 CC 进程槽内核（`-p --input-format stream-json --output-format stream-json`），配置键 `slot_kernel_settings`；CRAG 不启用（授权不开放，版本上限 2.1.348）。
- 三标签 `cc_exact_input` / `cc_expect_cached` / `cc_sidecar` 仅在 SDK/控制平面选项对象存在时出现，普通 HTTP 透传不会伪造它们。

## 6. 回滚

- 面板把 `native_claude_code_passthrough` 置 `false` 即回到旧路径（mimic system 注入仍默认关；如需完全恢复 M0 前的 mimic 行为，同时把 `claude_oauth_system_prompt_injection` 置 `true`）。
- 代码层回滚：`git revert <m0 merge commit>`，无 DB 迁移、无新表。
