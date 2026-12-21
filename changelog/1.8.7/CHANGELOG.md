# 1.8.7

## 本仓库（yiranhuo/ikun2api）

此前的签名引擎只挂在 **API Key 直通** 路径上（`forwardAnthropicAPIKeyPassthroughWithInput`），
只有账号显式开启 `extra.anthropic_passthrough` 才会走到。同一个分组里没开这个开关的账号
就完全不换签 —— 同一个客户端 key 时而拿到现签签名（lag 0~1s），时而拿到上游囤货签名
（实测 lag 从 4 天到 88 天不等）。
本次把换签同时接到 **原生转发** 路径（`handleStreamingResponse` /
`handleNonStreamingResponse`），账号开不开 passthrough 都能换签。
1. **流式 hook 必须挂在 fast path 之前**。`sseEventNeedsJSONParse` 对
   `content_block_delta` / `content_block_stop` 返回 false，这些事件不解析 JSON
   直接原样转发 —— 挂在后面的改写逻辑永远不会被触发。
2. **入方向还原必须排在 `FilterThinkingBlocks` 之前**。那个过滤器只看
   `signature != ""` 决定保留还是剥离，引擎签的假签名非空，会被判为「有效」
   原样送上游 → 400。
- `internal/service/thinking_signature_native.go`：流式改写适配器，复用
  `thinkingSignatureRewriteState`，把「扣住 / 改写 / stop 前补发」三态翻译成
  `0 / 1 / 2` 返回值，与既有的 `toolNameStreamRestorer` 保持同一种模式。
- 5 条单测覆盖扣签名、补发、非 thinking 块放行、无上游签名不凭空造、关闭时不构造。
在测试服务器上把账号的 `anthropic_passthrough` 置 `false` 强制走原生路径：
| 用例 | 结果 |
|---|---|
| 流式 | 200，lag = 1s |
| 非流式 | 200，lag = 0s |
| 原样回放 | 200 |
| 翻转末字节 | 400 `messages.1.content.0: Invalid \`signature\` in \`thinking\` block` |

## 上游（1812095643/ikun2api）

- 修复普通用户的用量图表、费用提示和公开号池中显示翻译键的问题，保留语言包按需加载。
- Kimi、DeepSeek、智谱和 MiniMax 账号可使用自定义上游地址，切换协议时保留已填地址。支持账号模型白名单与可选的同协议透传，跨协议调用继续由网关转换。
- 团队拥有者可为成员设置仅团队内可见的备注名，方便在成员列表和用量筛选中识别成员。
提供 Linux amd64、arm64 更新包和双架构容器镜像。升级时自动新增团队成员备注字段，服务器由管理员手动更新。
