-- Conversation memory's durable foundation: one owner namespace for
-- bank ids, one stable bank id per agent, and the per-bank delivery
-- queue that carries committed conversation turns to Hindsight.
--
-- The namespace row is minted once and never changes; bank ids are
-- derived from it on first use and persisted, so deleting an agent and
-- recreating it under the same name gets a fresh bank (the rows go
-- with the agent) instead of inheriting stale memory.
--
-- The queue row owns its immutable payload. operation_id is minted at
-- insert, before the first submit, so a crash between insert and
-- submit replays the same UUID; Hindsight treats a repeat of the same
-- id as the original operation. A missing operation schedules the same
-- frozen payload for replay under that id rather than parking the
-- document forever; a stalled operation stays accepted and backs off
-- its poll interval. A payload resubmitted after Hindsight closed its
-- operation gets a new id. destination records the base URL of the
-- row's latest submission attempt and gates nothing.
--
-- coalesced_into names the row a queued update was merged into: the
-- merged row stays visible as done rather than disappearing.

CREATE TABLE IF NOT EXISTS memory_owner (
    id        INTEGER PRIMARY KEY CHECK (id = 1),
    namespace TEXT    NOT NULL
);

CREATE TABLE IF NOT EXISTS memory_agent_banks (
    agent_id TEXT NOT NULL PRIMARY KEY REFERENCES agents(id) ON DELETE CASCADE,
    bank_id  TEXT NOT NULL UNIQUE
);

CREATE TABLE IF NOT EXISTS memory_deliveries (
    id              TEXT    NOT NULL PRIMARY KEY,
    agent_id        TEXT    NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    bank_id         TEXT    NOT NULL,
    destination     TEXT    NOT NULL,
    document_id     TEXT    NOT NULL,
    trigger_kind    TEXT    NOT NULL
                            CHECK (trigger_kind IN ('user', 'agent', 'run')),
    source_kind     TEXT    NOT NULL
                            CHECK (source_kind IN ('conversation', 'save')),
    item_id         TEXT    NOT NULL,
    messages        TEXT    NOT NULL,
    retain_context  TEXT    NOT NULL DEFAULT '',
    source_timestamp TEXT,
    operation_id    TEXT    NOT NULL,
    state           TEXT    NOT NULL
                            CHECK (state IN ('pending', 'accepted', 'done',
                                             'failed')),
    submit_attempts INTEGER NOT NULL DEFAULT 0,
    poll_attempts   INTEGER NOT NULL DEFAULT 0,
    retry_attempts  INTEGER NOT NULL DEFAULT 0,
    next_attempt_ms INTEGER,
    last_error      TEXT,
    coalesced_into  TEXT    REFERENCES memory_deliveries(id) ON DELETE SET NULL,
    created_ms      BIGINT  NOT NULL,
    updated_ms      BIGINT  NOT NULL,
    UNIQUE (bank_id, document_id, item_id)
);

CREATE INDEX IF NOT EXISTS memory_deliveries_due
    ON memory_deliveries (state, next_attempt_ms);
CREATE INDEX IF NOT EXISTS memory_deliveries_document
    ON memory_deliveries (bank_id, document_id, created_ms);
