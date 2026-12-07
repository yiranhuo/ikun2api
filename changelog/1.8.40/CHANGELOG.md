# 1.8.40

## 官方入口校验补齐

按官方 Messages API 的入口校验语义，补齐三项在 `entrance_strict` 开关下生效的拒绝：

- **缺 `max_tokens`**：返回 `400 invalid_request_error`，文案 `max_tokens: Field required`。
- **`cache_control` 断点超 4 个**：返回 `400`，文案 `A maximum of 4 blocks with \`cache_control\` may be provided. Found N.`
- **`cache_control.ttl` 顺序错误**：`1h` 断点不得排在 `5m` 断点之后，按官方固定顺序 `tools` → `system` → `messages` 扫描，文案与官方逐字一致：

  ```
  <path>.ttl: a ttl='1h' cache_control block must not come after a ttl='5m' cache_control block.
  Note that blocks are processed in the following order: `tools`, `system`, `messages`.
  ```

三项只在 `gateway_fidelity_settings.entrance_strict` 打开时生效（默认打开），关闭即回到原样透传。

## max_tokens=0 prewarm 仿真

官方 `max_tokens: 0` 是合法的 pre-warm 语义：只做 prefill 并写缓存，不生成输出，响应 `content: []`、`stop_reason: "max_tokens"`、`output_tokens: 0`，缓存写入照常计费。

上游不支持该语义（会把 0 当成不限制，正常生成正文）。网关现在本地改写：

- 识别到 `max_tokens == 0` 时改成 `1` 发上游，拿回真实的 `cache_creation_input_tokens`；
- 响应侧改写为官方形：`content: []`、`stop_reason: "max_tokens"`、`output_tokens: 0`、`output_tokens_details.thinking_tokens: 0`；
- **保留 `cache_creation_input_tokens` / `cache_read_input_tokens` 原值**，计费与上游真实用量一致。

官方对 `max_tokens: 0` 的拒绝组合仍按官方语义处理，不做仿真的情形包括：`stream: true`、`thinking.type: "enabled"`、`output_config.format`、`tool_choice` 为 `tool` 或 `any`。

## count_tokens 与真实请求口径对齐

`/v1/messages/count_tokens` 借道实现补两处：

- **走请求改写链**：与 `/v1/messages` 同一套 `emulateClaudeCompaction` + `emulateClaudeThinkingDropBlock`，避免「count_tokens 按原始体积算、真实请求按改写后体积算」的口径差。
- **剥离 `cache_control` 后取值**：带缓存断点时上游会把输入拆成未命中部分与缓存部分，只读 `usage.input_tokens` 会少算。现在统一剥离 `cache_control` 让上游返回完整输入量。

## 验证

- `upstream-probe` A/B/E 全量：**PASS 26 / WARN 1 / FAIL 0**，无一票否决。
- E4「不支持错误签名」用例已修正判据：原来没给上游 `thinking` 参数，上游会把历史 thinking 块直接忽略并回 200；补 `thinking` 后上游进入校验档位，三线（本网关 / nocf 上游 / antnext 对照）一致回 400。
- `max_tokens` 五档截断（5/20/64/200）与上游逐字段一致；`max_tokens: 0` 走 prewarm，`content` 空、`output_tokens=0`、缓存写入真实。
- `count_tokens` 三档（无 cache_control / 5m / 1h）返回值一致，与真实请求 `input_tokens + cache_creation + cache_read` 精确相等。
