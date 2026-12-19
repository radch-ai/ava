-- MCP server rows: CRUD + discovery diagnostics. Secret values never
-- flow through these queries -- the table holds key names only.

-- name: CreateMcpServer :exec
-- id (UUID) and tool_prefix are stamped by the caller; created_at
-- defaults in the DB. Connection is verified by the API before this runs.
INSERT INTO mcp_servers (id, name, tool_prefix, transport, command, args, env_keys,
                         inherit_env, process_ack, url, header_keys, timeout_ms,
                         allow_private_network, allow_plaintext,
                         catalog_name, catalog_title, catalog_description,
                         catalog_icon_url, catalog_transports,
                         catalog_repository_url, catalog_website_url,
                         catalog_version)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListMcpServers :many
-- Servers in creation order, diagnostics included so a down server's
-- inert tools are explainable.
SELECT * FROM mcp_servers ORDER BY created_at, id;

-- name: GetMcpServer :one
-- Row for one server; sql.ErrNoRows = unknown id.
SELECT * FROM mcp_servers WHERE id = ?;

-- name: McpServerPrefixTaken :one
-- The conflict check ahead of a handler's side effects: the insert that
-- owns the rule is the last step, behind the catalog lookup, the
-- approval records and the connection check -- or a whole OAuth sign-in.
-- Only the prefix is read: it is a function of the name and folds case,
-- so a taken name, in any letter case, is a taken prefix.
SELECT EXISTS (
    SELECT 1 FROM mcp_servers WHERE tool_prefix = ?
) AS taken;

-- name: UpdateMcpServer :exec
-- Whole-config replace; connection-affecting edits are re-verified
-- by the API before this runs. enabled is deliberately not here --
-- the kill switch has its own query.
UPDATE mcp_servers
SET name = ?, tool_prefix = ?, transport = ?, command = ?, args = ?, env_keys = ?,
    inherit_env = ?, process_ack = ?, url = ?, header_keys = ?, timeout_ms = ?,
    allow_private_network = ?, allow_plaintext = ?,
    -- Catalog provenance passes through untouched; a connection-target
    -- edit clears it (the API writes the nulls).
    catalog_name = ?, catalog_title = ?, catalog_description = ?,
    catalog_icon_url = ?, catalog_transports = ?,
    catalog_repository_url = ?, catalog_website_url = ?, catalog_version = ?
WHERE id = ?;

-- name: ToggleMcpServerEnabled :execrows
-- Flip the server-level kill switch; zero rows = unknown server.
UPDATE mcp_servers SET enabled = ? WHERE id = ?;

-- name: DeleteMcpServer :execrows
-- Cascades the server's tools and, through them, every agent opt-out.
DELETE FROM mcp_servers WHERE id = ?;

-- name: SetMcpServerState :execrows
-- Catalog admission state: paused after a listing the catalog
-- rejects as a whole (over its bounds, a repeated cursor, or every
-- tool rejected), active after a valid one. The tools themselves
-- stay put.
UPDATE mcp_servers SET catalog_state = ? WHERE id = ?;

-- name: SetMcpServerDiagnostics :exec
-- Post-discovery state: last error (NULL = healthy).
UPDATE mcp_servers SET last_error = ? WHERE id = ?;

-- name: SetMcpServerInstructions :exec
-- The initialize reply's scrubbed instructions, written inside the
-- publication transaction; '' when the server publishes none.
UPDATE mcp_servers SET instructions = ? WHERE id = ?;

-- name: SetMcpServerSkippedTools :exec
-- The tools the last listing left out and why, written with the
-- tools it describes.
UPDATE mcp_servers SET skipped_tools = ? WHERE id = ?;

-- name: ListMcpServerRefs :many
-- The Plugins sidebar's lean rows: identity and global switch only.
-- Detail pages read their own row by id.
SELECT id, name, enabled FROM mcp_servers ORDER BY created_at, id;
