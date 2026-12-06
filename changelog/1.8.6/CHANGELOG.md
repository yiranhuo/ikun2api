## 主动换签引擎

网关现在可以自己签发 thinking 签名，并在客户端回传时校验、换回上游真签名。

- 按上游实测的三代字节布局签发：v4（Opus 4.x / Sonnet 4.6）、v5（Opus 5 / Sonnet 5 / Fable 5）、v55（`*-5-5` / Fable 5.x，meta 16B，无时间戳与 UUID）。族判定按 meta 字段结构推断，不依赖外层信封。
- 每个 thinking 块新 UUID、新 64B 盐，时间戳取当前秒，密文段长度按正文长度计算，meta 长度与上游逐模型一致。
- 盐前 8 字节写入进程级指纹：客户端改坏了签名时仍能识别来源并在本地返回 400，而不是当成上游真签名放行。
- 出方向扣下上游真签名、下发自签签名，映射关系存 Redis（默认 7 天）；入方向查表换回真签名上送，因此多轮对话可以正常闭环。
- 缺 `signature` 字段返回 400 `Field required`（与官方 schema 一致）；空字符串与官方一致放行；`redacted_thinking` 不参与校验。

## 错误信封与 request_id 对齐

- 全站错误体统一为官方三字段形态：`type` / `error` / `request_id`，ID 为 `req_` + 24 字符 base62，前 9 字符按 195ms 时间片编码。
- `request_id` 优先取上游 body，其次上游响应头，最后才本地生成。上游 400 的 JSON body 字节级原样透传，缺 `request_id` 时只在末尾追加字段，不重排内容。
- 空 body 与非 JSON body 原样透传，不改写成官方信封。
- SSE 错误帧修正为官方格式：`event: error` 与 `data: {...}`。
- 使用记录与错误记录的 `request_id` 优先取响应体里的值，客户端手上的 ID 可以直接搜到对应记录。
- 当客户端没有自带 `X-Client-Request-ID` 时，中间件不再另造一个 UUID，而是复用本次请求 ID，避免响应头与使用记录出现两个互不相关的 ID。

## 管理面

- 新增 `GET/PUT /api/v1/admin/settings/thinking-signature`，密钥只回显配置状态，不回显内容。
- 面板只暴露一个「启用主动换签」开关；关闭时网关完全不碰签名，行为与未安装该模块一致。
