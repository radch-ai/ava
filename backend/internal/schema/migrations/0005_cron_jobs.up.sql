-- Cron jobs keyed by agent; the model pair follows the heartbeat
-- table's rule (0004).
CREATE TABLE IF NOT EXISTS cron_jobs (
    id              TEXT NOT NULL PRIMARY KEY,
    agent_id        TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    time            TEXT NOT NULL,
    frequency       TEXT NOT NULL,
    cron_expression TEXT NULL DEFAULT NULL,
    model           TEXT NULL DEFAULT NULL,
    provider_id     TEXT NULL DEFAULT NULL REFERENCES providers(id) ON DELETE SET NULL,
    prompt          TEXT NOT NULL,
    created_at      BIGINT NOT NULL
        DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    -- A schedule expression belongs to the custom cadence alone: every
    -- other frequency is derived from time.
    CHECK (cron_expression IS NULL OR frequency = 'custom')
);
