-- name: GetSubagents :many
-- The user's subagent configurations in creation order.
SELECT id, name, icon FROM subagents ORDER BY created_at ASC, id ASC;
