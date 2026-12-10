# 1.8.50

## 计费补记：上游已计费但网关没落库的请求不再漏账

与上游 new-api 对账发现我方金额**总是低于**上游。2026-12-08 一天的对账结果：

- 上游扣费 **$12,227.45**，我方 **$12,122.30**，差 **$105.15**。
- 其中「上游有、我方无」**1,045 行 / $121.03**，是全部差额的来源。
- 价格侧完全没有偏差：74,057 行逐行配对，我方单价 × 账号倍率 0.9 与上游单价
  拟合比恒为 1.000。**问题不在算价，在于有请求根本没有落库。**

### 漏账的成因

上游一旦回了 2xx 就已经开始计费，但网关在这个时刻之后仍可能拿不到 usage：

- 流式响应在 `message_start` 之前中断，`hasObservedTokens()` 全为 0，
  `partialStreamUsageResult` 直接返回 `nil`；
- 上游回了 200 但内容为空，网关判定为空响应、换号重试，第一次尝试的用量从未记账；
- 客户端在响应过程中断开，拿到的是不完整 usage 或没有 usage。

这些尝试的共同点是：**`OnUpstreamAccepted` 已经触发过，即上游确定开始计费，但
`Forward` 最终 `result == nil`**。旧代码对这种尝试一行都不记。

### 修复方式

新增 `backend/internal/handler/gateway_usage_estimate.go`：

- 在 failover 的每次 attempt 上标记「上游是否已接受」。一旦接受但拿不到 result，
  就把这次尝试记进 `acceptedButUnmetered`（连同请求体快照，独立拷贝，不会被后续
  attempt 复用缓冲区污染）。
- 在四条出口补记估算用量：流已写出但报错、failover 耗尽、客户端断开、非 failover
  错误且 result 为空。成功路径也会补记此前那些尝试的用量——它们确实被上游计过费。
- 估算口径偏向「宁多不少」：
  - 输入 token 用 `claudeweb.EstimateRequestTokens` 按请求体估算，
  - 再乘 **1.25**（`EstimatedUsageInputCacheWriteFactor`）覆盖 cache_write 相对
    input 的 25% 溢价——估算只能知道请求体总长，拆不出
    input / cache_read / cache_write 三档，全部按最贵的 cache_write 档记才不会低估。
    对 12-08 那 1045 行用上游真实用量复算：不乘系数有 **69 行低于上游**（最低只到
    上游的 0.800，全是 60 万级 cache_write 的会话）；乘 1.25 后 **1045 行全部 ≥ 上游**，
    最低恰好 1.000。
  - **输出 token 至少记 1**（上游对输出至少收 1 个 token 的钱），
  - 估算值为 0 时兜底为 1，绝不写空行。
- 补记行使用 `estimated:<request-id>:<account-id>:<seq>` 作为 request_id，并把它加进
  `isForcedUsageBillingRequestID`。**这一步是必须的**：不加强制前缀，request_id 会被
  上下文里的 client/local id 覆盖，补记行会和正常行撞上
  `ON CONFLICT (request_id, api_key_id) DO NOTHING`，被静默丢弃。
- 补记行落库时写 `usage_logs.billing_tier = "estimated"`，可以在账目里一眼区分
  「实测用量」与「估算补记」，便于事后核对与追平。
- 补记使用 `context.WithoutCancel`：客户端断开正是漏账主因，用请求上下文提交会
  直接失败。

### 影响

- 开箱即用，无需配置。
- 只在**已经发生漏账**的场景下产生记录，正常请求的记账路径完全不变。
- 补记只会让金额**变多**，不会变少：所有估算都取上界（输出至少 1、输入为空时也
  至少 1）。

## 其他

- `ForwardResult` 新增 `Unmetered` 字段，标记该结果不是上游原始 usage 而是估算补记。

### 透传分支补上「上游已接受」回调（决定本次修复是否真的生效）

`Forward` 在 `gateway_forward.go` 里上游回 2xx 后触发
`ParsedRequest.OnUpstreamAccepted`；**Anthropic API Key 透传分支
（`forwardAnthropicAPIKeyPassthroughWithInput`）从来没有这个触发点**。生产上
绝大部分流量走透传（账号开了 `anthropic_passthrough`），于是「上游已按
`input_tokens` 计费、但响应在 usage 之前就断了」的请求根本拿不到 accepted
标记——handler 侧的补记逻辑对主线流量完全不生效。

本次在透传分支「上游回 2xx」之后、读响应体之前补上同一处回调，语义与主路径
完全一致（4xx/5xx 分支在上面已经 return，不会误触发）。

端到端验证（118 上把账号指向一个「回 200 头 + 一小段 SSE 就断连」的假上游）：
```
usage_logs 新增一行
  request_id = estimated:c258b5ca-…:1:0
  input_tokens = 37, output_tokens = 1, billing_tier = estimated
日志
  WARN gateway.usage_estimated_backfill {"account_id":1,"estimated_input_tokens":37,"writer_bytes":0}
```
对照组（真实上游、正常 200）：只落一条真值行（`10/4`，无 `billing_tier`），
**不产生 estimated 行**——补记不会与真值重复计费。
