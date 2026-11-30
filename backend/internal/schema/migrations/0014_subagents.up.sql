-- Subagents: reusable, non-conversational worker configurations --
-- identity plus the prompt-text fields, one typed column each.
--   - no threads, heartbeat, cron jobs, or user_context: subagents
--     are configurations, not conversational agents
--   - ids derive from display names (lowercase-hyphen); "_"-prefixed
--     ids stay reserved for system subagents
--   - timestamps are BIGINT micros since epoch, stamped by the
--     database on insert (the agents convention, 0001)
CREATE TABLE IF NOT EXISTS subagents (
    id                     TEXT NOT NULL PRIMARY KEY,
    name                   TEXT NOT NULL,
    icon                   TEXT NOT NULL,
    soul_personality       TEXT NOT NULL,
    soul_identity          TEXT NOT NULL,
    operating_instructions TEXT NOT NULL,
    tools_context          TEXT NOT NULL,
    created_at             BIGINT NOT NULL
        DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000000 AS INTEGER))
);

-- Team memberships: which agents use which subagent configurations.
--   - an absent pair reads as disabled; a disable keeps the stored
--     row at 0, so only an explicit write ever changes state
--   - both parents cascade: deleting an agent or a subagent drops
--     the pairs that name it
--   - enabled is the desired state; SQLite has no boolean type, so
--     the CHECK pins the stored values to 0/1
CREATE TABLE IF NOT EXISTS agent_subagent_memberships (
    agent_id    TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    subagent_id TEXT NOT NULL REFERENCES subagents(id) ON DELETE CASCADE,
    enabled     INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
    PRIMARY KEY (agent_id, subagent_id)
);

-- The inverse read (a subagent's Used by list) walks this side.
CREATE INDEX IF NOT EXISTS agent_subagent_memberships_subagent
    ON agent_subagent_memberships (subagent_id);
