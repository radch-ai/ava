-- name: GetSubagentID :one
-- Existence check for the 404s on subagent endpoints; sql.ErrNoRows
-- means the subagent does not exist.
SELECT id FROM subagents WHERE id = ?;

-- name: CreateSubagent :exec
-- User-created subagent configurations; created_at is DB-stamped.
-- model/provider_id are the optional override pair; NULL means inherit.
INSERT INTO subagents (id, name, icon, calling_agent_description, soul_personality, soul_identity, operating_instructions, tools_context, model, provider_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetSubagentConfig :one
-- The full subagent row - the save surface's read step.
SELECT * FROM subagents WHERE id = ?;

-- name: UpdateSubagentConfig :exec
-- Full-row rewrite of the mutable columns; the save surface does
-- read-modify-write in Go, so every column is written every time.
UPDATE subagents
SET name = ?, icon = ?, calling_agent_description = ?, soul_personality = ?, soul_identity = ?,
    operating_instructions = ?, tools_context = ?, model = ?, provider_id = ?
WHERE id = ?;

-- name: DeleteSubagent :execrows
-- Removes one configuration; memberships and private tasks cascade.
DELETE FROM subagents WHERE id = ?;
