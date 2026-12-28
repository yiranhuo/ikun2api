# IKUN2API 3.0.14

本版修「远程浏览器授权永远显示被 Cloudflare 挑战」：daemon 不再用 curl 探针一票否决，而是让有头 Chrome 真正打开授权页，按页面实际是否停在 Cloudflare 挑战页来判定；顺带把 3.0.13 未接线项与 429 审查结论写清。

## 改了什么

### 远程浏览器 OAuth：挑战判定改由真实浏览器给出

- 根因：daemon 启动会话前用 `curl -x <proxy> https://claude.ai/` 探出口，只要 HTTP 403 或带 `cf-mitigated: challenge` 就返回 `blocked_by_exit`，后端随即删会话，前端一直显示黄色提示。实测同一出口下有头 Chrome（真实 X 显示，非 headless）约 4–6 秒自行通过 Cloudflare  interstitial，落到 `https://claude.ai/login`（标题 `Sign in or create an account | Claude.ai`），curl 的 403 只是 curl 的 TLS/JS 指纹过不了，不代表浏览器过不了。
- `deploy/oauth-browser/oauth_browser_daemon.py`：
  - `POST /sessions` 不再因 curl 探针拦截会话，`blocked_by_exit` 恒为 `false`，`probe` 仅作为参考信息随响应返回。
  - 新增 `is_challenge_page(title, url)`（匹配 `just a moment` / `attention required` / `checking your browser` / `verify you are human` / `sorry, you have been blocked`）与 `CHALLENGE_TIMEOUT`（环境变量 `OAUTH_BROWSER_CHALLENGE_TIMEOUT`，默认 20 秒）。
  - reaper 在会话 `ready` 期间读 CDP `/json/list` 的 `page` target：看到挑战页开始计时；超过 `CHALLENGE_TIMEOUT` 仍停在挑战页 → 状态置 `blocked_by_exit`、`error=cloudflare_challenge`（后端会删除会话，杀掉 Chrome/VNC）；挑战页自行消失 → 记 `challenge_cleared`，`ready_at` 重置为页面真正可用时刻（45 秒手动粘贴倒计时从此刻算起）；之后再遇挑战页会重新计时，不沿用旧时间戳。
- `backend/internal/service/oauth_browser.go`：`Status` 在 daemon 报 `blocked_by_exit` 时删除 daemon 会话并把流程状态记为 `blocked_by_exit`，返回提示「所选出口在远程浏览器里持续被 Cloudflare 挑战，请换一个出口代理重试，或改用『本机浏览器打开』并贴回 code#state」；之后轮询直接返回该结论不再打 daemon。`Start` 的同步 `blocked_by_exit` 分支保留给旧版 daemon。
- `frontend/src/composables/useOAuthBrowser.ts`：轮询收到 `blocked_by_exit` 立即切换到该状态、清空 iframe 地址并停止轮询（之前只在 start 响应里处理）。
- 宿主 `/opt/ikun-remote-browser/oauth_browser_daemon.py` 已与仓库同步并重启 `ikun-oauth-browser.service`（旧文件备份 `oauth_browser_daemon.py.bak.20261228-0850`）。

### 未接线 / 待决策项（如实说明，不改功能）

- `account_scope_enabled`（按账号隔离）与 `blocked_accounts` 仍只在配置结构体、归一化与前端表单里存在，判定逻辑未使用；界面已加「当前版本未接入：开关仅保存，封禁仍按用户生效」。语义有歧义（是按账号范围跳过硬规则，还是按账号隔离封禁），留待决策。
- 429 审查：风险控制并发名额泄漏已在 3.0.12 用 `defer riskRelease()` 修复；本版复查 `decide()`（并发名额只在 enforce 时自增、释放闭包下限为 0、重复请求命中时先释放再返回 400）、Messages 处理器的用户槽/账号槽/等待计数/余额预留在所有返回路径均成对释放，未发现第二处泄漏。其余 429 来源（槽位等待超时 `gateway_concurrency_limit` / `gateway_queue_full`、计费与 RPM 配额、上游透传 `slot_upstream_rate_limited`、无可用账号聚合）均为预期限流。

## 测了什么

- 后端：`CGO_ENABLED=0 go test -tags unit ./internal/service/ -run 'TestOAuthBrowser' -count=1` 通过（新增 `TestOAuthBrowser_StatusBlockedByExitAsync`：daemon 异步报 `blocked_by_exit` → 状态与提示正确、daemon 会话被删一次、再次轮询不再请求 daemon）；`./internal/handler/admin/ -run 'OAuthBrowser'` 通过；`CGO_ENABLED=0 go build ./...` 通过；`gofmt -l` 无输出。
- 前端：`useOAuthBrowser.spec.ts` 8/8（新增「异步 blocked_by_exit 停止轮询」）、`OAuthRemoteBrowser.spec.ts` 10/10、`CreateAccountModal.spec.ts` 65/65，共 83/83。
- daemon 回归：`python3 -m unittest scripts.release.test_release.OAuthBrowserDaemonRelay` 2/2 通过（`test_novnc_url_path_resolves_to_websocket_through_relay`、`test_challenge_verdict_comes_from_real_browser_not_curl`：挑战页 20 秒内不清 → `blocked_by_exit`；中途清掉 → `ready` 且 `ready_at` 重置、45 秒倒计时重算、第二次挑战重新计时）。
- 宿主实测（`proxy_id 1`，`https://claude.ai/login`）：`POST /sessions` 返回 `status: ready`、`blocked_by_exit: false`、`probe.blocked: true`（仅供参考）；CDP `page` target 标题为 `Sign in or create an account | Claude.ai`，无挑战标题；轮询 24 秒保持 `ready`；`DELETE` 返回 `stopped: true`，日志有 `session_started` / `session_stopped`，无残留 chrome。

## 已知边界

- 需要用户本人在 noVNC 里输入 Anthropic 账号密码；登录页可能再弹一次 hCaptcha（页面嵌了 `hcaptcha.html` iframe），真人可视化操作可过，本版不做自动绕过。
- 挑战判定基于 CDP `page` target 的标题关键字，Cloudflare 改文案或改成纯 JS 阻塞不换标题时需要补充关键字。
- 仓库 `scripts/release/test_release.py` 全量在本机 macOS（bash 3.2）跑时 `test_file_version_and_registry_names` / `test_exact_tag_wins` 会因 `${var,,}` 报 `bad substitution`（基线问题，CI ubuntu 不受影响）；本版新增用例与 relay 用例本机通过。
- `account_scope_enabled` / `blocked_accounts` 未接线（待决策）；风险规则只在 `/v1/messages` 生效。
- 既有基线失败未处理：后端 `TestCreateAndRedeem_Subscription*`，前端 `openaiFastPolicyLocales`、`channel-monitor-v2 designSystem`、`platformFilterCatalogUsage`、`AdminAccessKeysSettings.i18n`。

## 不做清单

- 不把 Chrome / noVNC / Mihomo 打进 ikun2api 镜像；不改 `sync-upstream.yml`；不合并上游；不轮换机器身份。
- 不实现按账号隔离判定的功能代码（留待决策）。
- 不做自动打码/绕过 hCaptcha。

## 回滚

```bash
cd /root/ikun2api
sed -i 's/^IKUN_VERSION=.*/IKUN_VERSION=3.0.13/' .env
docker compose up -d
docker exec ikun2api /app/data/runtime/ikun2api --version   # 应为 3.0.13
```

回滚远程浏览器 daemon：`cp /opt/ikun-remote-browser/oauth_browser_daemon.py.bak.20261228-0850 /opt/ikun-remote-browser/oauth_browser_daemon.py && systemctl restart ikun-oauth-browser`（旧版会再次出现 curl 探针误判 `blocked_by_exit`）。
