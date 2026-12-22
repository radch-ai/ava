-- name: ListBuiltinToolRefs :many
-- The Plugins sidebar's built-in rows: identity and global switch
-- only. MCP tool rows are their server page's own read.
SELECT id, name, enabled FROM tools WHERE kind = 'builtin' ORDER BY created_at, id;

-- name: GetTool :one
SELECT * FROM tools WHERE id = ?;

-- name: UpsertTool :exec
-- Boot sync: create missing entries with their defaults; refresh
-- code-owned metadata without touching the saved global switch.
INSERT INTO tools (id, name, description) VALUES (?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
    name = excluded.name,
    description = excluded.description;

-- name: DeleteVanishedMcpTools :execrows
-- Prune catalog rows the server no longer reports; their opt-outs
-- cascade away with them. The parameter is the JSON array of kept
-- tool ids (json_each), so an empty list prunes everything.
DELETE FROM tools
WHERE server_id = ?
  AND id NOT IN (SELECT value FROM json_each(CAST(sqlc.arg('kept_ids') AS TEXT)));

-- name: CountMcpServerTools :one
-- Tool count for server cards and refresh diagnostics.
SELECT COUNT(*) FROM tools WHERE server_id = ?;

-- name: ToggleToolEnabled :execrows
-- Flip one tool's global switch; zero rows = unknown tool.
UPDATE tools SET enabled = ? WHERE id = ?;

-- name: SetToolReviewedDigest :execrows
-- Mark the tool's current definition viewed: the review baseline
-- becomes exactly what is stored now, atomically, and only on the
-- server in the path: zero rows = unknown tool, another server's tool,
-- or pruned.
UPDATE tools SET reviewed_digest = definition_digest WHERE id = ? AND server_id = ?;

-- name: AddAgentDisabledTool :exec
-- The agent opts out of one globally enabled tool.
INSERT OR IGNORE INTO agent_disabled_tools (agent_id, tool_id) VALUES (?, ?);

-- name: RemoveAgentDisabledTool :exec
-- The agent inherits the tool again.
DELETE FROM agent_disabled_tools WHERE agent_id = ? AND tool_id = ?;

-- name: ListAgentTools :many
-- One row per installed tool as the agent sees it: the global
-- switch, and whether this agent opted out.
SELECT t.id, t.name, t.description, t.kind, t.server_id,
       t.enabled AS globally_enabled,
       EXISTS(SELECT 1 FROM agent_disabled_tools d
              WHERE d.agent_id = ? AND d.tool_id = t.id) AS locally_disabled
FROM tools t
ORDER BY t.created_at, t.id;

-- name: ResolveAgentToolsDetailed :many
-- The run's effective tool set: globally enabled tools the agent has
-- not opted out of, minus MCP tools whose server is switched off
-- globally, paused, or whose per-agent gate is not on. Builtins have
-- no server and no gate -- global switch alone. The predicate lives in
-- the agent_effective_tools view, shared with AuthorizeToolCall.
SELECT v.id, v.server_id FROM agent_effective_tools v
WHERE v.agent_id = ? AND v.tool_enabled = 1 AND NOT v.locally_disabled
  AND (v.server_id IS NULL OR (v.server_enabled = 1 AND v.catalog_state = 'active' AND v.gate_on = 1))
ORDER BY v.id;

-- name: ListMcpServerTools :many
-- One server's catalog rows: the response listing when an edit skipped
-- discovery (rename-only patches).
SELECT * FROM tools WHERE server_id = ? ORDER BY created_at, id;

-- name: SetAgentMcpEnabled :execrows
-- Flip the parent gate, creating the row when absent. A pure state
-- write: tools are never seeded or revoked by a gate toggle.
INSERT INTO agent_mcp_preferences (agent_id, server_id, enabled)
VALUES (?, ?, ?)
ON CONFLICT(agent_id, server_id) DO UPDATE SET enabled = excluded.enabled;

-- name: ListAgentMcps :many
-- Every parent gate row this agent holds, for the editor's server
-- switches (absent server = off).
SELECT * FROM agent_mcp_preferences WHERE agent_id = ? ORDER BY server_id;

-- name: AddSubagentDisabledTool :exec
-- The subagent opts out of one globally enabled tool.
INSERT OR IGNORE INTO subagent_disabled_tools (subagent_id, tool_id) VALUES (?, ?);

-- name: RemoveSubagentDisabledTool :exec
-- The subagent inherits the tool again.
DELETE FROM subagent_disabled_tools WHERE subagent_id = ? AND tool_id = ?;

-- name: ListSubagentTools :many
-- One row per installed tool as the subagent sees it: the global
-- switch, and whether this subagent opted out.
SELECT t.id, t.name, t.description, t.kind, t.server_id,
       t.enabled AS globally_enabled,
       EXISTS(SELECT 1 FROM subagent_disabled_tools d
              WHERE d.subagent_id = ? AND d.tool_id = t.id) AS locally_disabled
FROM tools t
ORDER BY t.created_at, t.id;

-- name: SetSubagentMcpEnabled :execrows
-- Flip the subagent's parent gate, creating the row when absent. A
-- pure state write: tools are never seeded or revoked.
INSERT INTO subagent_mcp_preferences (subagent_id, server_id, enabled)
VALUES (?, ?, ?)
ON CONFLICT(subagent_id, server_id) DO UPDATE SET enabled = excluded.enabled;

-- name: ListSubagentMcps :many
-- Every parent gate row this subagent holds, for the editor's server
-- switches (absent server = off).
SELECT * FROM subagent_mcp_preferences WHERE subagent_id = ? ORDER BY server_id;

-- name: ResolveSubagentToolsDetailed :many
-- The subagent twin of ResolveAgentToolsDetailed: one subagent
-- configuration's effective tool set, through the
-- subagent_effective_tools view shared with AuthorizeSubagentToolCall.
SELECT v.id, v.server_id FROM subagent_effective_tools v
WHERE v.subagent_id = ? AND v.tool_enabled = 1 AND NOT v.locally_disabled
  AND (v.server_id IS NULL OR (v.server_enabled = 1 AND v.catalog_state = 'active' AND v.gate_on = 1))
ORDER BY v.id;

-- name: AuthorizeSubagentToolCall :one
-- The subagent twin of AuthorizeToolCall: the per-invocation fold
-- against the subagent's gates and opt-outs. An unknown subagent or
-- tool resolves to no rows.
SELECT v.server_id, v.tool_enabled, v.server_enabled, v.catalog_state,
       v.gate_on, v.locally_disabled
FROM subagent_effective_tools v
WHERE v.subagent_id = ? AND v.id = ?;

-- name: AuthorizeToolCall :one
-- The per-invocation authorization fold: the current global switches,
-- the owning server's switch and catalog state, the agent's parent gate
-- and explicit opt-out. The caller applies the denial precedence. The
-- predicate lives in the agent_effective_tools view, shared with
-- ResolveAgentToolsDetailed.
SELECT v.server_id, v.tool_enabled, v.server_enabled, v.catalog_state,
       v.gate_on, v.locally_disabled
FROM agent_effective_tools v
WHERE v.agent_id = ? AND v.id = ?;
