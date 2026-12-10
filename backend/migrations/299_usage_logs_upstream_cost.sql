SET LOCAL lock_timeout = '5s';

-- 上游计费：这一笔请求在上游「实际该扣多少钱」（USD，上游口径，不含我方分组倍率）。
-- 用途：把我方按目录价算的 total_cost 与上游实收直接对齐做差，不再依赖
-- token 四元组拿上游 CSV 反推。
-- 取值来源见 upstream_cost_source；为空表示没有可用上游价目（未知，不是 0）。
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS upstream_reported_cost NUMERIC(24,10);

-- 上游计费来源：upstream_tariff（按上游价目表 × token 算出，newapi 型上游只能这样）。
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS upstream_cost_source VARCHAR(32);
