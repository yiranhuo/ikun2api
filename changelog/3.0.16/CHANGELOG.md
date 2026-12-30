# IKUN2API 3.0.16

本版修远程浏览器 OAuth 授权只认无认证出口的限制：新增账号时选带账号密码的代理行（HTTP/HTTPS 或 SOCKS5）也能直接点「远程浏览器授权」，不再报「远程浏览器暂不支持带账号密码的代理」。

## 改了什么

### 远程浏览器：支持带账号密码的代理（HTTP/HTTPS/SOCKS5）

- 根因：Chromium 的 `--proxy-server` 参数不能携带 `user:pass`，旧实现因此在后端 `validateProxy` 与宿主守护进程 `start_session` 两处直接拒绝带凭据的代理（`proxy_auth_not_supported`）。
- 宿主守护进程 `deploy/oauth-browser/oauth_browser_daemon.py` 新增 `ProxyAuthBridge`：代理行带账密时，为该会话在 `127.0.0.1:<随机端口>` 起一个一次性本机认证桥，Chrome 的 `--proxy-server` 只看到无凭据的 `http://127.0.0.1:<port>`；桥在转发时补齐凭据：
  - `http://` / `https://` 上游：在 `CONNECT` 或绝对 URI 请求上注入 `Proxy-Authorization: Basic ...`（`https` 上游用 TLS 连接）；剥离客户端的 `Proxy-Connection` 与自带 `Proxy-Authorization`。
  - `socks5://` / `socks5h://` 上游：由桥对上游做 RFC 1928 握手 + RFC 1929 用户名/密码子协商（`CONNECT` 目标域名按需走 ATYP=域名），对客户端表现为普通无认证 HTTP 代理，并把绝对 URI 改写为 origin-form。
  - 无凭据代理不经过桥，行为与之前一致；桥随会话创建、`stop_session`/启动失败清理时关闭并清空连接集合。
- `curl_probe` 改用 `curl -K -` 经 stdin 传 `proxy`/`proxy-user`，账密不再出现在 `ps` 可见的命令行参数里。
- 会话快照新增 `proxy_auth_bridge` 布尔字段（仅可观测，不参与状态机）。
- 后端 `internal/service/oauth_browser.go`：`validateProxy` 不再拒绝 `proxy_url` 或代理行里的 userinfo，整条带账密的代理 URL 交给守护进程；若命中旧版守护进程仍返回 `proxy_auth_not_supported`，错误信息改为提示升级宿主机守护进程。
- 前端无改动：错误文案本来就是透传后端 `message`。

### 测试

- `scripts/release/test_release.py` 新增 `OAuthBrowserDaemonProxyAuth` 7 个用例（HTTP CONNECT 注入 Basic、HTTP 绝对 URI 注入、SOCKS5 用户名密码握手与 CONNECT、SOCKS5 桥改 origin-form、URL 解析拒绝、curl argv 不带账密、快照字段）。
- `backend/internal/service/oauth_browser_test.go`：`TestOAuthBrowser_StartRejectsWithoutProxyOrAdmin` 更新；新增 `TestOAuthBrowser_StartAcceptsCredentialedProxy`（带账密代理行与带 userinfo 的 `proxy_url` 覆盖均放行，URL 原样送达守护进程）。

## 测了什么

- `python3 -m unittest scripts.release.test_release.OAuthBrowserDaemonProxyAuth` 7/7 通过；`OAuthBrowserDaemonRelay`、ChallengeVerdict 通过（`ReleaseTest` 两条为 macOS 自带 bash 3.2 不支持 `${VAR,,}` 的既有环境差异，CI 为 bash 5）。
- `CGO_ENABLED=0 go build ./...` 通过；`gofmt -l internal` 无输出；`go test -tags unit ./internal/service/ -run 'TestOAuthBrowser'` 与 `go test -tags unit ./internal/handler/admin/ -run 'OAuthBrowser'` 通过。
- 线上验证（149，已先升级宿主机守护进程并重启 `ikun-oauth-browser.service`）：用带账密的 4 号代理 `POST /sessions` → `status=ready`、`proxy_auth_bridge=true`；Chrome 命令行 `--proxy-server=http://127.0.0.1:<随机端口>`（无账密）；经该桥 `curl https://api.ipify.org` 出口为代理 4 的真实出口 IP；`DELETE /sessions/<id>` 后无残留 Chrome/VNC 进程与运行目录。

## 已知边界

- 带账密的 `https://` 上游走 `ssl.create_default_context()` 校验证书；自签证书的 https 代理会失败（http/socks5 不受影响）。
- `proxy_auth_not_supported` 仅旧版守护进程会返回，需同步更新宿主机 `/opt/ikun-remote-browser/oauth_browser_daemon.py`。
- 既有基线失败未处理：后端 `TestCreateAndRedeem_Subscription*`，前端 `openaiFastPolicyLocales`、`channel-monitor-v2 designSystem`、`platformFilterCatalogUsage`、`AdminAccessKeysSettings.i18n`。

## 不做清单

- 不把 Chrome / noVNC / 守护进程打进镜像；不改 `sync-upstream.yml`；不合并上游；不轮换设备身份；不动 `identity.json`。

## 回滚方法

- 后端：`.env` 中 `IKUN_VERSION` 改回 `3.0.15`，删旧镜像后 `docker pull ghcr.io/yiranhuo/ikun2api:3.0.15 && docker compose up -d`（回滚后带账密代理恢复为旧提示）。
- 守护进程：`/opt/ikun-remote-browser/oauth_browser_daemon.py` 回退到上一版（3.0.15 部署时的版本，无 `ProxyAuthBridge`）并 `systemctl restart ikun-oauth-browser.service`。
