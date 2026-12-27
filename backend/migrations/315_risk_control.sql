-- 315_risk_control.sql
-- 风险控制：拒答阶梯封禁、拦截/放行日志、上游 400 分类统计与拒答缓存指纹。

CREATE TABLE IF NOT EXISTS risk_bans (
    id            BIGSERIAL PRIMARY KEY,
    principal     TEXT NOT NULL DEFAULT '',
    subject_kind  TEXT NOT NULL DEFAULT 'device',
    subject_value TEXT NOT NULL,
    violations    INTEGER NOT NULL DEFAULT 1,
    reason        TEXT NOT NULL DEFAULT '',
    message       TEXT NOT NULL DEFAULT '',
    expires_at    TIMESTAMPTZ NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    unbanned_at   TIMESTAMPTZ NULL,
    unbanned_by   TEXT NOT NULL DEFAULT '',
    UNIQUE (principal, subject_kind, subject_value)
);
CREATE INDEX IF NOT EXISTS idx_risk_bans_active ON risk_bans (principal, subject_kind, subject_value, unbanned_at);

CREATE TABLE IF NOT EXISTS risk_events (
    id            BIGSERIAL PRIMARY KEY,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    principal     TEXT NOT NULL DEFAULT '',
    api_key_id    BIGINT NOT NULL DEFAULT 0,
    user_id       BIGINT NOT NULL DEFAULT 0,
    model         TEXT NOT NULL DEFAULT '',
    action        TEXT NOT NULL DEFAULT 'allow',
    rule          TEXT NOT NULL DEFAULT '',
    category      TEXT NOT NULL DEFAULT '',
    status_code   INTEGER NOT NULL DEFAULT 0,
    error_code    TEXT NOT NULL DEFAULT '',
    device_id     TEXT NOT NULL DEFAULT '',
    session_id    TEXT NOT NULL DEFAULT '',
    preview       TEXT NOT NULL DEFAULT '',
    detail        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_risk_events_created ON risk_events (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_risk_events_action ON risk_events (action, created_at DESC);

CREATE TABLE IF NOT EXISTS risk_refusal_cache (
    fingerprint   TEXT PRIMARY KEY,
    signature     TEXT NOT NULL DEFAULT '',
    model         TEXT NOT NULL DEFAULT '',
    category      TEXT NOT NULL DEFAULT '',
    preview       TEXT NOT NULL DEFAULT '',
    hits          BIGINT NOT NULL DEFAULT 0,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_hit_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at    TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_risk_refusal_expires ON risk_refusal_cache (expires_at);
