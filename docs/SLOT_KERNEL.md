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

## 7. M1 槽内核（P1-01..P1-07，2026-12-23）

包 `backend/internal/slotkernel/`，本阶段**只建内核、不接线**：`GatewayService` 只加 `slotKernel *slotkernel.SlotKernelService` 字段与 `SetSlotKernel` setter，请求路径仍走 M0 的 HTTP 透传。

| 文件 | 内容 |
|---|---|
| `config.go` | `SlotKernelSettings` 全量 schema（enabled / version / profiles / default_mode / modes / http_fallback / process / capacity / telemetry / wire / drift / egress / session / observability / native_passthrough）；`DefaultSlotKernelSettings()`（enabled=false，fail-closed）；`DecodeStrict`（DisallowUnknownFields + 单值）；`ValidateSlotKernelSettings` / `ValidateSlotKernelSettingsStruct`（default_mode∈{slot,http}、`http_fallback.mimic` 必须 false、args 白名单 `processArgFlags`、max_procs 1..16、max_slots 1..4·NumCPU、`telemetry.blocked_paths` 必须含 4 条强制路径、wire.sample_rate∈[0,1]、ring_size 10..1000、required_version `^\d+\.\d+\.\d+$` 等）；`MergeSlotKernelSettings(global, groupOverride, accountOverride)` 三层合并（账号覆盖支持别名 `mode`→`default_mode`、`profile_id`→`version`），返回 `EffectiveSlotConfig{SlotKernelSettings; AccountID; GroupID; Source}`；`SlotKernelResponse{Settings,Revision}`、`ErrRevisionMismatch`。常量 `SettingKeySlotKernelSettings = "slot_kernel_settings"`。 |
| `settings_provider.go` | `SettingStore` 接口 + `DefaultSettingsProvider`：`atomic.Value` 缓存 + `singleflight` + 30s TTL / 5s 错误缓存 / 5s DB 超时，可注入时钟；`Get` / `GetRuntime` / `Set`（带 revision 比较）/ `Invalidate`；DB 出错或落库 JSON 非法时返回默认（disabled）——fail-closed。 |
| `telemetry.go` | `TelemetryOffEnv` 11 键：`CLAUDE_CODE_DISABLE_TELEMETRY=1`、`DISABLE_TELEMETRY=1`、`DO_NOT_TRACK=1`、`CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`、`DISABLE_ERROR_REPORTING=1`、`DISABLE_GROWTHBOOK=1`、`CLAUDE_CODE_DISABLE_GIT_INSTRUCTIONS=1`、`OTEL_SDK_DISABLED=true`、`OTEL_METRICS_EXPORTER=none`、`OTEL_LOGS_EXPORTER=none`、`OTEL_TRACES_EXPORTER=none`；`TelemetryMinimalEnv` 仅 `CLAUDE_CODE_DISABLE_TELEMETRY=1`；profile∈{off,minimal,default}；**禁止键** `IsForbiddenTelemetryKey`：`CLAUDE_CODE_ENABLE_TELEMETRY`、`CLAUDE_CODE_ATTRIBUTION_HEADER`、`CLAUDE_CODE_ENHANCED_TELEMETRY_BETA`、`OTEL_LOG_USER_PROMPTS`、`OTEL_LOG_RAW_API_BODIES`、`OTEL_LOG_SYSTEM_PROMPTS`（`CLAUDE_CODE_DISABLE_SELF_NAMED_CERT_DROP` 不在禁止之列，它是测试夹具用的白名单对照项）。 |
| `capsule.go` | `IdentityCapsule{Version, Headers, TLS, Fingerprint}`、`LoadIdentityCapsule(path)`：`profiles/2.1.353.json` 是占位 `{"_placeholder": true}` → `ErrCapsulePlaceholder`；只读不发送。 |
| `health.go` | `SlotState{cold,starting,ready,busy,degraded,dead}`、迁移表 `validTransitions`（cold→starting→ready↔busy→ready；ready/busy→degraded；任意→dead；dead→starting）、`Slot.Transition`（同态幂等）、`MarkRestart` / `RestartAllowed`（5 分钟内 >5 次不再重启）、`RestartBackoff(backoff, n)`。 |
| `egress.go` | `EgressBinder`：`BindProxy(ctx, accountID)`（`require_bound_proxy=true` 且无代理 → `ErrNoBoundProxy`）、`CheckHealth(ctx, proxyURL)`（TCP + HTTP `CONNECT api.anthropic.com:443` 只握手，2xx 才健康；连续 3 次失败 → `ErrEgressUnhealthy` / degraded）、`HealthSnapshot`、`parseProxyURL`（http/https/socks5/socks5h + userinfo）、`basicAuth`、`tcpProbe`。 |
| `process.go` + `process_unix.go` + `process_other.go` | `BuildSlotEnv(cfg, slotDir, proxyURL, accountID, extra)`：白名单重建（**不用 `os.Environ()` append**）——`HOME`/`CLAUDE_CONFIG_DIR`/`TMPDIR` 指向槽目录、`TZ=UTC`、`TERM=dumb`、`LANG=C.UTF-8`、`PATH` 继承、代理写 `HTTPS_PROXY`/`HTTP_PROXY`/`ALL_PROXY` 大小写两套、叠加 `TelemetryEnv(profile)`、extra 只在白名单且非禁止键时生效、末尾 `SLOT_ACCOUNT_ID`。`StartCcProcess(ctx, cfg, slotDir, proxyURL, opts)`：先 `CheckClaudeVersion`（不符 → `ErrVersionMismatch`）→ `cleanupOrphanSlot`（读 `<slotDir>/slot.pid` 对存活进程组 SIGKILL）→ `buildSlotArgs` → `Setpgid=true` → 三管道 → 写 `slot.pid` → 后台读 stdout 发 `StreamEvent{Seq,Raw,Type,Subtype,SessionID,Result,IsError}` 到 `events`（缓冲 64）→ `done`。参数：`-p --input-format stream-json --output-format stream-json --include-partial-messages --verbose --permission-mode <opts.PermissionMode|bypassPermissions> --session-id <uuid> --model <model>`，`max_procs>1` 追加 `--max-procs N --single-process-subagents`，`tools=none` 追加 `--tools ""`，`debug_file_enabled` 追加 `--debug-file <slotDir>/logs/claude-debug.log`。`Stop(graceful)`：SIGTERM 到进程组等 5s 再 SIGKILL；stderr 进 5MiB 滚动环。`process_other.go` 给 Windows 交叉编译用退化实现。 |
| `service.go` | `SlotKernelService{provider, egress, baseDir, slots, byAccount}`、`NewSlotKernelService`、`SetEgressBinder`、`SlotDir`、`Ensure(ctx, accountID, model, proxyURL)`（disabled → `ErrKernelDisabled`；复用 ready 槽；`BindProxy`；起进程；ready）、`StopAll`、`GetSlot`。 |
| `profiles/2.1.353.json` | 占位 `{"_placeholder": true}`（真 capsule 待 2.1.353 实机抓取后填入）。 |
| 测试 | `config_test.go`（Defaults / UnknownKey / PartialJSONFillsDefaults / UnknownArgs / RequiresBlockedPaths / RangeChecks / TrailingData / Merge）、`settings_provider_test.go`（TTL & Invalidate / ErrorFailClosed / InvalidJSON / Set+Revision / Singleflight 32 并发→1 次 DB）、`telemetry_test.go`、`capsule_test.go`、`health_test.go`、`egress_test.go`、`process_test.go`（`//go:build unix`：EnvWhitelistOnly、StartCcProcess+stream-json 解析、VersionMismatch、Stop 向进程组发 SIGTERM、OrphanCleanupOnStart、ParseStreamEventTolerant；用 fake claude shell 脚本）。 |

Service 侧接线（仅字段/setter，不启请求路径）：`internal/service/slot_kernel_settings.go`（`SetSlotKernelSettingsRaw` / `GetSlotKernelSettingsRaw` / `SlotKernelSettingsProvider()` 单例 / `slotKernelStoreAdapter`）、`internal/service/domain_constants.go` 的 `SettingKeySlotKernelSettings`、`gateway_service.go` 的 `slotKernel` 字段 + `SetSlotKernel`、`setting_service.go` 的 `slotKernelProvider` 字段。

```bash
cd backend
CGO_ENABLED=0 go test ./internal/slotkernel/ -count=1
go vet -tags unit ./internal/slotkernel/
GOOS=windows CGO_ENABLED=0 go build ./internal/slotkernel/
CGO_ENABLED=0 go test -tags unit ./internal/service/ -run 'TestSlotKernelSettingsAdapter|TestGatewayService_SetSlotKernel' -count=1
```

本机实跑：`ok internal/slotkernel 1.90s`（全部包测试）；`go vet` 通过；`GOOS=windows` 交叉编译通过；service 侧 adapter/provider/setter 测试通过；`CGO_ENABLED=0 go build ./...` 通过。

### 7.1 stream-json 事件表（P1-05，43 服务器真 claude 2.1.353 Linux 实测）

命令形状（`backend/internal/slotkernel/testdata/spike.sh`，脚本可重跑）：

```bash
# 43 上：真 claude 2.1.353 Linux 二进制 + 本地 spike_mock.py（假 Messages 端点，无真实 Anthropic 请求）
cd testdata && SLOT_CLAUDE_CLI=/path/to/claude ./spike.sh c1-text-353 --tools none --mock-mode text --permission-mode default
```

stdin 帧：`{"type":"user","message":{"role":"user","content":"<prompt>"}}`（每行一个 JSON）。argv 与 `buildSlotArgs` 同形（`-p --input-format stream-json --output-format stream-json --include-partial-messages --verbose --model claude-opus-4-5 --permission-mode default --session-id <uuid> [--tools ""]`）。**`--permission-mode bypassPermissions` 在 root 下被拒绝**（`--dangerously-skip-permissions cannot be used with root/sudo privileges for security reasons`，exit 1）→ 实跑用 `default`，并在 `BuildSlotEnv`/文档里注明 root 部署需非 root 用户或改权限模式。

stdout 每行一个 JSON 对象（ndjson），`type` 五种：

| `type` / `subtype` | 关键字段 | 说明 |
|---|---|---|
| `system` / `init` | `cwd`, `session_id`, `tools[]`, `mcp_servers[]`, `model`, `permissionMode`, `slash_commands[]`, `terminal_slash_commands[]`, `claude_code_version`, `apiKeySource` | 首行；`--tools ""` 时 `tools=[]`，`--tools default` 时 26 个（Task、Bash、CronCreate、Edit…） |
| `system` / `status` | `status:"requesting"`, `session_id`, `uuid`, `written_at` | 每轮上游请求前一条；并发/多轮时重复 |
| `system` / `permission_denied` | `tool_name`, `tool_use_id`, `message`, `session_id`, `uuid`, `written_at`（另有 `decision_reason_type`） | 本地权限层拒绝某次工具执行；**不是**上游错误 |
| `stream_event` | `event`（标准 Anthropic SSE：`message_start` / `content_block_start` / `content_block_delta` / `content_block_stop` / `message_delta` / `message_stop`）、`session_id`, `parent_tool_use_id`, `uuid`, `ttft_ms`, `thinking_display`, `api_message_id` | 一条上游 SSE 事件一行；`event` 内层就是 Anthropic SSE payload，可直接转回 `event: <type>\ndata: <json>\n\n`（P1-08 映射） |
| `assistant` | `message`（含 `id, content[], model, stop_reason, stop_sequence, usage{…}, context_management`）、`parent_tool_use_id`, `session_id`, `uuid`, `timestamp`, `request_id` | 非增量完整助手消息（与 stream_event 并行出现）；tool_use 块在这里 |
| `user` | `message.content[]`（`tool_result` 块：`type, tool_use_id, is_error, content`）、`tool_result_meta`, `tool_use_result`, `session_id`, `timestamp`, `parent_tool_use_id`, `uuid` | 槽内 CC 自己把工具结果回填给模型时出现；客户端侧不可见（v1 由 CC 本地消化） |
| `result` / `success`（或 `error_*`） | `duration_api_ms`, `stop_reason`, `session_id`, `total_cost_usd`, `usage{input_tokens, cache_creation_input_tokens, cache_read_input_tokens, output_tokens, output_tokens_details{thinking_tokens}, server_tool_use{web_search_requests, web_fetch_requests}, service_tier, cache_creation{ephemeral_1h_input_tokens, ephemeral_5m_input_tokens}, inference_geo, iterations, speed, fallback_credit}`, `modelUsage{<model>:{inputTokens, outputTokens, cacheReadInputTokens, cacheCreationInputTokens, costUSD, contextWindow, maxOutputTokens, thinkingTokens, …}}`, `is_error`, `subtype`, `result`, `num_turns` | 末行；`is_error:false, subtype:"success", result:"ok", num_turns:1`（纯文本） |

上游请求体（槽内 CC 发出的，spike_mock 抓到）：`tools: []`（`--tools ""`）或 12 个（`--tools default`）、`thinking` 存在、`output_config: {"effort": "high"}`、`max_tokens: 32000`、model `claude-opus-4-5`（短名）。stdin 帧里额外带的顶层 `tools:[…]` **不会**进入请求（c9：请求 `tools:[]`）——`--tools` 参数是唯一入口。

夹具（`testdata/streamjson/`，来自 43 实跑 stdout 原样）：`c1_text_blank_tools.ndjson`（`--tools ""` 纯文本）、`c6_tool_use_bash_denied.ndjson`（`--tools default`，上游首轮回 `tool_use Bash` → 本地 `permission_denied` → 二轮文本）、`c7_tool_use_no_such_tool.ndjson`（`--tools ""`，上游回 `tool_use t1` → 本地 `No such tool available` → 二轮文本）。

### 7.2 tools 边界结论（P1-05）

实测（2.1.353 Linux，43 服务器，`/root/m0-verify/spike/out/`）：

| 用例 | arguments | 上游回 | 槽内 CC 行为 | 结论 |
|---|---|---|---|---|
| c1 | `--tools ""` | text | 正常一轮 `result/success` | v1 基线路径 |
| c2 | `--tools default` | text | init 26 tools、请求 12 tools、正常一轮 | 默认工具集会被注入请求体（**改变客户端请求**） |
| c3b | `--tools default` | 每轮 `tool_use t1` | 本地回 `No such tool available: t1` 作 `tool_result` 再请求 → 1008 轮直到 timeout（exit 143） | 未知工具不会透传给客户端 |
| c4 | `--tools default` | `tool_use Bash`（写 `/tmp/...`） | 本地权限层 `permission_denied` 916 次 → 973 轮 timeout；文件未生成 | 工具在槽内 CC 本地执行/被拒，**不**透传 |
| c5 | `--tools ""` | 每轮 `tool_use t1` | 本地 `user.tool_result` `<tool_use_error>Error: No such tool available: t1</tool_use_error>` → 957 轮 timeout | 即使 tools 空，上游返回的 `tool_use` 也被 CC 吞掉 |
| c6 | `--tools default` | 首轮 `tool_use Bash`，之后 text | `system/permission_denied`（"Output redirection to '/tmp/spike-bash-marker' needs approval. The path is outside the working directories for this session (slotDir)"）+ `user.tool_result is_error:true` + 二轮 assistant text → `result/success num_turns:2`；marker 不存在 | auto 模式下 CC 会用带错误的结果继续对话并结束 |
| c7 | `--tools ""` | 首轮 `tool_use t1`，之后 text | `user.tool_result` 报 `No such tool available` → 二轮文本 → success num_turns 2 | tools 空时 tool_use 被替换为错误结果继续 |
| c8 | `--tools default` | `tool_use Bash`（cwd 内 `echo … > spike-local.txt; pwd`） | `permission_denied` `decision_reason_type:"subcommandResults"`：`This Bash command contains multiple operations. The following parts require approval: echo spike-local-ran, pwd`；文件未生成 | 复合命令也被权限层拦 |
| c9 | `--tools ""` + stdin 帧带 `tools:[t1]` | auto `t1`→text | 请求 `tools:[]`（帧里 tools 被忽略） | 仅 `--tools` 参数决定请求工具集 |

**v1 设计边界（写死）**：

1. 槽路径是"自带工具集的完整 CC 代理端"，不是"透传客户端 tools 的壳"。凡是客户端请求里带 `tools` / `tool_choice` / `mcp_servers` 的，**回退 HTTP 透传（native 路径）**，不进槽。
2. 即使客户端不带 tools，如果上游模型返回 `tool_use`（幻觉工具、被注入的工具调用等），槽内 CC 会把它替换成 `No such tool available` / `permission_denied` 的 `tool_result` 并 **继续发下一轮请求**——表现为"自动多轮"。v1 的兜底：`SlotWire` 侧对 `tool_use` 的 stop_reason / `assistant` 中含 `tool_use` 块的情况，要么在 P1-08 映射层把它当作可回传事件（不做本地回填），要么给槽进程设 `max_turns` 上限（P1-09 待办：`--max-turns` 参数白名单补入 `processArgFlags`）。**在 P1-08 决定前，槽路径只开放给纯文本、非工具请求，且运维上需观察 `system/permission_denied` 计数作为告警。**
3. `--tools ""` 是唯一能保证请求 `tools:[]` 的方式；stdin 帧与 `--tools default` 都会被忽略或放大请求工具集。
4. 权限模式：`bypassPermissions` 在 root 下拒启 → 槽进程应以非 root 运行（或用 `default` 并接受工具被拒）。`BuildSlotEnv` 里的槽目录 `HOME` 隔离保证 CC 的本地文件（`.claude.json` 等）不碰宿主。

### 7.3 真 claude 实测（P1-02/P1-05 验收，`real_cli_test.go`）

`internal/slotkernel/real_cli_test.go`（`//go:build unix`，未设 `SLOTKERNEL_REAL_CLI` 时 SKIP）：用 `SlotKernelService.Ensure` 起真 claude 槽进程（默认配置 + `--tools ""`、`--permission-mode default`，`Telemetry.Profile=off`），`Ensure` 返回前已完成 `--version` 校验 + `BuildSlotEnv` 白名单环境 + `--session-id` 生成；`SetExtraEnv` 注入 `ANTHROPIC_BASE_URL`（指向进程内 `httptest` 假 `/v1/messages`，无外网）、`_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL=1`、`ANTHROPIC_AUTH_TOKEN=sk-ant-oat01-mocktoken`、`CLAUDE_CODE_DISABLE_SELF_NAMED_CERT_DROP=1`（后 4 个键需在 `process.env_allow` 中追加，示例见测试）。stdin 发送 `{"type":"user","message":{"role":"user","content":"reply with ok"}}`。断言：收到 `result/success`；假上游收到 1 次 `/v1/messages`；`claudewire.VerifyBody` 报 `billing=true cch_present=true cch_match=true fp3_match=true`；请求 `tools` 为空、`model` 为客户端给的短名。

- macOS 2.1.353（`samples/cc-2.1.353/native/package/claude`，42.7 s 内完成，实测 0.47s）：`slot pid=2796 state=ready`，事件序列 `system/init system/status stream_event×3 assistant stream_event×3 result/success`，wire `billing=true cch_present=true cch_match=true fp3_match=true got=4eab5 want=4eab5`，请求 30692 B，`anthropic-beta` 10 token。
- Linux 2.1.353（43 服务器 `/opt/crag-lab/cc353-linux/package/claude`）：`slot pid=1931419 state=ready`，同型事件序列，wire `billing=true cch_present=true cch_match=true fp3_match=true got=77cd3 want=77cd3`，请求 30553 B。**root 下必须用 `--permission-mode default`**（`bypassPermissions` 被 CLI 拒：`--dangerously-skip-permissions cannot be used with root/sudo privileges for security reasons`）——测试里 `process.args` 显式写 `--permission-mode default`；`buildSlotArgs` 只在缺少该 flag 时补 `bypassPermissions`。
- 结论：槽内核产出的就是真实 CC 2.1.353 的 billing/cch/fp3，逐字节可验；`Telemetry.Profile=off`（11 键）下 CC 正常运行、无异常退出。
- **root 守卫的精确条件和绕过**：2.1.337 源码 `chunk-cjk07f8k.js`（~46852）与 `chunk-rx3yyzh7.js`（~7275 `isRootOutsideDeliberateSandbox`）：`platform !== "win32" && getuid()===0 && IS_SANDBOX !== "1" && !CLAUDE_CODE_BUBBLEWRAP` 时 `bypassPermissions` 直接 `process.exit(1)`。即只在「root 且非自认沙箱」时触发；Docker 镜像 `deploy/docker-entrypoint.sh` 用 `su-exec ikun2api` 降到 uid 1000，正常容器部署不受影响。裸机以 root 跑时给槽进程环境加 `IS_SANDBOX=1` 即可（需把 `IS_SANDBOX` 写进 `process.env_allow`；43 上 Linux 2.1.353 实测：无该变量 exit 1 报错，加上后 `--permission-mode bypassPermissions` 正常跑通 spike，exit 0 / 0.5 s / `result/success`）。代价：CC 内部少数分支会把请求标成 `sandbox` 来源、`passesAntDspEnvGate` 依赖 `IS_SANDBOX`（遥测已全关时无实际影响）。
- 最终验收用 GitHub Actions run `51132706829`（head `86dc071ba`，success）的 artifact `slotkernel-tests-linux-amd64`（zip 6990309 B → 解压 12396679 B，sha256 `1aaafdab783f259ce0014a65a564b26ea14a45765c38cf88e58f71beaa8c0ef8`）；43 服务器上 `./slotkernel-ci.test -test.v` 全 PASS（`TestRealClaudeSlotStreamJSON` 不设 env 时 SKIP），设 `SLOTKERNEL_REAL_CLI=/opt/crag-lab/cc353-linux/package/claude` 单跑 PASS 0.22 s，`wire billing=true cch_present=true cch_match=true fp3_match=true got=24b50 want=24b50`，事件序列 `system/init system/status stream_event×3 assistant stream_event×3 result/success`，请求 30553 B。

### 7.4 已知缺口（M1 阶段）

- `profiles/2.1.353.json` 仍是占位，`LoadIdentityCapsule` 返回 `ErrCapsulePlaceholder`——真 capsule（headers/TLS fingerprint）待 P1-08 从 2.1.353 实机抓取。
- `SlotKernelService.Ensure` 只做"起进程 + 标 ready"，还没有会话复用/租约/排队/容量限制（P1-10 以后）；`GatewayService` 未接 `slotKernel`（请求路径不经过槽）。
- `--max-turns`、`--output-format` 之外的 stream-json 选项未进白名单。
