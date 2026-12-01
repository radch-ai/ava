-- name: GetMemoryConfig :one
-- The singleton row migration 0015 seeds; a miss is a broken database.
SELECT mode, base_url, runtime_path, install_if_missing, model, provider_id
FROM memory_config
WHERE id = 1;

-- name: UpdateMemoryConfig :exec
-- Replace the singleton's settings. The external API key travels
-- separately through the vault, in the same transaction.
UPDATE memory_config
SET mode = ?,
    base_url = ?,
    runtime_path = ?,
    install_if_missing = ?,
    model = ?,
    provider_id = ?
WHERE id = 1;
