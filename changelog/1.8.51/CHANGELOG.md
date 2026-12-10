# 1.8.51

## 修复：补记对主线流量不生效

1.8.50 引入了「上游已计费、我方没落库」的补记逻辑，靠
`ParsedRequest.OnUpstreamAccepted` 判断上游是否已经开始计费。这个回调只在
主转发路径 `gateway_forward.go` 里触发，**Anthropic API Key 透传分支
（`forwardAnthropicAPIKeyPassthroughWithInput`）从来没有这个触发点**。

生产上绝大部分流量走的正是透传（账号开了 `anthropic_passthrough`），所以
1.8.50 的补记对主线流量完全不生效——等于没修。

本版在透传分支「上游回 2xx」之后、读响应体之前补上同一个回调，语义与主路径
完全一致：4xx/5xx 的分支在上方已经 return，不会误触发。

### 端到端验证

在 118 上把账号指向一个「回 200 头 + 一小段 SSE 后立刻断连」的假上游，
复现「上游已接受、已按 input_tokens 计费，但 usage 还没回来就断流」：

```
usage_logs 新增一行
  request_id    = estimated:c258b5ca-…:1:0
  input_tokens  = 37
  output_tokens = 1
  billing_tier  = estimated
  actual_cost   = 0.0002100000
日志
  WARN gateway.usage_estimated_backfill
       {"account_id":1,"model":"claude-opus-4-8",
        "estimated_input_tokens":37,"writer_bytes":0}
```

对照组（真实上游、正常 200）：只落一条真值行（`input=10 output=4`，
`billing_tier` 为 NULL），**不产生 estimated 行**——补记不会与真值重复计费。

### 测试

新增两个用例，均验证过「去掉修复即 FAIL」：

- `TestGatewayService_AnthropicAPIKeyPassthrough_TriggersOnUpstreamAccepted`
  断言透传分支在上游回 2xx 后必须触发回调一次。
- `TestGatewayService_AnthropicAPIKeyPassthrough_DoesNotAcceptOnError`
  断言上游 4xx 不触发（那说明没有开始计费）。

## 复算依据（沿用 1.8.50）

对 2026-12-08 那批真实漏账 1045 行 / $121.03，用上游真实用量复算本次补记口径：

| 输入估算系数 | 低于上游的行数 | 最低比值 |
| --- | --- | --- |
| 1.00 | 69 | 0.800 |
| **1.25** | **0** | **1.000** |
| 1.30 | 0 | 1.010 |

取 1.25（`EstimatedUsageInputCacheWriteFactor`），方向是「只能多不能少」。
