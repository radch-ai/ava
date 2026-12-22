-- name: ListSubagentAgents :many
-- Every agent identity plus its membership state for one subagent;
-- absent pairs read as disabled. The system superagent is included:
-- this is a complete team read, not the sidebar's user-agent list.
SELECT a.id, a.name, a.icon,
       CAST(COALESCE(m.enabled, 0) AS INTEGER) AS enabled
FROM agents a
LEFT JOIN agent_subagent_memberships m
       ON m.agent_id = a.id AND m.subagent_id = sqlc.arg(subagent_id)
ORDER BY a.created_at ASC, a.id ASC;

-- name: ListAgentSubagents :many
-- Every subagent identity plus its membership state for one agent;
-- absent pairs read as disabled, so disabled rows stay listed.
SELECT s.id, s.name, s.icon,
       CAST(COALESCE(m.enabled, 0) AS INTEGER) AS enabled
FROM subagents s
LEFT JOIN agent_subagent_memberships m
       ON m.subagent_id = s.id AND m.agent_id = sqlc.arg(agent_id)
ORDER BY s.created_at ASC, s.id ASC;

-- name: SetAgentSubagentEnabled :one
-- Desired-state write: an absent pair is inserted, an existing pair
-- updated in place. RETURNING carries the confirmed row, so the
-- handler never performs a second read.
INSERT INTO agent_subagent_memberships (agent_id, subagent_id, enabled)
VALUES (sqlc.arg(agent_id), sqlc.arg(subagent_id), sqlc.arg(enabled))
ON CONFLICT (agent_id, subagent_id) DO UPDATE SET enabled = excluded.enabled
RETURNING agent_id, subagent_id, enabled;

-- name: ListEnabledAgentSubagents :many
-- What a parent run advertises, in creation order: the subagents this
-- agent may call, with their caller-facing routing text. Metadata only;
-- instruction bodies, models, and tools resolve lazily on first use.
SELECT s.id, s.name, s.calling_agent_description
FROM subagents s
JOIN agent_subagent_memberships m ON m.subagent_id = s.id
WHERE m.agent_id = sqlc.arg(agent_id) AND m.enabled = 1
ORDER BY s.created_at ASC, s.id ASC;
