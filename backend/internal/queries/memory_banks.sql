-- Conversation memory's bank identities. The owner row mints the
-- namespace once; each agent's bank id is namespaced from it on first
-- use and persisted, so a recreated agent never inherits an old bank
-- even when its name is reused.

-- name: GetMemoryNamespace :one
SELECT namespace FROM memory_owner WHERE id = 1;

-- name: InsertMemoryNamespace :exec
INSERT INTO memory_owner (id, namespace) VALUES (1, ?)
ON CONFLICT (id) DO NOTHING;

-- name: GetAgentBank :one
SELECT bank_id FROM memory_agent_banks WHERE agent_id = ?;

-- name: InsertAgentBank :exec
INSERT INTO memory_agent_banks (agent_id, bank_id) VALUES (?, ?)
ON CONFLICT (agent_id) DO NOTHING;
