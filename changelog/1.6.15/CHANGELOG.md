# IKUN2api 1.6.15

## 新增

- **上游流式 / 下游同步**（面板开关 `upstream_stream`，默认关闭）：客户端要非流式时，网关仍以 `stream=true` 请求上游，收完整段 SSE 后在本地聚合为一份 message JSON 再一次性返回。
  用于规避上游经 Cloudflare 前置时非流式长时间空转被改写成 524（实测 `latency_ms` 125297）。

## 实现要点

- 新增 `backend/internal/service/gateway_anthropic_passthrough_aggregate.go`：按 `content_block` 的 `index` 合并 `text_delta` / `thinking_delta` / `signature_delta` / `input_json_delta`，`message_delta` 的 `usage` 与 `message_start` 的 `usage` 按 key 合并（保住 `cache_creation_input_tokens`）。
- 聚合刻意走原始 JSON 合并而非 `apicompat.AnthropicResponse`，避免结构体白名单丢掉 `context_management` 这类顶层扩展字段。
- 上游不按流式回时用原始字节兜底（`jsonFallbackAggregate`），避免直接报错。
- 响应头强制改回 `application/json; charset=utf-8`，防止 SSE 头透传给下游中间层。

## 兼容性

- 默认关闭；关闭总开关、关闭该项，或把账号 / 分组 ID 加入排除名单后，行为与 1.6.13 完全一致。

## 修复

- 修掉与 `gateway_messages_cache.go` 内 `mustJSONString` 的包级重名（改为 `aggregateJSONString`），该重名导致 1.6.14 的 CI 编译失败。