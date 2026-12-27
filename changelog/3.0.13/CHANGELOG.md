# IKUN2API 3.0.13

本版三件事：①「添加账号」弹窗选好代理后自动拉起平台内置浏览器（noVNC）走 Anthropic OAuth，用户不用再先找单选框；②修掉宿主远程浏览器 daemon 与仓库版本分叉导致的 noVNC WebSocket 路径错误；③把 3.0.12 的 429 并发泄漏修复在线上按项验完（RPM / 并发 / 重复刷量）。

## 改了什么

### 添加账号：选代理后自动启动远程浏览器授权

- `frontend/src/components/account/CreateAccountModal.vue`：新增 `effectiveClaudeOAuthProxyId`（表单显式代理优先，否则 Anthropic 的 Claude 默认代理）、`remoteBrowserAutoStart`、`initialOAuthInputMethod`。Anthropic + OAuth 且已绑定代理时，OAuth 步骤默认选中「远程浏览器授权」并传入 `remote-browser-auto-start`；没有代理时仍回到手动 `code#state` 粘贴，不启动浏览器。
- `frontend/src/components/account/OAuthAuthorizationFlow.vue`：把 `remoteBrowserAutoStart` 传给 `OAuthRemoteBrowser`。
- `frontend/src/components/account/OAuthRemoteBrowser.vue`：新增 `autoStart` prop（默认 `false`，其他调用方不受影响）。挂载、代理变化或开关打开时自动 `start(proxyId)` 一次：同一代理不重复启动；用户点「关闭浏览器」后不会自己复活；启动失败停在 failed 由用户点重试。
- 远程浏览器仍只有 Anthropic OAuth 可选；出口被 Cloudflare 挑战（`blocked_by_exit`）时照旧提示并给「改用手动粘贴 code#state」按钮。

### 远程浏览器 daemon：noVNC WebSocket 路径

- 宿主 `/opt/ikun-remote-browser/oauth_browser_daemon.py` 与仓库 `deploy/oauth-browser/oauth_browser_daemon.py` 分叉：宿主把 `novnc_url` 的 `path` 写成了 `<relay-token>/websockify`，经 nginx relay 后不落在 `/websockify`，VNC 画面能加载但 WebSocket 连不上。宿主已换回仓库版本并重启 `ikun-oauth-browser.service`（旧文件备份为 `oauth_browser_daemon.py.bak.20261228-014722`）。
- `scripts/release/test_release.py` 新增 `OAuthBrowserDaemonRelay.test_novnc_url_path_resolves_to_websocket_through_relay`：断言 `novnc_url` 的 `path=websockify`、`urljoin` 后的路径能被 relay 解析到 WebSocket 目标，`/vnc.html` 返回 200、未知 token 返回 403。

### 风险审计页

- `RiskAuditView.vue` 的「按账号隔离」开关当前版本未接入后端判定（只保存），界面加了说明「当前版本未接入：开关仅保存，封禁仍按用户生效」，避免误以为已生效。

### 429 排查结论（无代码改动，3.0.12 已修）

- 风险控制并发名额泄漏（`applyRiskGate` 返回的 `Release` 未在放行路径调用）已在 3.0.12 用 `defer riskRelease()` 修复并有回归测试；本版在 3.0.12 线上再次实测 RPM / 并发 / 重复三类限流与名额释放，见下。

## 测了什么

- 后端：本版后端无改动；`CGO_ENABLED=0 go build ./...` 通过。
- 前端：`npx vue-tsc --noEmit` 无输出；`CreateAccountModal.spec.ts` 65/65（新增 4 个自动启动用例）、`OAuthRemoteBrowser.spec.ts` 10/10（新增 5 个）、`useOAuthBrowser.spec.ts` 7/7。
- `scripts/release/test_release.py` 的 `OAuthBrowserDaemonRelay` 在本机通过。
- 宿主实测：重启 daemon 后 `GET /health` ok；经 `127.0.0.1:9445` relay 取 `vnc.html` 返回 200（17894 B）；WebSocket 升级请求返回 `101 Switching Protocols`；会话 `DELETE` 返回 `stopped: true`。
- 3.0.12 线上（临时把 `shadow_mode=false`、逐项开限流后恢复基线）：
  - RPM：`max_rpm=5`，第 1–5 次 `/v1/messages` 200，第 6、7 次 429 `rate_limit_error` / `rate_limit_exceeded`，带 `Retry-After: 52`。
  - 并发：`max_concurrency=1`，3 线程并发 1 个 200、2 个 429 `concurrency_limit_exceeded`（`Retry-After: 1`）；随后连续 2 个新请求 200，名额已释放。
  - 重复：`duplicate_max_repeats=2`，同一文本 4 连发：前 2 次 200，第 3、4 次 400 `duplicate_request_blocked` 且 `x-should-retry: false`。
  - 恢复后策略与基线逐键比对无差异，良性请求 200，`active_bans=0`。

## 已知边界

- 两个线上出口代理（id 1、id 3）访问 claude.ai 仍被 Cloudflare 挑战，远程浏览器 `/start` 会直接返回 `blocked_by_exit`；这是出口 IP 问题，自动启动逻辑本身已通过单测与 daemon 直连验证，真实 OAuth 登录换到不被挑战的出口前无法端到端跑通。
- 远程浏览器运行在宿主（`/opt/ikun-remote-browser`，systemd `ikun-oauth-browser.service` + nginx `/oauth-browser-client/` relay），不在容器镜像里；本版仓库内只同步了 daemon 文件与回归测试。
- 「按账号隔离」(`account_scope_enabled`) 与 `blocked_accounts` 仍未接入判定逻辑，本版只在界面加了说明。
- 风险规则判定（硬规则 / 拒答守卫 / 封禁阶梯 / 上游 400 分类）只在 `/v1/messages` 上生效；OpenAI/Gemini 网关不经过风控闸门。

## 不做清单

- 不把 Chrome/noVNC 打包进 ikun2api 镜像；不改 nginx 配置结构；不改 `sync-upstream.yml`；不合并上游。
- 不实现按账号隔离判定的功能代码（留待决策）。
- 不处理既有基线测试失败（`openaiFastPolicyLocales`、`channel-monitor-v2 designSystem`、`platformFilterCatalogUsage`、`AdminAccessKeysSettings.i18n`；后端 `TestCreateAndRedeem_Subscription*`）。

## 回滚

```bash
cd /root/ikun2api
sed -i 's/^IKUN_VERSION=.*/IKUN_VERSION=3.0.12/' .env
docker compose up -d
docker exec ikun2api /app/data/runtime/ikun2api --version   # 应为 3.0.12
```

回滚远程浏览器 daemon：`cp /opt/ikun-remote-browser/oauth_browser_daemon.py.bak.20261228-014722 /opt/ikun-remote-browser/oauth_browser_daemon.py && systemctl restart ikun-oauth-browser`（注意：旧版 daemon 的 noVNC WebSocket 路径有问题，只在排查时使用）。
