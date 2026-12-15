-- Memory plugin configuration. One row: id is pinned to 1, so the
-- primary key is also the singleton rule. Off is the seeded default.
--
-- A successful save writes only the selected mode's fields: the setup
-- of the mode being left — and of an abandoned endpoint — is cleared,
-- so the next connection lookup never reads an obsolete destination.
-- The external API key never lives here; it is sealed in the runtime
-- vault.
--
-- The model pair follows the heartbeat convention (model id + owning
-- provider row): a deleted provider clears provider_id, and a row with
-- either half missing reads as default routing.

CREATE TABLE IF NOT EXISTS memory_config (
    id                 INTEGER PRIMARY KEY CHECK (id = 1),
    mode               TEXT    NOT NULL DEFAULT 'off'
                               CHECK (mode IN ('off', 'external', 'local')),
    base_url           TEXT    NOT NULL DEFAULT '',
    runtime_path       TEXT    NOT NULL DEFAULT '',
    install_if_missing INTEGER NOT NULL DEFAULT 0
                               CHECK (install_if_missing IN (0, 1)),
    model              TEXT,
    provider_id        TEXT    REFERENCES providers(id) ON DELETE SET NULL
);

INSERT INTO memory_config (id) VALUES (1) ON CONFLICT (id) DO NOTHING;
