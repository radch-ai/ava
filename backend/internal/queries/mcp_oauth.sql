-- OAuth sign-in attempts and the server credential-owner cutover.
-- Attempt payloads are sealed in the vault; a row holds digests,
-- lifecycle and expiry only.

-- name: CreateMcpOAuthAttempt :exec
-- id, digests and the lifecycle start (setup or ready) are stamped by
-- the caller; timestamps are micros since epoch from the service clock.
INSERT INTO mcp_oauth_attempts (id, state_digest, target_kind, target_ref, server_id, state, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetMcpOAuthAttempt :one
-- Row for one attempt; sql.ErrNoRows = unknown or cleaned up.
SELECT * FROM mcp_oauth_attempts WHERE id = ?;

-- name: GetMcpOAuthAttemptByState :one
-- The provider-return lookup: the state digest the callback presents.
SELECT * FROM mcp_oauth_attempts WHERE state_digest = ?;

-- name: ActivateMcpOAuthAttempt :execrows
-- setup -> ready, once the client setup is complete. Zero rows = not
-- in setup, expired, or unknown.
UPDATE mcp_oauth_attempts SET state = 'ready'
WHERE id = sqlc.arg(id) AND state = 'setup' AND expires_at > sqlc.arg(now);

-- name: ClaimMcpOAuthAttempt :execrows
-- The single-use claim: ready -> claimed. Zero rows = unknown, not
-- ready, expired, or already claimed.
UPDATE mcp_oauth_attempts SET state = 'claimed'
WHERE id = sqlc.arg(id) AND state = 'ready' AND expires_at > sqlc.arg(now);

-- name: DeleteMcpOAuthAttempt :execrows
-- Terminal cleanup; the payload trigger removes the sealed payload.
DELETE FROM mcp_oauth_attempts WHERE id = ?;

-- name: DeleteReadyMcpOAuthAttempt :execrows
-- Pre-claim cleanup of an owned terminal failure: only a ready attempt
-- goes. A claimed one belongs to an in-flight callback whose fence must
-- still find it.
DELETE FROM mcp_oauth_attempts WHERE id = ? AND state = 'ready';

-- name: DeleteExpiredMcpOAuthAttempts :execrows
-- Opportunistic sweep from the sign-in endpoints; never a worker.
DELETE FROM mcp_oauth_attempts WHERE expires_at <= ?;

-- name: SetMcpServerAuth :execrows
-- Credential-owner cutover, fenced on the auth and the endpoint the
-- caller read: zero rows = the row moved on (reauthorized, switched,
-- deleted, recreated).
UPDATE mcp_servers
SET auth_mode = sqlc.arg(auth_mode), oauth_generation = sqlc.arg(oauth_generation),
    header_keys = sqlc.arg(header_keys)
WHERE id = sqlc.arg(id)
  AND auth_mode = sqlc.arg(expect_auth_mode)
  AND oauth_generation = sqlc.arg(expect_oauth_generation)
  AND url IS sqlc.arg(expect_url);
