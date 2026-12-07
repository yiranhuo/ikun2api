# 1.8.41

## count_tokens 借道开关

`/v1/messages/count_tokens` 在上游未实现时会用 `max_tokens=1` 的 `/v1/messages`
借道取回 `input_tokens`。借道是一次真实的上游调用，会占用上游额度，所以补一个
线路级开关：

- 新增 `gateway_fidelity_settings.count_tokens_borrow`（默认 `true`）
- 关闭后该端点回到 404，与上游行为一致
- 开关沿用网关保真度已有的分组 / 账号排除名单

### 兼容性

- 老配置缺少该字段时按默认 `true` 回填，不需要改数据库
- 面板新增对应开关

## 验证

- `count_tokens` 200 `{"input_tokens": 11}`（借道正常）
- prewarm / 缺 max_tokens / 缓存断点超限 / 正常请求 四项回归通过
