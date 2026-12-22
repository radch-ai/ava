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

-- A subagent's own tool opt-outs: the same live preference the agent
-- tables hold, scoped to the subagent configuration. Separate tables
-- (rather than one owner column) keep equal textual agent/subagent ids
-- structurally distinct: each FK can only name its own kind.
CREATE TABLE IF NOT EXISTS subagent_disabled_tools (
    subagent_id TEXT NOT NULL REFERENCES subagents(id) ON DELETE CASCADE,
    tool_id     TEXT NOT NULL REFERENCES tools(id) ON DELETE CASCADE,
    PRIMARY KEY (subagent_id, tool_id)
);

-- Per-subagent MCP server gate: absent = off, matching
-- agent_mcp_preferences. A gate toggle never seeds or revokes a
-- per-tool choice.
CREATE TABLE IF NOT EXISTS subagent_mcp_preferences (
    subagent_id TEXT NOT NULL REFERENCES subagents(id) ON DELETE CASCADE,
    server_id   TEXT NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
    enabled     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (subagent_id, server_id)
);

CREATE INDEX IF NOT EXISTS idx_subagent_mcp_preferences_server
    ON subagent_mcp_preferences (server_id);

-- One definition of the subagent effective-tool predicate: the
-- subagent twin of agent_effective_tools, over the subagent
-- preference tables above. Both consumers (resolution and per-call
-- authorization) bind the subagent in the outer WHERE.
CREATE VIEW IF NOT EXISTS subagent_effective_tools AS
SELECT t.id, t.server_id,
       t.enabled AS tool_enabled,
       CAST(COALESCE(s.enabled, 1) AS INTEGER) AS server_enabled,
       CAST(COALESCE(s.catalog_state, 'active') AS TEXT) AS catalog_state,
       CAST(CASE WHEN t.server_id IS NULL THEN 1 ELSE COALESCE(mp.enabled, 0) END AS INTEGER) AS gate_on,
       EXISTS(SELECT 1 FROM subagent_disabled_tools d
              WHERE d.subagent_id = a.id AND d.tool_id = t.id) AS locally_disabled,
       a.id AS subagent_id
FROM tools t
CROSS JOIN subagents a
LEFT JOIN mcp_servers s ON s.id = t.server_id
LEFT JOIN subagent_mcp_preferences mp ON mp.server_id = t.server_id AND mp.subagent_id = a.id;
