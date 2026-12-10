# 1.8.54

## 新增

- **上游口径成本落账：`usage_logs.upstream_reported_cost`**
  新增两列（迁移 `299_usage_logs_upstream_cost.sql`）：
  `upstream_reported_cost NUMERIC(24,10)` 与 `upstream_cost_source VARCHAR(32)`。
  每条请求在落账时按上游价目表单独算一次「上游这一笔该扣多少」，与按目录价
  算出的 `total_cost` 并存，让「上游成本 vs 我方标准计费」可以直接做差，
  不必再拿上游导出的 CSV 用 token 四元组反推单价的回归法去对账。

  - 新文件 `internal/service/upstream_tariff.go`：价目表 + `Calculate`。
  - 价目来自 2026-12-10 上游 newapi 40 万行账单回归（r² = 0.98~1.0000），
    规律是**官方目录价 × 0.9**（账号级九折，不是模型级串价）。
  - 可用 `gateway.upstream_tariff` 覆盖：`disabled` / `default_factor` / `tariffs[]`，
    换上游或换账号后应重跑回归更新，不要长期手改。
  - 计价模型优先取 `upstream_response_model`（model mapping 之后上游真实回的模型），
    回退 `upstream_model`、`model` —— 上游偷换模型时按上游那个算。
  - 没有可用价目时保持 NULL 而非 0：写 0 会让对账把「未知」当成「上游免费」。

- **管理端看板三口径并列输出**
  `GET /admin/dashboard/stats` 新增三个字段，彼此**不做任何乘法推导**：

  | 字段 | 含义 |
  | --- | --- |
  | `total_actual_cost` | 客户实付（标准计费 × 分组倍率） |
  | `total_cost` | 标准计费（目录价 × token） |
  | `total_upstream_cost` | 上游成本（逐行按上游价目算） |
  | `total_gross_margin` | 毛利 = 实付 − 上游 |
  | `upstream_coverage` | 覆盖率，<1 说明部分请求缺价目 |

  此前站上把「成本」算成 `total_cost × 0.9`，等于假设上游永远九折；
  上游改倍率、换账号、或 1h 缓存分档不一致时这个乘数就整个失效。
  现在成本由逐行累加得出，乘数退出账务链路。

  前端首页在「实付 / 账号倍率 / 标准」三行下补第四行「上游 · 毛利」，
  覆盖率不足时标琥珀色提示毛利被高估；`accountCost` 标签由「成本」改为
  「账号倍率」——它本来就是标准计费乘账号倍率，不是真成本。

  `account_cost` 一列实测在生产库全为 NULL，撑不起成本展示，这正是此前
  只能拿 `total_cost × 0.9` 凑数的原因。

## 修复

- **渠道只手配 5m 价时会覆盖掉基础价的 1h 价（边界修复）**
  `billing_service.go` 与 `model_pricing_resolver.go` 两处在渠道只配了
  `cache_write_price`、未配 `cache_write_1h_price` 时，无条件把
  `CacheCreation1hPrice` 设成 5m 价，把基础价里本就存在的 1h 价抹掉。
  现在 1h 档从基础价继承，只有基础价也没有 1h 价时才回落到 5m。

  > 影响范围要写准：生产 12-10 的 Claude 走的是 `pricing_service` 里的
  > LiteLLM 价目（`CacheCreationInputTokenCostAbove1hr`），不经过渠道覆盖，
  > **所以这一天的 1h 分档实际是对的** —— 分档抽查 opus-5-5：纯 1h 请求
  > 22,743 行均价 $8.00/M、纯 5m 请求 239,199 行均价 $5.00/M，均为官方价。
  > 这条修复针对的是「渠道配了 5m 价」这种写法下的静默抹平，
  > **不是**在追讨 12-10 的少收，也没有对应的金额可追。

- **带日期快照后缀的模型名查不到上游价目**
  `normalizeUpstreamTariffModel` 只处理大小写与 `.`/`_` → `-`，不剥
  `-YYYYMMDD`。12-10 生产有 99 行 `claude-opus-4-5-20251101` 因此整行算不出价。
  现在剥掉末尾八位纯数字后缀；`claude-sonnet-5-1` 这类版本号不受影响。

- **上游价目表缺 1h 缓存写价**
  内置 15 条价目补上 `CacheWrite1hPerM`（官方 × 0.9），`Calculate` 支持
  5m/1h 混合分档；聚合字段与分档字段不一致时，差额按 5m 处理。

- **上游已计费但我方没落库的请求仍会漏账**
  `gateway_handler.go` 三处出口（`result == nil`、`BillingUsageIsEmpty`、
  Forward 返回后）统一走 `settleUnmetered`，循环前置 `unmeteredDirty` 标记 +
  `defer` 兜底，确保「上游已能确认计费」的请求一定补记。

## 兼容

- 迁移只加列，不改既有列；未部署前旧代码读不到这两列也能正常跑。
- 回填历史数据需单独执行（`upstream_reported_cost IS NULL` 的行可事后补），
  回退方式是 `UPDATE usage_logs SET upstream_reported_cost = NULL`。

- **聚合表也带上游口径（否则看板恒 0）**
  `usage_dashboard_hourly` / `usage_dashboard_daily` 各加
  `upstream_reported_cost NUMERIC(24,10) NOT NULL DEFAULT 0`（迁移
  `300_usage_dashboard_upstream_cost.sql`），小时/日两级聚合都从明细累加，
  upsert 的 `DO UPDATE SET` 一并更新。此前只给 `usage_logs` 加列，后台首页
  走聚合分支，`total_upstream_cost` 会静默恒为 0 —— 不报错，但等于没统计。

  > 注：聚合列必须放在**新迁移**里。迁移框架按 `sha256(TrimSpace(内容))`
  > 记账，已应用的 `299` 再改一字即 checksum mismatch，服务直接起不来。

### 说明：上游价目表的来源

上游对本账号是全站九折，不是按模型串价。判定方法是逐模型算「上游账单金额 ÷ 本方
`total_cost`」：2026-12-10 的 14 个模型里 13 个落在 0.895~0.904，总比值 0.9071。

唯一落在区间外的是 sonnet-5-5（1.0151），原因不在上游，而在本方 cache_write 的
5m/1h 分档没拆开、1h 贵价混进了均价（实测 2.5556 > 目录 2.50）。这一条随本次
1h 独立价一并修复，修复后该比值回到 0.9 附近。

换上游或换账号后要重新校准：拿上游账单金额除以本方 `total_cost` 并按模型分组，
比值集中说明口径一致，散开说明某一方有结构差异。

### 尚未查实

- **sonnet-5-5 的上游/本方比值 1.0151 高于九折**。该模型的 5m 与 1h 分档
  抽查均正确（纯 1h $4.00/M、纯 5m $2.50/M），所以不能用"1h 被压平"解释。
  可能的两个方向（上游对该模型未打满折扣 / 本方某处多算）**均未查实**，
  不据此改动任何价目。
- **逐行算出的上游成本 $48,780.17 与上游账单 $48,202.29 相差 1.2%**，
  差额构成未完全对平；已确认其中 $172.25 是上游有、本方无的 2,910 行漏单。

> 注意：不要用上游导出的 token 列去乘官方价来反推单价——上游账单的「输入 Token」
> 已含缓存读取，与本方 `input_tokens` 不是同一口径，量级差两个数量级。
