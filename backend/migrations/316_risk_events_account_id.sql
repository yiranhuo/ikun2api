-- 316_risk_events_account_id.sql
-- 风险事件表补齐 account_id 列：risk_control.go 的 recordEvent 会写入上游账号 ID。
-- 315 建表时遗漏了该列，导致上线后所有风险事件 INSERT 失败（仅留在内存）。
ALTER TABLE risk_events ADD COLUMN IF NOT EXISTS account_id BIGINT NOT NULL DEFAULT 0;
