# IKUN2API 3.0.11

3.0.10 上线后按管理接口实测路径复测「风险审计」时发现的问题修复版：风险控制的内存状态与数据库落盘不一致（`risk_events` 表没有 `account_id` 列，写入错误被吞掉，控制台只看到内存里的记录，重启即丢）。本版新增一个幂等迁移补齐列，并把风险控制里所有被静默吞掉的数据库写入错误改为结构化日志，同时给事件表加了重启后从库回读的能力。无新功能、无接口变更。

## 改了什么

### 修复：风险事件 / 风险封禁落库失败被静默吞掉

- 根因：`internal/service/risk_control.go` 的 `recordEvent` 向 `risk_events` 写入 15 列（含 `account_id`），但迁移 `315_risk_control.sql` 建表时没有 `account_id` 列；`_, _ = s.db.ExecContext(...)` 把 PostgreSQL 的 `column "account_id" of relation "risk_events" does not exist` 直接丢弃，于是 `/api/v1/admin/risk-audit/events` 能看到（内存）事件，而库里 `risk_events` 永远 0 行。
- 迁移 `backend/migrations/316_risk_events_account_id.sql`：`ALTER TABLE risk_events ADD COLUMN IF NOT EXISTS account_id BIGINT NOT NULL DEFAULT 0;`。只做增量、幂等，不改已应用的 315 文件（迁移器按文件校验）。
- `internal/service/risk_control.go`：
  - 风险封禁写入、解封更新、拒答缓存清理、封禁加载的数据库错误不再被丢弃，改用 `logger.LegacyPrintf("service.risk", ...)` 记录 `risk_ban_persist_failed` / `risk_ban_unban_persist_failed` / `risk_refusal_cache_clear_failed` / `risk_bans_load_failed` / `risk_event_persist_failed`。
  - 新增 `loadEventsLocked`：首次读取事件列表 / 统计 / 记录新事件时从 `risk_events` 回读最近 5000 条（按 `created_at DESC, id DESC`），反转为旧→新放入内存环并按 id 去重；查询失败不置已加载标记，下次重试。这样进程重启后 `/risk-audit/events`、`/overview` 今日计数仍能显示历史事件，且 `nextEvent` 不会与已有 id 冲突。
- `internal/service/risk_guard.go`：拒答缓存 upsert 与会话封禁写入失败改为 `risk_refusal_cache_persist_failed` / `risk_session_ban_persist_failed` 日志；拦截行为本身不变（内存热路径优先）。

### 测试

- 新增 `internal/service/risk_events_persist_test.go`（sqlmock）：
  - `TestRiskEventsPersistToDatabase`：断言 INSERT 的 15 个参数顺序与值（含 `account_id=1038`），并验证内存事件带 `account_id`。
  - `TestRiskEventsHydrateFromDatabaseAfterRestart`：库中 2 行 → 列表按新→旧返回、`Stats()` 今日 shadow=1 / blocked=1 来自回读事件。
  - `TestRiskEventsRecordFailureDoesNotLoseMemoryEvent`：回读与写入均报 `column "account_id" ... does not exist` 时内存事件不丢、后续回读会重试。
- 新增 `migrations/risk_events_account_id_migration_test.go` → `TestRiskEventsAccountIDMigration`：315 不含 `ACCOUNT_ID`、316 为幂等 `ADD COLUMN IF NOT EXISTS`、INSERT 的 15 列在 315+316 中均有定义、316 不含 `DROP/DELETE/TRUNCATE/UPDATE`。

## 测了什么

- `CGO_ENABLED=0 go build ./...` 通过；`gofmt -l` 无输出。
- `CGO_ENABLED=0 go vet -tags unit ./internal/service ./internal/handler/admin ./internal/handler ./migrations` 无输出。
- `CGO_ENABLED=0 go test ./migrations -run 'TestRiskEvents' -count=1` 通过（`TestRiskEventsAccountIDMigration`）。
- `CGO_ENABLED=0 go test -tags unit ./internal/service -run 'TestRiskEvents|TestRiskGuard|TestRiskRules' -count=1` 通过（3 个新持久化用例 + 原风险规则/守卫用例）。
- `CGO_ENABLED=0 go test -tags unit ./internal/handler/admin -run 'TestRiskAudit'` 通过；`CGO_ENABLED=0 go test -tags unit ./internal/handler -run 'TestGatewayRiskGate'` 通过。
- 未改前端与其它后端包；无接口/字段变更，前端无需改动。
- 生产复测（部署 3.0.11 后，走网关真实 `/v1/messages` 触发 shadow 规则 + 管理端 `/api/v1/admin/risk-audit/events` + 库内 `SELECT count(*) FROM risk_events` + `schema_migrations` 含 `316_risk_events_account_id.sql`）：见发布后回报。

## 已知边界

- 事故只影响落库：3.0.10 及之前 `risk_events` 表为空、进程重启后内存事件丢失；`risk_bans` 表的封禁写入在 3.0.10 之前同样是吞错，但表结构本身包含全部列，本次只是让错误可见，不再静默。
- 事件内存环上限 5000 条；回读只取最近 5000 条，更早的记录仍需直接查库。
- 风险策略默认仍为 `shadow_mode=true`（只记录不拦截）；本版不改变任何默认策略、封禁阶梯或规则集。
- 其它既有失败（service 全量套件、handler/admin 订阅用例、前端 5 个）与 v3.0.9 基线一致，本版未处理。

## 不做清单

- 不改风险规则集与默认开关；不实现 JEV 三级语义分类器。
- 不改 G17 路由、G12 热池、上游同步工作流、Cage VM / 指纹轮换、镜像内浏览器或 Mihomo。

## 回滚方法

1. 生产 `.env` 把 `IKUN_VERSION=3.0.11` 改回 `IKUN_VERSION=3.0.10`（改动前备份 `.env.bak.<时间戳>`、`docker-compose.yml.bak.<时间戳>`）。
2. `cd /root/ikun2api && docker compose up -d`，确认 `docker ps` healthy 且 `docker exec ikun2api /app/data/runtime/ikun2api --version` 输出 3.0.10。
3. 迁移 316 只新增一个带默认值的列，旧版本不会读取，无需回退；如需彻底移除：`ALTER TABLE risk_events DROP COLUMN IF EXISTS account_id;` 并从 `schema_migrations` 删除该文件名记录（不推荐，3.0.11 之后回写该表仍会失败）。
