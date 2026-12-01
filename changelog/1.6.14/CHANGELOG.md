# IKUN2api 1.6.14

## 新增

- **上游流式 / 下游同步**（`upstream_stream`）：客户端请求 `stream=false` 时，网关可选地把发往上游的请求改写成 `stream=true`，读完整个 SSE 后聚合为一份完整的 `message` JSON，再以 `Content-Type: application/json` 一次性写回。用于规避上游经 Cloudflare 一类前置时「非流式要等整段生成结束才吐首字节、超过 100s/125s 空闲阈值被改写成 524」的问题（实测上游 `latency_ms` 125297 → 524）。下游客户端行为不变，仍然是一份同步响应。
- 系统设置 → 网关服务 → 网关保真度修复：新增「上游流式 / 下游同步」开关，与既有总开关、单项开关、分组级 / 账号级排除名单一致生效。**默认关闭**，因为它会改变上游请求形态。

## 实现要点

- 聚合器只做原始 JSON 级别合并（不经过 `apicompat.AnthropicResponse` 结构体），因为结构体字段白名单里没有 `context_management`，会把官方非流式响应顶层的 `applied_edits` 丢掉。
- `content_block_delta` 按 `index` 归并：`text_delta` 拼 `text`、`thinking_delta` 拼 `thinking`、`signature_delta` 覆盖写 `signature`、`input_json_delta` 拼 `input`（`json.Valid` 通过才写入）。
- `message_delta` 的 `usage` 按 key 合并到 `message_start` 的 `usage` 上，保住只在 start 里出现的 `cache_creation_input_tokens` 等字段。
- 流式协议本身没有 `context_management.applied_edits` 事件；聚合结果缺该字段时，按原始请求里的 `edits` 补一份回执，避免同一请求在 `stream=false` 下从「回执齐全」退化为「回执缺失」。只补字段形状，不动 usage。
- 上游若忽略 `stream=true` 直接回了一份完整 JSON，聚合器会识别并原样返回（`jsonFallbackAggregate`），不会因为「等不到 message_start」而报错。
- 扫描缓冲区（`getSSEScannerBuf64K`）只在读取 goroutine 里归还一次，避免回收池出现重复条目。
- 空闲超时沿用 `gateway.stream_data_interval_timeout` 的语义：只在「这么久没有任何新数据」时才判定超时，不是总时长超时。

## 兼容性

- 新字段使用缺字段回填默认（`upstream_stream=false`），老版本落库的 `gateway_fidelity_settings` JSON 无需迁移；管理员显式写入的 `true` / `false` 会被保留。
- 关闭总开关、关闭该项，或把账号 / 分组 ID 加入排除名单后，行为与 1.6.13 完全一致。
