-- name: GetSubagentID :one
-- Collision check for CreateSubagent's 409 response and the 404
-- check on read/update/delete; sql.ErrNoRows means the id is free.
SELECT id FROM subagents WHERE id = ?;

-- name: CreateSubagent :exec
-- User-created subagent configurations; created_at is DB-stamped.
INSERT INTO subagents (id, name, icon, soul_personality, soul_identity, operating_instructions, tools_context)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: GetSubagentConfig :one
-- The full subagent row - the save surface's read step.
SELECT * FROM subagents WHERE id = ?;

-- name: UpdateSubagentConfig :exec
-- Full-row rewrite of the mutable columns; the save surface does
-- read-modify-write in Go, so every column is written every time.
UPDATE subagents
SET name = ?, icon = ?, soul_personality = ?, soul_identity = ?,
    operating_instructions = ?, tools_context = ?
WHERE id = ?;

-- name: DeleteSubagent :exec
-- Removes one configuration; its team memberships cascade.
DELETE FROM subagents WHERE id = ?;
