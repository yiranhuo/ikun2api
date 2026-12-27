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
- 槽内核（SDK MCP 桥）本地覆盖：`cd backend && CGO_ENABLED=0 go test -tags unit ./internal/slotkernel/ ./internal/service/ -run 'TestForwardViaSlot|TestMCP|TestSlotKernel' -count=1`（`internal/service` 的测试文件带 `//go:build unit`，不加 `-tags unit` 编译失败：`undefined: resetGatewayFidelityCacheForTest` 等）。本机实跑两包 `ok`：slotkernel 5 个 `TestMCP*`，service 28 个 PASS（`TestForwardViaSlot_*` 7 个 + 正则顺带匹配的 `TestMCPOAuth*` 19 个 + `TestSlotKernelSettingsAdapter` 2 个）。43 真机复验以 CI 产出的 `slotkernel-tests-linux-amd64` 为准（见 §7.3 / §10.1）。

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
| `capsule.go` | **已在 v3.0.10 §5 清理中删除**（连同 `capsule_test.go` 与 `profiles/2.1.353.json` 占位文件）：`IdentityCapsule`/`LoadIdentityCapsule` 从未接线，槽路径不加载 identity capsule；真实 2.1.353 头/TLS 指纹由 `internal/pkg/claude` 的 profile 常量与 `internal/pkg/tlsfingerprint` 的抓包样本承担（G9）。 |
| `health.go` | `SlotState{cold,starting,ready,busy,degraded,dead}`、迁移表 `validTransitions`（cold→starting→ready↔busy→ready；ready/busy→degraded；任意→dead；dead→starting）、`Slot.Transition`（同态幂等）、`MarkRestart` / `RestartAllowed`（5 分钟内 >5 次不再重启）、`RestartBackoff(backoff, n)`；`(*Slot).MCP()` 懒初始化 SDK MCP 桥状态（跨租约存活，见 §7.4）。 |
| `egress.go` | `EgressBinder`：`BindProxy(ctx, accountID)`（`require_bound_proxy=true` 且无代理 → `ErrNoBoundProxy`）、`CheckHealth(ctx, proxyURL)`（TCP + HTTP `CONNECT api.anthropic.com:443` 只握手，2xx 才健康；连续 3 次失败 → `ErrEgressUnhealthy` / degraded）、`HealthSnapshot`、`parseProxyURL`（http/https/socks5/socks5h + userinfo）、`basicAuth`、`tcpProbe`。 |
| `process.go` + `process_unix.go` + `process_other.go` | `BuildSlotEnv(cfg, slotDir, proxyURL, accountID, extra)`：白名单重建（**不用 `os.Environ()` append**）——`HOME`/`CLAUDE_CONFIG_DIR`/`TMPDIR` 指向槽目录、`TZ=UTC`、`TERM=dumb`、`LANG=C.UTF-8`、`PATH` 继承、代理写 `HTTPS_PROXY`/`HTTP_PROXY`/`ALL_PROXY` 大小写两套、叠加 `TelemetryEnv(profile)`、extra 只在白名单且非禁止键时生效、末尾 `SLOT_ACCOUNT_ID`；基础 env map 里固定注入 `CLAUDE_AGENT_SDK_MCP_NO_PREFIX=1`（不经 `env_allow`），SDK MCP 桥下工具名保持客户端原名。`StartCcProcess(ctx, cfg, slotDir, proxyURL, opts)`：先 `CheckClaudeVersion`（不符 → `ErrVersionMismatch`）→ `cleanupOrphanSlot`（读 `<slotDir>/slot.pid` 对存活进程组 SIGKILL）→ `buildSlotArgs` → `Setpgid=true` → 三管道 → 写 `slot.pid` → 后台读 stdout 发 `StreamEvent{Seq,Raw,Type,Subtype,SessionID,Result,IsError}` 到 `events`（缓冲 64）→ `done`。参数：`-p --input-format stream-json --output-format stream-json --include-partial-messages --verbose --permission-mode <opts.PermissionMode|bypassPermissions> --session-id <uuid> --model <model>`，`max_procs>1` 追加 `--max-procs N --single-process-subagents`，`tools=none` 追加 `--tools ""`，`debug_file_enabled` 追加 `--debug-file <slotDir>/logs/claude-debug.log`。`Stop(graceful)`：SIGTERM 到进程组等 5s 再 SIGKILL；stderr 进 5MiB 滚动环。`process_other.go` 给 Windows 交叉编译用退化实现。 |
| `service.go` | `SlotKernelService{provider, egress, baseDir, slots, byAccount}`、`NewSlotKernelService`、`SetEgressBinder`、`SlotDir`、`Ensure(ctx, accountID, model, proxyURL)`（disabled → `ErrKernelDisabled`；复用 ready 槽；`BindProxy`；起进程；ready）、`StopAll`（逐槽 `MCP().Reset()`）、`GetSlot`。 |
| `profiles/2.1.353.json` | **已删除**（v3.0.10 §5）：原为 `{"_placeholder": true}` 占位，未被任何运行路径加载。 |
| 测试 | `config_test.go`（Defaults / UnknownKey / PartialJSONFillsDefaults / UnknownArgs / RequiresBlockedPaths / RangeChecks / TrailingData / Merge）、`settings_provider_test.go`（TTL & Invalidate / ErrorFailClosed / InvalidJSON / Set+Revision / Singleflight 32 并发→1 次 DB）、`telemetry_test.go`、`health_test.go`、`egress_test.go`、`process_test.go`（`//go:build unix`：EnvWhitelistOnly、StartCcProcess+stream-json 解析、VersionMismatch、Stop 向进程组发 SIGTERM、OrphanCleanupOnStart、ParseStreamEventTolerant；用 fake claude shell 脚本）。 |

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

stdout 每行一个 JSON 对象（ndjson），`type` 除下表五种外还有 SDK MCP 桥的 `control_request`（CLI→gateway，§7.4）：

| `type` / `subtype` | 关键字段 | 说明 |
|---|---|---|
| `system` / `init` | `cwd`, `session_id`, `tools[]`, `mcp_servers[]`, `model`, `permissionMode`, `slash_commands[]`, `terminal_slash_commands[]`, `claude_code_version`, `apiKeySource` | 首行；`--tools ""` 时 `tools=[]`，`--tools default` 时 26 个（Task、Bash、CronCreate、Edit…） |
| `system` / `status` | `status:"requesting"`, `session_id`, `uuid`, `written_at` | 每轮上游请求前一条；并发/多轮时重复 |
| `system` / `permission_denied` | `tool_name`, `tool_use_id`, `message`, `session_id`, `uuid`, `written_at`（另有 `decision_reason_type`） | 本地权限层拒绝某次工具执行；**不是**上游错误 |
| `stream_event` | `event`（标准 Anthropic SSE：`message_start` / `content_block_start` / `content_block_delta` / `content_block_stop` / `message_delta` / `message_stop`）、`session_id`, `parent_tool_use_id`, `uuid`, `ttft_ms`, `thinking_display`, `api_message_id` | 一条上游 SSE 事件一行；`event` 内层就是 Anthropic SSE payload，可直接转回 `event: <type>\ndata: <json>\n\n`（P1-08 映射） |
| `assistant` | `message`（含 `id, content[], model, stop_reason, stop_sequence, usage{…}, context_management`）、`parent_tool_use_id`, `session_id`, `uuid`, `timestamp`, `request_id` | 非增量完整助手消息（与 stream_event 并行出现）；tool_use 块在这里 |
| `user` | `message.content[]`（`tool_result` 块：`type, tool_use_id, is_error, content`）、`tool_result_meta`, `tool_use_result`, `session_id`, `timestamp`, `parent_tool_use_id`, `uuid` | 槽内 CC 消化工具结果时产生的内部事件（SDK MCP 桥下 `tools/call` 的答复走 `control_response`，见 §7.4）；`Bridge` 对 `user` 不输出 SSE |
| `result` / `success`（或 `error_*`） | `duration_api_ms`, `stop_reason`, `session_id`, `total_cost_usd`, `usage{input_tokens, cache_creation_input_tokens, cache_read_input_tokens, output_tokens, output_tokens_details{thinking_tokens}, server_tool_use{web_search_requests, web_fetch_requests}, service_tier, cache_creation{ephemeral_1h_input_tokens, ephemeral_5m_input_tokens}, inference_geo, iterations, speed, fallback_credit}`, `modelUsage{<model>:{inputTokens, outputTokens, cacheReadInputTokens, cacheCreationInputTokens, costUSD, contextWindow, maxOutputTokens, thinkingTokens, …}}`, `is_error`, `subtype`, `result`, `num_turns` | 末行；`is_error:false, subtype:"success", result:"ok", num_turns:1`（纯文本） |
| `control_request` | `request_id`, `request{subtype, server_name, message, tool_name, input}` | CLI→gateway 控制请求（SDK MCP 桥）：`mcp_message`（`message` 是 JSON-RPC 2.0 信封：initialize / notifications/initialized / tools/list / tools/call）、`can_use_tool`（权限放行）；见 §7.4 |

SDK MCP 桥的 `control_response` 是网关写回槽进程 stdin 的答复帧（`control_response{response:{subtype:"success"/"error", request_id, response:{mcp_response:{jsonrpc, id, result/error}}}}`），不来自 stdout。

上游请求体（槽内 CC 发出的，spike_mock 抓到）：`tools: []`（`--tools ""`）或 12 个（`--tools default`）、`thinking` 存在、`output_config: {"effort": "high"}`、`max_tokens: 32000`、model `claude-opus-4-5`（短名）。stdin 帧里额外带的顶层 `tools:[…]` **不会**进入请求（c9：请求 `tools:[]`）——`--tools` 参数是唯一入口（P1-05 裸 stream-json 结论；SDK MCP 桥改走 initialize 的 `sdkMcpServers`，见 §7.4）。

夹具（`testdata/streamjson/`，来自 43 实跑 stdout 原样）：`c1_text_blank_tools.ndjson`（`--tools ""` 纯文本）、`c6_tool_use_bash_denied.ndjson`（`--tools default`，上游首轮回 `tool_use Bash` → 本地 `permission_denied` → 二轮文本）、`c7_tool_use_no_such_tool.ndjson`（`--tools ""`，上游回 `tool_use t1` → 本地 `No such tool available` → 二轮文本）。

### 7.2 tools 边界结论（P1-05 实测，已被 SDK MCP 桥取代）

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

**v1 设计边界（已被 SDK MCP 桥取代）**：

以上 c1–c9 是 P1-05 用裸 stream-json user 帧 + `--tools ""` / `--tools default` 得到的 spike 结论，当时槽路径被写死为「纯文本、非工具请求」：带 `tools` / `tool_choice` / `mcp_servers` 的请求回退 HTTP（native 路径）；上游回 `tool_use` 时由 CC 本地回填 `No such tool available` / `permission_denied` 的 `tool_result` 并自动多轮，靠 `--max-turns`（P1-09）兜底；`--tools ""` 是唯一能保证请求 `tools:[]` 的方式。

SDK MCP 桥落地后（commit `304f26735`，见 §7.4）这些边界不再成立：`--tools ""` 只关 CLI 内置工具，客户端 `tools` 经 initialize 的 `sdkMcpServers:["client"]` 交给 CC，`tool_use` 回传给客户端、`tool_result` 由网关用 `control_response` 答复。现在仍跳过槽路径的只剩不可桥接的请求（见 §8.2）。

仍然成立的约束：权限模式 `bypassPermissions` 在 root 下拒启 → 槽进程应以非 root 运行（或用 `default` 并接受工具被拒；裸机 root 可加 `IS_SANDBOX=1`，见 §7.3）。`BuildSlotEnv` 里的槽目录 `HOME` 隔离保证 CC 的本地文件（`.claude.json` 等）不碰宿主。

### 7.3 真 claude 实测（P1-02/P1-05 验收，`real_cli_test.go`）

`internal/slotkernel/real_cli_test.go`（`//go:build unix`，未设 `SLOTKERNEL_REAL_CLI` 时 SKIP）：用 `SlotKernelService.Ensure` 起真 claude 槽进程（默认配置 + `--tools ""`、`--permission-mode default`，`Telemetry.Profile=off`），`Ensure` 返回前已完成 `--version` 校验 + `BuildSlotEnv` 白名单环境 + `--session-id` 生成；`SetExtraEnv` 注入 `ANTHROPIC_BASE_URL`（指向进程内 `httptest` 假 `/v1/messages`，无外网）、`_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL=1`、`ANTHROPIC_AUTH_TOKEN=sk-ant-oat01-mocktoken`、`CLAUDE_CODE_DISABLE_SELF_NAMED_CERT_DROP=1`（后 4 个键需在 `process.env_allow` 中追加，示例见测试）。stdin 发送 `{"type":"user","message":{"role":"user","content":"reply with ok"}}`。断言：收到 `result/success`；假上游收到 1 次 `/v1/messages`；`claudewire.VerifyBody` 报 `billing=true cch_present=true cch_match=true fp3_match=true`；请求 `tools` 为空、`model` 为客户端给的短名（该用例走裸 stream-json 单轮，不涉及 SDK MCP 桥；桥的覆盖见 §7.4 与 §4 的本地测试行）。

- macOS 2.1.353（`samples/cc-2.1.353/native/package/claude`，42.7 s 内完成，实测 0.47s）：`slot pid=2796 state=ready`，事件序列 `system/init system/status stream_event×3 assistant stream_event×3 result/success`，wire `billing=true cch_present=true cch_match=true fp3_match=true got=4eab5 want=4eab5`，请求 30692 B，`anthropic-beta` 10 token。
- Linux 2.1.353（43 服务器 `/opt/crag-lab/cc353-linux/package/claude`）：`slot pid=1931419 state=ready`，同型事件序列，wire `billing=true cch_present=true cch_match=true fp3_match=true got=77cd3 want=77cd3`，请求 30553 B。**root 下必须用 `--permission-mode default`**（`bypassPermissions` 被 CLI 拒：`--dangerously-skip-permissions cannot be used with root/sudo privileges for security reasons`）——测试里 `process.args` 显式写 `--permission-mode default`；`buildSlotArgs` 只在缺少该 flag 时补 `bypassPermissions`。
- 结论：槽内核产出的就是真实 CC 2.1.353 的 billing/cch/fp3，逐字节可验；`Telemetry.Profile=off`（11 键）下 CC 正常运行、无异常退出。
- **root 守卫的精确条件和绕过**：2.1.337 源码 `chunk-cjk07f8k.js`（~46852）与 `chunk-rx3yyzh7.js`（~7275 `isRootOutsideDeliberateSandbox`）：`platform !== "win32" && getuid()===0 && IS_SANDBOX !== "1" && !CLAUDE_CODE_BUBBLEWRAP` 时 `bypassPermissions` 直接 `process.exit(1)`。即只在「root 且非自认沙箱」时触发；Docker 镜像 `deploy/docker-entrypoint.sh` 用 `su-exec ikun2api` 降到 uid 1000，正常容器部署不受影响。裸机以 root 跑时给槽进程环境加 `IS_SANDBOX=1` 即可（需把 `IS_SANDBOX` 写进 `process.env_allow`；43 上 Linux 2.1.353 实测：无该变量 exit 1 报错，加上后 `--permission-mode bypassPermissions` 正常跑通 spike，exit 0 / 0.5 s / `result/success`）。代价：CC 内部少数分支会把请求标成 `sandbox` 来源、`passesAntDspEnvGate` 依赖 `IS_SANDBOX`（遥测已全关时无实际影响）。
- 最终验收用 GitHub Actions run `51132706829`（head `86dc071ba`，success）的 artifact `slotkernel-tests-linux-amd64`（zip 6990309 B → 解压 12396679 B，sha256 `1aaafdab783f259ce0014a65a564b26ea14a45765c38cf88e58f71beaa8c0ef8`）；43 服务器上 `./slotkernel-ci.test -test.v` 全 PASS（`TestRealClaudeSlotStreamJSON` 不设 env 时 SKIP），设 `SLOTKERNEL_REAL_CLI=/opt/crag-lab/cc353-linux/package/claude` 单跑 PASS 0.22 s，`wire billing=true cch_present=true cch_match=true fp3_match=true got=24b50 want=24b50`，事件序列 `system/init system/status stream_event×3 assistant stream_event×3 result/success`，请求 30553 B。

### 7.4 SDK MCP 桥（全功能，P1-16，commit `304f26735`）

`internal/slotkernel/mcp.go` 把槽路径从「纯文本」扩展为「带 tools/system/thinking/tool_result 的完整 Anthropic 请求」，走真 CC 的官方 SDK MCP 通道。

**原理**
- 槽进程仍以 `--tools ""` 启动（`buildSlotArgs`，只关 CLI 内置工具）；客户端请求的 `tools` 由网关在 initialize control_request 里以 `sdkMcpServers:["client"]` + `sdkMcpServerConfigs:{"client":{"timeout":600000}}`（`slotMCPToolTimeoutMS=600000`）声明，CLI 随后通过 `control_request{subtype:"mcp_message", server_name:"client"}` 发 `tools/list`、`tools/call` 回来。
- 客户端 `system` 块经 initialize 的 `systemPrompt` 数组传入（字符串或 text 块数组，丢弃 `x-anthropic-billing-header:` 开头的行），`appendSystemPrompt` 为空串。
- 槽进程环境固定注入 `CLAUDE_AGENT_SDK_MCP_NO_PREFIX=1`（`BuildSlotEnv` 基础 env map，不经 `env_allow`），工具名保持客户端原名，不加 `mcp__client__` 前缀。
- `ParseSlotTurn(body)` 产出 `SlotTurn{SessionID, Text, HasText, ToolResults []SlotToolResult, SystemBlocks []string, Tools []MCPTool, ThinkingType, ThinkingMax *int, Model, Hash}`：`MCPTool{Name, Description, InputSchema}`（空/`null` 的 `input_schema` 补 `{"type":"object"}`，空名跳过，`tools` 非数组报 `slotkernel: unsupported for slot v1: tools`）；`tool_choice`、`mcp_servers`、`stop_sequences` 等其它字段被忽略。`SlotToolResult{ToolUseID, Content, IsError}`，`content` 由 `flattenToolResultContent` 压平（字符串原样；块数组里 text 块取 `text`、非 text 块写 `(non-text content)`，以 `\n` 连接）。
- `Hash = turnHash`：`{system, tools, model}` 的 JSON 做 sha256 取前 16 字节 hex。

**帧序（gateway ↔ CLI）**
1. gateway → CLI：`control_request{request_id:"slot-init-<16hex>", request:{subtype:"initialize", hooks:{}, sdkMcpServers:["client"], sdkMcpServerConfigs:{"client":{"timeout":600000}}, systemPrompt:[…], appendSystemPrompt:""}}`（`BuildInitializeFrame`，request_id 由 `NewControlRequestID("init")` 生成）。
2. CLI → gateway：`control_request{subtype:"mcp_message", server_name:"client", message:{jsonrpc:"2.0", id, method, params}}`，method 依次为 `initialize`、`notifications/initialized`、`tools/list`、`tools/call`；网关逐条回 `control_response{response:{subtype:"success", request_id, response:{mcp_response:{jsonrpc:"2.0", id, result}}}}`（`HandleControlRequest` + `mcpReplyFrame`）。`initialize` 回 `protocolVersion:"2025-11-25"`、`capabilities:{tools:{listChanged:false}}`、`serverInfo:{name:"client", version:"1.0.0"}`；`notifications/initialized` 回空对象；`tools/list` 回 `{tools: SlotMCP.ToolList()}`；未知 method 回 JSON-RPC error `-32601` `method not found: <method>`；未知控制 subtype 回 control_response error `unsupported control request: <subtype>`。`can_use_tool` 直接放行：`control_response` success `{behavior:"allow", updatedInput: 回显 req.Input（空/null → {}）}`。JSON-RPC `id` 以 `json.RawMessage` 原样透传（避免 >2^53 的大整数被 float64 改写）。
3. `tools/call` 不在同一 HTTP 响应里等结果：CLI 先把本轮 SSE 输出完（`message_stop`，assistant 消息里带 `tool_use` 块），然后才发 `tools/call`。网关在 `HandleControlRequest` 里解 `params{name, arguments, _meta["claudecode/toolUseId"]}`：缺 `_meta["claudecode/toolUseId"]` 直接回 JSON-RPC error `-32602` `missing _meta["claudecode/toolUseId"]`；否则登记 `PendingCall{ControlRequestID, JSONRPCID, ToolUseID, ToolName, Arguments}`（`SlotMCP.AddPending`，挂在 `Slot` 上跨租约存活），本轮循环退出、HTTP 响应结束并 `Release` 租约（进程保留，不杀）。
4. 客户端下一次带 `tool_result` 的 `/v1/messages` 到达：`forwardViaSlot` 先遍历 `mcp.Pending()`，`turn.ToolResultFor(p.ToolUseID)` 命中 → `MCPToolCallReply`（`mcp_response.result = {content:[{type:"text", text: r.Content}], isError: r.IsError}`）；未命中 → `MCPToolCallErrorReply(p, -32000, "missing tool result for "+p.ToolUseID)`（`mcp_response.error = {code, message}`）；两种都 `DropPending`。随后按需发文本 user 帧（`turn.HasText` 时 `BuildUserFrame(sessionID, text, nil)`；`tool_result` 不塞 user 帧）。若本轮请求已带该 `toolUseId` 的结果（同请求内完成调用），事件循环里立刻 `MCPToolCallReply` 回写，不挂起。

**thinking**
- `thinking.type=="enabled"` → `set_max_thinking_tokens{max_thinking_tokens: budget}`（`budget_tokens` 缺或 ≤0 用默认 `31999`，`BuildSetThinkingFrame`，request_id 由 `NewControlRequestID("think")` 生成）。
- `disabled` → `max_thinking_tokens:0`。
- `adaptive` / 未指定 → 复位帧 `set_max_thinking_tokens{max_thinking_tokens:null}`（`BuildResetThinkingFrame`）。
- 值只在变化时下发：`SlotMCP.ThinkingKey()` 记上一轮的 `""`（未设）/`"0"`/`"<n>"`，与 `turn.ThinkingKey()` 不同才发设置帧或复位帧（`ThinkingMax==nil` 时 `BuildSetThinkingFrame` 返回 nil 不发），然后 `SetThinkingKey`。

**initialize 重发与状态复位**
- `SlotMCP` 记 `initHash`；只有 `turn.Hash`（`system+tools+model` 指纹）与 `InitializedHash()` 不同才重发 initialize 并 `MarkInitialized(hash, tools)`。同一进程第二次 initialize 不会重新应用 `systemPrompt`，所以 `trySlotForward` 看到已有槽 `InitializedHash()!="" && != turn.Hash && !HasPending()` 时先 `SlotAction(ctx, existing.ID, "stop")` 再租新进程。
- `Slot.MCP().Reset()`（清 initialized / initHash / tools / thinkingKey / pending）发生在：`Lease.Recycle()`、`SlotAction("stop")`（`restart` 先 stop）、`TryLease` 丢弃 stale 槽（模型或客户端会话变化）；`SlotKernelService.StopAll()` 也逐槽 Reset。
- 会话亲和：`TryLease` 复用 ready 槽要求 `sameModel && slotClientSession[id] == req.ClientSessionID`（`ClientSessionID` 取自 `metadata.user_id` 的 session_id，取不到为空串）；模型或客户端会话变了 → 旧槽 Stop + `MCP().Reset()` + Dead，再冷启新进程。

**边界（仍回退 HTTP 的情况，见 §8.2）**
- `ParseSlotTurn` 报错分两类：错误文本含 `invalid request body` / `not a JSON object` / `request has no messages` → `trySlotForward` 写 400 `invalid_request_error`（`slot kernel: …`）且 `handled=true`；其余（非文本内容块 image 等 `non_text_content`、最后一条不是 user 的 `slotkernel: last message role must be "user"`、`tools` 非数组 `slotkernel: unsupported for slot v1: tools`）→ 静默回退 HTTP 原路径。
- 纯 `tool_result` 且槽上没有 pending（网关重启/换槽后 `MCP().HasPending()` 为 false）→ `trySlotForward` `lease.Release()` 后回退 HTTP。
- 构帧失败 → `Recycle` + 502 `api_error` / `slot_bridge_error`；一帧都没组出来（无 pending 可答复、无需 initialize、无 thinking 变化、无文本）→ `Release` + 400 `slot kernel: nothing to send for this request`；事件循环结束 `!gotAny && !awaitingClient` → 502 `slot_crashed`。

**非流式聚合（`BridgeAggregate` / `NonStreamingResponse`）**
- `BridgeAggregate{Text strings.Builder; ToolUses []BridgeToolUse}`、`BridgeToolUse{ID, Name, Input json.RawMessage}`；`AggregateCollect` 从 `assistant` 行收 `text`（`\n` 连接）与 `tool_use` 块（按 id 去重，`input` 空/null → `{}`），`result` 行覆盖 usage / `stop_reason` / `is_error`，`stream_event` / `user` 忽略。
- `NonStreamingResponse(model)` 输出 Anthropic message：`content` 先 text 块（`len(ToolUses)==0 || text != ""` 时才加），再按序 `{type:"tool_use", id, name, input}`；`stop_reason` 缺省时有 `ToolUses` → `tool_use`，否则 `end_turn`；`text` 为空回落 `ResultText`。
- 流式侧 `Bridge` 仍只把 `stream_event` 内层事件原样写成 SSE（`tool_use` 内容块随 CLI 的 SSE 到达），`assistant` 行不写 SSE。
- `SlotIncompatibleReason` / `AnthropicBodyToStdinFrames` 仍保留在 `bridge.go`，但网关请求路径已不调用（仅测试/压测用）。

### 7.5 已知缺口（M1 阶段）

- ~~`profiles/2.1.353.json` 仍是占位~~ —— **v3.0.10 §5：占位 capsule 与 `capsule.go` 已整体删除**（从未接线）；真实头/TLS 指纹走 `internal/pkg/claude` profile 常量与 `internal/pkg/tlsfingerprint` 抓包样本。
- `SlotKernelService.Ensure` 只做"起进程 + 标 ready"，还没有会话复用/租约/排队/容量限制（P1-10 以后）；`GatewayService` 未接 `slotKernel`（请求路径不经过槽）。
- `--max-turns`、`--output-format` 之外的 stream-json 选项未进白名单。

---

## 8. M2 请求通路（P1-08..P1-15，2026-12-23）

槽内核从「能起进程」走到「真接流量的可选通路」。开关仍是 `slot_kernel_settings.enabled`（默认 false）+ `native_claude_code_passthrough` 正交；`native_claude_code_passthrough` 是 HTTP 层透传，`slot_kernel_settings` 是进程内原生 CC 槽。

### 8.1 文件与职责

| 文件 | 职责 |
|---|---|
| `internal/slotkernel/mcp.go` | SDK MCP 桥（§7.4）：`ParseSlotTurn` 解析 `SlotTurn`（system/tools/thinking/tool_result）、`turnHash`/`ThinkingKey`；构帧 `BuildInitializeFrame` / `BuildSetThinkingFrame` / `BuildResetThinkingFrame` / `BuildUserFrame`；`HandleControlRequest`（`can_use_tool` 放行、`mcp_message` 的 initialize/notifications/initialized/tools/list/tools/call）、`MCPToolCallReply` / `MCPToolCallErrorReply`、`PendingCall`；`SlotMCP`（挂 `Slot` 跨租约存活的状态：`InitializedHash` / `MarkInitialized` / `ToolList` / `ThinkingKey` / `SetThinkingKey` / `Pending` / `HasPending` / `AddPending` / `DropPending` / `Reset`）；`ParseControlRequest`、`NewControlRequestID` |
| `internal/slotkernel/bridge.go` | `Bridge(ev, w, state)` 把槽进程事件转 SSE（只透传 `stream_event` 内层事件）；`AggregateCollect` + `BridgeAggregate{Text, ToolUses []BridgeToolUse}` 收集 `assistant` 行的 text 与 `tool_use` 块；`(state).NonStreamingResponse(model)` 聚合非流式 JSON（含 `tool_use` 内容块，缺省 `stop_reason=tool_use`）；`SlotResultError`；`SlotIncompatibleReason(body)` / `AnthropicBodyToStdinFrames` 为 v1 遗留，网关请求路径已不调用（仅测试/压测用） |
| `internal/slotkernel/sse.go` | `SSEWriter` / `FormatSSE` / `WriteSSETo`（多行 data 逐行 `data: ` 前缀） |
| `internal/slotkernel/lease.go` | `TryLease(ctx, LeaseRequest)` 非阻塞取租约：复用同账号 ready 槽（要求同模型且同 `ClientSessionID`，否则旧槽 Stop + `MCP().Reset()` 后冷启新进程）/ 容量检查 / 会话 resume / 遥测闸门代理；`Lease{Slot, SendFrames, Events, Done, PID, Release, Recycle, RecordSession}`（`Recycle` → `Slot.MCP().Reset()`）；`HasCapacity`、`ListSlots`、`SlotAction(drain/stop/start/restart)`（`stop`/`restart` 会 `MCP().Reset()`） |
| `internal/slotkernel/session_store.go` | `SessionStore` 接口（`Upsert` / `FindActive` / `PruneExcess`）+ `MemorySessionStore`；Postgres 实现在 `internal/service/slot_kernel_wiring.go` |
| `internal/slotkernel/gate.go` | 遥测硬闸 `TelemetryGate`：blocked_hosts → CONNECT 403；放行的 host 用本地 CA 现场签叶证书做 TLS MITM，按 `blocked_paths` 本地 200 短路；`CAPath()`、`BlockedSnapshot()` |
| `internal/slotkernel/drift.go` | `ClassifyWireSample` / `WireSample` / `DriftRing` / `DriftAnalyzer`（Score/Alert/Summarize） |
| `internal/slotkernel/metrics.go` | 自建 Prometheus 文本注册表 `Metrics`（Inc/Add/Set/Value/Render/RenderAlertsYAML） |
| ~~`internal/slotkernel/crag.go`~~ | **已在 v3.0.10 §5 清理中删除**（从未接线的 `CragAdapter` 占位接口，`ErrCragNotAvailable` 一并移除）；等价能力由 `internal/cragkernel`（§11）提供。 |
| `internal/service/gateway_slot_forward.go` | `trySlotForward`（`ParseSlotTurn` 解析：`isSlotTurnInvalidBody` 的错误写 400，其余不可桥接错误回退 HTTP；指纹变化时停旧槽 → `TryLease`（含 `ClientSessionID` 会话亲和）→ 错误/回退决策（纯 tool_result 且无 pending 回退 HTTP）→ `forwardViaSlot`）；`forwardViaSlot`（组帧顺序：答复 `mcp.Pending()` 的 tool_result → 指纹变化才 initialize → thinking 变化才 set/reset → 有文本才发 user 帧；事件循环处理 `control_request`，`tools/call` 登记 pending 后结束本轮 HTTP 响应并 `Release` 租约；SSE 或非流式写响应，收集 usage，返回 `ForwardResult`）；`slotUsageFromState`；`slotErrorStatus`；`slotAccountOverride`；`slotClientSessionID`；`recordSlotWireSample` |
| `internal/service/slot_kernel_wiring.go` | `ProvideSlotKernelService`：DATA_DIR/slotkernel、PG SessionStore、遥测闸门启动与注入 |
| `backend/migrations/314_slot_kernel_tables.sql` | `slot_sessions`、`slot_kernel_config_revisions` |

### 8.2 请求路径（`GatewayService.Forward` 开头，nativePass 计算之后）

```
if s.slotKernel != nil {
    if handled, slotRes, slotErr := s.trySlotForward(ctx, c, account, parsed); handled {
        return slotRes, slotErr
    }
}
```

跳过槽路径的条件（回退 HTTP 原路径）：kernel 未注入/设置禁用/`default_mode=="http"`/账号非 OAuth/非 Anthropic/`Account.Extra["slot_kernel_mode"]=="http"` 或账号覆盖 `slot_kernel` JSON 的 `mode/default_mode` 为 http；以及 `ParseSlotTurn(body)` 报错且不属于非法请求时（非文本内容块如 image 等 `non_text_content`、最后一条非 user 的 `slotkernel: last message role must be "user"`、`tools` 非数组的 `slotkernel: unsupported for slot v1: tools`）静默回退 HTTP；纯 `tool_result` 且槽上无 pending 调用时 `Release` 后回退 HTTP。

`tools` / `tool_choice` / `mcp_servers` / `thinking` / 自定义 `system` / `stop_sequences` 等不再跳过槽路径（SDK MCP 桥，§7.4）：`tools`、`system`、`thinking` 经控制帧下发，`tool_choice`、`mcp_servers`、`stop_sequences` 等字段被忽略。

`ParseSlotTurn` 报非法请求（错误文本含 `invalid request body` / `not a JSON object` / `request has no messages`，`isSlotTurnInvalidBody`）时写 400 `invalid_request_error`（`writeAnthropicError`，`slot kernel: …`）并 `handled=true`；其他不可桥接错误静默回退 HTTP。

### 8.3 错误映射（P1-13）

| 条件 | HTTP | 类型 / code | Retry-After |
|---|---|---|---|
| `ErrNoCapacity`、`ErrSlotDraining`、排队超时 | 503 | `overloaded_error` / `slot_busy`（`slot_busy_timeout`） | 5 s |
| `ErrNoBoundProxy` | 503 | `api_error` / `slot_no_proxy` | 30 s |
| `ErrEgressUnhealthy` | 503 | `api_error` / `slot_egress_degraded` | 30 s |
| kernel 关闭 | 503 | `api_error` / `slot_disabled` | — |
| 进程崩溃/无事件 | 502 | `api_error` / `slot_crashed` | — |
| 槽心跳/请求超时 | 504 | `api_error` / `slot_timeout` | — |
| CC `result.is_error`（429/529） | 透传 `APIErrorStatus`（缺省 502） | `api_error` | — |

`http_fallback.on`（默认 `[no_capacity, slot_busy_timeout]`）含对应原因且 `enabled=true` 时，不回 503 而是回退到 HTTP 透传/上游分支。

客户端断连（ctx.Done）→ `lease.Release()`（中断本次 stdin，不杀进程）；超时 → `lease.Recycle()`（进程回收，下次重建）。

### 8.4 调度与账号级路由（P1-10 / P1-14）

- `gateway_scheduling.go` 的 `filterAccountsBySchedulingThreshold` 先问 `candidateHasSlotCapacity(ctx, account)`：kernel 启用且账号为 Anthropic OAuth、且 `http_fallback.enabled=false` 时调用 `HasCapacity(ctx, account.ID, override)`，满则跳过该账号。
- `Account.Extra["slot_kernel"]` 可写 JSON 覆盖（`{"mode":"http"}` / `{"default_mode":"http"}` / `{"mode":"slot","profile_id":"2.1.353"}` 等）；`slotAccountOverride` 读取，`MergeSlotKernelSettings` 按别名归并。
- 槽路径不写 `recordSlotWireSample`；HTTP 分支在 `buildUpstreamRequest` 成功后按 `wire.capture_enabled` + `sample_rate` 采样 `$wire`。

### 8.5 会话续聊（P1-12）

`TryLease` 读 `sessionSvc := s.sessionStore()`：`ResumeEnabled=true` 且 `ClientSessionID` 非空时 `FindActive(accountID, clientSessionID)` 命中 → 以 `ResumeSessionID` 起 `--resume <claude_session_id>`；`RecordSession` 在 result 后 `Upsert`；`PruneExcess(maxResumeChains)` 由 `session.State` 配置控制迁移 314 已建表。`slot_sessions` 唯一键 `(account_id, claude_session_id)`，按 `(account_id, state)` 建索引。

### 8.6 遥测硬闸（P2-05，提前落地于 M2）

`SlotKernelService` 构造时若 `enabled && telemetry.egress_block` → `NewTelemetryGate(settings)`（`egress.go` 同文件 `gate.go`）→ `gate.Start()` 拿本地 `http://127.0.0.1:<port>` → `SetTelemetryGate(gate, url)`；`TryLease` 在 `EgressBlock` 时把 `boundProxy` 强制改写为闸门地址（优先于账号代理），并把 `gate.CAPath()` 写入 `NODE_EXTRA_CA_CERTS`/`SSL_CERT_FILE`，追加 `CLAUDE_CODE_DISABLE_SELF_NAMED_CERT_DROP=1` 到 env 白名单。闸门行为：`blocked_hosts`（statsig.anthropic.com、sentry.io、cdn.growthbook.io、http-intake.logs.us5.datadoghq.com）→ CONNECT 403；`blocked_paths`（`/api/event_logging/v2/batch`、`/api/eval/`、`/api/claude_code/metrics`、`/api/claude_code/organizations/metrics_enabled`、`/api/directory/`）→ 200 `{}`（metrics_enabled → `{"metrics_logging_enabled":true}`），上游零请求。测试：`telemetry_gate_test.go` `TestTelemetryHardGate_NoLeak`（真 fake cli 走 curl -x 代理打 4 个路径 + 负对照直连打 `/api/eval/sdk-control` 确证上游可达）、`gate_mitm_test.go` `TestTelemetryGate_MITMBlocksHTTPSPaths`（HTTPS 路径拦截 + 普通 `/v1/messages` 透传）。

---

## 9. M3 配置管理与 M4 可观测（P2-01..P2-14，2026-12-23）

### 9.1 配置存储与乐观锁（P2-01）

- 存到既有 settings 表，键 `slot_kernel_settings`（`SettingKeySlotKernelSettings`）；版本号 = 该行的 `updated_at.UnixNano()`（`SettingService.GetSlotKernelSettingsRaw/SetSlotKernelSettingsRaw` 已带 `expectedRevision` 比对）。
- `SlotKernelHandler`（`internal/handler/admin/slot_kernel_handler.go`，`RequireAdmin` 用 `businessReportAdminID`）：PUT 时带 `if_match`，过期返回 409 + `metadata.code=REVISION_CONFLICT`；成功后 `recordRevision` 把 `(revision, sha256, yaml_snapshot, actor)` 写入 `slot_kernel_config_revisions`，只保留最近 50 条。
- 写设置后 `provider.Invalidate()`，缓存立即失效（30s TTL）。
- 审计：变更走既有 admin 审计中间件（`setting` 域路由已挂 `auditLog`）。

### 9.2 管理 REST（`/api/v1/admin/slot-kernel`）

路由在 `internal/server/routes/admin_slot_kernel.go`，由 `RegisterAdminRoutes` 在 `registerAdminComplianceRoutes` 之后调用，整组 `h.Admin.SlotKernel.RequireAdmin`。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/overview` | `{enabled, version, pinned_version, pin_percent, slots_total, slots_by_state, drift_score, drift_alert, requests_total, restarts_total, telemetry_blocked_total, telemetry_blocked[]}` |
| GET | `/settings` | `{settings, revision}`；无配置时返回默认值 + revision 0 |
| PUT | `/settings` | body `{settings, if_match}`；校验失败 400，版本冲突 409 |
| GET | `/config?format=yaml\|json` | `{format, yaml, revision}`（默认 yaml） |
| POST | `/config/apply` | body `{yaml, dry_run, if_match}` → `{valid, diff[], applied, revision, settings}`；`diff` 形如 `~ capacity.max_slots`；非法配置返回 200 `{valid:false, error}` |
| POST | `/rollback` | body `{revision}` → 从 `slot_kernel_config_revisions` 取快照写回，返回 `{settings, revision}` |
| GET | `/slots` | `{slots:[{id, account_id, state, pid, restarts, last_active, proxy_bound, model, leased}]}` |
| POST | `/slots/:id/:action` | action ∈ start/stop/restart/drain |
| GET | `/wire?sample=N` | 最近 N 条（1..200）采样：`{at, account_id, model, has_billing, cch_present, cch_match, fp3_match, beta_set, header_names[], reasons[]}`——**只有头名，不含头值/正文** |
| GET | `/telemetry/blocked` | `{total, entries:[{host, path, count, last_at}]}` |
| POST | `/probe` | 必须 `{"i_have_quota":true}`（否则 400 `PROBE_QUOTA_NOT_ACKNOWLEDGED`）；kernel 禁用 503；只检查 `HasCapacity(0)`，不发真实请求、不刷配额 |
| GET | `/versions` | `{current, pinned, percent, profiles[]}` |
| POST | `/versions/pin` | body `{version, percent}`；`Percent ∈ [0,100]`、版本形如 `^\d+\.\d+\.\d+$`；`SlotKernelVersionForAccount` 按 `accountID%100 < percent` 命中 pin |

### 9.3 YAML 导入/导出（P2-03）

`JSONToYAML` 用 `gopkg.in/yaml.v3` 保序转换；`ApplyConfig` 里 `slotKernelYAMLToJSON` → `slotKernelConfigDiff(old, new)` 走 `slotKernelNormalize`（`json.Number` → float64）后递归比较，产出 `~ path` / `+ path` / `- path`；`dry_run=true` 只返回 diff 不落库。无损性单测见 `TestSlotKernelHandler_ConfigYAMLApplyDryRunAndDiff`（默认值 → 应用 → 读回）。

### 9.4 管理页（P2-04）

`frontend/src/views/admin/SlotKernelView.vue` + `frontend/src/api/admin/slotKernel.ts` + i18n `admin/slotKernel`（zh/en），路由 `/admin/slot-kernel`（name `SlotKernel`），菜单 `AppSidebar.vue` / `menuPages.ts`。单测 `src/views/admin/__tests__/SlotKernelView.spec.ts` 8 个用例；`pnpm exec vue-tsc -b`、`pnpm run build`、`pnpm run check:i18n` 均通过（`pnpm run lint:check` 全仓有 516 条既有 error，新增文件 eslint 通过）。

### 9.5 版本 pin 与升级检查（P2-06）

`slot_kernel_pin` 设置键（`SettingKeySlotKernelPin`，`{version, percent}`），`SlotKernelVersionForAccount(ctx, accountID, current)`；**v3.0.10 §5 已接线**：`slotkernel.SlotKernelService.PinnedVersionForAccount` 在 `cragkernel.Kernel.Submit` 按 `accountID%100 < percent` 选版本（命中即克隆 settings 换 `Version`，随后 `runTurn` 校验安装的 CLI 版本，不符 fail-closed），管理端 `POST /versions/pin` 与前端“版本灰度”面板均已接通；`DefaultSlotKernelSettings().Version` 仍 2.1.353，`claude.SlotKernelTargetVersion` 同值。升级检查清单：`claude --version` → 生成新的 `profiles/<ver>.json` capsule（当前仍是 `{"_placeholder": true}`，`LoadIdentityCapsule` 会返回 `ErrCapsulePlaceholder`）→ 用 `claudewire.VerifyBody` 对 2.1.353 抓包复核 → `--help` 检查 `--resume/--session-id/--debug-file/--include-partial-messages/--input-format/--output-format/--tools/--permission-mode/--max-procs` 仍存在 → AOT 池标签差分（`experiments/cc353-static/aot_records.py`）。

### 9.6 Drift 与指标（P2-08 / P2-09）

- `recordSlotWireSample`（`gateway_slot_forward.go`）：HTTP 分支 `buildUpstreamRequest` 成功后按 `wire.capture_enabled` + `wire.sample_rate` 采样 → 小写头名、解析 `anthropic-beta` 值 → `SlotKernelService.WireSampleFromBody`（`claudewire.VerifyBody` + `ComputeBetaSetHash`）→ `DriftRing`（`ring_size`）；`DriftAnalyzer{Threshold: drift_alert_threshold}` 评分（`!HasBilling || !CCHMatch` = +3；`HasBilling && !FP3Match` = +2；其它原因 +1）。
- `Metrics{prefix}`：`slotkernel_slots{state}`、`slotkernel_requests_total{outcome}`、`slotkernel_wire_drift_score`、`slotkernel_telemetry_blocked_total{host,path}`、`slotkernel_restarts_total`、`slotkernel_egress_checks_total{outcome}`、`slotkernel_queue_timeouts_total`；`Render()` 输出 Prometheus 文本；`RenderAlertsYAML(threshold)` 输出 5 条告警规则（重启突发、wire 漂移、遥测拦截突发、出口失败率、排队超时率）。
- `SlotKernelService` 暴露 `Metrics()`、`WireSnapshot(n)`、`DriftStatus()`、`BlockedSnapshot()`、`ListSlots()` 供管理端读。

### 9.7 ~~CragAdapter（P2-11）~~ → 已删除（v3.0.10 §5）

原 `internal/slotkernel/crag.go` 的 `SlotBackend` / `CragAdapter{StartFn}` / `ErrCragNotAvailable` 占位从未被任何请求路径调用，**已整体删除**。CRAG（逐轮原生 CC 内核）由 `internal/cragkernel` 实现并在 `service/gateway_crag_forward.go` 的 `tryCragForward` 接线（`crag.enabled=true` 开启，见 §11）；槽内核（M1）只走进程内真 CC：`--tools ""` 关 CLI 内置工具，客户端 tools/system/thinking 经 SDK MCP 桥（§7.4）交给真 CC。

### 9.8 并发压测（P1-15）

`scripts/slot_loadtest.sh`（`chmod +x`）：`CGO_ENABLED=0 go test ./internal/slotkernel/ -run TestLoad_10Slots -count=1 -timeout 90m -v`；默认 10 s 假 claude：`requests=251891 failures=0 error_rate=0.0000%`，10 槽并发无僵尸 pid 文件；`SLOTKERNEL_LOAD_SECONDS=3600` 做 1 h；`SLOTKERNEL_CLI_PATH` + `SLOTKERNEL_EXTRA_ENV` 用真 claude 跑。验收线：错误率 <0.5%，goroutine 不泄漏，`slot/*/slot.pid` 不残留。

### 9.9 安全评审要点（P2-14）

- `/wire` 只回 `header_names`（小写头名去重排序）与 `beta_set` 的 sha256 前 12 位，**绝不返回头值、body、token**。
- `/telemetry/blocked` 只回 host/path/count/last_at。
- 槽目录 `0700`（`MkdirAll(slotDir, 0o700)`），pidfile `0600` 只含 `{pid, session_id, started_at}`，不含任何 token。
- 槽进程 env 走 `BuildSlotEnv` 白名单重建，绝不 `os.Environ()` 追加；`IsForbiddenTelemetryKey` 拒绝任何 `CLAUDE_CODE_ENABLE_TELEMETRY`/`CLAUDE_CODE_ATTRIBUTION_HEADER` 等。
- 旧 mimic 路径：`claude_oauth_system_prompt_injection` 自 M0 起默认 false，`native_claude_code_passthrough` 默认 false；两者都不启用时请求走原 HTTP 路径，行为与基线一致。
- 闸门本地 CA 私钥只存在内存，证书 PEM 写临时目录 `0600`；闸门只监听 `127.0.0.1:0`。

### 9.10 已知边界（M2–M4 收尾时仍未做）

- 槽路径可接 tools/system/thinking/tool_result（SDK MCP 桥，§7.4）；仍回退 HTTP 的只有不可桥接请求：非文本内容块（image 等）、最后一条非 user、`tools` 非数组（`ParseSlotTurn` 报错且非非法请求），以及纯 `tool_result` 而槽上无 pending 调用（见 §8.2）。
- `--max-turns` 未进默认参数白名单（`processArgFlags` 已放行，未默认启用）。
- CRAG（P2-15）未做：授权链不开放。
- 43 服务器磁盘 ≈1.7 GB 空闲，完整 1 h 压测与真 claude 多槽压测需换盘或只跑短时版。

## 10. 43 服务器实测（2026-12-23，M2–M4）

环境：root@43.131.251.155（x86_64，2 vCPU / 3.7 GB，磁盘 98% 用），隔离实例 `/root/m0-verify`（DB `ikun2api_m0verify`，端口 127.0.0.1:18095），CI 产物 sha256 `3c49f7a5…`（run 51231061617，commit 94065abae）换入 `/root/m0-verify/ikun2api` 后启动。

### 10.1 槽内核测试二进制（CI artifact `slotkernel-tests-linux-amd64`）

- 本节及 §10.2–§10.4 是 SDK MCP 桥（commit `304f26735`，2026-12-23 23:42）之前的 43 实测记录（槽路径当时仅纯文本）。SDK MCP 桥的本地覆盖：`CGO_ENABLED=0 go test -tags unit ./internal/slotkernel/ ./internal/service/ -run 'TestForwardViaSlot|TestMCP|TestSlotKernel' -count=1`（`internal/slotkernel/mcp_test.go` 覆盖 `ParseSlotTurn` / initialize / set/reset thinking / user 帧 / `HandleControlRequest` / `MCPToolCallReply` / `ErrorReply` / `SlotMCP` 状态 / `BridgeAggregate` tool_use；`internal/service/gateway_slot_forward_test.go` 的 `TestForwardViaSlot_ToolsRequestGoesThroughSlot`、`TestForwardViaSlot_MCPToolCallRoundTrip` 等 7 个 `TestForwardViaSlot_*` 覆盖网关组帧与两轮 tool_result 往返）。43 真机复验以 CI 产出的 `slotkernel-tests-linux-amd64` 为准，本文尚未记录该轮数据。
- 直接把 CI 产物拷到 43 跑全量：两类失败都暴露了「测试二进制不依赖 cwd」的问题，已修并推 `a0c597d77`：
  - `bridge_test.go` 原来 `os.Open("testdata/streamjson/...")` → 改成 `//go:embed testdata/streamjson/*.ndjson` 打进测试二进制（`streamjsonFixtures` + `loadFixtureEvents` 从 embed.FS 读）。
  - `TestLoad_10Slots` 固定 10 槽，但 `ValidateSlotKernelSettingsStruct` 的 `max_slots` 上限是 `runtime.NumCPU()*4`；43 只有 2 核 → 上限 8 → 10 槽的 settings 被拒、回落 disabled。改成 `slotsN = min(10, NumCPU*4)`，并加 `firstErr` 日志方便下次一眼看到根因。
- 修复后 43 上全量 `slotkernel.test` PASS（含 `TestLoad_10Slots`：slots=8、10 s、83894 请求、0 失败、0.0000% 错误率、goroutine 2→2、无 pid 残留）。
- `TestRealClaudeSlotStreamJSON`（`SLOTKERNEL_REAL_CLI=/opt/crag-lab/cc353-linux/package/claude`）PASS 0.22 s：`billing=true cch_present=true cch_match=true fp3_match=true got=c83c7 want=c83c7 reasons=[]`，事件序列 `system/init → system/status → stream_event×3 → assistant → stream_event×3 → result/success`，请求 30553 B / 10 个 anthropic-beta token，model 为短名 `claude-opus-4-5`。

### 10.2 真 CC 槽进程端到端（HTTP `/v1/messages` → slotkernel → 真 claude 2.1.353 → mock 上游）

配置：`enabled=true`、`cli_path=/opt/crag-lab/cc353-linux/package/claude`、`args=[-p --input-format stream-json --output-format stream-json --include-partial-messages --verbose --permission-mode default]`、`max_procs=1`、`capacity.max_slots=2`、`telemetry.egress_block=true`、`egress.require_bound_proxy=false`、`http_fallback.enabled` 默认 true 但 `on` 列表只含 `no_capacity/slot_busy_timeout`。

| 请求 | 结果 |
|---|---|
| `POST /v1/messages` stream=true（UA `claude-cli/2.1.353 (external, cli)`，model `claude-opus-4-5`） | HTTP 200，SSE 五事件（`message_start` → `content_block_start` → `content_block_delta:"ok"` → `content_block_stop` → `message_stop`），mock 上游记录 +1（`/v1/messages?beta=true`，30502 B，tools=0） |
| 同上 stream=false | HTTP 200 `application/json`，`content:[{text:"ok"}]`，`usage.input_tokens=12 output_tokens=3`，mock 上游记录 +1（30783 B） |
| 两轮抓包用 `claudewire.VerifyBody` 复核 | stream: `HasBilling=true CCHMatch=true FP3Match=true got=9ff93 want=9ff93`；non-stream: `HasBilling=true CCHMatch=true FP3Match=true got=7942a want=7942a`；捕获里的 billing 为 `cc_version=2.1.353.bc4; cc_entrypoint=sdk-cli; cch=<5hex>`（真 claude 自己生成，网关没有代签） |

排障记录：
- 首次端到端 401 `OAuth access token is invalid`：账号 `m0-mock-oauth` 的 `extra.custom_base_url_enabled` 被别处改回 `false` 且 `custom_base_url` 丢失 → 槽进程 `slotExtraEnv` 回落到 `https://api.anthropic.com` 并带 mock token 打真 Anthropic。恢复 extra 后**要 `POST /slots/acct-1/stop` 让旧槽进程重建**（槽进程的 env 是冷启时定的，改账号 extra 不会热更新已经 ready 的进程）。
- `POST /slots/acct-1/stop` 返回 200 后 `GET /slots` 为空，下一次请求冷启新进程（pid 2434515，restarts=1），随即两项端到端通过。
- 43 上 `run-m0.sh` 启动日志出现 `claude_code_version_synced 2.1.356→2.1.357`、openai_codex `0.179.0→0.180.0`：这是服务自身后台同步版本，与本槽内核 `version 2.1.353` 无关（槽内核版本只用于校验/漂移参考）。

### 10.3 管理面（隔离库 + `compliance/accept` 之后）

| 调用 | 结果 |
|---|---|
| `GET /slot-kernel/overview` | 200：`enabled/slots_total/slots_by_state/drift_score/drift_alert/requests_total/restarts_total/telemetry_blocked_total/revision` 齐全 |
| `PUT /slot-kernel/settings`（合法 settings + 当前 `if_match`） | 200，新 revision；用同一旧 `if_match` 重放 → **409 `REVISION_CONFLICT`**（PG 路径已实测）；未知键 → 400 |
| `GET /slot-kernel/config?format=yaml` | 200，`format=yaml`，完整配置 YAML + `revision` |
| `POST /slot-kernel/probe {}` | 400 `PROBE_QUOTA_NOT_ACKNOWLEDGED`（未带 `i_have_quota`） |
| `POST /slot-kernel/probe {"i_have_quota":true}` | 200 `{ok:true, message:"slot kernel enabled; capacity available (no request sent by probe)"}`（当前实现只查容量，不发请求） |
| `GET /slot-kernel/slots` | 200，`acct-1` 字段完整（state/pid/restarts/model/leased/proxy_bound） |
| `GET /slot-kernel/wire?sample=5` | 200；**槽路径请求不写 wire 采样**（采样只在 HTTP 分支 `buildUpstreamRequest` 里，`wire` 采样=0 条） |
| `GET /slot-kernel/telemetry/blocked` | 200 `{total:0, entries:[]}`（该轮真 claude 槽未发起被拦路径） |
| `GET /slot-kernel/versions` | 200 `{current:"2.1.353", pinned:"", percent:0, profiles:[...]}` |
| `GET /slot-kernel/metrics` / `?format=alerts` | 新增（commit `acb35eb7c`）：Prometheus 文本（`slotkernel_requests_total{outcome=...}` 等）+ 5 条告警规则 YAML；每次槽请求按 ok/error/timeout/canceled 记数。43 实测（artifact `85b233ac…`）：一轮非流式槽请求后 `GET /metrics` 返回 `slotkernel_requests_total{outcome="ok"} 1` 与 `slotkernel_slots{state="busy"} 1`；`?format=alerts` 返回 5 条规则（SlotKernelRestartsBurst/SlotKernelWireDrift/SlotKernelTelemetryBlockedBurst/SlotKernelEgressFailureRate/SlotKernelQueueTimeoutRate）；`overview` 同时显示 `requests_total=1, restarts_total=0, slots_by_state={ready:1}, revision=1797995666824784000` |

### 10.3.1 `slotkernel_slots{state}` 仪表修复（commit `e20a059b3`）

43 实测暴露：`slotkernel_slots` 原来在冷启进入 Busy 时 `Inc("slots",{state:busy})` 一次，但租约释放回 Ready、或槽 stop/recycle 后没有递减，导致指标里永远是启动时的计数（实测请求完成后仍显示 `busy 1`）。修法：删除热路径上的 `Inc`，新增 `(*SlotKernelService).RefreshSlotGauges()`，在 `Metrics()`（即每次抓取 `/admin/slot-kernel/metrics` 时）按 `s.slots` 当前状态重算 6 个状态（cold/starting/ready/busy/degraded/dead）的仪表值并 `Set` 全部状态（没有的写 0，避免旧标签残留）。热路径不再动这个指标，`TestLoad_10Slots` 与 `TestTelemetry*`/`TestMetrics` 仍通过。43 上用 e20 二进制重跑一轮非流式请求后实测 `GET /slot-kernel/metrics`：`slotkernel_requests_total{outcome="ok"} 1`，`slotkernel_slots{state="busy"} 0`、`{state="cold"} 0`、`{state="dead"} 0`、`{state="degraded"} 0`、`{state="ready"} 1`、`{state="starting"} 0`（释放后正确回到 ready）；`/overview` 同刻 `slots_by_state={ready:1}`。

### 10.4 观测到的已知边界（实测确认）

- **槽路径不写 wire 采样**：`TestTelemetryGate_NoLeak` 用假 claude 证明了遥测硬闸能拦；真 claude 槽那两轮 `/telemetry/blocked` 是 0，因为该轮只打了 `/v1/messages`（槽进程遥测已被 `TelemetryOffEnv` 关掉，所以没有 `event_logging`/`eval` 流量可拦）。要验证真 claude 的遥测拦截，需要在 GB 开 gate 或手动注入 `OTEL_*`/`CLAUDE_CODE_ENABLE_TELEMETRY` 后再跑——属于 P2-05 的加固验证，默认 off 配置下不会产生。
- **`max_slots` 上限绑 CPU 数**：`max_slots ≤ NumCPU*4`，2 核机器最多 8 槽，改大配置会被拒（fail-closed 回默认 disabled）。
- **账号 extra 改动不热更新已 ready 的槽进程**：需 `POST /slots/acct-N/stop` 重建；这是当前实现的行为（槽进程 env 冷启时定），上线时要写进运维手册或在账号更新 hook 里自动 stop。

## 11. CRAG 内核（P2-15，2026-12-24，逐轮原生 CC + native_handoff + 续接账本）

闭源 CRAG 的等价实现：**每个调用方轮次启动一个独立原生 claude 进程**，不再复用常驻槽进程。内核自写 `prompt_spec` 合成、native_handoff 状态机与 tool_result 续接账本（vm2api 的账本在其闭源二进制里，语义按 `docs/INFERENCE.md` 契约重新设计）。

### 11.1 文件与职责

| 文件 | 职责 |
|---|---|
| `backend/internal/cragkernel/prompt_spec.go` | `PromptSpec` v1 结构、四档 persona 预设（`official` / `official_full` / `zero` / `custom`）、`Sanitize()` 自修复、`Synthesize(callerSystem, EnvContext)` 生成本轮系统提示块、`CheckPromptSpec` 校验 |
| `backend/internal/cragkernel/ledger.go` | 续接账本 `Ledger`：`Handoff`/`PendingTool`、`Register`、`Consume(account, sessionKey, results, echoed…)`、`Commit`、`Rollback`、`SetTTL`、`Prune`；`HashArguments`（规范化 JSON sha256） |
| `backend/internal/cragkernel/kernel.go` | `Kernel`：`Submit`（租户/会话锁 + 容量准入）、`runTurn`（逐轮新进程、种子 transcript、SDK MCP 帧循环、handoff/完成分支）、`ParseRequestOptions`/`CheckParams`/`ExtractEchoedToolUses`、transcript 读写/重写/修剪与 `observeStreamEvent` |
| `backend/internal/service/gateway_crag_forward.go` | `tryCragForward`：参数兼容检查（不兼容显式回退 HTTP）、惰性 `cragKernelFor`、流式/非流式写回、错误映射（409/410/502/503/504） |
| `backend/internal/slotkernel/config.go` | `SlotKernelSettings.Crag *SlotCrag`（`enabled` / `persona_preset` / `continuation_ttl_seconds` / `turn_timeout_seconds` / `native_tools_mode` / `custom_blocks` / `caller_system_policy`）及校验；`default_mode` 枚举保持 `slot｜http` 不变 |
| `backend/internal/slotkernel/native_filter.go` | `NativeToolStreamFilter` 与 `FilterBridgeStateForTools`：`preserve_native` / `merge_native` 下把内层 CLI 自己执行的 builtin `tool_use`（流式 `content_block_start/delta/stop` 与 `assistant` 块）从返回给调用方的流与状态里剔除并重排索引，调用方只看得到桥接的自己的工具 |
| `backend/internal/slotkernel/service.go` | 导出 `ConfiguredExtraEnv()`、`EgressBinder()`、`EnsureTelemetryGate()`、`NewSlotMCP()`，供 cragkernel 复用出口绑定/遥测硬闸 |
| `backend/internal/slotkernel/process.go` | `BuildSlotEnv`：按最终命令行权限模式注入 `IS_SANDBOX=1`（root 下 `bypassPermissions` 必需）；M1 槽路径真机两轮工具调用因此可用 |
| `backend/internal/service/gateway_slot_forward.go` / `gateway_service.go` | `trySlotForward` 在 M1 槽分支之前按 `settings.Crag.Enabled` 分派 `tryCragForward`；`GatewayService` 增 `cragKernel` 惰性单例 |

### 11.2 配置

`PUT /api/v1/admin/slot-kernel/settings` 的 `settings.crag`：

```json
{"enabled": true, "persona_preset": "official_full", "continuation_ttl_seconds": 300, "turn_timeout_seconds": 120, "native_tools_mode": "caller"}
```

- `enabled=true` 且 `slot_kernel_settings.enabled=true`、账号为 OAuth+anthropic、非 `slot_kernel_mode=http`、`default_mode != http` 时走 crag；`crag.enabled=false` 回落到 M1 常驻槽路径。
- `persona_preset` ∈ `official｜official_full｜zero｜custom`（默认 `official_full`）；`continuation_ttl_seconds` 默认 300（`<=0` 时内核默认 30m）；`turn_timeout_seconds` 默认 0 = 沿用 `capacity.queue_timeout_seconds`（下限 15s）。
- 容量：`capacity.max_slots` 是并发原生轮次总数上限，`max_slots_per_account` 是单账号并发轮次上限；超限返回 `slotkernel.ErrNoCapacity`。`http_fallback.enabled=true` 且 `on` 含 `no_capacity` 时，crag 在**尚未写任何响应字节前**释放已占的 claim（`Kernel.Submit` 已 `Rollback`，handoff 不被消耗）并返回给 HTTP 上游；否则 503 `slot_busy`。handoff 校验/过期/重放类错误永不回退 HTTP。
- 并发回退语义：槽已满的请求走 HTTP 透传路径（OAuth 账号会带指纹/身份重写与 metadata 改写），与 crag 原生轮互为独立容量池；实测 1 原生 + 5 HTTP 并发全部 200。
- `native_tools_mode` ∈ `caller｜preserve_native｜merge_native`（默认 `caller`，与 vm2api CRAG 的同名字段及默认值一致；非法值 400）：决定内层 CLI 的内建工具是否启用、调用方 `tools` 是否桥接。
  - `caller`（默认）：`--tools ""` 禁用内建工具；调用方 `tools` 全部经 SDK MCP 桥交还调用方，`tool_use` 走 native_handoff。调用方不传 `tools` 时上游收到 `tools:[]`，不注入任何内置工具。
  - `preserve_native`：内层 CLI 保留自己的内建工具（不传 `--tools ""`），调用方的 `tools` **不桥接**；内层模型直接调用内建工具，由 CLI 进程内执行工具并在同一轮给出文本结果，不产生 handoff。返回给调用方的流与响应会过滤掉所有 builtin `tool_use` 块（`NativeToolStreamFilter` 允许集合为空），调用方只看到文本。
  - `merge_native`：内层内建工具启用，同时桥接调用方 `tools`。内层模型可能在同一回复里既调 builtin 又调 caller 工具：builtin 由 CLI 进程内执行（`can_use_tool` 自动 allow），只有桥接工具的 `tool_use` 进入 handoff；handoff 前等 transcript 里非桥接 `tool_use` 全部有 `tool_result` 行（`waitForToolUseRowsMerged`），返回给调用方的整批 `tool_use` 只含桥接工具（流式按块过滤 + 重排 index，非流式由 `FilterBridgeStateForTools` 过滤）。调用方只为自己拿到的桥接工具回 `tool_result`。
- 单轮子进程参数：内核剥离 `process.args` 里的 `--permission-mode/--resume/--session-id/--model/--max-procs/--tools/--effort` 后追加 `--permission-mode bypassPermissions`、`--session-id`/`--resume`、`--model`、可选 `--effort`；`caller` 模式再追加 `--tools ""`。

### 11.3 一轮的生命周期（native_handoff 状态机）

`TurnPhase`：`idle → running → awaiting_caller_tool_result → completed`，任意阶段可 `failed`（`handoffFSM.phaseTransitions` 校验）。

1. **纯文本轮**：取该 `(account, metadata.user_id.session_id)` 的 transcript 快照；无快照则 `--session-id <新 uuid>` 冷启，新进程目录 `data/slotkernel/crag/acct-N/turn-<uuid>/`。发送 `initialize`（`sdkMcpServers:["client"]`、`sdkMcpServerConfigs.client.timeout=600000`、`systemPrompt=本轮合成块`）→ 可选 `set_max_thinking_tokens` → `user` 帧。进程独立完成，结束时读回 transcript 快照（最多 256 个会话，按 LRU 淘汰）。
2. **工具调用轮**：助手消息里的 `tool_use` 块（`stream_event`/`assistant` 事件）是交接的权威集合——工具 id、名字与 `input` 都取自这些块。CC 2.1.353 对客户端侧 SDK MCP 工具是**顺序派发**：一次回复有 N 个 `tool_use` 块时，它先发第一个 `control_request mcp_message tools/call`，等内核回复之后才发第二个；内核在交接时挂起第一个 `tools/call` 不回，因此每个批次只会看到首个 `tools/call`。`handoffReady` 因此要求：至少一个 `pending` `tools/call`、至少一个 `tool_use` 块（按 id 去重，不要求 pending 数等于 `tool_use` 数）、且流上出现 `message_stop` 或 `stop_reason=tool_use`。满足后内核**在停进程之前**从 transcript 读回截至最后一个 tool_use 助手行的种子行（`waitForToolUseRows` 等齐整批 id），停止并清理进程目录（不留下合成的 interrupted 行），`Ledger.Register` 把**整批** `tool_use_id → {租户, 会话, 工具名, 参数哈希}` 绑定进同一个 handoff（TTL），返回 `handoff=true`，HTTP 响应把整批 `tool_use` 原样交还调用方。调用方必须对整批 id 逐个回传 `tool_result`（缺一个即 502 `native_handoff_incomplete`），整批在同一 handoff 内一次提交；真客户端每批一个 user 消息（`tool_result` 块集）——把两批合进一个 user 消息会触发 `native_handoff_conflict: tool_result set spans multiple handoffs`。
3. **续接轮（调用方带回 `tool_result`）**：先 `Ledger.Consume` 校验，**通过前不启动任何进程、不产生上游计费**；随后把调用方 `tool_result` 作为 user 行（`parentUuid=助手 tool_use 行 uuid`）写进新进程的种子 transcript，重写全部 `prompt_snapshot`（`systemPrompt` + `tools`；2.1.353 `--resume` 读的是 transcript 快照而非 `initialize.systemPrompt`），`--resume <同一 native 会话>` 启动**新 PID**，发 `initialize` + 轻量 user 帧（无新文本时为 `continue`）。真 CLI 实测新进程直接把 `tool_result` 原文发给上游，不重发 `tools/call`、不注入 interrupted 占位。
4. 完成（`result` 且非 `IsError`）→ `Commit(handoffID)`（in-flight → consumed）→ 读回并修剪 transcript 存快照；失败 → `Rollback(handoffID)`（可重试同一 tool_result 集）。

### 11.4 续接账本语义（`internal/cragkernel/ledger.go`）

| 情况 | HTTP | 错误码 |
|---|---|---|
| tool_result 指向未登记 / 空 id / 重复 id | 502 | `native_handoff_missing`（未登记）/ `native_handoff_invalid`（非法集合） |
| 租户不符、会话不符、同一结果集跨多个 handoff、调用方历史里 tool_use 的 name/input 被改 | 502 | `native_handoff_conflict` |
| 结果集缺项 | 502 | `native_handoff_incomplete` |
| 已消费或正在消费中的 handoff | **409** | `tool_result_replayed`（不删记录、不清状态、不自动重放、不冷却账号） |
| 超过 TTL | **410** | `tool_result_expired`（墓碑保留到 `Prune`） |
| `tool_use_id` 已被消费/占用/异租户时再次 Register | 409 | `tool_use_id %s already bound`（`native_handoff_conflict`） |

- 绑定校验：`Consume` 除 id 外，还拿调用方 messages 里 assistant `tool_use` 块的 `name` 与规范化 `input` 哈希（`HashArguments`：解析 JSON → 排序键 → 规范化序列化 → sha256）与登记值比对；不一致即 502 `native_handoff_conflict: tool_use %s was altered in caller history`，且失败不消耗 handoff。
- `InFlight` 是并发门票：同 handoff 的第二个并发请求在第一个完成前即 409；`Rollback` 后才允许重试。
- 内核为每个 `(tenant, session_key)` 串行化轮次（`lockSession`），避免同一 native 会话的 transcript 分叉。
- **租户 = 调用方身份，不是上游账号**：`TurnRequest.Tenant` 在网关层由 `cragTenant` 计算——调用方带着已认证的 API Key 时是 `key:<APIKeyID>`；没有 key 身份（内核直连 / 单测）时退回 `acct:<账号ID>`。账本（`Handoff.Tenant`）与 transcript 快照（键 `<tenant>|<session_key>`）都按租户隔离，所以同一把 key 的续接轮即使被调度到同组另一台上游账号（粘性未命中、故障切换、负载再平衡、重启后粘性丢失）仍能找到上一轮 handoff 与快照并成功续接；换一把 key 或换一个会话仍是 502 `native_handoff_conflict`。`AccountID` 只用于选上游凭据、egress 绑定与单账号并发上限，不参与账本判定。
- 升级兼容：旧版账本里数字型 `AccountID`（无 `Tenant`）在加载时迁移为 `acct:<id>`；旧版快照键 `<accountID>|<session_key>` 迁移为 `acct:<accountID>|<session_key>`，重写后不再带旧字段。
- `session_key` 来自 `metadata.user_id` 的 `session_id`（`slotClientSessionID`）；没有 `metadata` 的客户端（如 SDK 裸 `x-api-key` 调用）用 `gh:` 稳定派生键（租户 + 会话上下文区分因子 + 首条用户文本，`cragSessionSeed`），纯文本续轮与 tool_result 续轮落到同一键，快照与会话校验都可用（见 §11.10）。

### 11.5 prompt_spec v1 合成（`prompt_spec.go`）

- 输入：调用方 `system[]` 文本块、`EnvContext{Cwd, Timezone, Locale, Now}`；输出本轮 `systemPrompt []string`（既写进 `initialize`，也写进种子 transcript 的 `prompt_snapshot`）。
- `official`：身份句（默认 `You are Claude Code, Anthropic's official CLI for Claude.`，仅 `InSystem`）+ 调用方块（去 billing 行、去官方身份句）。`official_full`：再加行为引导段与 `<env>Working directory/Timezone/Locale/Date</env>`。`zero`：仅调用方块（剔除 billing 行与官方身份句），不注入 env。`custom`：`custom_blocks`（≤64 个 text 块）替代身份/引导段。
- 管理端字段（`slot_kernel_settings.crag`，经 `PUT /api/v1/admin/slot-kernel/settings` 或 YAML `config/apply` 写入，严格校验未知键）：`custom_blocks: [{type:"text", text:"..."}]` 供 `persona_preset:"custom"` 使用（custom 且块为空 → 400）；`caller_system_policy: "preserve"|"replace"`（默认 preserve）。`replace` 会丢弃调用方 `system` 块，只保留 prompt_spec 合成块（内置预设的身份/引导/env 或 custom_blocks）；`preserve` 把调用方块追加在末尾（顺带去掉 billing 行与重复的官方身份句）。
- 实测接线：turn1 上游 `system=[billing header, 身份句, BehaviorGuidance, 调用方块]`（`official_full`）；`zero` 时上游 `system=[billing header, SDK cliPrefix, 调用方块]`——CC 2.1.353 对非交互会话会自动前置记录的 `cliPrefix`（"You are a Claude agent, built on Anthropic's Claude Agent SDK."）与 billing header，这是 CLI 自身行为。
- 已知边界：`custom` 预设经管理端配置为空块时校验拒绝；直接调内核 API 构造的空块 spec 会在 `Synthesize` 时回落身份句。参考实现中的 `relocate_user` 策略未提供（只有 preserve/replace）。

### 11.6 请求参数兼容（`ParseRequestOptions`）

- 接受：`model`、`messages`、`system`、`tools`、`thinking`、`stream`、`max_tokens`（→ `CLAUDE_CODE_MAX_OUTPUT_TOKENS`，模型上限内 CLI 会截断）、`output_config{effort∈low/medium/high/xhigh/max}`（→ `--effort`）、`context_management`、`diagnostics`、`metadata`（后三者真实 CC 2.1.353 客户端默认携带，原样交 CLI 处理）。
- **采样与工具控制参数经 `CLAUDE_CODE_EXTRA_BODY` 透传给原生 CLI**（`parseExtraBody`）：`temperature`（0..1）、`top_p`（0..1）、`top_k`（≥0 整数）、`stop_sequences`（字符串数组，元素非空）、`tool_choice`（`auto`/`any`/`none`/`{type:"tool",name}`）、`service_tier`（`auto`/`standard_only`）。值不合法 → `ErrUnsupportedParam` → 回退 HTTP 让上游报标准错误（内核不改写、不截断）。合并规则：操作者 `ConfiguredExtraEnv`/`req.ExtraEnv` 里的 `CLAUDE_CODE_EXTRA_BODY` 基础对象保留，调用方键覆盖同名键；`model`/`messages`/`system`/`tools`/`thinking`/`stream`/`max_tokens`/`output_config`/`metadata` 等内核自管字段**永不**进入 ExtraBody（CC 2.1.353 实测 EXTRA_BODY 能覆盖 `thinking`/`model`/`stream`，必须白名单隔离）。43 实测（crag_extra_e2e.py）：OAuth 账号带 `temperature:0.35, top_p:0.9, top_k:40, stop_sequences:["STOPX"], tool_choice:{"type":"auto"}, service_tier:"auto"` → 200 tool_use，上游 raw 115.raw 出现全部 6 个字段且 `model`/`max_tokens`/`thinking`/`output_config` 仍由内核控制；tool_result 续接 200；重放 409；无残留 claude 进程。
- 其它**非空且非 null** 的顶层键（`mcp_servers`、`container`、`betas`、`output_config.format` 等）→ `ErrUnsupportedParam` → 网关显式**回退 HTTP**，不静默丢参。非文本内容块仍由 `ParseSlotTurn` 判为不可桥接 → 回退 HTTP。
- M1 常驻槽路径（`trySlotForward` 的 legacy 分支）在 `TryLease` 之前同样跑一遍 `cragkernel.ParseRequestOptions`：解析失败或带 ExtraBody 采样参数（常驻槽兑现不了）即 `handled=false` 直接交 HTTP 上游，不建槽、不启进程（`TestForwardViaSlot_UnsupportedParamFallsBackToHTTP`）。CRAG 路径是唯一能透传这 6 个参数的槽后端。

### 11.7 43 真机实测（2026-12-24，真 claude 2.1.353 Linux，`/opt/crag-lab/cc353-linux/package/claude`）

测试工具：`mcp_mock_seq.py`（seq 递增 tool_use id 的确定性 mock，`/root/m0-verify/crag-e2e/mock-seq.jsonl` + `mcp-raw/`）、`crag_e2e.py`、`crag_e2e2.py`、`slot_real_e2e.py`；网关 127.0.0.1:18095，隔离库 `ikun2api_m0verify`。

| 场景 | 结果 |
|---|---|
| turn1 非流式（tools t1 + system + think budget） | 200，0.3 s，`tool_use toolu_mock0012 t1 {"x":1}`，`stop_reason=tool_use`；结束后无残留 claude 进程 |
| turn2 流式续接 tool_result "42" | 200，0.3 s，新进程 PID 不同，SSE `text tool-result-seen:toolu_mock0012` + `message_stop`；mock 记录 msgs=5，`tool_result text="42" is_error=false`，无 interrupted 占位 |
| turn3 原样重放 turn2 | **409** `invalid_request_error` `tool_result_replayed: tool_result for toolu_mock0012 was already consumed`，未启动新进程 |
| 篡改历史里的 tool_use input（x:1→x:999） | **502** `native_handoff_conflict: tool_use … was altered in caller history`，PID 数未增加；随后正确重试 200（失败不消耗） |
| TTL=2 s，等 3 s 后重放 | **410** `tool_result_expired: tool_result for … expired at 2026-12-23T21:12:53Z`；恢复 TTL 后可重新绑定并 200 |
| 重复使用同一 tool_use id 开新一轮 | 409 `native_handoff_conflict: tool_use_id toolu_mock0001 already bound`（防重绑） |
| `persona_preset=zero` | 200；上游 system 如上（无 CLI 身份句，有 caller 块） |
| 不支持的参数（`temperature` 等） | `tryCragForward` 返回 handled=false，走原 HTTP 路径（单测断言） |
| 多工具批次（`crag_multi_e2e.py` + `mcp_mock_multi.py`，每批 2 个 tool_use、连续 2 批） | turn1 200 返回 `toolu_mb0500/0501`（`{"x":100/101}`）；只回第一个结果 → **502** `native_handoff_incomplete: missing [toolu_mb0501]`；整批（第二个 `is_error=true`）→ 200 返回新一批 `toolu_mb0600/0601`；重放第一批 → **409** `tool_result_replayed`；回传两批后 → 200 SSE 文本回显四个结果（含 `[ok]`/`[err]`）；重放第二批与已提交批次的残缺集 → **409**；结束后无残留 claude 进程 |
| **真 Claude Code 2.1.353 当客户端直连网关**（`/root/m0-verify/real_client_e2e.py` + `mcp_mock_bash.py :18917`） | 客户端 `-p … --output-format stream-json --dangerously-skip-permissions` 零改动走 `ANTHROPIC_BASE_URL=http://127.0.0.1:18095`；外层收到 `tool_use Bash {"command":"echo crag-outer-ok"}` → 本地 Bash 执行 → 回传 `tool_result "crag-outer-ok" is_error=false` → crag 第二轮 → SSE `outer-result:crag-outer-ok` + `result/success`，rc 0，1.0 s；结束后无残留 claude 进程 |
| 真客户端多轮多工具批（`real_client_rounds.py` + `mcp_mock_rounds.py :18920 --rounds 3 --batch 2`） | 外层拿到 3 个 `tool_use Bash`（`toolu_rnd0001_1/2`、`toolu_rnd0002_1`）逐条本地执行并回传结果；crag 账本两批交接 → 模型 `outer-final:crag-round-2 \|\| crag-round-1 \|\| crag-round-3`，`result/success`，`is_error=false`，1.6 s；结束后无残留 claude 进程 |
| **续接跟 key 不跟账号**（`/root/m0-verify/cross_account_e2e.py`，同组账号 1/2 均指向 `:18915`） | 账号 1 唯一可调度时 turn1 200 返回 `toolu_mock0040`；另一把 API key 提交同一 `tool_result` → **502** `native_handoff_conflict: tool_use_id toolu_mock0040 belongs to another tenant`，进程数不变；把账号 1 停用、账号 2 置 active 后，原 key 的 turn2 由账号 2 承接 → **200** SSE `tool-result-seen`；`ledger.json` 中该条 `Tenant=key:1`（升级前旧记录 `acct:1` 已迁移）；原 key 重放 → **409** `tool_result_replayed`；结束后无残留 claude 进程，账号 1/2 恢复 active |
| **`native_tools_mode` 三档**（`/root/m0-verify/crag_native_e2e.py`，真 CLI 2.1.353） | 非法值 → **400**。`preserve_native`（mock `:18917`）：turn1 非流式 200 纯文本 `outer-result:crag-outer-ok`，无任何 `tool_use` 交还调用方，上游看到内层内建 `Bash` 由 CLI 自行执行并回填结果；结束后无残留进程。`merge_native`（mock `:18916`）：turn1/turn2 各交出 2 个桥接 `t1` 工具且响应/流里**无 `Bash`**，整批续接 200 文本 `tool-result-seen…`，重放 **409**；结束后无残留进程。`caller` 回归：`--tools ""`、turn1 `tool_use t1` → turn2 200、零工具请求上游 `tools==[]` |
| **修复：deferred tool loading**（`ENABLE_TOOL_SEARCH=false`，见 §11.11） | 修复前真客户端 12 工具时内层首个上游请求只广告 `ToolSearch`/`DeferredToolPlaceholder`，模型给出占位 tool_use → 客户端报 `No such tool available: DeferredToolPlaceholder`；修复后首个上游请求即含 `Agent/Bash/Edit/…/t1/Workflow/Write` 全部可见工具，`real_client_e2e.py`、`real_client_rounds.py` 均闭环成功 |

### 11.8 SDK MCP 桥真机复验（补齐 §10.1 未记录项）

此前 43 上真实 CLI 的 SDK MCP 桥只有纯文本轮通过；两轮工具调用失败根因是 `--permission-mode default` 下 CLI 合成权限拒绝（`Claude requested permissions to use t1, but you haven't granted it yet.`），且 43 以 root 运行，`bypassPermissions` 需 `IS_SANDBOX=1`。

修复：`slotkernel.BuildSlotEnv` 在最终命令行处于 bypass 模式（args 未写 `--permission-mode`，或写了 `bypassPermissions`）时注入 `IS_SANDBOX=1`（先于 extra 写入，外部不可覆盖；`--permission-mode default/acceptEdits` 不注入）。单测 `TestBuildSlotEnv_IsSandboxForBypassPermissions` 覆盖五种形态。

43 真机复验（`slot_real_e2e.py`，crag disabled，M1 常驻槽 + `--permission-mode bypassPermissions`）：

| 步骤 | 结果 |
|---|---|
| PUT settings `crag.enabled=false`，account custom_base_url `http://127.0.0.1:18915` | 200 |
| turn1 stream=true，tools t1 + system `SLOT_REAL_SYS` + thinking budget 1024 | 200（0.2 s），SSE 含 `tool_use toolu_mock0010 t1 {"x":1}`；槽进程常驻 PID 3455667（同一 `--session-id`） |
| turn2 stream=true，assistant tool_use + user `tool_result "42"` | 200，SSE `text tool-result-seen:toolu_mock0010`；同一 PID 3455667；mock 记录 seq 13：msgs=5、`tool_result text="42" is_error=false`、tools `["t1"]` |
| 判定 | `SLOT_REAL_E2E PASS` |

修复后重跑 crag 全流程（`crag_e2e.py`，crag enabled）同样通过：turn1 toolu_mock0012 → turn2 `tool-result-seen` → turn3 409，且 turn1/turn2 结束后 `CLAUDE PROCS` 均为空（逐轮进程退出并清理目录）。

### 11.9 本地验证命令

```
CGO_ENABLED=0 go test ./internal/cragkernel/                       # prompt_spec / ledger / FSM / params / observe
CGO_ENABLED=0 go test -tags unit -run 'TestForwardViaCrag' ./internal/service/
CGO_ENABLED=0 go test -tags unit -run 'TestForwardViaSlot|TestForwardViaCrag' ./internal/service/
CGO_ENABLED=0 go test ./internal/slotkernel/                       # 含 IS_SANDBOX 注入与新槽路径
CGO_ENABLED=0 go build ./... && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o /tmp/ikun2api-crag ./cmd/server
```

`cragkernel` 单测覆盖：四档预设合成与非法 mode、账本生命周期（claim→commit / rollback / 重放 409 / 过期 410）、租户隔离与不完整集合、未绑定 id、历史回显校验（缺回显 `native_handoff_invalid`、篡改 name/args `native_handoff_conflict` 且不消耗）、`ParseRequestOptions` 真实 CC 形状请求、`ExtractEchoedToolUses`、`handoffReady`（含多工具批次：2 个 tool_use 只有 1 个 pending 也必须就绪）、FSM 转移、`encodeCwd`。网关单测 `gateway_crag_forward_test.go` 用假 CLI 覆盖：逐轮新 PID + 种子 transcript 回放、tools/system 改写、usage、重放 409 不再起进程、未知 tool_result 502、篡改历史 502 但正确重试 200、harness 字段接受、不支持参数回退 HTTP、非文本回退 HTTP、容量满 `http_fallback` 回退、多工具批次交接（`TestForwardViaCrag_MultiToolBatchHandoff`：只发首个 `tools/call` 仍 200 交出整批；残缺结果集 502 不起进程；整批续接 200 且 `is_error=true` 落盘；重放 409）；`slotkernel` 另覆盖 `ENABLE_TOOL_SEARCH=false` 注入（`TestBuildSlotEnv_DisablesDeferredToolSearch`）、`NativeToolStreamFilter` 剔除 builtin 块并重排索引（`TestNativeToolStreamFilter_DropsBuiltinBlocksAndReindexes`）。`native_tools_mode` 网关单测：`TestForwardViaCrag_NativeToolsModeArgs`（preserve_native 不传 `--tools ""`、响应无 `tool_use`）、`TestForwardViaCrag_NativeToolsModeCallerKeepsToolsEmpty`、`TestForwardViaCrag_MergeNativeHandsOffOnlyBridgedTools`（只交接桥接 `t1`、builtin `Bash` 块不出现、续接两 PID）、`TestValidateSlotKernelSettings_CragNativeToolsMode`、`TestPromptSpec_NativeToolsModeSanitizeAndValidate`、`TestWaitForToolUseRowsMergedWaitsForBuiltinResults`。

### 11.10 已知边界

- 默认仍是 M1 槽路径（`crag.enabled=false`）；crag 为 opt-in。
- crag 仅支持 OAuth+anthropic 账号（与槽路径相同的前置判定）；非文本内容块、未在白名单里的顶层键（`mcp_servers`/`container`/`output_config.format` 等）回退 HTTP（不静默丢参）。`temperature/top_p/top_k/tool_choice/stop_sequences/service_tier` 自 200154c33 起经 `CLAUDE_CODE_EXTRA_BODY` 透传（§11.6），不再回退。
- `--max-turns` 未默认启用；`prompt_spec` 的 `custom_blocks`/`caller_system_policy` 通过 `slot_kernel_settings.crag` 的 REST/YAML 设置暴露（`PUT /api/v1/admin/slot-kernel/settings`、`POST /api/v1/admin/slot-kernel/config/apply`，字段见 §11.5）；`custom` 预设必须有 ≥1 个非空 custom_blocks。
- 账本清理：每次 `Submit` 前 `Prune(24h)` 清掉两类记录——「已消费且 `ConsumedAt` 早于 24h 前」的墓碑，以及「未被消费、未在途（`!InFlight`）、`ExpiresAt` 早于 24h 前」的弃置 handoff。24h 内：重放仍 409、过期未消费的 tool_result 仍 410 `tool_result_expired`；超过 24h 后对应 id 被移出账本，再次提交按未绑定处理（502 `native_handoff_missing`）。在途 claim 永不被清理。
- `crag.enabled=true` 时 crag 是唯一的槽后端：crag 显式回退（不支持的参数、非文本内容块、容量已满且 `http_fallback` 允许 `no_capacity`）时 `trySlotForward` 直接返回 `handled=false`，由 HTTP 上游接管，不再落回 M1 槽路径。容量回退只在响应未写出前发生，且 `ErrNoCapacity` 之前已 `Rollback` 的 handoff 不受影响；若回退请求在 HTTP 路径失败，调用方需按普通上游错误处理（与 crag 账本无关）。
- 非文本内容块（`tool_result.content` 里的 `image` 等、`system` 里的非 `text` 块）不进入 crag：`SlotTurn.ToolResultNonText/SystemNonText` 置位后直接回退 HTTP，保留原始内容。M1 槽路径的旧行为（占位符 `(non-text content)`）未改。
- 会话键：优先 `metadata.user_id.session_id`；缺失时用 `gh:` + 稳定派生 hash（租户 + `ClientIP:UA:APIKeyID` 区分因子 + 首条用户文本），跨轮稳定（首条用户文本在后续轮仍留在 messages 历史里），但同一上下文里改首条 prompt 会得到新会话。
- 持久化（本轮新增）：`data/slotkernel/crag/ledger.json` 与 `data/slotkernel/crag/sessions.json` 原子落盘（0600，temp+rename）。网关重启后：已消费的 handoff 墓碑仍是 409 `tool_result_replayed`、未过期 handoff 仍可用（重启时 `InFlight` 视为未提交并释放，允许调用方重试）、历史绑定（tool id + name + arguments hash）仍校验；transcript 快照按 `<tenant>|<session_key>` 恢复（旧文件里的 `acct:<id>|key` 键自动迁移；见 §11.4 租户说明）。损坏的账本/快照文件会让内核退回纯内存模式（构造不失败）。
- 验证回退时的实验室坑：本地 `tls_mock_proxy.py` mock 对非流式请求也回 SSE 文本，旧 HTTP 路径会判 `non-JSON 2xx` → 502；用 `stream:true` 请求验证可见 200，且 `image` 块原始 base64 字节完整到达上游（43 实测 `tlsmock-raw/028_*.raw`）。
- `native_tools_mode` 为 crag 专属配置（M1 槽路径无此字段，仍以 `process.tools=none|default` 控制）；默认 `caller`，与升级前行为一致。`preserve_native` / `merge_native` 下内层 CLI 的内建工具（Bash/Read/...）在网关主机上以内核子进程权限运行，隔离性同 M1 的 `process.tools=default`：仅建议在受控环境或对可信调用方开启。
- `ENABLE_TOOL_SEARCH=false` 固定注入 crag 内核 extra 与 M1 槽 `BuildSlotEnv`（调用方不可覆盖）：否则真实 CC 客户端一次带 ≥12 个内建工具时，内层 CLI 会开启 deferred tool loading，首个上游请求只广告 `ToolSearch`/`DeferredToolPlaceholder`，模型第一轮永远看不到调用方的工具（§11.11）。调用方自己的 `tools` 列表中仍可能带 `defer_loading` 占位条目（外层 CLI 自带），原样转交。
- 内核不实现 VM/KVM 隔离：每轮独立进程 + 独立目录（0700），进程组在结束/超时/取消时被终止并删除目录。
- 本地 `go vet ./internal/service` 因既有测试文件 `resetGatewayFidelityCacheForTest` 未定义而失败（非本次改动引入）。

### 11.11 真客户端内建工具与 deferred tool loading（2026-12-24，修复）

把真实的 Claude Code 2.1.353 当**客户端**（`-p … --output-format stream-json --dangerously-skip-permissions`，`ANTHROPIC_BASE_URL` 指向网关）直接打网关时，外层客户端会把自己的一整套内建工具（实测 12 个：`Agent/Bash/Edit/ListAgents/Read/ReportFindings/ScheduleWakeup/Skill/ToolSearch/Workflow/DeferredToolPlaceholder/Write`）放进请求的 `tools`，并带 `metadata.user_id` JSON、`context_management`、`output_config.effort`、`thinking.budget_tokens` 等字段。参数白名单全部接受（`RealClientHarnessFieldsAccepted` 已覆盖该形状）。

**遇到的缺陷**：内层原生 CLI（crag 每轮起的进程）把调用方的这些工具通过 SDK MCP 注册后，当工具数量多（实测 ≥ 12）时 2.1.353 自动开启 *deferred tool loading*：首个上游请求的 `tools` 只剩 `ToolSearch` 与 `DeferredToolPlaceholder`（均带 `defer_loading:true`），模型第一轮看不到调用方的真实工具，只能吐出 `DeferredToolPlaceholder` 的 `tool_use` → 外层客户端报 `No such tool available: DeferredToolPlaceholder`。对照探针 `defer_probe.py` 证实：加 `ENABLE_TOOL_SEARCH=false` 后首个上游请求立刻列出全部 12 个工具并正常 `tools/call Bash`。

**修复**：
- `cragkernel.prepareEnv` 在所有 extra 之后固定 `ENABLE_TOOL_SEARCH=false`（调用方 `ExtraEnv` 不能覆盖），并自动进入 `envAllowed`。
- `slotkernel.BuildSlotEnv` 把 `ENABLE_TOOL_SEARCH=false` 写进固定环境（在 `extra` 之前、`extra` 不可覆盖），M1 常驻槽路径同样生效。

**单测**：`TestPrepareEnv_DisablesDeferredToolSearch`（kernel 额外项含 `ENABLE_TOOL_SEARCH=false`、`IS_SANDBOX=1`、进白名单、`ExtraEnv` 覆盖无效）、`TestBuildSlotEnv_DisablesDeferredToolSearch`（slot 固定 `false` 即使 extra 传 `true`）。

**43 真机复验（修复后同一二进制）**：
- `real_client_e2e.py`（mock `mcp_mock_bash.py :18917`）：外层拿到 `tool_use Bash … echo crag-outer-ok` → 本地 Bash 真执行 → `tool_result "crag-outer-ok" is_error=false` → crag 续轮 → 外层 `result/success` `outer-result:crag-outer-ok`，rc 0，1.0 s，无残留 claude 进程；上游 3 次请求（首轮工具列表含 11 个可见工具，不含 `ToolSearch`）。
- `real_client_rounds.py` + `mcp_mock_rounds.py :18920 --rounds 3 --batch 2`：模型先后给出 `toolu_rnd0001_1/2`、`toolu_rnd0002_1` 两批；外层逐条本地 Bash 执行并回传结果；crag 两批交接后模型输出 `outer-final:crag-round-2 || crag-round-1 || crag-round-3`，`result/success`，`is_error=false`，1.6 s，无残留 claude 进程。
- 回归：`crag_multi_e2e.py`（`MULTI E2E PASS`，整批绑定/残缺 502/重放 409/两批回显 4 结果）与 `slot_real_e2e.py`（`SLOT_REAL_E2E PASS`，同 PID 续轮）均仍通过。
- 注意：调用方仍会在自己的工具列表里看到 `DeferredToolPlaceholder` 占位条目（外层 CLI 自带的 `defer_loading` 工具），内核只是把 `tools` 原样转交；真实模型不会调用该占位符（其描述为 "never call this tool"）。

### 11.12 防封：每账号固定 CC 设备身份（2026-12-24）

**问题（43 抓包实测）**：crag 每轮在 `acct-<N>/turn-<uuid>/` 下起新 CLI 进程并给它全新的 `HOME`/`CLAUDE_CONFIG_DIR`，CLI 每次都会新建一份 `~/.claude.json`，随机生成 `userID`/`machineID`；上游 `metadata.user_id.device_id` 等于这个 `userID`，于是**同一账号、同一会话的连续两轮出站请求 device_id 都不同**（43 实测 raw 094/095：`device_id` 分别为 `50593261…` 与 `f01b7d10…`，`session_id` 相同）。上游按设备/会话做风控时，一台机器每轮换一张脸是最容易被判为代理池的信号；M1 常驻槽路径因为 `claude-config/.claude.json` 持久存在，device_id 天然稳定。

**探针验证**：预写 `$CLAUDE_CONFIG_DIR/.claude.json`（`{"userID":"aaaa…(64hex)","machineID":"bbbb…(64hex)","firstStartTime":"2026-12-20T00:00:00.000Z","firstStartVersion":"2.1.353","migrationVersion":15}`）再启动 CLI，上游 `metadata.user_id.device_id` 即等于预写的 `userID`；CLI 自己补全 `pluginUsage` 等其余字段，`userID`/`machineID` 保持不变。

**实现（`internal/cragkernel/identity.go` + `kernel.go`）**：
- 每个上游账号一份身份：`<baseDir>/acct-<N>/identity.json`（0600），首次使用时 `crypto/rand` 生成 64-hex `userID` 与 `machineID`（两者不同）、`firstStartTime`（UTC 毫秒 ISO）、`firstStartVersion`（取 `versionString(settings)`，默认 `2.1.353`）、`migrationVersion:15`；内存缓存 `Kernel.identities` + `identityMu`，并发首轮只生成一份；文件损坏或字段非法时重新生成并覆盖，不让坏身份钉住出站请求。
- 每轮 `runTurn` 在创建 turn 目录、`EvalSymlinks` 之后、启动 CLI 之前，把这份身份写成该轮 `claude-config/.claude.json`（0600，原子写）；turn 目录每轮独立，所以不存在与运行中 CLI 的写冲突。启动失败/结束时目录照旧整目录删除，身份文件在账号目录持久保存，网关重启后身份不变。
- 不改 CLI 自身行为、不改出站请求：`device_id` 本来就是 CLI 自己按 `userID` 填的 `metadata.user_id.device_id`；调用方请求里的 `metadata.user_id` 不会转发给上游（内核只把 `session_id` 用作会话键），上游看到的 `device_id` 只会是本账号持久身份。

**单测**：`TestKernel_IdentityIsStablePerAccountAndSeededIntoClaudeJSON`（同账号跨重启同一份身份；不同账号不同；写入 turn 的 `.claude.json` 与持久身份一致；损坏身份文件被替换为合法新身份）。

**43 真机（`crag_identity_e2e.py`，真 claude 2.1.353）**：两轮（turn1 非流式 `tool_use` + turn2 流式 `tool_result` 续接）上游 `metadata.user_id.device_id` 均为 `2e91996472d540e5a9cd302b52d300f1acfa18e7ab7c81f8bb495f4f7016513b`，等于 `data/slotkernel/crag/acct-2/identity.json` 的 `userID`（`machineID 74acc51e…`）；`session_id` 两轮一致；turn2 200；结束后无残留 claude 进程。

### 11.13 防封：中性稳定工作目录 + 去除网关自述 + 历史泄漏擦除（2026-12-24）

**问题（43 抓包实测）**：crag 每轮的 CLI 工作目录 / `HOME` 都在网关内部路径 `…/slotkernel/crag/acct-<N>/turn-<uuid>/home` 下，CLI 会把 cwd 写进每条出站请求：`<env>Working directory: /root/m0-verify/data/slotkernel/crag/acct-1/turn-<uuid>/home`（system 块）、`# Environment … Primary working directory: …`（首条 user system-reminder）、续轮 `# Environment update … (was …/turn-<旧>)`，以及转写行的 `cwd` 字段（raw 104–107 每份含 `/root`、`m0-verify`、`slotkernel`、`turn-` 各 2 次）。同时 `official_full` 的 `BehaviorGuidance` 首句写着 "You are running behind a gateway that executes every caller turn in an independent native process."，等于主动告诉上游这是代理。两项都是上游风控可直接归类的指纹：真实用户机器的 cwd 不会是一台服务器的临时 UUID 目录、也不会每轮变化。

**实现**：
- `crag.working_dir`（`SlotCrag.WorkingDir`，须为绝对路径否则 400）可为每个部署指定稳定目录；留空默认中性常量 `/home/user/work`（`cragkernel.DefaultCragWorkingDir`，首次使用 `0755` 创建，解析 symlink）。`resolveCragWorkingDir` 在当前主机无法创建该目录（如非特权本机）时退回该轮的 home，不让外观设置阻断请求。
- CLI 进程以该目录为 cwd（`slotkernel.ProcessOptions.Cwd` → `exec.Cmd.Dir`）；`env`、`prompt_spec` 的 `<env>Working directory`、首轮 `system-reminder`、续轮转写行 `cwd`、转写文件定位（`projects/<encodeCwd(cwd)>/`）全部用同一 cwd。`HOME`/`CLAUDE_CONFIG_DIR` 仍指向该轮隔离目录，因此 `identity.json`、转写与 `.claude.json` 的隔离语义不变。
- `BehaviorGuidance` 去掉网关自述，只保留「工具结果下一轮到达、不要重复调用、直接作答」。
- 旧快照/账本种子里遗留的 `…/acct-<N>/turn-<uuid>/home` 路径与旧自述前缀在续轮前由 `scrubLegacySeed` 擦除（`legacyTurnDirRe` → 当前 cwd，旧前缀整句删除），已持久化的历史会话续转时不再把内部路径发回上游。

**单测**：`TestResolveCragWorkingDir_CustomStableDirAndLegacySeedScrub`（自定义目录被创建并解析；路径不可创建时退回；默认值为中性常量；旧 turn 路径/旧自述被擦除且重写为 `…/home/user/work`）；`TestPromptSpec_DefaultIsOfficialFull` 等仍校验 `official_full` 含 `BehaviorGuidance`。服务层假 CLI 改用 `$CLAUDE_CONFIG_DIR/projects/<encodeCwd($PWD)>/<session>.jsonl` 定位转写（与 cwd 解耦），全部 crag/slot 单测通过。

**43 真机（`crag_antiban_e2e.py`，真 claude 2.1.353，crag `caller` 模式）**：两轮（turn1 200 `toolu_mock0108`、turn2 200 续接 `tool-result-seen`），新抓包 raw 108/109 中 `/root`、`m0-verify`、`slotkernel`、`turn-`、`acct-1/acct-2`、`behind a gateway` 出现次数均为 **0**；出站 cwd 行只有 `Primary working directory: /home/user/work` 与 `Working directory: /home/user/work`；`/home/user/work` 在主机上已创建；结束后无残留 claude 进程。验证脚本自动恢复 crag 设置与两账号上游地址。

**边界**：`/home/user/work` 对 `preserve_native`/`merge_native` 的内层内置工具是真实可写目录（Bash 的默认 cwd），多账号共享同一路径——这是刻意选择的中性外观，不提供 per-account 文件系统隔离（VM/KVM 边界未变）；旧快照只在续轮被读入内存时擦除，`sessions.json` 磁盘文件本身不会回写净化（升级后每个旧会话首次续转即净化并随快照保存覆盖）。

### 11.14 防封：crag 逐轮原生进程的出站 wire 观测进漂移环（2026-12-24）

**问题**：`slotkernel` 的 wire 漂移环（`GET /api/v1/admin/slot-kernel/wire`、`slotkernel_wire_drift_score`）此前只由 HTTP 转发路径的 `recordSlotWireSample` 采样，crag 逐轮原生进程经本地遥测硬闸（`telemetry.egress_block` 的 MITM 代理）发往上游的 `/v1/messages` 一条都进不了环——43 实测 admin `/wire` 返回 `{"samples": []}`，crag 出站指纹/计费头是否漂移处于盲区。

**实现**：
- crag 内核 `prepareEnv` 在启用 `telemetry.egress_block` 且硬闸已启动时，把进程代理 URL 写成带账号标记的 `http://crag-a<上游账号ID>:x@127.0.0.1:<端口>`（账号 ID 即本轮实际使用的上游账号）。Node 代理客户端会把 userinfo 编成 `Proxy-Authorization: Basic`，实测 2.1.353 对 `CONNECT api.anthropic.com:443` 与绝对 URI 明文 `POST http://…/v1/messages` 都携带。
- `TelemetryGate` 新增 `OnAPIRequest` 回调；`SetService` 注入后闸门在放行转发前调用 `observeRequest`：仅对 `POST` 且路径以 `/v1/messages` 结尾的请求缓冲请求体（读完后 `io.NopCloser` 原样放回，不改写任何字节），收集小写头名与 `anthropic-beta` token，连同账号 ID 交给回调。CONNECT 分支在 hijack 前用 `taggedAccountID` 从 `Proxy-Authorization` 解析 `crag-a<N>` 并传入 `serveMITM`；明文分支 `ServeHTTP → forwardPlain` 同理解析。
- 明文分支转发前 `Header.Del("Proxy-Authorization")`：账号标记只给本地闸门看，绝不出现在发往上游的请求头里（单测断言上游未收到该头、样本 `header_names` 也不含它）。
- `SlotKernelService.observeAPIRequest` 按 `wire.capture_enabled` / `wire.sample_rate` 采样（与 HTTP 路径同一套概率），解析请求体 `model`，调用既有 `WireSampleFromBody`（`ClassifyWireSample` + `ComputeBetaSetHash`）入环；未带标记的旧常驻槽代理请求不在这里采样（仍由 HTTP 转发侧直接采样），被硬闸拦截的路径（如 `/api/eval/`）不产生样本。
- 脱敏口径不变：环里只存头名、beta 集合摘要、billing/cch/fp3/版本判定与 reasons，不存头值、不存请求体。

**单测**：
- `TestTaggedAccountID`（`crag-a42:x`、`crag-a9002:pw` 解析正确；`other:y`、`crag-a0:x`、`crag-ax:x`、空头、nil 请求均为 0）。
- `TestTelemetryGate_WireObserverAttributesCragTraffic`（真实闸门 + 本地 mock 上游：带标记的代理 URL 发 `/v1/messages` → 恰一条样本、`account_id=9012`、`model=claude-opus-4-5`、`beta_set` 非空；上游未收到 `Proxy-Authorization`、样本头名不含 `proxy-authorization`；无标记代理请求不增样本（负对照）；`/api/eval/` 被硬闸拦截不增样本）。
- `TestPrepareEnv_TaggedTelemetryGateProxy`（crag `prepareEnv` 在 `egress_block` 开启时产出 `http://crag-a43:x@127.0.0.1:<port>`）。

**43 真机（`crag_wire_e2e.py`，真 claude 2.1.353，`wire.sample_rate=1.0`，crag `caller` 模式）**：调用前 admin `/wire` 样本数 0 → 两轮 crag 请求后样本数 2（`account_id` 1 与 2 各一条，`model=claude-opus-4-5`），样本字段 `has_billing=true cch_present=true cch_match=true fp3_match=true fp_version_match=true reasons=null`，`beta_set=f225244685b6`，头名含 `anthropic-beta`、`x-claude-code-*`、`user-agent` 等且不含 `proxy-authorization`；结束后无残留 claude 进程；脚本把 `wire.sample_rate` 还原为 0.1、`crag` 还原为 `{enabled:true, persona_preset:official_full, continuation_ttl_seconds:60, native_tools_mode:caller}`，恢复 PUT 返回 200。

**边界**：观测只在 `telemetry.egress_block=true`（出站经本地硬闸）时生效；`egress_block=false` 直连上游时 crag 出站没有第三方观测点，不进漂移环（HTTP 路径的 `recordSlotWireSample` 不受影响）。闸门每次采样缓冲整个请求体（上游请求体本来就由进程整块写出，量级为单轮 prompt），仅限 `/v1/messages` POST。

### 11.15 防封：响应侧计费/限流漂移监控（2026-12-24）

**动机**：上游可用 `usage.service_tier` 与 `anthropic-ratelimit-unified-status` 响应头把「非标准档位」或「被限流/降级」的账号标出来；此前网关只观测出站请求指纹（§11.14），响应侧这些信号完全没读（`grep service_tier` 在响应路径无命中），账号被悄悄降级/限流时运维无感知。参考 claude-for-you `billing-monitor.ts`：`service_tier != "standard"` 或 `unified-status ∉ {allowed, allowed_warning}` 即告警，60s 冷却。

**实现**（`internal/slotkernel/billing_monitor.go` + 两路接入点）：
- `BillingMonitor.Observe(accountID, serviceTier, header)`：记录每次观测（`observed_count`、按账号 `by_account`），`service_tier` 非空且 ≠ `standard`、或 `anthropic-ratelimit-unified-status` 非空且 ∉ `{allowed, allowed_warning}` 时递增 `non_standard_count`/`non_standard_by_account`，并在距上次告警 ≥60s 时产生 `BillingAlarm`（`reasons: service_tier=<tier>` / `unified-status=<status>`，附 `representative-claim` 头值）。只观测、不阻断、不改写任何响应。
- `ExtractAnthropicServiceTier(body)`：同时解析非流式 JSON（`usage.service_tier`）与流式 SSE（逐行 `data:` 取最后一个非空 `message.usage.service_tier`/`usage.service_tier`，`message_start` 的首值与 `message_delta` 的末值都覆盖）。
- **crag / MITM 路径（`gate.go`）**：`TelemetryGate` 新增 `OnAPIResponse` 回调，`SetService` 注入 `SlotKernelService.observeAPIResponse`。TLS 终结的 CONNECT 分支在已读出完整响应体后、写回客户端前，对带账号标记（§11.14）的 `/v1/messages` 响应调用 `OnAPIResponse(acctID, resp.Header, body)`；明文代理分支用 `io.TeeReader` + 1 MiB 上限的 `boundedMirror` 边转发边镜像响应体，客户端读完后再回调，不改变转发字节。
- **HTTP 路径（`slot_billing_observe.go`）**：`GatewayService.recordSlotBillingResponse(account, headers, body)`（非流式）与 `recordSlotBillingTier(account, headers, tier)`（流式，`slotBillingSniffer` 在 SSE 行里嗅探 `service_tier`）。接入 4 个响应处理器：`gateway_upstream_response.go` 的 `handleStreamingResponse`（UpdateSessionWindow 后挂 defer sniffer，`processSSEEvent` 每行喂 sniffer）与 `handleNonStreamingResponse`（`observer.ObserveAnthropic` 后调用）；`gateway_anthropic_passthrough.go` 的 `handleStreamingResponseAnthropicAPIKeyPassthrough`（`processCompleteEvent` 喂 sniffer）与 `handleNonStreamingResponseAnthropicAPIKeyPassthrough`。仅当 `GatewayService.slotKernel != nil` 时生效。
- **admin 暴露**：`GET /api/v1/admin/slot-kernel/billing` 返回快照（`observed_count/non_standard_count/alarm_count/last_observation/last_alarm/cooldown_seconds/by_account/non_standard_by_account`）；`GET /api/v1/admin/slot-kernel/overview` 增加 `billing` 字段。
- **指标与告警**：`slotkernel_billing_observed_total` / `slotkernel_billing_nonstandard_total` / `slotkernel_billing_alarm_total`；`DefaultAlertRules` 追加第 6 条 `SlotKernelBillingNonStandard`（`increase(slotkernel_billing_nonstandard_total[5m]) > 0`，`for: 1m`，`severity: warning`），`?format=alerts` YAML 随之带出。

**单测**：
- `internal/slotkernel/billing_monitor_test.go`：`TestBillingMonitor_StandardTierAndOKStatusDoNotFlag`（standard/allowed、allowed_warning 不告警）、`TestBillingMonitor_BadTierOrStatusFlagsAndAlarmsWithCooldown`（priority、rejected、冷却期内不重复告警、冷却后再次告警、按账号计数）、`TestIsBillingUnifiedStatusOK`、`TestExtractAnthropicServiceTier`（JSON、SSE 首值/末值取最后非空、缺失返回空）、`TestTelemetryGate_BillingObserverOnPlainAndTunnel`（真实明文代理分支走 httptest 上游：带标记代理 URL → `observed=1/nonstandard=1/alarm=1/account=77`，`reasons` 含 `service_tier=priority`/`unified-status=rejected`，`representative_claim=five_hour`，metrics 三个计数均为 1；未标记请求仍计入观测但不归属账号）。
- `internal/service/slot_billing_observe_test.go`（`-tags unit`）：`TestRecordSlotBillingResponse_FeedsMonitor`（priority+rejected → 观测/非标准/告警各 1 + metrics；standard+allowed 不告警；空 body / nil account / nil slotKernel 护栏）、`TestSlotBillingSniffer_KeepsLastTierFromSSE`（`standard` → `batch` 取末值；空流不置 tier）。
- `metrics_test.go` 改名为 `TestDefaultAlertRules_SixRulesWithNames`（顺序追加第 6 条，断言其表达式中含 `billing_nonstandard_total`），`TestRenderAlertsYAML_ContainsRuleNamesAndParses` 断言 6 条规则。

**43 真机（`crag_billing_e2e.py`，真 claude 2.1.353，`crag.native_tools_mode=caller`，新增 `mcp_mock_billing.py` 两个变体：`:18921` 发 `usage.service_tier=priority` + `anthropic-ratelimit-unified-status: rejected`，`:18922` 发 `standard` + `allowed`）**：
- 阶段 A（非标准，accounts 1/2 → `:18921`）：crag 两轮（turn1 `tool_use` `toolu_billNNNN` → turn2 `tool_result` 200 文本）后 `observed_count 0→2`、`non_standard_count 0→2`、`alarm_count 0→1`，`last_observation.service_tier=priority`、`unified_status=rejected`、`representative_claim=five_hour`，`last_alarm.reasons=["service_tier=priority","unified-status=rejected"]`。
- 阶段 B（标准对照 → `:18922`）：`observed 2→3`，`non_standard` 保持 2，`last_observation` 为 `standard/allowed`。
- 阶段 C：`/metrics` 含三个 `slotkernel_billing_*_total`；`?format=alerts` YAML 含 `SlotKernelBillingNonStandard`。阶段 D：`/overview.billing` 快照存在。脚本还原 settings 与账号 URL 为 `:18915`（均 200），`FAILURES []`。
- HTTP 回退路径真机（`http_billing_probe.py`）：请求带 `temperature:0.5` → crag 显式回落 HTTP → 经账号代理 `:18910` 得 200 SSE；`observed 3→4`、`non_standard` 不变、`last_observation {service_tier:"", unified_status:"", account_id:2}`——证明 HTTP 响应路径的 `recordSlotBillingResponse/recordSlotBillingTier` 钩子确实被调用并记录了一次观测（实验室 `tls_mock_proxy` 响应本身不含 `service_tier`/unified 头，故字段为空：为空不告警）。实验：把账号直连 `custom_base_url` 的 HTTP 回退探针（`http_billing_probe2.py`）在 43 实验室返回 502 `upstream_error`（HTTP 直连自定义 base URL 的实验室环境限制，非本钩子问题；已还原账号）。

**边界**：监控为纯观测（只读响应体/头），不阻断、不改写、不影响计费；crag/gate 侧只有 `telemetry.egress_block=true` 时响应经本地硬闸才被观测（与 §11.14 相同前提），HTTP 路径不依赖硬闸；明文代理分支镜像上限 1 MiB（超出部分不参与 tier 解析，头仍解析）；状态在内存中，重启清零；告警冷却为全局 60s（非按账号）。

### 11.16 隐藏注入：人格注入 + 对调用方隐藏痕迹（2026-12-24）

**动机**：crag 用原生 CC 进程服务第三方调用方，经 `prompt_spec` 注入 CLI 身份/环境块后，上游按注入后 token 计费、回复文本里也可能复述注入内容。vm2api 的做法是「注入 + 隐藏」（`crs-persona-usage.mjs`）：① 从对调用方可见的 usage 中扣掉注入人格的 token；② 在响应/SSE 中把注入的提示词文本遮掉；③ `usage_logs` 记扣减后的 usage（原始上游 usage 仍在请求级尝试记录里）。ikun2api 此前只有 `persona_preset`，没有任何隐藏逻辑，属于「注入了但没藏」。

**实现**（`internal/personamask` 为纯算法包，接线在 `cragkernel/persona_hide.go`、`service/gateway_crag_hidden.go`、`service/gateway_crag_forward.go`、`cragkernel/prompt_spec.go`）：
- **开关**：隐藏注入**默认开启**（`crag.enabled=true` 时即生效，无需任何手写配置）。`slot_kernel_settings.crag.usage_passthrough_presets` 只是按预设的退出开关：缺省 / 该预设无条目 = 隐藏；`{"official_full": false}` 才回到原样透传（`official/official_full/zero/custom` 可选）。官方客户端豁免：`IsClaudeCodeClient(ctx)` 或 `c.GetBool(ctxkey.NativeClaudePassthrough)` 为真时仍走原样透传（真 CC 客户端自带 billing header + 身份，不能再遮）。未知预设名在 `ValidateSlotKernelSettingsStruct` 拒收。
- **隐藏计划（`ResolveCragPersonaHideForTurn`）**：对当前预设调用 `spec.Synthesize` 得到注入后块，去掉调用方自己提供的块（调用方 system、首条用户文本出现在注入块里的不算注入）；注入块按 `floor(len/4.2)` 估算隐藏 token（`personamask.EstimatePersonaHideTokens`），`official*` 预设额外计入 `CLIBillingIdentity` 与 `BehaviorGuidance`；最小可见输入以调用方侧字符量 `7+max(1,chars/5)` 估算（`EstimateCallerMinInputTokens`）。经 `personamask.BoxHide(uncached, cacheHide, overlay, tools, minInputTokens, cachedPrefix=true)` 得到 `HidePlan{InputHide, CacheHide, CachedPrefix, MinInputTokens}`。
- **usage 扣减（对齐 vm2api `hidePersonaUsage`，`personamask/buckets.go`）**：`visible = input + cache_read + cache_creation`，下限 `min(visible, Max(1, MinInputTokens))`，可隐藏量 `rest = visible - floor`；`totalInputHide = InputHide`、`totalCacheHide = CacheHide`；当 `CachedPrefix` 且 `InputHide > input_tokens` 时把超出 input 的部分并入 cache 桶（`totalCacheHide += InputHide - input_tokens; totalInputHide = 0`）。先扣 cache 桶（`cache_read` → 嵌套 `cache_creation.ephemeral_1h` → `ephemeral_5m` → 平铺 `cache_creation_input_tokens`），再扣 uncached `input_tokens`（同步镜像 `prompt_tokens`、`prompt_tokens_details.cached_tokens`、`cache_creation` 总和），最后重算 `total_tokens = input + output`，负数钳 0。`ApplyPlanToMap` 当 `InputHide/CacheHide/CachedPrefix` 任一非零走桶模式，否则回退旧的单总量 `DeductUsageMap`。扣减作用于 `message_start.message.usage`、`message_delta.usage`、非流式 `usage` 字段，以及 `ForwardResult.Usage`（`cragHideClaudeUsage`，usage_logs 因此记隐藏后的数字）。
- **响应遮罩（`personamask`）**：`BuildConfig(targets, billing=true, replacement="")`：精确目标 ≥12 字符、≥60 字符段落按 `\n\n` 拆分、最长优先、去重、上限 512 条；`Billing=true` 额外按整行丢弃大小写不敏感的 `x-anthropic-billing-header:` 行（含未闭合超长行）。
  - **流式**：`personamask.SSEWriter` 包在 `slotkernel.Bridge` 的 `SSEWriter` 外（`cragHiddenSSEWriter`）。`content_block_start` 的初始文本进 `Push`，`content_block_delta` 的 `text_delta.text`/`thinking_delta.thinking` 逐块 `Push`：命中目标的字符被替换为空、跨块前缀留在缓冲里（64 KiB force-flush 保留 rune 边界与完整匹配前缀）；整块被遮成空时该 delta 事件不下发；`content_block_stop` 前先冲刷尾巴（必要时合成一个 `content_block_delta`）；`message_delta`/`message_stop`/`error` 先冲刷所有未关块再发事件；`tool_use`/`input_json_delta`/`signature_delta`/`ping` 原样透传。`message_start` 的 `message.usage` 与 `message_delta.usage` 在同一层扣减。
  - **非流式**：`MaskResponseBody`（`content[].text`/`thinking`、`message.content`、顶层字符串 `content`）→ `HideUsageInBody`（顶层 `usage` 与 `message.usage`）。
- **zero 预设对齐 vm2api**：`PresetZero` 身份改为 `Identity{Text: CLIBillingIdentity, InSystem:false, InBilling:true, BillingKey:"prompt", BillingFormat:"angle"}`，`Synthesize` 产出首块 `x-anthropic-billing-header: <billing> prompt=<You are Claude Code, Anthropic's official CLI for Claude.>`（此前 zero 只保留调用方块，无身份，上游 OAuth 资质门槛不满足）。
- **`HideMask` 空判定**：`Plan.InputHide<=0 && Mask.Empty()` 时 `Enabled=false`，接线处退化为原样透传，不包 writer、不改 payload。

**单测**：`internal/personamask/personamask_test.go` 89 用例（mask 配置/流式前缀/跨块目标/64 KiB/usage 扣减各桶/SSE writer start-delta-stop 尾巴/空 delta 抑制/usage 扣减）；`internal/slotkernel` 中 prompt_spec zero 用例更新为 `TestPromptSpec_ZeroKeepsCallerPlusBillingIdentity`；`internal/service` `-tags unit`：`TestForwardViaCrag_HiddenInjectionMasksStreamAndDeductsUsage`、`_MasksNonStream`、`_OffByDefault`、`_OfficialClientExempt`。

**43 真机（真 claude 2.1.353 Linux + `mcp_mock_hidden.py` :18930，`crag_hidden_e2e.py` / `crag_official_exempt.py`）**：
- 实测时显式 `usage_passthrough_presets.official_full=true`（现在缺省即为开启），mock 文本 `HELLO ` `You are Claude ` `Code, Anthropic's official ` `CLI for Claude.` ` WORLD`，usage `input 30 / cache_creation 100 / cache_read 300 / output 7`：
  - 非流式 200：`content="HELLO  WORLD"`，usage `input 30 / cache_creation 100 / cache_read 221 / output 7`（430→351）。
  - 流式 200：`message_start.usage` 同上，delta 只剩 `["HELLO ", " WORLD"]`，注入文本跨 4 个上游 delta 被遮掉。
  - 上游请求 system 里同时含注入人格与调用方 system（隐藏只发生在上游→调用方方向，上游看到的仍是完整人格）。
- 开关关：200 原样文本含人格、usage 30/100/300（430）。
- `usage_logs` 行：id 201/202/203（流式/非流式隐藏）`input 30 / output 7 / cache_creation 100 / cache_read 221`，`total_cost 0.0010605`；id 204（关）`cache_read 300`，`0.0011`。**usage_logs 记扣减后数字**。
- 官方客户端形状（billing block `x-anthropic-billing-header: cc_version=2.1.353.e80; cc_entrypoint=sdk-cli;` + 身份 + `metadata.user_id` JSON 含 device_id/session_id + UA `claude-cli/2.1.353 (external, cli)` + `X-App: cli` + `anthropic-beta: claude-code-20250219`）：200，人格不遮，usage 430 原样。

**2.0.13 默认开启 43 实测**（`crag_hidden_default_e2e.py`，真 CLI 2.1.353，crag 配置里完全不带 `usage_passthrough_presets`）：非流式 200 `content` `"HELLO  WORLD"`、usage 30/100/221；流式 `message_start` usage 30/100/221、delta `["HELLO ", " WORLD"]`；上游 mock 原始请求仍带 persona（`x-anthropic-billing-header: cc_version=2.1.353.21f; cc_entrypoint=sdk-cli;` + `You are Claude Code, …`）与调用方 system；显式 `{"official_full": false}` 时原文 `HELLO You are Claude Code, Anthropic's official CLI for Claude. WORLD` 与 430 原样返回；官方形态请求（UA claude-cli/2.1.353 + billing block + metadata）豁免、原文与 430 不扣不擦；`usage_logs` id 221/222 = 30/7/100/221（默认开启落库即扣减），id 223/224 = 30/7/100/300（显式关闭原样）。全部断言 PASS，`FAILURES []`。

**默认值变更（2.0.13）**：`crag.usage_passthrough_presets` 缺省不再等于关闭——`PersonaHideEnabled` 在槽内核设置已配置 crag、且该预设未被显式写 `false` 时返回 true；显式 `{"official_full": false}` 保留原样透传路径（单测 `TestForwardViaCrag_HiddenInjectionDefaultOn` / `_CanBeDisabled` / `_OfficialClientExempt`）。

**边界**：遮罩是**精确字符串**匹配——模型换个说法复述身份（如口语化“我是 Claude Code”）不会被遮；隐藏不改变上游收到的请求，也不改变上游计费；原生 CC 进程的 billing header / SDK 身份句 / `# Environment` system-reminder 仍会发往上游（探针确认 `CLAUDE_CODE_DISABLE_ENVIRONMENT_INFO=1` 只去掉 `# Environment` 块，无法让上游看到零注入），隐藏注入的定位是「对调用方隐藏痕迹」而不是「对上游零注入」；usage 扣减是估算（字符/4.2 与 /5），不是精确 tokenizer；`usage_passthrough_presets` 对 M1 槽路径（`crag.enabled=false`）不生效。

**v3.0.10 · G10：独立开关 + HTTP mimic 回退纳入隐藏注入**
- **新开关 `crag.persona_hide_presets`**（`map[string]bool`，按 preset 控制，`official/official_full/zero/custom` 之外的键在校验时拒收）：优先于旧的 `usage_passthrough_presets`；旧字段保留为兼容读取，两者都缺省 = 隐藏。`official_full` 同时控制 HTTP mimic 回退路径（见下）。Console 快捷配置新增「隐藏注入遮罩（official_full）」开关，写入 `persona_hide_presets.official_full`。
- **HTTP mimic 回退（`/v1/messages` → OAuth 账号 + 非官方客户端）**：`gateway_forward.go` 在改写前抓取调用方原始 `system` 文本与基线字符数；上游成功后对 **最终出网 body**（已含 `applyClaudeCodeOAuthIdentityAttribution` 追加的 billing header + 身份句，以及开启注入时 `rewriteSystemForNonClaudeCodeWithPromptBlocks` 写入的指南块）与调用方原始 system 求差集，得到本请求真正注入的块（`cragkernel.MimicInjectedSystemTexts`），再经 `cragkernel.ResolveInjectedPersonaHide` 生成 `HideMask`。官方客户端 / NativeClaudePassthrough 豁免；`cragkernel.MimicPersonaHideEnabled` 读 `persona_hide_presets.official_full`（其次 `usage_passthrough_presets.official_full`），无设置时默认开。
  - 流式：`handleStreamingResponseWithHide` 中把每个上游 SSE 块（`processSSEEvent` 产出的 `outputBlocks`）先喂给 `mimicSSEMaskStage`（内部是 `personamask.SSEWriter`，emit 回调重建 `event:/data:` 帧），再把遮罩后的帧交给原有的 tool 名还原/签名还原/写出逻辑；写出前 `flush()` 冲刷被扣住的尾巴。`message_start` / `message_delta` 的 usage 在 `SSEWriter` 内扣减；`Forward` 返回前再经 `cragHideClaudeUsage` 扣减 `ForwardResult.Usage`（usage_logs 记隐藏后的数字）。
  - 非流式（含 `forceUpstreamStream` 聚合路径）：`handleNonStreamingResponseWithHide` 在最终 `c.Data` 前调用 `cragMaskAndHidePayload`（`MaskResponseBody` + `HideUsageInBody`），并把 `response.Usage` 经 `cragHideClaudeUsage` 扣减后返回。
  - 隐藏计划口径与 CRAG 相同：注入块（≥12 字符、去重、跳过动态边界行）按 `floor(len/4.2)` 估算 `InputHide`，可见下限 `EstimateCallerMinInputTokens(调用方基线字符)`，`BoxHide(..., cachedPrefix=true)`，`BuildConfig(targets, billing=true, "")`。调用方自己的 system 文本（被 `rewriteSystemForNonClaudeCodeWithPromptBlocks` 迁到 messages 的 `[System Instructions]`）不算注入，不遮不扣。
- **M1 旧槽路径（`crag.enabled=false`）**：`forwardViaSlot` 经 `BuildInitializeFrame` 把调用方 `turn.SystemBlocks` 原样作为 `systemPrompt` 下发，网关自身不注入任何块，因此没有可遮/可扣的注入物；`persona_hide_presets` 对 M1 仍是空操作（与旧口径一致）。
- **未覆盖边界**：OpenAI 协议入口的转换路径（`gateway_forward_as_chat_completions.go` / `gateway_forward_as_responses.go` 经 `applyClaudeCodeOAuthMimicryToBody` 注入，以及 `gateway_count_tokens.go` 计数接口——计数接口不回传文本也不产生 usage）不在本次遮罩范围内；遮罩仍是精确字符串（含 billing header 整行正则），不复述/改写的转述不会命中。
- **测试**：`internal/cragkernel` `TestPersonaHideEnabledForName_PersonaHidePresetsOverridesLegacyMap`、`TestMimicPersonaHideEnabled_Switches`、`TestResolveInjectedPersonaHide_ComputesPlanAndTargets`、`TestMimicInjectedSystemTexts_DiffsOutboundAgainstCaller`、`TestSystemTextsFromValue_AndBaselineChars`；`internal/slotkernel` `TestValidateSlotKernelSettings_CragPersonaHidePresets`；`internal/service` `-tags unit` `TestForwardHTTPMimic_HidesInjectedIdentityAndDeductsUsage`、`_PersonaHidePresetsCanDisable`、`_StreamHidesInjectedIdentityAndDeductsUsage`、`_WithPromptInjectionHidesGuidanceAndEnv`；前端 `SlotKernelView.spec.ts` 新增 `persists the persona hide toggle into persona_hide_presets.official_full`。

### 11.17 原生路径的账号限流/会话窗回写（2026-12-24）

**动机**：HTTP 路径在 429/529 时调 `RateLimitService.HandleUpstreamError`、成功时调 `UpdateSessionWindow`；crag 与 M1 槽原生路径此前完全不调（grep `rateLimitService` 在 `gateway_crag_forward.go`/`gateway_slot_forward.go`/`internal/slotkernel/*.go` 为 0 命中），原生请求把账号打到限流后网关不会冷却该账号，`:claude` 侧的 5h 窗与被动利用率也不刷新，账号调度与防封遥测脱节。

**实现**：
- `TelemetryGate.OnAPIResponse` 签名扩为 `func(accountID int64, statusCode int, header http.Header, body []byte)`，MITM 与明文两条分支都把 `resp.StatusCode` 传进来。
- `SlotKernelService.observeAPIResponse`：计费监控（§11.15）之后调用 `responseObserver` 回调；新增 `SetResponseObserver(fn)` 注入点。
- `GatewayService.SetSlotKernel(k)` 在 `rateLimitService != nil && accountRepo != nil` 时注册 `s.observeSlotKernelUpstreamResponse`（`internal/service/slot_kernel_ratelimit.go`）：10s 超时 goroutine + panic recover（日志 `slot_kernel_ratelimit_writeback_panic`）；`accountRepo.GetByID` → `status >= 400` 走 `HandleUpstreamError(ctx, account, status, header, body, model…)`（model 取 `slotKernel.LastObservedModel(accountID)`，由闸门 `observeAPIRequest` 记录 `/v1/messages` 请求体里的 model，上限 4096 账号），否则走 `UpdateSessionWindow(ctx, account, header)`。
- **M1 槽也归属到账号**：`TryLease` 以前把 `boundProxy` 直接设为不带标记的 `gateURL`，闸门 `taggedAccountID` 返回 0 → M1 槽的响应从未被计入观测。新增 `slotkernel.TaggedProxyURL(proxyURL, accountID)` 把 `crag-a<ID>:x` userinfo 盖到闸门 URL 上，`lease.go` 改用它；crag 内核此前已带同格式标记（§11.14）。未标记的直连 HTTP 回退流量不经过闸门，仍由 HTTP 路径自己的 `HandleUpstreamError`/`UpdateSessionWindow` 覆盖。

**前提**：gate 只有在 `slot_kernel_settings.telemetry.egress_block=true` 时才启动并承载 crag/slot 出站流量；关闭时原生路径没有回写（与 §11.14/§11.15 同一前提）。

**43 实测**（`writeback_e2e.py` + `mcp_mock_rl.py`，真 CLI crag 原生路径，账号 1）：`window` 模式（200 + `anthropic-ratelimit-unified-status: allowed`、`5h-status: allowed`、`5h-reset: now+7200`、`5h-utilization: 0.42`、`7d-utilization: 0.10`）→ 账号 `session_window_status=allowed`、`session_window_end≈now+7200`、`session_window_start=end-18000`、`extra.session_window_utilization=0.42`、`passive_usage_7d_utilization=0.10`，未限流；`429` 模式（`rate_limit_error` + `5h-status: rejected` + `5h-reset: now+10800` + `5h-utilization: 1`）→ `rate_limit_reset_at≈now+10800`、`rate_limited_at` 置位；`529` 模式（`overloaded_error`）→ `overload_until≈now+600`；`clear-rate-limit` 后三项清空。429/529 时内层 CC 会重试（mock 各收到 9 次），客户端最终看到 `slot_timeout` 错误事件，但账号状态回写在首次响应即已落库。

**单测**：`internal/slotkernel` `TestTaggedProxyURL_StampsUserinfo` / `_RoundTripsThroughProxyAuthorization`（盖标记、保留原 host/port/query、已有 userinfo 替换、空/非法 URL 原样、Basic 头还原账号 id）、`TestTelemetryGate_OnAPIResponseGating`（status/header/body 三参到位，accountID<=0 或空 body 不触发，529 原样透传）、`TestSlotKernel_ObserveAPIRequestRecordsLastModel`、`TestTryLease_TagsTelemetryGateProxyWithAccount` / `_DoesNotTagProxyWhenGateDisabled`；`internal/service` `-tags unit` `TestObserveSlotKernelUpstreamResponse_SuccessUpdatesSessionWindow`（200 → 5h 窗 end=unified-5h-reset、start=end-5h、status=allowed、被动利用率采样、无 overload）、`_529SetsOverload`（529 → SetOverloaded，未来时间，不写 session window）、`_429WindowExhaustedMarksRateLimited`（429 rejected + reset → SetRateLimited(reset)，不写 session window/overload）、`_Guards`（nil / 非正账号 / 未知账号安全返回）、`TestSetSlotKernel_InstallsResponseObserver`（SetSlotKernel 装 observer，经真实 `TelemetryGate.OnAPIResponse` 529 触发 SetOverloaded）、`TestSetSlotKernel_NoRateLimitServiceLeavesObserverUnset`（缺限流服务不装 observer，计费观测仍记录）。

### 11.18 模拟模板灰度与计费告警自动回滚（P1-2，2026-12-24）

**动机**：调研报告 P1-2——给「模拟 system 模板」加 candidate 与 canary_percent，账单告警把 candidate 置为 tripped 直到人工 reset（参考 claude-for-you `src/canary.ts`：`decide/recordRequest/trip/reset/snapshot`，随机分流；这里改为确定性分桶）。

**实现**（`internal/slotkernel/canary.go`、`internal/service/slot_kernel_canary.go`、`internal/service/slot_kernel_wiring.go`、`gateway_crag_forward.go::canaryMimicPromptBlocks`、3 个 mimic 调用点、admin handler + routes）：
- **状态**：`CanaryConfig{Candidate, Percent, Tripped, TrippedAt(ms), TrippedReason}` 持久化在 settings 键 `slot_kernel_canary`；`ProvideSlotKernelService` 启动时 `Restore`，并给控制器装 `persist` 回调（5s 超时写回，失败记日志 `slot kernel canary persist failed`），所以 trip 后进程重启仍保持 tripped。
- **分流**：`TemplateCanary.Decide(accountID)`：无 candidate → `no-candidate`；`percent<=0` → `disabled`；`tripped` → `tripped`（且记 stable 计数）；否则 `bucket = accountID % 100`（负 ID 归一）`< percent` → `bucket-candidate` 并返回 candidate blocks，否则 `bucket-stable`。计数 `candidate_requests`/`stable_requests` 在内存快照里。
- **生效点**：OAuth mimic 的 system 块重写三处——`/v1/messages` HTTP 路径（`gateway_forward.go`）、chat completions/responses 兼容路径（`applyClaudeCodeOAuthMimicryToBody`）、count_tokens（`gateway_count_tokens.go`）：`claudeOAuthSystemPromptBlocksForModel` 之后若 canary 判定为候选，则用 candidate blocks 替换 stable blocks 传给 `rewriteSystemForNonClaudeCodeWithPromptBlocks`（候选按账号稳定命中，不随请求抖动）。
- **自动回滚**：`ObserveBillingResponse` 产生 `BillingAlarm`（任一非 `standard` tier 或 unified-status 非 OK，§11.15）时调 `s.Canary().Trip("billing_alarm: <reasons>")`。`Trip` 只在 canary 激活（candidate 非空且 percent>0）且尚未 tripped 时生效，置位后持久化；此后 `Decide` 一律返回稳定模板，直到人工 reset。**是全局任一告警即 trip，不区分告警来自候选流量还是稳定流量**（fail closed 取向，与参考实现一致）。
- **admin**：`GET /api/v1/admin/slot-kernel/canary` → `{snapshot, config}`；`POST /api/v1/admin/slot-kernel/canary`：`{candidate, percent}` 设置候选并清 tripped（视为人工 reset，候选经 `ValidateClaudeOAuthSystemPromptBlocksConfig` 校验，与 `claude_oauth_system_prompt_blocks` 同格式：JSON 数组或 `{blocks:[…]}`）；`{reset:true}` 只清 tripped；`{percent}` 仅改比例。

**单测**：`internal/slotkernel/canary_test.go`：`TestTemplateCanary_InactiveByDefault`、`_DeterministicBucketSplit`（0/3/9/100/109 命中、10/11/99/110 稳定、计数 5/4）、`_PercentZeroAndNegativeIDs`（0=disabled、150 钳到 100、负 ID）、`_TripStickyAndReset`（重复 trip no-op、trip 后全落 stable、Reset/Configure 清 tripped、persist 回调）、`_RestoreNoPersist`、`_Concurrent`（32 goroutine×200 无丢计数）、`TestBillingAlarmTripsCanary`（standard/allowed 不 trip，priority/rejected trip 后不再选候选）、`TestSlotKernelService_CanaryLazyInitAndPersist`。

**43 实测**（`canary_e2e.py`，第三方客户端带 crag 不支持的 `container` 键走 HTTP mimic，经账号代理 `:18910`，模板从 `tlsmock-raw` 解密请求体核对）：`enable_claude_oauth_system_prompt_injection=true` + 候选 `[{text:"CANARY_E2E_CANDIDATE_SENTINEL {billing_header}"},{text:"{claude_code_system_prompt}"}]`、`percent=2` → 账号 1（1<2）上游 system 为候选模板（含占位符展开后的 billing 头与官方 CLI 句），账号 2（2≥2）为默认稳定模板；账号 1 切到 `:18921` 发一轮 crag 工具调用 → `tripped=true`、`tripped_at=1798111285936`、`tripped_reason=billing_alarm: service_tier=priority,unified-status=rejected`，随后账号 1 再走 mimic 得到稳定模板（`stable_requests` 计数 +1）；重启网关（pid 47566 → 新进程）后 `tripped/reason/candidate/percent` 全部还在；`{reset:true}` 后账号 1 重新命中候选模板，`{percent:0}` → `active=false`。注意：计费告警有全局 60s 冷却（内存态），冷却期内告警不会重复触发也不会 trip，E2E 需等过冷却或重启网关。

**边界**：canary 只覆盖 OAuth mimic（HTTP）路径的 system 模板；crag 原生路径的 `persona_preset`/`custom_blocks` 不在灰度范围（走 `crag` 设置，无 candidate 概念）；trip 为全局粘性，不按账号隔离，也不会自动切回候选；候选被 trip 后其 `TrippedAt/TrippedReason` 可在 admin 快照里看到；请求计数仅内存，重启归零。

### 11.19 CRAG 冷启动历史导入、服务端工具拒绝、时区/locale、跨账号隔离（2.0.16，2026-12-25）

- **冷启动历史导入**：`slotkernel.SlotTurn` 新增 `History`（`ParseSlotTurn` 保留触发消息之前的全部 `messages`：text、`tool_use`、`tool_result`）。`cragkernel/history_seed.go` 的 `buildCallerHistorySeedRows` 在无快照且无 handoff 的冷启动时用调用方历史合成 CLI transcript（user/assistant/tool_result 行与 `prompt_snapshot` 附件；uuid/parentUuid 链、`sessionId=nativeID`、cwd、version、entrypoint=sdk-cli），以 `--resume nativeID` 启动真实 CLI；触发消息仍由 `BuildUserFrame` 单独发送。历史中含非文本块时 `turn.HistoryNonText=true`，`tryCragForward` 回退既有 HTTP 路径。
- **快照一致性**：存在快照时 `snapshotMatchesHistory` 比对存储的可见文本序列与调用方历史；一致则沿用原 `--resume`；不一致时丢弃旧快照、用调用方历史重建新 native 会话（首条 user 文本变化也会改变 session key，属既有设计）。
- **服务端工具不桥接**：`web_search_20250305`、`code_execution_20250522`、`bash_20250124` 等非 `custom` 类型或缺少 `input_schema` 的工具，`ParseSlotTurn` 记入 `NonBridgeableTools`（仍保留旧结构补空 schema 行为以兼容 M1 单测）；CRAG 路径遇到即返回 `400 invalid_request_error`（`crag kernel: tools not bridgeable through native transport: <names>`），不回退 HTTP。自定义工具（`type=custom` 或省略 `type`，且带 `input_schema`）照常桥接。
- **时区/locale**：`SlotCrag` 新增 `timezone`（IANA 名，`ValidateSlotKernelSettingsStruct` 用 `time.LoadLocation` 校验）与 `locale`；`prepareEnv` 在 `crag.timezone` 非空时设置 `extra["TZ"]`（覆盖默认 UTC），`Synthesize` 的环境段传入 `Timezone`/`Locale`，`renderEnvironment` 输出 `Timezone:` 与 `Locale:` 行。留空保持原 UTC 行为。
- **跨账号续接隔离**：`sessionSnapshot.AccountID`（`account_id`）与 `ledger.Handoff.OriginAccountID`（`OriginAccountID`）记录来源账号。纯文本续接落到另一账号且调用方带历史时，丢弃旧快照并以新 nativeID 从调用方历史重建会话；无历史时仅用 `stripForeignThinkingSeed` 去掉旧账号的 thinking 块后继续。handoff 跨账号时同样剥离旧账号 thinking。租户粘性（按 API key）不变。
- **验证**：`go test ./internal/slotkernel/ ./internal/cragkernel/` 与 `go test -tags unit ./internal/service/ -run 'TestForwardViaCrag|…'` 全绿；实验机真 CLI 2.1.353 冷启动多轮历史（Bob/Paris）出现在上游 messages，时区/locale 出现在 system `<env>` 与 CLI TZ，跨账号新会话 ID 不同。

## 12. 镜像内置 Claude Code CLI 与首次启动自动配置（v3.0.7，2026-12-26）

### 12.1 镜像内置

- 三个 Dockerfile（`Dockerfile`、`Dockerfile.localbuild`、`Dockerfile.goreleaser`）的最终镜像阶段都会下载 npm 官方 musl 版 Claude Code CLI 并解压到 `/opt/claude-code/claude`（同时带 `LICENSE.md` / `README.md`）：
  - `linux/amd64` → `@anthropic-ai/claude-code-linux-x64-musl@2.1.353`
  - `linux/arm64` → `@anthropic-ai/claude-code-linux-arm64-musl@2.1.353`
- 构建参数：`CLAUDE_CODE_VERSION`（默认 `2.1.353`，须与代码里的 `claude.SlotKernelTargetVersion` 一致）、`CLAUDE_CODE_BASE_URL`（默认 `https://registry.npmjs.org`，镜像源可覆盖）。
- 下载后按 tarball 的 sha512 校验（值硬编码在 Dockerfile 中，amd64 `c0b15ccd…b149`、arm64 `807eff6f…3536`），解压后 `chmod 755`。Alpine 原生即可执行，不再需要宿主机的 `/opt/crag-lab` 挂载或 glibc loader 包装脚本。
- release.yml 在构建 `linux/amd64` 镜像后会实际运行 `/opt/claude-code/claude --version` 断言 `2.1.353 (Claude Code)`；`linux/arm64` 镜像在 CI 里校验文件存在且可执行（CI runner 为 x86_64，不做 QEMU 执行）。

### 12.2 首次启动自动写入默认配置

新增 `backend/internal/service/slot_kernel_bundled.go`，在 `ProvideSlotKernelService` 开头（数据库迁移完成之后、服务启动之前）调用 `SeedBundledSlotKernelSettings`：

- 仅当 `settings` 表里**没有** `slot_kernel_settings` 行时写入；管理员保存过的任何配置（哪怕 `enabled=false`）都不会被覆盖。
- 仅在探测到 Claude CLI（默认 `/opt/claude-code/claude`，可用 `IKUN_CLAUDE_CLI_PATH` 覆盖）存在、可执行且 `--version` 输出与 `claude.SlotKernelTargetVersion`（2.1.353）一致时写入；CLI 缺失时保持未配置（默认禁用），版本不一致/不可执行时记日志并保持禁用（fail-closed）。
- 写入内容（通过 `ValidateSlotKernelSettingsStruct` 严格校验）：`enabled=true`、`version=2.1.353`、`default_mode=slot`、`modes.slot=[anthropic-oauth]`、`process.cli_path=/opt/claude-code/claude`、`process.required_version=2.1.353`、`process.max_procs=1`、`process.args` 为默认白名单参数、`capacity.max_slots=2`、`capacity.max_slots_per_account=1`、`capacity.queue_timeout_seconds=120`、`telemetry.egress_block=true`（闸门按账号绑定代理出站）、`egress.require_bound_proxy=true`、`crag.enabled=true`、`crag.persona_preset=official_full`、`crag.continuation_ttl_seconds=60`、`crag.native_tools_mode=caller`、`crag.working_dir=<DATA_DIR>/slotkernel/work`、`crag.timezone=$TZ`（合法 IANA 时）。
- 关闭自动写入：`IKUN_SLOT_KERNEL_AUTOSEED=false`（或 `0`/`off`/`no`）；也可在首次启动前于管理面手动保存一份 `slot_kernel_settings`。
- 写库后立即 `provider.Invalidate()`，同一个进程里无需重启即生效；日志输出 `[slotkernel] seeded bundled defaults: cli_path=… cli_version=… crag=official_full`。

### 12.3 使用条件

- 需要给 Anthropic OAuth 账号绑定可用代理（`egress.require_bound_proxy=true` 时，无代理账号走 CRAG 会返回 `503 slot_no_proxy`，不会直连）。在管理面「代理」里添加代理后，新建/编辑账号时选择它即可。
- `docker compose up -d` 使用官方镜像即可，无需再挂载 `/opt/crag-lab`，也无需在 `docker-compose.yml` 里写额外环境变量。
- 升级已有实例（库里已有 `slot_kernel_settings`）时不会自动改 `cli_path`；如需改用内置 CLI，在管理面槽内核设置或 `PUT /api/v1/admin/slot-kernel/settings` 把 `process.cli_path` 改为 `/opt/claude-code/claude`（`required_version` 保持 2.1.353）。

## 13. C4 安全体检报告 + C5 只读 DoH 探测（v3.0.10，2026-12-27）

### 13.1 C5：经绑定代理的只读 DoH 探测（`internal/slotkernel/egress_doh.go`）

- `EgressBinder` 在每次出口体检（`CheckHealth`/`CheckHealthForAccount` 成功路径）之后追加一次只读 DoH 探测：经**本账号绑定的同一个代理**向 `https://cloudflare-dns.com/dns-query`、`https://dns.google/dns-query` 依次 POST `application/dns-message`（`Accept: application/dns-message`），查询 `api.anthropic.com` 的 A 记录一题（`dnsmessage` 打包/解包，校验响应 ID 与 RCODE，要求至少一条 A/AAAA 答案并校验 `Content-Type: application/dns-message`）。
- 结果记录在 `EgressDoHInfo{ok, endpoint, domain, answers, latency_ms, checked_at, clock_skew_seconds, err}`：`clock_skew_seconds` 取响应 `Date` 头与本机时间之差；探测失败**不**令出口体检失败（`observeDoH` 的返回值被忽略），只作为体检项 `dns_over_proxy` 的证据。
- 缓存键是代理 URL，TTL 与出口缓存一致（`exitCacheTTL()`，5–30 分钟）；`EgressDoHSnapshot(accountID)` 供 `/api/v1/admin/slot-kernel/console` 每行输出 `dns_ok / dns_latency_ms / dns_checked_at / dns_endpoint / dns_answers / dns_error`。
- **不接管 CLI 的解析器**：只验证「经该代理能完成一次 DoH 往返」，不修改 `/etc/resolv.conf`、不注入 `HTTPS_PROXY` 以外的 DNS 配置、不实现本地 DNS 服务器；CLI 自身的域名解析行为保持不变（其域名解析错误由 TelemetryGate 放行规则单独处理）。
- 测试（`egress_doh_test.go`）：`TestEgressBinder_ProbeDoHParsesAnswer`（本地 httptest 应答 A `104.18.209.36`，断言 `ok`、endpoint、domain、`checked_at` 非零）、`TestParseDoHResponse_RejectsBadMessages`（ID 不符 / 截断报文 / 无答案均报错）、`TestEgressBinder_DoHCacheReuseAndSnapshot`。

### 13.2 C4：预检安全报告（`internal/slotkernel/safety_report.go`）

- 模型：`SafetyReport{id, policy_id, policy_version, account_id, run_id, configuration, created_at, expires_at, checks[], passed, total}`；策略常量 `SafetyPolicyID=ikun-slotkernel-egress-preflight`、`SafetyPolicyVersion=safety-v1`，有效期 24h，复用窗口 5 分钟，时钟偏移容差 ±5 分钟、未来容差 1 分钟。
- 六项强制体检（缺一即拒）：`egress_bound`（账号绑定了代理且允许出网 / 或 `require_bound_proxy=false` 时的直连豁免）、`egress_alive`（绑定代理的 CONNECT/TCP 健康探测，3 次连续失败 degraded）、`egress_country`（出口国家与账号期望国家一致，期望国家来自 `ExpectedCountryByAccount` 回调；未设期望国家不判失败）、`dns_over_proxy`（13.1 的 DoH 答案非空）、`exit_ttl`（出口观测未超过缓存 TTL）、`clock_skew`（|DoH Date 偏移| ≤ 5 分钟）。每个检查携带 `status`（`passed`/`failed`）、`evidence` 文本与 `checked_at`。
- `Authorizes(runID, configuration string, now time.Time) error`：校验 policy id/version、`RunID` 绑定、`Configuration` 为 `SafetyConfigurationFingerprint`（`account_id + version + egress + telemetry + process + crag + http_fallback + session` 的 sha256）且与当前配置一致、`CreatedAt` 不在未来（>1 分钟拒）、`ExpiresAt ≤ CreatedAt+24h` 且 `now < ExpiresAt`、缺项、重复项、状态非 `passed`、证据为空、检查时间超出 `[CreatedAt-1m, now+1m]` 一律拒绝。
- 生命周期：`EvaluateSafety(ctx, accountID, settings, proxyURL, runID)` 计算六项并记录（`recordSafetyReport`）；`EnsureSafety(ctx, accountID, settings, proxyURL, runID)` 在配置指纹、`RunID` 相同且报告未超 5 分钟复用窗口时复用，否则重新体检；随后仅当 `egress.require_safety_report=true` 时执行 `Authorizes(runID, config, now)`，失败返回 `ErrSafetyReportFailed`（`slotkernel: safety report not passed (体检未通过，外网保持关闭)`）。
- 接入点：`TryLease`（M1 旧槽）与 `cragkernel.prepareEnv`（CRAG 回合）在出口体检之后调用 `EnsureSafety(..., "acct-<accountID>")`；服务层 `slotErrorStatus` 把 `ErrSafetyReportFailed` 映射为 **503 `slot_safety_report_unmet`**（`type=api_error`，retry-after 30）。**开关 `egress.require_safety_report` 默认 `false`**：只记录报告并在控制台展示徽章，不拦截；打开后才对新回合执行门禁（不会中断已在跑的回合）。
- 可观测：`/api/v1/admin/slot-kernel/console` 每行输出 `safety_passed / safety_total / safety_badge`（形如 `体检 6/6`，无报告时 `体检 0/6`）以及存在报告时的 `safety_checks / safety_report_id / safety_expires_at`；配置段输出 `require_safety_report`。前端「槽内核」控制台：通道状态列显示 `体检 N/6` 徽章，代理列显示出口 IP·国家（C1）与 `DoH ✓/✗ → 答案 · Nms`（C5），快捷配置新增「安全体检门禁（C4）」开关（写入 `egress.require_safety_report`，默认关）。
- 测试：`safety_report_test.go` `TestSafetyReport_Authorizes`（策略/版本/runID/指纹/过期/未来时间/缺项/重复/非 passed/空证据 逐项拒绝）、`TestSafetyConfigurationFingerprint_Changes`、`TestEgressBinder_EvaluateSafety_BoundProxyPassing`（6/6；国家不符仅 `egress_country` 失败；无代理且强制绑定 = 1/6 徽章 `体检 1/6`）、`TestEgressBinder_EnsureSafety_Gate`（门禁开+国家不符 → `ErrSafetyReportFailed`；门禁关 → 只记录；同配置同 runID 复用同 ID；换 runID 生成新报告）、`TestSafetyReport_SlotErrorCode`；`handler/admin` `-tags unit` `TestConsoleChannelSafetyBadgeAndDoHFields`（sqlmock 控制台断言 `体检 6/6`、DoH 字段、出口字段、`require_safety_report=true`）；前端 `SlotKernelView.spec.ts` 新增 `persists the C4 safety-report gate into egress.require_safety_report (default off)`。
- 已知边界：体检结果只在进程内缓存（`EgressBinder` 内存 map），重启后首个回合重新体检；`require_safety_report=true` 且账号走直连豁免（无代理且 `require_bound_proxy=false`）时，`egress_bound/egress_alive/egress_country/dns_over_proxy/exit_ttl/clock_skew` 按「不适用」处理但 `Authorizes` 不区分适用性，因此直连豁免场景会因缺代理证据而无法通过门禁——需绑定代理后才能开启门禁。`http_fallback` 到 HTTP 直连的回合不经过 `TryLease`/`prepareEnv`，不受 C4 门禁约束（仍是原有出口逻辑）。

## 14. G6 usage 完成证明 + G16 每回合延迟/失败聚合（v3.0.10，2026-12-27）

### 14.1 G6 — `usage_complete`（真 0 vs 字段缺失）

- `slotkernel.BridgeState` 新增 `usageFields`（出现的字段集合）与 `usageComplete`；`applyUsage` 只在 provider 实际给出某个计数（指针非 nil）时记值并标记字段存在。新增 `UsageFieldPresent(field)`、`UsageComplete()`、`UsageMissingFields()`（必需 `input_tokens`、`output_tokens`）。
- `applyResult` 在 `result` 事件携带非空且非 `null` 的 `usage` 对象时置 `usageComplete=true`。因此：provider 明确给出 `0` → complete 且 missing 为空（真 0）；`result` 没带 `usage` → incomplete；只给了 `output_tokens` → complete 但 `input_tokens` 列为 missing；只有流式 `message_start/message_delta` 的 usage 而 `result` 无 usage → incomplete。
- `service.ClaudeUsage` 新增 `UsageComplete` / `UsageMissing`（`json:"-"`），由 `slotUsageFromState` 从 `BridgeState` 填充；CRAG 与 M1 两条路径共用。
- `/api/v1/admin/slot-kernel/console` 每个通道新增 `usage_complete`、`usage_missing_fields`、`usage_complete_turns`、`usage_incomplete_turns`（进程生命周期内累计）。前端控制台通道行在 `usage_complete === false` 时显示「usage 字段缺失」及缺失字段列表。
- 写入 `usage_logs` 的既有计费口径未改变（仍记整数），完成证明只做可观测，不把缺失字段伪造成真实计数。

### 14.2 G16 — 每回合延迟 / 首字节 / 失败原因

- `cragkernel.Kernel.Submit` 包装 `emit`，在第一个转发给调用方的原生事件到达时记录首字节时间；两个回合结束点改用 `turnFinishedObs(accountID, startedAt, firstByte, err, res)`。
- 新增 `classifyTurnOutcome(err, res) (outcome, code)`：`ok` / `handoff` / `error:<subtype>` / `upstream_abort:upstream_<status|abort>` / `timeout:turn_timeout` / `canceled:canceled` / `rejected:<no_capacity|version_mismatch|safety_report_unmet|egress_unhealthy|no_bound_proxy>` / `failed:kernel_error` / `error:result_error`。
- 每账号保留最近 256 个回合的时长与首字节样本（环形），p95 用 nearest-rank；`requests_by_outcome` 保留；非 ok/handoff 的回合按 `outcome|code` 计入 `failures_top`（按次数降序、取前 5），并记录 `recent_failure`（`outcome:code — 错误文案`）与 `recent_failure_at`。
- `/console` 每通道输出 `p95_duration_ms`、`p95_first_byte_ms`、`failures_top`、`recent_failure`、`recent_failure_at`、`requests_by_outcome`（`applyWorkload` 从 CRAG kernel 拷贝；`requests_by_outcome` 为 CRAG 回合口径）。前端通道行显示 `p95 · ttfb` 与最近失败原因。
- 边界：统计为进程内、重启归零；M1 旧槽路径目前只在 `usage_logs` 的 `avg_duration_ms/avg_first_token_ms` 口径中可见，尚未接入 CRAG 款 p95 / top-N 聚合。

### 14.3 测试

- `internal/cragkernel/workload_observability_test.go`：`TestP95NearestRank`、`TestAppendRingBounds`、`TestClassifyTurnOutcome`、`TestKernelWorkloadTurnObservability`、`TestKernelWorkloadUsageCompleteFlag`。
- `internal/slotkernel/usage_complete_test.go`：`TestBridgeUsageCompleteness`（真 0 / 无 usage / 部分 usage / 仅流式 usage / nil state）。
- `internal/handler/admin/slot_kernel_console_g16_test.go`：`TestApplyWorkloadCopiesG16AndG6Fields`。
- 前端 `SlotKernelView.spec.ts`：`renders G16 p95 latency / recent failure and G6 usage-incomplete hints per channel`。

## 15. G5 按模型的 thinking / max_tokens / effort 整形（v3.0.10，2026-12-27）

`internal/pkg/claude/model_policy.go` 是内核路径（CRAG 逐轮 + M1 旧槽共用的 `slotkernel.ParseSlotTurn`）的模型表，`cragkernel.ParseRequestOptions` 与 `slotkernel.ParseSlotTurn` 都经由它整形：

| 规则 | 行为 |
|---|---|
| Haiku 4.5 及更早（`haiku-4-5` / `sonnet-4-5` / `3.x`） | `thinking.type=adaptive` → 转 `enabled` + `budget_tokens`（有 effort 按 effort：low 2048 / medium 8192 / high 16384 / xhigh·max 32768；无 effort 用模型 fallback 4096），钳在 `[1024, min(max_tokens-1, 32768)]` |
| Claude 5.5/5.6（opus/sonnet/haiku-5-5/fable-5-2/mythos-5-2） | `adaptive_only`：`enabled` → 改写为 `adaptive`（不再下发 budget 帧） |
| Claude 5 / Opus 4.7+ | 调用方省略 `thinking` → 补 `adaptive`，默认 `display=omitted` |
| Opus 4.6 / 4.5 / Sonnet 4.6 | 自适应可用但非默认：省略 `thinking` 保持原生默认（不发帧） |
| `max_tokens` | 省略 → 模型默认（5.5+ 128000/100000，opus-4-6 32000，sonnet-4-6 16384，haiku-4-5 8192 …）；超过上限 → 钳到模型 cap（64000/128000/100000） |
| `output_config.effort` | 调用方省略且模型支持 → 非官方客户端（`!IsClaudeCodeClient(ctx)`）默认 `high`；模型不支持 effort 却显式传了 → `ErrUnsupportedParam`（HTTP 回退，由上游给出明确错误） |
| `context_management.edits` | 只支持原生 CLI 自己会重放的 `clear_thinking_20251015` + `keep:"all"`（不支持的模型返回 `ErrUnsupportedParam`）；其它 edit 类型 / 非 all 的 keep → `ErrUnsupportedParam`，经 `tryCragForward` 显式回退 HTTP，绝不静默忽略 |
| 未知模型/别名 | 不整形，保持历史解析（`enabled` 无 budget → 31999；`adaptive` → 不发帧） |

整形结果落到 `TurnRequest.Turn.ThinkingType/ThinkingMax`（`tryCragForward` 在 `slotkernel.ParseSlotTurn` 之后覆盖），`max_tokens` 经 `CLAUDE_CODE_MAX_OUTPUT_TOKENS`，`effort` 经 `--effort`。测试：`internal/pkg/claude/model_policy_test.go`（7 个）、`internal/cragkernel/model_shaping_test.go`（8 个）、`internal/slotkernel/model_shaping_test.go`（1 个）。

已知边界：`effort` 默认值只作用于 CRAG 路径（M1 网关不下发 effort 标志）；HTTP mimic 路径沿用 `normalizeClaudeOAuthRequestBody` 既有逻辑，不在 G5 范围内。

## 16. G15 cache_control 断点：线上取证 + 桥接透传（v3.0.10，2026-12-27）

### 6.1 线上取证（account 1038，近 48h `usage_logs`，只读 SQL）
- 68 条 `claude-opus-4-8`：`cache_read_tokens` 全 0、`cache_creation_tokens` 全 0，`input_tokens` 平均 661、最大 2900，仅 5 条 `>= 1024`；其余模型（4.5/4.6/4.7/sonnet-5）`input_tokens` 400–660，远低于 Anthropic 的最小可缓存前缀（1024 token；haiku 系 2048），因此 `cache_read_tokens=0` 是**真实未命中**而不是扣减。
- 同一账号在 5.5/5.6 系模型上却出现了缓存：`claude-sonnet-5-5` `cache_read 1016 / cache_creation 508`、`opus-5-6` `cache_creation 914`、`haiku-5-5` `cache_creation 529`、`sonnet-5-6` `cache_creation 3218`（`input_tokens=2`，说明 CLI 自带 system prompt 断点命中了上游缓存）。故 CRAG 进程级缓存**本身可用**，不是"桥接导致全量 miss"。
- 结论：1038 的 0 命中主因是请求本身低于最小可缓存长度 + 短单轮；同时发现桥接层确实丢弃了调用方 tools[].cache_control 断点（`anthropicToolDef` / `MCPTool` 无该字段）。

### 6.2 修复
- `slotkernel.MCPTool` 新增 `CacheControl json.RawMessage json:"cache_control,omitempty"`；`ParseSlotTurn` 把调用方 `tools[].cache_control` 解析进 `anthropicToolDef` 并带入 `MCPTool`；`tools/list` 的 JSON-RPC 结果因此原样携带断点。`turnHash`（system+tools+model 指纹）随之区分仅断点不同的两次请求，避免旧槽复用丢断点。
- `cragkernel.snapshotTools`（G1 冷启动历史种子里的 prompt_snapshot 工具表）同步写入 `cache_control`。
- 回归测试：`internal/slotkernel/model_shaping_test.go::TestParseSlotTurn_PreservesToolCacheControlBreakpoints`（解析保留、tools/list 输出携带、hash 区分）；`go test ./internal/slotkernel ./internal/cragkernel -count=1` 通过。

### 6.3 已知边界
- MCP `tools/list` 里的 `cache_control` 是非标准附加字段，CLI 2.1.353 是否把它带入上游请求未在容器内实测（容器无 CLI 二进制、且不得用账号 token 直接打上游）；若 CLI 忽略，该字段无副作用。
- system 块经 `parseSystemBlocksFlagged` 拍平成 `[]string` 送进 initialize `systemPrompt`，system 块级 `cache_control` 不经网关透传（由 CLI 自己组织 system prompt 断点——6.1 的 5.5/5.6 缓存创建证明 CLI 自己会加断点）。
- 每回合新进程（G12 热池不做）使前缀缓存只在同一 session 续轮或上游 5 分钟 TTL 内有效；这是架构边界，不在本版修复范围。

## 17. G4 环境块版式：`<env>` 不再进顶层 system，改用户轮 `<system-reminder>` + `persona_env_presets`（v3.0.10，2026-12-27）

**问题**：`official_full` 过去把 `<env>Working directory: …/slotkernel/crag/acct-N/turn-<uuid>/home … Date: …</env>` 作为顶层 system 块经 `initialize.systemPrompt` 交给 CLI，而 2.1.353 的原生 CLI 自己会在用户轮里发 `# Environment` 提醒（工作目录/平台/Shell）。网关再塞一份 `<env>` 既重复又每天变 Date、每轮变 turn 目录，破坏前缀缓存。

**改法**
- `cragkernel/prompt_spec.go`：`Synthesize` 只产出身份（`CLIBillingIdentity`）、`BehaviorGuidance` 与调用方 system 块，顶层 system 不再有 `<env>`。新增 `(*PromptSpec).EnvReminder(env)`：当 `Sections.Environment && Env.Enabled` 且配置了 timezone/locale 时渲染
  `<system-reminder>\n# Environment\n - Timezone: …\n - Locale: …\n</system-reminder>`（只含网关知道的时区/语言环境，不含工作目录/日期，不与 CLI 自带提醒重复）；未配置时返回空串。
- `cragkernel/kernel.go`：`runTurn` 把 `EnvReminder` 放在用户轮触发文本之前（`reminder + "\n\n" + trigger`，走 `BuildUserFrame`），不新增 initialize 字段；`prepareEnv` 的 `TZ` 导出与 reminder 同受开关控制。历史种子（`buildCallerHistorySeedRows` / `rewritePromptSnapshots`）使用的 `blocks` 同样来自新 `Synthesize`，G1 快照语义不变。
- 新开关 `crag.persona_env_presets`（`map[string]bool`，键限 `official|official_full|zero|custom`，非法键在 settings 校验时报错）：缺省仅 `official_full` 开启；`false` 时不渲染 reminder、不导出 `TZ`、不写时区/语言环境。可被分组/账号级 override 合并。
- 隐藏注入同步：`ResolveCragPersonaHide` 把 reminder 也计入注入目标（估算 token、遮罩、扣减），`ResolveCragPersonaHideForTurn` 的 tz/locale 读取与 kernel 同一道 `PersonaEnvEnabled` 闸门。
- 控制台：快捷配置新增开关 `quick-persona-env`，保存时写 `crag.persona_env_presets.official_full`。

**测试**：`internal/cragkernel` — `TestPromptSpec_DefaultIsOfficialFull`（顶层无 env/reminder；`EnvReminder` 布局含时区/语言环境、不含工作目录；`official` 预设默认不渲染）、`TestPersonaEnvEnabled_PresetSwitches`、`TestResolveCragPersonaHideForTurn_MasksInjectedEnvWithTimezoneAndLocale`、`_TrimsTimezoneAndLocale`、`_FallbackEnvAndNilSettings`（含开关关闭子用例）；`internal/slotkernel` — `TestValidateSlotKernelSettings_CragPersonaEnvPresets`；`internal/service` — `TestForwardViaCrag_PersonaEnvPresetSwitch`（默认：用户帧含 reminder、TZ 导出、initialize systemPrompt 无 `<env>`；开关关：无 reminder、无 TZ 导出）、`TestForwardViaCrag_TimezoneLocaleInPromptAndEnv`（改写为断言用户帧）、以及全部既有 `TestForwardViaCrag*` 通过。前端 `SlotKernelView.spec.ts` 新增 `persists the G4 env reminder toggle into crag.persona_env_presets.official_full`，locale 完整性通过。

**已知边界**：reminder 只承载 timezone/locale；工作目录/平台/Shell 仍由原生 CLI 的 `# Environment` 提醒发出。旧配置里 `persona_preset=official` 等预设默认不渲染也不导出 `TZ`。reminder 仅对 CRAG 原生内核生效，HTTP mimic 路径不相关。

## 18. G11 灰度 canary 扩到 CRAG persona（`persona_preset` / `custom_blocks`，v3.0.10，2026-12-27）

**原状**：`slotkernel/canary.go` 的 `TemplateCanary`（`candidate` / `percent` / 自动 `Trip`）只被 HTTP mimic 的三个注入点（`canaryMimicPromptBlocks`）使用；CRAG 的 persona 模板（`crag.persona_preset`、`custom_blocks`、`caller_system_policy`）不走灰度。

**改法**
- `slotkernel/canary.go`：同一控制器、同一 `accountID%100 < percent` 桶、同一 `Tripped` 粘性状态覆盖 CRAG。新增 `CragCanaryCandidate{PersonaPreset, CustomBlocks, CallerSystemPolicy}`（候选为 JSON 对象：`{"persona_preset":"custom","custom_blocks":[{"text":"…"}],"caller_system_policy":"preserve"}`，`DisallowUnknownFields`、preset 限 `official|official_full|zero|custom`、`custom` 必须带 blocks、policy 限 `preserve|replace`、blocks ≤64 且非空）；`ParseCragCanaryCandidate` 校验，`DecideCrag(accountID) CanaryDecisionCrag{UseCandidate, Reason, Candidate}` 决策。`Decide`（mimic）只接受数组形态的 blocks 候选，CRAG 对象不会流进 mimic 注入点，反之亦然；两条路径计数器分开：`crag_candidate_requests` / `crag_stable_requests`，快照新增 `crag_candidate_configured` / `candidate_kind`（`mimic-blocks|crag-persona|both|""`）。
- `service/gateway_crag_forward.go`：新增 `cragApplyCanary(accountID, settings)` — 命中候选桶时对该请求克隆一份 settings（不改共享运行时对象），覆盖 `Crag.PersonaPreset` / `CustomBlocks` / `CallerSystemPolicy`，随后照常解析 prompt spec、合成、隐藏注入计划；`tryCragForward` 在取 preset 之前调用。`Trip` 之后 `DecideCrag` 返回 `tripped`，下一轮直接落回运营方稳定配置；`BillingMonitor` 的 `billing_alarm` 告警仍调用同一个 `Canary().Trip(...)`，因此 mimic 与 CRAG 同时退出候选。
- `handler/admin/slot_kernel_handler.go` `UpdateCanary`：候选按形态分流校验 — 以 `[` 开头走原 `ValidateClaudeOAuthSystemPromptBlocksConfig`，否则走 `ParseCragCanaryCandidate`；无效候选 400。

**测试**：`slotkernel/canary_test.go` — `TestTemplateCanary_CragPersonaCandidate`（未配置/数组候选不适用 CRAG、10% 桶命中与稳定账户、两条路径计数器互不污染、Trip 后回 stable、Reset 恢复）、`TestParseCragCanaryCandidate_Validation`；`service/gateway_crag_history_test.go` — `TestForwardViaCrag_PersonaCanaryCandidateAndTrip`（候选块真实进入 `initialize.systemPrompt`、共享设置未被改写、Trip 后下一轮回到稳定 persona）；`handler/admin/slot_kernel_canary_test.go` — `TestSlotKernelHandler_UpdateCanaryAcceptsCRAGPersonaCandidate`（两种候选形态均 200，非法对象 400）。既有 `TestTemplateCanary_*` / `TestBillingAlarmTripsCanary` / `TestSlotKernelService_Canary*` 全部通过。

**已知边界**：`UpdateCanary` 只接受数组（mimic）或 CRAG 对象两种候选之一，不能同时配置两套候选（同时需要时用对象里的 `persona_preset` 等字段在一个 CRAG 候选内表达）；CRAG 候选的 `custom_blocks` 只在 preset 为 `custom` 时进入合成（`official_full` 仍以官方块为准，与原 `crag.custom_blocks` 语义一致）。canary 管理接口仍只有后端 `/api/v1/admin/slot-kernel/canary`，前端无对应面板（既有现状）。

## 19. §5 半成品清理（v3.0.10，2026-12-27）

逐项结论（“接线或删除”，不留原地）：

| 项 | 结论 | 说明 |
|---|---|---|
| `SlotKernelPin` / `SlotKernelVersionForAccount` | **已接线（保留）** | `slotkernel/version_pin.go` 存 `slot_kernel_pin{version,percent}`；`service/slot_kernel_wiring.go` 把 `GetSlotKernelPin` 装进 `SetVersionPinReader`；`cragkernel/kernel.go` `Submit` 开头调用 `k.svc.PinnedVersionForAccount(ctx, accountID, req.Settings.Version)`，命中桶且版本不同即克隆 settings 换 `Version`（不迁移运行时对象），`runTurn` 校验安装 CLI 版本，不符 fail-closed。管理端 `POST /slot-kernel/versions/pin` + `GET /versions` + 前端 `pinVersion` 面板（`SlotKernelView.vue` data-testid `pin-version`）均已接。测试：`handler/admin/slot_kernel_handler_test.go` `TestSlotKernelHandler_PinVersionAndGrayscale`（10% 桶内 account 5 → 2.1.354，桶外 account 50 → 2.1.353）。 |
| `IdentityCapsule` / `profiles/2.1.353.json` / `capsule_test.go` | **已删除** | 从未接线的占位（无调用方、不加载）。真实 2.1.353 头与 TLS 指纹改由 `internal/pkg/claude` profile 常量 + `internal/pkg/tlsfingerprint` 抓包样本提供（G9，见 §14 之后对应小节）。 |
| `CragAdapter`（原 `slotkernel/crag.go`） | **已删除** | 从未接线的接口占位；等价能力由 `internal/cragkernel` + `service/gateway_crag_forward.go` `tryCragForward` 承担（§11）。 |
| `Kernel.Close()` | **已实现并在退出时调用（v3.0.10 补测试）** | `cragkernel/abort.go` `Close()`：置 closed、取消全部在飞 turn（`AbortTurnsByAccount` 同机制）、等待 `turnWG`（≤3s）、`ledger.Flush()` 落盘；`GatewayService.CloseCragKernel()`（置空 `cragKernel` 后调用）在 `cmd/server/main.go` 进程退出清理里调用（`defer app.Gateway.CloseCragKernel()`）；`slotkernel.SlotKernelService.StopAll` 由同一退出路径停止槽进程。**没有热重载调用点**：本服务没有 SIGHUP/热重载 CRAG 内核的机制，settings 变更走 `provider.Invalidate()`（不清内核），处于在飞的 turn 继续用旧 settings 只是每轮 `GetRuntime` 的取值，下一轮读取新值。 |
| provider 配置 TTL 30s | **说明（不调整）** | `settings_provider.go` 默认 30s TTL 只约束**外部**（绕过 API 的 DB/配置直改）被感知的最大延迟；管理端 `PUT /settings`、`POST /config/apply` 成功后立刻 `Invalidate()`，下一次请求即取新值；`POST /versions/pin` 写入后也立即生效（`GetSlotKernelPin` 每次直接读 repo，不经过 30s 缓存；`SetSlotKernelPin` 无需 Invalidate）。`test` 覆盖 TTL & Invalidate / ErrorFailClosed / InvalidJSON / Singleflight。 |
| `SlotKernelService.Ensure` 等 M1 早期“已知缺口” | 已过时 | §7.5 所列“未接 slotKernel、无租约/容量”等描述面向 M1 阶段；当前 M1/M2 已接线（§8、§11），保留该节仅作历史。 |

**新增测试（v3.0.10 §5）**：`slotkernel/model_shaping_test.go` — `TestPinnedVersionForAccount`（10% 桶命中/未命中、pinned==current、空/非法 JSON/percent 0、percent=100、`SetVersionPinReader` 接线、无 reader 保持 current）；`cragkernel/workload_test.go` — `TestKernelCloseIsIdempotentAndRejectsNewTurns`（Close 幂等、Closed()、Close 后 `Submit` 报 `cragkernel: kernel closed`、nil kernel 安全）、`TestKernelCloseCancelsInFlightTurns`（已注册在飞 turn 被取消、Close 等 `turnWG` 归零后才返回、有界等待）。

**文档修正**：删除了上文对已删除 `capsule.go`、`profiles/2.1.353.json`、`capsule_test.go`、`slotkernel/crag.go`（`CragAdapter`）的“现存”描述，改为已删除/已接线标注；`SlotKernelVersionForAccount` 说明补上了请求路径接线点。
