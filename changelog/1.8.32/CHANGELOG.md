# IKUN2api 1.8.32

本轮把「官方能做的、我们没做」的部分补齐，重点是 thinking 语义和上下文压缩。
所有改动都从上游中转站实测反推而来，没有照文档猜。

## 1. `thinking.block_binding` 不再透传给上游

官方 `thinking-binding-controls-2026-08-01` 允许客户端写
`thinking.block_binding.prefix_mismatch_behavior`，声明「前缀对不上就丢掉旧思考块」。
我们的网关在本地实现了这套语义 —— 但**忘了把字段摘掉**，于是原样发给上游，
上游不认这个字段，直接 400：

```
thinking.adaptive.block_binding: Extra inputs are not permitted
```

讽刺的是，客户端越规范（beta 和 block_binding 都给）越会被拒。
上游容忍度实测：只带 beta 通过、beta + block_binding 拒绝、beta + thinking 通过、
不带 beta 但带 block_binding 拒绝 —— 说明这个字段上游完全不做处理。

现在 `emulateClaudeThinkingDropBlock` 判定进入 emulated 分支后，
先用 `stripClaudeThinkingBlockBinding` 删掉 `thinking.block_binding`（保留
`thinking.type` / `display` / `budget_tokens`），再走丢块逻辑。
即使这次没有历史块可丢，字段也照删 —— 否则上游照样 400。
但**不出 `input_transformations` 回执**：官方只在真的丢了块时才会带。

## 2. 单条超长 message 也能触发压缩

`compact_20260112` 的仿真此前要求 `len(messages) >= claudeCompactKeepTail+2 = 4`。
但官方 compact 模板实际只有**一条** message（211028 字符，1784 条内容块）——
这条路径永远命中不了，压缩等于没实现。

现在拆成两条路径：

- `len(list) >= 4` → 原来的按消息折叠（`claudeCompactFoldMessages`）。
- 否则 → `claudeCompactFoldInMessage`：从后往前找第一条正文 ≥ 8000 字符的
  message，把它内部折掉，保留末尾 4000 字符 + 前段 8 段等距摘录。

摘录段长默认 400 字符；若正文头部太厚（`len(headRunes)/samples > 4*400`）
自动放大到 1600，避免 21 万字符的长文只剩几行摘要。

实测官方模板：210795 字符 → `stop_reason=compaction`，
`iterations` 两段（compaction 53186 / message 3902），
`applied_edits` 带 `compact_20260112`，
压缩块正文 15343 字符，模型仍能正确回答「1,784 条记录」。

## 3. 上游不认的签名不再被本地提前拒掉

`thinking_signature_restore` 原来把「decoder 解不出」当作假签名，本地直接 400。
但上游有多种签名外壳，解不出不等于伪造。本地拒绝的副作用是：
上游原本会回一个带 `(request id: ...)` 的原生 400，
被我们换成一句没有追踪线索的自造文案，运维无从对账。

现在解不出就放行，交给上游判定，上游的原生 400 原文透传。

## 4. `signature_repair_on_no_binding` 默认改为关

这个开关打开时，签名校验失败会触发一次「剥掉历史 thinking 重试」，
把上游的 400 洗成 200 —— 等于**遮掉整个签名校验**。
`DefaultGatewayFidelitySettings` 的注释写着默认关，代码里却填了 `true`，
自相矛盾。现在改成 `false`，注释也重写成实际语义。

顺带修了 normalize 的缺字段回填：老配置里没有这个键时，
Go 零值 `false` 会盖掉默认值，表现为「代码默认开、线上读出来却是关」。
现在缺字段显式回落到默认值。

## 5. 验收脚本

`upstream-probe` 新增 E 组，把客户那五份需求落成可复跑的判据：

- E1 max_tokens 截断
- E2 usage 对象合规（9 个模型的 input_tokens 精确值 + 键白名单 + 正文内容）
- E3 `thinking-binding-controls` 回执
- E4 不支持签名应回 400
- E5 `compact_20260112` 压缩

另有两处判据修正，避免把上游能力缺口记成网关缺陷：

- C4 细粒度工具流：分片数由解码器决定，网关只能透传。判 FAIL 前先拿对照线路
  跑一遍，上游自己也不切细就降级 INFO。
- E4：上游本身不做签名归属校验时，网关无从产出 400 语义，同样降级 INFO。

## 6. 回归

`--heavy` 全量（A/B/C/E 共 32 项）：**PASS 29 / WARN 1 / INFO 2 / FAIL 0，无一票否决**。
