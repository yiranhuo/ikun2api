# 1.8.55

## 修复

- **Claude Sonnet 5.5 的缓存读取被算成两倍（多收客户的钱）**
  官方 2026-10-07 把 Sonnet 5.5 的 cache read 从 0.1x 降到 0.05x
  （$0.20 → $0.10 / MTok），缓存写入与其他价格不变：
  <https://platform.claude.com/docs/en/about-claude/pricing>

  第三方价格源可能仍带旧值 0.20。2026-12-10 生产实测：同一模型、同一天、
  同一个上游账号，**分组 1013 算出 $0.10/M（命中内置 fallback，正确），
  分组 35 算出 $0.20/M（命中远端旧目录，多收一倍）**。

  ```
  claude-sonnet-5-5  group 1013   cache read $0.1000/M   14,707 行   ✓
  claude-sonnet-5-5  group 35     cache read $0.2000/M   11,445 行   ✗
  ```

  其他六个模型（opus-5-5 / opus-5 / opus-4-8 / opus-4-7 / sonnet-5 /
  fable-5-1）在分组 35 上的缓存读单价均与官方一致，**只有 Sonnet 5.5 这一条
  错**，说明是单条目录数据陈旧，不是配置问题。

  现在在 `applyModelSpecificPricingPolicyEx` 里强制按「基础输入价 × 0.05」
  修正，且：

  - **只降不升**：已经把价调到目标值以下的，保持不动
  - **运营显式覆盖优先**：`priceOverrides.cacheRead` 为真时跳过
  - **只认 Sonnet 5.5**：Sonnet 5 / 4.x 的官方缓存读仍是 0.1x，不受影响

  12-10 受影响约 19.1 亿个缓存读 token，多收约 $191。

## 兼容

- 无需迁移。修正发生在查价阶段，对已写入的历史明细**不做追溯**；
  历史多收的部分需要单独确认如何处理。

## 已知问题（1.8.56 修复）

- 运营者手配的 `cache_read_price` 会被本版的兜底改掉：兜底只看
  `priceOverrides.cacheRead`，而分组/渠道显式配价的路径不设这个标记。
  若某分组给 Sonnet 5.5 手配了价格，升级到 1.8.56 或之后版本。
