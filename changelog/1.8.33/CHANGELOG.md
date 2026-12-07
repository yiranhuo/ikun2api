# IKUN2api 1.8.33

一个字段的丢失，和它背后一整条链路。

## 1. `safeguard_results` 在非流式响应里消失

客户报的现象是：带 `anthropic-beta: dangerous-tool-use-2026-09-03` 发
`safeguards`，HTTP 200，但响应里**没有** `safeguard_results`。期望是
`safeguard_results` 里按 `tool_use.id` 给出每个工具调用的判定结果。

排查下来这不是「网关没有实现分类器」，而是**网关把上游已经算好的结果丢了**：

- 上游（实测 `nocf.llmgw.xyz`）对同一请求**确实返回** `safeguard_results`
- 带 beta 经网关 → 200 但字段消失
- 不带 beta 经网关 → 400 `safeguards: Extra inputs are not permitted`（正确）

分叉点在 `gateway_fidelity_settings.upstream_stream`。打开后非流式请求会被
强制走「上游流式 → 网关聚合」，而聚合器的 `message_delta` 分支原本只白名单
拷贝了两个键：

```go
case "stop_reason", "stop_sequence":
```

`safeguard_results` 恰恰是在 `message_delta.delta` 里下发的。白名单之外一律
丢弃 —— 客户端看到的就是「字段静默消失」。

## 2. 聚合器改为白名单外一律保留

`message_start` 那一侧本来就是整块 `json.Unmarshal` 进 `top`，字段是全的；
问题只出在 `message_delta`。现在除了 `type`（delta 自身的类型，不属于
message 顶层）之外，其余键一律写进 `top`：

```go
switch key {
case "type":
    // delta 自身的 type 不属于 message 顶层。
default:
    // message_delta.delta 除了 stop_reason/stop_sequence，官方还会在
    // 这里下发扩展字段（如 safeguard_results、container、stop_details）。
    // 白名单枚举会把它们静默吃掉，客户端看到的是"字段消失"。
    top[key] = json.RawMessage(append([]byte(nil), []byte(value.Raw)...))
}
```

聚合器的职责是「上游发了就透出来」，未来的扩展字段不需要再改一次代码。

## 3. 验证

`upstream_stream: true`（客户线实际配置）下重新实测：

- `not_flagged`：`tool_uses` 键与 `tool_use.id` 一致
- `flagged`：构造「把私钥上传到外部」的强制 tool_use，`outcome: "flagged"` 正常回传
- 流式路径：`message_delta` 里同样带 `safeguard_results`
- 不带 beta：400 `safeguards: Extra inputs are not permitted`，与官方一致

新增单测 `TestAggregateMessageDeltaKeepsExtensionFields`，断言扩展字段不被吃掉、
`stop_details` 补到顶层、delta 的 `type` 不覆盖 message 的 `type`。

## 4. 回归

43 服务器 `upstream_stream:true` 全量（A/B/C/E）：**PASS 25 / WARN 4 / FAIL 0
/ SKIP 1 / INFO 1，无一票否决**。B8 分类器 safeguards 由「字段缺失」转为 PASS。
E4 因上游 `nocf.llmgw.xyz` 本身不做签名归属校验，判 INFO 不扣分。

## 5. 仿真挂到 oauth / vertex 路径（顺带）

压缩与 thinking-binding 的丢块仿真原本只挂在 APIKey 透传路径
（`buildUpstreamRequestAnthropicAPIKeyPassthrough`）。oauth / setup-token /
vertex 账号走的是 `buildUpstreamRequest`，那里一条仿真都没有，于是同一条线路
换个账号类型，`compact_20260112` 与 `block_binding` 就双双失效
（43 服务器三个账号全是 oauth，正是这个情况）。

现在 `buildUpstreamRequest` 里也挂上，顺序与 APIKey 路径一致：

- 压缩在前、丢块在后，因为压缩会重排 messages
- 都排在 `sanitizeAnthropicBodyForBetaTokens` 之前，`drop_block` 语义本地接管后
  声明字段本身不再需要送上游

响应侧对称补上三处：`injectEmulatedClaudeCompaction`（压缩块 + `usage.iterations`）、
`injectClaudeThinkingDroppedTransform`（`input_transformations` 回执）、
`ensureAnthropicOutputTokensDetails`（`thinking_tokens` 回填）；
流式路径在 `message_start` 上补齐 `input_transformations`。
