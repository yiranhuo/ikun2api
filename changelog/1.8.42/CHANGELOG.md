# 1.8.42

## count_tokens 借道开关的前端入口

1.8.41 只加了后端字段，配置只能改数据库。本次补全管理界面：

- 管理台「网关保真度」新增 `count_tokens 端点借道补偿` 开关（`data-test="gf-count-tokens-borrow"`）
- 中英文案齐备，附带说明「这是一次真实的上游调用，会占用上游额度」
- 保存时随 `gateway-fidelity` 一起提交

## 兼容性

- 默认 `true`，与后端 `DefaultGatewayFidelitySettings` 一致
- 不改变任何既有转发行为
