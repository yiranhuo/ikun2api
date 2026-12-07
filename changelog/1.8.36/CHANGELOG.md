# 1.8.36

## count_tokens 借道：上游不实现该端点时用 max_tokens=1 取回 input_tokens

官方 `/v1/messages/count_tokens` 是免费端点，只算 token 不生成。大量中转上游并不实现它
（返回 404 `Invalid URL (POST /v1/messages/count_tokens)`），客户端拿不到基线后只能退化成
粗糙的本地估算，进而把「Token 计量」类的比对全部判成不一致。

本版在上游明确表示该端点不存在时（`isCountTokensUnsupported404`），改为发出一次
`max_tokens=1` 的真实 messages 请求，只取 `usage.input_tokens` 返回。请求体会先剥掉
`stream` / `stop_sequences` / `metadata` / `service_tier` / `output_config` /
`context_management` / `safeguards` 这些只影响生成、不影响计量的字段，其余
`messages` / `system` / `tools` / `tool_choice` / `thinking` 原样保留。

之所以成立：实测同一请求体下，`max_tokens=1` 借道请求返回的 `input_tokens` 与正常请求
逐位相同（简单请求 9=9、system 16=16、system+tools 358=358）。

借道失败（网络错误、上游仍报错、返回值非正）时退回原有的 404 行为，不改变既有语义。

## 验证

- 线上 `POST /v1/messages/count_tokens`：简单 200 `{"input_tokens":9}`；system 200
  `{"input_tokens":16}`（同 body 真实请求也是 16）；system+tools 200 `{"input_tokens":358}`
- 单测 `TestCountTokensBorrowableBodySanitizes` / `TestCountTokensBorrowableBodyRejectsInvalid`
- `probe.py` 新增 E6 判据：count_tokens 数值与真实请求 `input_tokens` 一致；上游 404/405
  时记 INFO 不扣分
