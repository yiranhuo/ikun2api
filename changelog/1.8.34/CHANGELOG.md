# 1.8.34

## 修复：非流式响应里 `usage.cache_creation` 丢失 TTL 分类键

### 现象

客户端（严格校验脚本）比对 `usage.cache_creation.ephemeral_1h_input_tokens`
得到 `undefined`，期望 `0`，据此判 FAIL。

### 根因

上游流式事件的两段 usage 形态不一致：

```
message_start  "cache_creation": {"ephemeral_5m_input_tokens": 6583, "ephemeral_1h_input_tokens": 0}
message_delta  "cache_creation": {"ephemeral_5m_input_tokens": 6583}
```

`message_delta` 只携带本次真正用过的那一侧 TTL 桶。

当 `gateway_fidelity_settings.upstream_stream = true` 时，非流式请求会被改成
「上游流式 + 网关聚合」。聚合器用 `mergeRawJSONObject` 做浅合并，
`message_delta` 的残缺 `cache_creation` 整块覆盖掉 `message_start` 的完整对象，
最终返回给客户端的非流式响应里就只剩一个键。

同一个请求在 `upstream_stream = false` 的网关上完全正常——那是直连上游的非流式
响应，字段本来就齐。

### 修复

新增 `mergeUsageObject`：浅合并之后，对 `cache_creation` 再做一层逐键合并，
先出现的键保留、后出现的键覆盖。`message_delta` 缺失的那一侧沿用
`message_start` 的值。

调用点由 `mergeRawJSONObject` 换成 `mergeUsageObject`。

### 验证

| 场景 | 修复前 | 修复后 |
| --- | --- | --- |
| TTL 5m | `{"ephemeral_5m_input_tokens":6595}` | `{"ephemeral_1h_input_tokens":0,"ephemeral_5m_input_tokens":6607}` |
| TTL 1h | 同缺陷 | `{"ephemeral_1h_input_tokens":6583,"ephemeral_5m_input_tokens":0}` |
| 无 cache_control | 同缺陷 | `{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}` |

### 回归

- `TestMergeUsageObjectKeepsCacheCreationKeys`
- `TestMergeUsageObjectKeepsFiveMinuteSide`
- `TestMergeUsageObjectWithoutCacheCreation`
- upstream-probe A/B 组：PASS 18 / WARN 4 / FAIL 0，无一票否决
