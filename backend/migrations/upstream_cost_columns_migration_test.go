package migrations

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 299/300 是「上游口径成本」落账的两步：先给明细表加列，再给看板聚合表加列。
// 两个文件都被迁移框架按 sha256(TrimSpace(content)) 记账，所以只能新增、不能改动
// 已应用的文件——这条测试同时钉住列名与幂等写法，防止有人回头重写历史迁移。
func TestUpstreamCostColumnsMigration(t *testing.T) {
	detail, err := FS.ReadFile("299_usage_logs_upstream_cost.sql")
	require.NoError(t, err)
	detailSQL := strings.Join(strings.Fields(string(detail)), " ")
	require.Contains(t, detailSQL, "ADD COLUMN IF NOT EXISTS upstream_reported_cost NUMERIC(24,10)")
	require.Contains(t, detailSQL, "ADD COLUMN IF NOT EXISTS upstream_cost_source VARCHAR(32)")
	require.Contains(t, detailSQL, "SET LOCAL lock_timeout")

	aggregate, err := FS.ReadFile("300_usage_dashboard_upstream_cost.sql")
	require.NoError(t, err)
	aggregateSQL := strings.Join(strings.Fields(string(aggregate)), " ")
	require.Contains(t, aggregateSQL, "ALTER TABLE usage_dashboard_hourly ADD COLUMN IF NOT EXISTS upstream_reported_cost")
	require.Contains(t, aggregateSQL, "ALTER TABLE usage_dashboard_daily ADD COLUMN IF NOT EXISTS upstream_reported_cost")
	// NOT NULL DEFAULT 0 是必须的：聚合读取直接 SUM 这一列，NULL 会污染历史分区。
	require.Contains(t, aggregateSQL, "NUMERIC(24,10) NOT NULL DEFAULT 0")
	require.Contains(t, aggregateSQL, "SET LOCAL lock_timeout")
}
