-- Sealed material is not part of the schema: clear both OAuth vault
-- namespaces before the triggers that own their deletion go away, so a
-- later re-migrate cannot resurrect a stale client setup or grant.
DELETE FROM vault_entries
WHERE vault = 'runtime'
  AND (name LIKE 'mcp-oauth/%' OR name LIKE 'mcp-oauth-attempt/%');

DROP TRIGGER IF EXISTS mcp_servers_drop_oauth_grant;
DROP TRIGGER IF EXISTS mcp_oauth_attempts_drop_payload;
DROP TABLE IF EXISTS mcp_oauth_attempts;

-- Generation first: its CHECK reads auth_mode, which goes next.
ALTER TABLE mcp_servers DROP COLUMN oauth_generation;
ALTER TABLE mcp_servers DROP COLUMN auth_mode;
