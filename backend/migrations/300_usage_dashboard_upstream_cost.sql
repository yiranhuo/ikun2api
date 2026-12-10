SET LOCAL lock_timeout = '5s';

-- 上游口径成本进入聚合表：后台首页默认读 usage_dashboard_daily，
-- 聚合表不带这一列时看板的 total_upstream_cost 只能恒为 0（不报错，等于没统计）。
ALTER TABLE usage_dashboard_hourly ADD COLUMN IF NOT EXISTS upstream_reported_cost NUMERIC(24,10) NOT NULL DEFAULT 0;
ALTER TABLE usage_dashboard_daily ADD COLUMN IF NOT EXISTS upstream_reported_cost NUMERIC(24,10) NOT NULL DEFAULT 0;

COMMENT ON COLUMN usage_dashboard_hourly.upstream_reported_cost IS '该小时桶内 usage_logs.upstream_reported_cost 之和（上游口径，USD）。';
COMMENT ON COLUMN usage_dashboard_daily.upstream_reported_cost IS '该日桶内 usage_logs.upstream_reported_cost 之和（上游口径，USD）。';
