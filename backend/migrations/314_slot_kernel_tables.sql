-- 314_slot_kernel_tables.sql
-- M2/M3 槽内核持久化：槽会话（--resume 续会话）与配置版本历史（审计 + 回滚）。

CREATE TABLE IF NOT EXISTS slot_sessions (
    id                BIGSERIAL PRIMARY KEY,
    slot_id           TEXT NOT NULL DEFAULT '',
    account_id        BIGINT NOT NULL,
    client_session_id TEXT NOT NULL DEFAULT '',
    claude_session_id TEXT NOT NULL,
    model             TEXT NOT NULL DEFAULT '',
    state             TEXT NOT NULL DEFAULT 'active',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_active_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (account_id, claude_session_id)
);

CREATE INDEX IF NOT EXISTS idx_slot_sessions_account
    ON slot_sessions (account_id, state);

CREATE INDEX IF NOT EXISTS idx_slot_sessions_client
    ON slot_sessions (account_id, client_session_id, state);

CREATE TABLE IF NOT EXISTS slot_kernel_config_revisions (
    id            BIGSERIAL PRIMARY KEY,
    revision      BIGINT NOT NULL,
    sha256        TEXT NOT NULL,
    yaml_snapshot TEXT NOT NULL,
    actor         TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (revision)
);
