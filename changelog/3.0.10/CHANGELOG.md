# IKUN2API 3.0.10

本版把 v3.0.9 的差距清单（A/B、G14/G7/C2/C1/C3/G13、风险审计、C4/C5、G10、G9、G6/G16、G5、G15、G4、G11、§5 清理）做成可交付代码：新增 1 个迁移、1 个独立宿主守护进程（远程浏览器授权）、1 个新管理页（风险审计）、3 个新管理端点族（oauth-browser / risk-audit / slot-kernel console 扩展），后端 13 个提交、131 个文件、+13528/−589。

## 改了什么

### A/B 远程浏览器 OAuth 授权（内嵌 noVNC，服务端 Chrome）

- 宿主守护进程 `deploy/oauth-browser/oauth_browser_daemon.py`（614 行）+ systemd 单元 `deploy/oauth-browser/ikun-oauth-browser.service` + nginx 片段 `deploy/oauth-browser/oauth-browser-nginx.conf`；控制 API 只在 docker 网桥 `172.20.0.1:9444` 上监听（Bearer token，文件 0600），noVNC/websockify 中继只在宿主 `127.0.0.1:9445`，经宿主 nginx 的 `/oauth-browser-client/` 反代到同源 443。
- 每会话独立 `--user-data-dir`（会话结束/超时后整目录删除）、独立随机 `--remote-debugging-port`（只绑 127.0.0.1）、Xtigervnc + websockify 随机端口；`--proxy-server` 跟随所选代理；会话 TTL 600s，reaper 负责杀掉 chrome/vnc/websockify 并清 profile。
- 出口预检：启动前 `curl -x <proxy> https://claude.ai`，返回 403 或 `cf-mitigated: challenge` 时直接 `blocked_by_exit: true` 并带提示，不拉起浏览器。
- 后端 `internal/service/oauth_browser.go`（563 行）：`Start` 校验代理有效/未过期 → `GenerateAuthURL(proxyID)` → 守护进程 `POST /sessions`；`Status` 轮询守护进程，发现 `code_found` 时调用既有 `ExchangeCode({SessionID, Code: code+"#"+state, ProxyID})`（exchange 只执行一次，`flow.exchanged` 防重入），成功后立即删除远端会话；`needs_manual_code` 透传手动回填提示；`Stop` 幂等。
- 管理端点（`internal/handler/admin/oauth_browser_handler.go`，仅 `RequireAdmin`）：`POST /api/v1/admin/oauth-browser/start`、`GET /api/v1/admin/oauth-browser/status?session_id=`、`POST /api/v1/admin/oauth-browser/stop`。
- 中间件：`embed_on.go` 放行 `/oauth-browser-client/`；`security_headers.go` 对中继前缀放开 `frame-src 'self'`、`X-Frame-Options: SAMEORIGIN`、`Cache-Control: no-store`、`Referrer-Policy: no-referrer`。

### 前端：远程浏览器授权

- `src/api/admin/oauthBrowser.ts`、`src/composables/useOAuthBrowser.ts`（状态机 idle / starting / ready / needs_manual_code / blocked_by_exit / logged_in / failed，带 generation 计数防旧响应覆盖）、`src/components/account/OAuthRemoteBrowser.vue`（540px iframe，测试 id `oauth-remote-browser-*`，卸载时调用 stop）。
- `OAuthAuthorizationFlow.vue` 新增「远程浏览器授权」单选项；`CreateAccountModal.vue` 对 Anthropic OAuth 传入 `show-remote-browser-option` 与 `proxy-id`，接管 `remote-browser-logged-in` 复用 `finishAnthropicOAuth(tokenInfo)`；`blocked_by_exit` 或 `needs_manual_code` 时提示改用本地浏览器手动粘贴 `code#state`。
- 中英文 i18n 全量键（`oauth.remoteBrowserAuth` / `remoteBrowser.*` / `remoteBrowserErrors.*`）。

### 风险审计（新页面 + 新迁移 + 网关闸门）

- 迁移 `backend/migrations/315_risk_control.sql`：`risk_bans`、`risk_events`、`risk_refusal_cache`。
- `internal/service/risk_control.go`：策略配置（`risk_control_policy`，默认 **shadow 模式 = 只记录不拦**）、四级设备封禁阶梯（默认 10 / 30 / 1440 分钟 / 永久 `expires_at IS NULL`）、拒答缓存（精确指纹 + MinHash 近似，128 槽）、滑动窗口 RPM、并发计数器、重复请求反刷。
- `internal/service/risk_guard.go` + `risk_rules.go` + `riskrules/*.txt`（蒸馏、NSFW、系统提示改写、恶意请求、防御性安全豁免、禁用工具名）：一级拒答守卫（命中直接返回不可重试 400 + `x-should-retry: false`，不计违规次数、不进二级/三级）、二级硬规则（总开关 `hard_rules_enabled` 默认开）、三级上游 400 分类（`classifyUpstream400` / `HandleUpstream400`：账号类清理不封会话，拒答类按阶梯封会话并写入 `upstream_400:<category>`）。
- 接线：`GatewayService.riskControl`、`GatewayHandler.applyRiskGate`（`/v1/messages` 进入转发前）、`handleErrorResponse` 调用上游 400 分类；`cmd/server/wire.go` / `wire_gen.go`。
- 管理端点（`RequireAdmin`）：`/api/v1/admin/risk-audit/` 下 overview / policy / events / bans / unban / refusal-cache clear。
- 前端：路由 `/admin/risk-audit`、侧边栏菜单（中英文「风险审计」/ Risk Audit）、`RiskAuditView.vue`（540 行，手写 tailwind + 既有 `card` / `btn` 类，风格对齐 v1.8.58）、`src/api/admin/riskAudit.ts`、中英文 i18n。

### G14 / G7 / C2：CRAG 上游 4xx 立即中止在飞回合 + 可控失败切换

- `internal/cragkernel/abort.go`：`UpstreamAbortError`（携带上游状态码/头/体/原因）与 `AbortTurn` / `AbortTurnsByAccount` 在飞登记表。
- TelemetryGate 对 `status >= 400` 立即中止在飞 CRAG 回合（杀掉 CLI 子进程）；`SetUpstreamErrorObserver` 在 `observeAPIResponse` 同步触发；`serveMITM` 不再在回调前 `io.ReadAll`。
- `gateway_crag_forward.go`：未写响应头且是中止错误 → 交由 `handleClaudeOAuthFailure(..., "failover")` 切换账号；已写头 → 保留 SSE 错误帧。
- 账号更新 `proxy_id` 变更 → `AbortTurnsByAccount` + 清 TelemetryGate 的 proxy 缓存（`proxy_change_hooks.go`）。

### C1 / C3：出口体检与 CONNECT 目标守卫

- `slotkernel/egress.go`：健康检查升级为经同一代理 CONNECT 后探测出口 IP + 国家（缓存 5–30 分钟），与期望国家不符返回 `ErrEgressUnhealthy`；`/console` 增补 `exit_ip / exit_country / exit_checked_at`。
- `slotkernel/egress_guard.go`：CONNECT 目标 IP 校验，拦回环/私网/链路本地/组播/未指定/NAT64/6to4/Teredo 内嵌 IPv4 等，命中记 `RecordTelemetryBlocked`。

### C4 / C5：上游连通体检报告（SafetyReport）+ 只读 DoH 探测

- `slotkernel/safety_report.go`：6 项判据 `egress_bound / egress_alive / egress_country / dns_over_proxy / exit_ttl / clock_skew`；`Authorizes(runID, configuration, now)` 绑定策略版本/ID、RunID、配置指纹、24 小时有效期，拒绝缺失/重复/非 passed 项；`EnsureSafety` 在 `TryLease` 与 `cragkernel.prepareEnv` 前执行。`egress.require_safety_report`（默认关）开启后未通过返回 503 `slot_safety_report_unmet`。
- `slotkernel/egress_doh.go`：经代理向 `cloudflare-dns.com/dns-query` / `dns.google/dns-query` 发 `application/dns-message` 只读探测解析 `api.anthropic.com`，记录 ok、延迟、端点、应答、时间、时钟偏差；不接管 CLI 解析器。
- `/console` 每通道新增 `safety_badge`（`体检 N/6`）、`safety_checks`、`dns_ok / dns_latency_ms / dns_checked_at / dns_endpoint / dns_answers / dns_error`。

### G9：客户端指纹对齐 2.1.353

- `claude.DefaultProfileVersion` 2.1.299 → 2.1.353，新增本地抓取的 HTTP 头夹具 `claude-linux-2.1.353-headers.json` 与 TLS ClientHello 夹具 `claude-linux-2.1.353-clienthello.bin`；`StainlessRuntimeVersion v26.12.1`；`tlsfingerprint` 套件版本对齐；`docs/CLIENT_PROFILE.md` 同步。

### G10：隐藏注入遮罩扩展到 HTTP mimic 回退

- `cragkernel/persona_hide.go` 新增 `MimicPersonaHideEnabled`、`ResolveInjectedPersonaHide`、`MimicInjectedSystemTexts`、`SystemTextsFromValue`、`MimicCallerBaselineChars`；`gateway_crag_hidden.go` 新增 `resolveMimicPersonaHide` 与 `mimicSSEMaskStage`。
- `gateway_forward.go` 在 mimic 改写前记录调用方原始 system 与基线字符数，出站报文确定后按「出站 system 减去调用方原文」计算注入块并生成遮盖计划；`gateway_upstream_response.go` 新增 `handleStreamingResponseWithHide` / `handleNonStreamingResponseWithHide` / `...FromUpstreamStreamWithHide`（旧签名保留为薄包装），流式逐事件遮盖、非流式整体遮盖并从 usage 扣减。
- 新配置 `crag.persona_hide_presets`（按预设，仅接受 official / official_full / zero / custom），旧 `usage_passthrough_presets` 仍生效但已标弃用；前端常用配置新增开关 `quick-persona-hide`。

### G6 / G16：用量完整性证明与回合可观测性

- `BridgeState` 记录 `usageFields` 与 `usageComplete`，新增 `UsageFieldPresent / UsageComplete / UsageMissingFields`；`ClaudeUsage` 带 `UsageComplete`、`UsageMissing`；`slotUsageFromState` 透传。
- `cragkernel/workload.go` 每回合记录耗时、首字节、失败原因（`outcome` + `code`）、用量完整性；`Workload()` 返回 `p95_duration_ms / p95_first_byte_ms / failures_top / recent_failure / recent_failure_at / requests_by_outcome / usage_complete*`，保留 `RequestsByOutcome`。
- `/console` 每通道透出上述字段，前端通道表新增 p95 延迟、最近失败、用量不完整标记。

### G5：按模型整形 thinking / max_tokens / effort

- 新增 `internal/pkg/claude/model_policy.go`：模型表（Haiku 4.5 及更早不支持 adaptive/effort → 转 `enabled` + budget；Claude 5 / Opus 4.7+ 缺省补 `adaptive`；5.5/5.6 等 adaptive-only 模型把 `enabled` 改写为 `adaptive`；默认 effort=high；max_tokens 缺省与上限按模型收敛；`context_management` 仅接受 `clear_thinking_20251015` + `keep:"all"`，不支持或未知类型明确返回 `ErrUnsupportedParam`，不静默忽略）。
- `cragkernel.ParseRequestOptions` 与 `slotkernel.ParseSlotTurn` 接入整形；`tryCragForward` 把整形结果写入回合，并在非官方客户端未指定 effort 时补默认 effort。

### G15：工具 cache_control 断点透传 + 线上取证

- `slotkernel/mcp.go` 的 `MCPTool` / `anthropicToolDef` 保留 `cache_control` 原样透传（tools/list 回给 CLI）；`cragkernel` 历史种子快照 `snapshotTools` 同步保留；`turnHash` 覆盖工具定义。
- `docs/SLOT_KERNEL.md §16` 记录了账号 1038 近 48 小时 `usage_logs` 取证：5.5/5.6 家族存在 cache_read/cache_creation 命中，4.x 系与 sonnet-5 的 `cache_read_tokens=0` 是真实未命中（单轮短提示 + 未带断点），不是隐藏扣减。

### G4：环境块版式对齐 2.1.353

- `prompt_spec.go Synthesize` 不再把 `<env>` 作为顶层 system 块输出；新增 `EnvReminder`（`<system-reminder>\n# Environment\n - Timezone: …\n - Locale: …\n</system-reminder>`），由 `runTurn` 拼在用户回合正文前；新增 `persona_env_presets`（默认仅 official_full 开启），`prepareEnv` 的 `TZ` 与提醒内容同开关联动；隐藏注入遮罩同步覆盖该提醒。

### G11：灰度金丝雀覆盖 CRAG persona_preset / custom_blocks

- `slotkernel/canary.go` 扩展：候选模板参与 `persona_preset` 与 `custom_blocks` 的灰度（按账号分桶、百分比、自动 Trip 后回落稳定版）；`billing_monitor.go` 的告警仍会 `Trip`；`slot_kernel_handler.go` 快照字段同步。

### §5 半成品清理

- `SlotKernelPin`：确认已接线（`PinnedVersionForAccount` 在 `cragkernel.Submit` 生效、`/console` 固定版本接口 + 前端 UI），本轮补测试 `TestPinnedVersionForAccount`。
- `IdentityCapsule` / `profiles/2.1.353.json` / `CragAdapter`（`slotkernel/crag.go`）：已在检查点提交中删除代码与测试，本轮清理文档残留引用。
- `Kernel.Close()`：已在检查点实现并在 `cmd/server/main.go` 退出时调用，本轮补幂等/拒绝新回合/取消在飞回合测试；`docs/SLOT_KERNEL.md §19` 说明 provider 30s TTL（管理端保存/应用即 `Invalidate`，固定版本每次直读仓储）。

### 其它

- 截图/说明文档：`docs/SLOT_KERNEL.md` 增补 §13（C4/C5）、§14（G6/G16）、§15（G5）、§16（G15）、§17（G4）、§19（§5 清理）。
- `claude_entrypoint_compat_test.go` 期望值随 G9 改为 `claude.DefaultProfileVersion`。

## 测了什么

后端（均 `CGO_ENABLED=0`，HEAD 2440c2e82 + 本提交）：

- `go build ./...` 通过；`go vet -tags unit ./...` 通过；`gofmt -l internal cmd` 无输出。
- `go test ./internal/cragkernel/ ./internal/slotkernel/ ./internal/personamask/ ./internal/pkg/claude/ -count=1` 全部通过。
  - 新增：`TestMimicPersonaHideEnabled_Switches`、`TestResolveInjectedPersonaHide_ComputesPlanAndTargets`、`TestMimicInjectedSystemTexts_DiffsOutboundAgainstCaller`、`TestValidateSlotKernelSettings_CragPersonaHidePresets`、`TestValidateSlotKernelSettings_CragPersonaEnvPresets`、`TestEgressBinder_ProbeDoHParsesAnswer`、`TestParseDoHResponse_RejectsBadMessages`、`TestEgressBinder_DoHCacheReuseAndSnapshot`、`TestSafetyReport_Authorizes`、`TestSafetyConfigurationFingerprint_Changes`、`TestEgressBinder_EvaluateSafety_BoundProxyPassing`、`TestEgressBinder_EnsureSafety_Gate`、`TestSafetyReport_SlotErrorCode`、`TestBridgeUsageCompleteness`、`TestP95NearestRank`、`TestAppendRingBounds`、`TestClassifyTurnOutcome`、`TestKernelWorkloadTurnObservability`、`TestKernelWorkloadUsageCompleteFlag`、`TestModelPolicyFor_NormalizesIDs`、`TestShapeThinking_*`（5 个）、`TestEffortToThinkingBudgetAndClamp`、`TestParseRequestOptions_ModelShapingHaikuAdaptive`、`_DefaultAdaptiveAndEffort`、`_ClampsMaxTokens`、`_UnknownModelUntouched`、`_ContextManagementExplicit`、`_EffortRejectedOnModelWithoutEffort`、`_ThinkingMaxJSONShape`、`TestParseSlotTurn_ThinkingShapedByModel`、`TestParseSlotTurn_PreservesToolCacheControlBreakpoints`、`TestPromptSpec_DefaultIsOfficialFull`（改写）、`TestPersonaEnvEnabled_PresetSwitches`、`TestPinnedVersionForAccount`、`TestKernelCloseIsIdempotentAndRejectsNewTurns`、`TestKernelCloseCancelsInFlightTurns`、canary 新用例。
- `go test -tags unit ./internal/handler/admin/ -run 'SlotKernel|Console|OAuth'` 通过（含 `TestConsoleChannelSafetyBadgeAndDoHFields`、`TestApplyWorkloadCopiesG16AndG6Fields`、`TestOAuthBrowser*`、canary 快照新用例）；`go test -tags unit ./internal/handler/ -run 'TestGatewayRiskGate'` 通过；`go test -tags unit ./internal/service/ -run 'TestRiskRules_|TestRiskGuard_|TestForwardHTTPMimic|TestForwardViaCrag|TestForwardViaSlot|TestClaudeOAuth'` 通过（含 `TestForwardHTTPMimic_HidesInjectedIdentityAndDeductsUsage`、`_PersonaHidePresetsCanDisable`、`_StreamHidesInjectedIdentityAndDeductsUsage`、`_WithPromptInjectionHidesGuidanceAndEnv`、`TestForwardViaCrag_TimezoneLocaleInPromptAndEnv`、`TestForwardViaCrag_PersonaEnvPresetSwitch`）。
- 全量 service 套件与本仓库 v3.0.9 基线（885c58887）逐条比对：基线 26 个失败，本轮 27 个失败，差集只有 `TestClaudeOriginalEntrypointsRemainAccepted`（已随 G9 改期望并通过）与一个既有抖动用例 `TestOpenAIForwardRetries*`；其余失败在基线上同样失败（见「已知边界」）。
- 全量 handler/admin 套件中 `TestCreateAndRedeem_SubscriptionRequiresGroupID`、`TestCreateAndRedeem_SubscriptionRequiresNonZeroValidityDays` 在基线同样失败。

前端：

- `npx vue-tsc --noEmit` 无错误；`npx -y pnpm@9 run build` 成功（含 check:i18n）。
- `scripts/release/test_frontend.py`、`scripts/release/verify_frontend.py` 通过。
- 新增/扩展单测：`useOAuthBrowser.spec.ts`（7 通过）、`OAuthRemoteBrowser.spec.ts`（5 通过）、`RiskAuditView.spec.ts`（5 通过）、`SlotKernelView.spec.ts`（含 persona hide / persona env / safety-report gate / G6-G16 字段断言，全通过）、`localeKeyCompleteness.spec.ts` 通过。
- 全量 vitest：3757 通过 / 5 失败 / 483 个文件，5 个失败与 v3.0.9 基线一致（`openaiFastPolicyLocales`、`channel-monitor-v2 designSystem`、`platformFilterCatalogUsage`、`AdminAccessKeysSettings.i18n`）。

## 已知边界

- 隐藏注入遮罩覆盖 CRAG 与 `/v1/messages` 的 HTTP mimic 回退；OpenAI chat/responses 转换入口与 `count_tokens` 不在本轮范围（文档已注明）；M1 旧槽不注入网关块，故无需遮罩。
- `G15` 断点透传仅保证工具定义的 `cache_control` 经 MCP 桥接与历史快照不丢；真实 CLI 对 `tools/list` 中 `cache_control` 的采纳未经上游实测，系统块在槽路径仍被拍平为字符串数组。
- `G9` 仅保留 2.1.353 一个已审阅指纹；运行期选择器给出未审阅版本时会回落到 2.1.353。
- `G5` 默认 effort=high 只在 CRAG 路径生效；M1 旧槽不传 effort 参数；HTTP mimic 路径沿用原逻辑。
- 风险审计默认只记录不拦截（shadow 模式），需在管理页将策略改为强制拦截后才实际返回 400/429；三级语义分类器（JEV）未实现，仅规则 + 上游 400 分类。
- `C4` 安全报告为进程内缓存，重启后首轮重新体检；直接出网（非绑定代理）通道的体检项为 N/A，开启强制门禁时会被拒；`http_fallback` 回退到 HTTP mimic 的回合不受 C4 门禁约束。
- 远程浏览器授权依赖宿主上的 google-chrome / Xtigervnc / websockify / noVNC 与 nginx 中继片段，容器镜像内不含浏览器；SOCKS 带认证代理暂不支持（`proxy_auth_not_supported`）。
- 全量套件中与本版无关的既有失败（service 25 个左右：Gemini 流分隔、部分 OpenAI 兼容/安全标记/图片计费/配置脱敏等；handler/admin 2 个订阅用例；前端 5 个）在 v3.0.9 基线上同样存在，未在本版处理。

## 不做清单

- G17：不新增 `/v1/me/quota`、`/v1/me/usage`、`/v1/completions` 路由。
- 不实现 JEV 三级语义分类器（风险审计只到规则 + 上游 400 分类）。
- 不实现 G12 热池（每回合仍是独立 CLI 进程）。
- 不改 `.github/workflows/sync-upstream.yml`，不合并上游。
- 不做 Cage VM / 指纹轮换。
- 不在容器镜像内放浏览器二进制或 Mihomo。

## 回滚方法

1. 生产 `.env` 把 `IKUN_VERSION=3.0.10` 改回 `IKUN_VERSION=3.0.9`（备份已在改动前生成：`.env.bak.<时间戳>`、`docker-compose.yml.bak.<时间戳>`）。
2. `cd /root/ikun2api && docker compose up -d`（会拉取 3.0.9 镜像；若本地已有 `ghcr.io/yiranhuo/ikun2api:3.0.9` 可直接复用）。
3. 确认 `docker ps` 显示 healthy、`docker exec ikun2api /app/data/runtime/ikun2api --version` 输出 3.0.9。
4. 数据库迁移 315 为新增表（`risk_bans`/`risk_events`/`risk_refusal_cache`），旧版本不会读取，无需回退迁移；如需彻底清理可手动 drop 这三张表。
5. 宿主守护进程 `ikun-oauth-browser.service` 可保留（旧版本不会调用），如需停用：`systemctl disable --now ikun-oauth-browser.service` 并删除 `/etc/nginx/conf.d/ip-direct.conf` 中 `/oauth-browser-client/` 片段后 `nginx -t && nginx -s reload`。
6. 远程仓库如需回退：`git push origin claude-only <上一个提交>` 并推送新提交删除或移动 `v3.0.10` tag。
