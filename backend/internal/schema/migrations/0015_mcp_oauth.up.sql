-- OAuth for HTTP MCP servers.
--   - auth_mode names the owner of the connection's Authorization
--     header: 'manual' (the sealed static headers) or 'oauth' (the
--     managed grant sealed at runtime/mcp-oauth/{slug}); never both
--   - oauth_generation is the opaque generation the managed grant was
--     activated under. Every sign-in mints a fresh one, so a delayed
--     refresh or a reused slug cannot write over a newer grant. The
--     CHECK ties the two: only an oauth row carries a generation
ALTER TABLE mcp_servers ADD COLUMN auth_mode TEXT NOT NULL DEFAULT 'manual'
    CHECK (auth_mode IN ('manual', 'oauth'));
ALTER TABLE mcp_servers ADD COLUMN oauth_generation TEXT NOT NULL DEFAULT ''
    CHECK ((auth_mode = 'oauth') = (oauth_generation <> ''));

-- Pending sign-ins, one row per prepare. The row carries digests and
-- lifecycle only; the sensitive payload (PKCE verifier, client secret,
-- the originating session and browser binding) is sealed in the
-- runtime vault under mcp-oauth-attempt/{id}. state_digest is the
-- lookup key for the provider's return; the lifecycle is setup -> ready
-- -> claimed and ClaimMcpOAuthAttempt is the single-use transition.
CREATE TABLE IF NOT EXISTS mcp_oauth_attempts (
    id           TEXT NOT NULL PRIMARY KEY,
    state_digest TEXT NOT NULL UNIQUE,
    target_kind  TEXT NOT NULL CHECK (target_kind IN ('catalog', 'server')),
    target_ref   TEXT NOT NULL,
    -- Set for target_kind = 'server': the cascade cancels a pending
    -- reauthorization when its server is deleted.
    server_id    TEXT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
    state        TEXT NOT NULL CHECK (state IN ('setup', 'ready', 'claimed')),
    created_at   BIGINT NOT NULL,
    expires_at   BIGINT NOT NULL,
    -- A server attempt always names its row; a catalog attempt never
    -- does.
    CHECK ((target_kind = 'server') = (server_id IS NOT NULL))
);

CREATE INDEX IF NOT EXISTS idx_mcp_oauth_attempts_expiry
    ON mcp_oauth_attempts (expires_at);

-- Sealed material dies with the row that owns it, whichever statement
-- deletes the row: terminal cleanup, the expiry sweep, or the cascade.
CREATE TRIGGER IF NOT EXISTS mcp_oauth_attempts_drop_payload
AFTER DELETE ON mcp_oauth_attempts
BEGIN
    DELETE FROM vault_entries
    WHERE vault = 'runtime' AND name = 'mcp-oauth-attempt/' || OLD.id;
END;

CREATE TRIGGER IF NOT EXISTS mcp_servers_drop_oauth_grant
AFTER DELETE ON mcp_servers
BEGIN
    DELETE FROM vault_entries
    WHERE vault = 'runtime' AND name = 'mcp-oauth/' || OLD.id;
END;
