# IKUN2API 3.0.5

## 修复：TelemetryGate 的 CRAG 流量现在按账号绑定代理出站

- **问题**：`telemetry.egress_block=true` 时，CRAG / M1 槽进程的 `HTTPS_PROXY` 被改写为本地 `TelemetryGate`，而闸门内部用 `http.Transport{DialContext: g.dialer.DialContext}` 或 `http.DefaultTransport` 直接拨号上游。于是所有上游流量从服务器本机 IP 发出，账号绑定的代理只在启动前的 health probe 里用过一次 —— 既不符合「每账号走对应代理」的要求，也会在多个账号间造成出口 IP 串号。
- **修复**（`internal/slotkernel/gate.go`）：
  - `TelemetryGate` 新增 `ResolveEgress func(accountID int64) (string, error)` 与按代理 URL 缓存的 `proxyTr` 连接池。`SetService` 注入的解析器调用 `EgressBinder.BindProxyWithRequire(ctx, accountID, 运行期 require_bound_proxy)`（`require_bound_proxy` 每次从设置提供器读，支持运行期变更）；没有注入 binder 时保持旧行为（单测 / 无出口绑定场景）。
  - `transportFor(accountID)`：无账号标记（acctID<=0）或解析出空代理（`require_bound_proxy=false`）→ 原有 `g.tr` 直连；解析出代理 → `transportForProxy` 用 `proxyurl.Parse`（`socks5://` 自动升级 `socks5h://`）+ `proxyutil.ConfigureTransportProxy` 构造 transport（HTTP/HTTPS 代理走 `Transport.Proxy`，SOCKS5/SOCKS5H 走 `DialContext`），按 URL 缓存复用；继承 `g.tr.TLSClientConfig`（测试自签上游用）。
  - **fail-closed**：解析出错，或 `require_bound_proxy=true` 且账号无绑定代理（`ErrNoBoundProxy`）→ CONNECT（在 Hijack 之前）与明文 HTTP 均回 `502 slotkernel telemetry gate: no bound egress proxy for account`，绝不回退直连。
  - **两条转发路径都走账号代理**：`handleConnect` 在 Hijack 前解析 transport 传给 `serveMITM(hostOnly, conn, acctID, tr)`，MITM 内 `tr.RoundTrip(req)`；`forwardPlain` 用 `tr.RoundTrip(outReq)`（不再是 `http.DefaultTransport`）。
  - 转发给上游前 `serveMITM` 也删除 `Proxy-Authorization`（此前只有明文路径删除），账号标记 `crag-a<id>` 不会泄漏到上游或代理；真正连接上游代理时使用代理 URL 自带凭据。
  - `Close` 时关闭各代理连接池的空闲连接。
- **影响范围**：CRAG 与 M1 槽（两条路径都从闸门出站）；开放明文代理转发同样生效。未开启 `egress_block` 的路径不变（槽进程直接拿账号绑定代理 URL）。
- **兼容性**：无配置变化；`telemetry.egress_block` 可以继续保持开启（不必用关闭硬闸的方式绕过）。

## 测试

- 新增 `internal/slotkernel/gate_egress_test.go`：
  - `TestTelemetryGate_EgressProxyPerAccount`：两个账号 77/88 绑定不同上游代理 A/B，验证明文 HTTP 与 HTTPS(CONNECT→MITM) 流量分别只走各自代理、计数互不串号，且代理/上游收到的 `Proxy-Authorization` 只含代理自身凭据（Base64 解码后为 `cragproxy-user:...`），不含 `crag-a` 标记。
  - `TestTelemetryGate_EgressRequiredButUnbound`：`require_bound_proxy=true` 且账号无代理 → 明文与 CONNECT 均 502，绑定代理与直连上游计数保持 0；解析函数报错时同样 502（fail-closed）。
  - `TestTelemetryGate_EgressOptionalDirectFallback`：`require_bound_proxy=false` 时无代理账号走直连、绑定代理的账号仍走其代理，且不会借用别人的代理。
- 回归：`CGO_ENABLED=0 go test -tags unit ./internal/slotkernel/ -count=1` 通过（含既有 MITM 拦截、wire observer、billing/ratelimit 标记、lease 代理打标测试）；`./internal/cragkernel/` 与 `./internal/service/ -run 'TestSlotKernel|TestCrag|TestTryCrag'` 通过。
