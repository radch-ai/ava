-- Conversation memory's owner namespace. The owner row mints the
-- namespace once; bank ids are derived from it as <namespace>-<agentID>
-- and <namespace>-user.

-- name: GetMemoryNamespace :one
SELECT namespace FROM memory_owner WHERE id = 1;

-- name: InsertMemoryNamespace :exec
INSERT INTO memory_owner (id, namespace) VALUES (1, ?)
ON CONFLICT (id) DO NOTHING;
