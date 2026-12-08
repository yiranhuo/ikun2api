# 1.8.45

## 修复

### 小请求 effort 稳压对不支持 effort 的模型注入导致 400

`small_request_effort_cap` 只按请求形态（无 tools、无 system、messages 小）判断，
没有看模型能力，于是给 `claude-haiku-4-5` 也注入了 `output_config.effort=low`。
上游对该模型回：

```
400 This model does not support the effort parameter.
```

线上 43 一小时出现 69 次该错误，全部集中在 `claude-haiku-4-5` 与
`claude-haiku-4-5-20251001`（group 1013）。

修复：新增 `claudeSmallRequestEffortSupported(model)`，按前缀排除
`claude-haiku-4-5`、`claude-3-5-haiku`、`claude-3-haiku`；取不到模型名时也跳过。
其余 11 个模型实测均支持 effort，行为不变。

逐个模型实测（`output_config.effort=low`）：

| 模型 | 结果 |
|---|---|
- claude-opus-5-5 / opus-5 / opus-4-8 / opus-4-7 / opus-4-6 / opus-4-5 → 200
- claude-sonnet-5-5 / sonnet-5 / sonnet-4-6 → 200
- claude-haiku-5-5 / fable-5 / fable-5-1 / fable-5-2 → 200
- claude-haiku-4-5 / claude-haiku-4-5-20251001 → 400

## 验证

118 抓包确认网关实际发出的请求体：

- `claude-haiku-4-5` 小请求 → 无 `output_config` ✅
- `claude-haiku-4-5-20251001` → 无 `output_config` ✅
- `claude-haiku-5-5` 小请求 → 仍带 `{"effort":"low"}` ✅
- `claude-opus-5-5` 小请求 → 仍带 `{"effort":"low"}` ✅

单测：`TestClaudeSmallRequestEffortSupported`、`TestApplySmallRequestEffortCapSkipsUnsupportedModel` 通过。
