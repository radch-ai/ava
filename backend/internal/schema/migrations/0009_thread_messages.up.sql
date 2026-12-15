-- One row per message in a thread; the complete schema.AgenticMessage
-- as one JSON payload — role, ordered blocks, response metadata, and
-- message and block extras — so replay unmarshals the whole message
-- and nothing is projected or reassembled. 'error' rows are the one
-- exception: they carry the journal's plain failure text and never
-- feed the model. Only the gateway's conversation runs write here;
-- scheduled runs live in agent_activity.
--
-- Working-context structure: run_id — a run's id — groups a queue
-- item's rows (the stream id). Tool outcomes are user-role messages
-- carrying a FunctionToolResult block; display reads their name and
-- args from the paired assistant call of the same run. Replay reads
-- the message role from the JSON; the SQL role only identifies rows
-- for queries and distinguishes journal errors. The persona is never
-- a stored row: each run rebuilds it from the agent config.
CREATE TABLE IF NOT EXISTS thread_messages (
    id         TEXT NOT NULL PRIMARY KEY,
    agent_id   TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    created_at BIGINT NOT NULL
        DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    run_id     TEXT NOT NULL,
    thread_id  TEXT NOT NULL,
    -- SQL discriminator derived from the message role on write.
    -- 'error' denotes an existing journal-only failure row.
    role       TEXT NOT NULL CHECK (role IN ('system', 'user', 'assistant', 'error')),
    -- Complete AgenticMessage JSON; plain journal error text on 'error' rows.
    payload    TEXT NOT NULL,
    -- /shake's working-context elision flag: 1 means the model replay
    -- projection replaces this row's payload with a placeholder naming
    -- it. The stored content is never rewritten.
    elided     INTEGER NOT NULL DEFAULT 0 CHECK (elided IN (0, 1)),
    -- Marks a compaction thread's seeded summary row — the identity
    -- range detection and the successor projection's sort band key on.
    is_summary INTEGER NOT NULL DEFAULT 0 CHECK (is_summary IN (0,1)),
    -- Composite ownership: a row can never name another agent's
    -- thread. Cascade on agent deletion, like the direct FK above.
    FOREIGN KEY (agent_id, thread_id) REFERENCES threads(agent_id, id)
        ON DELETE CASCADE
);

-- Covers ListActiveThreadRows' exact predicate and ordering — also
-- the display page read (same columns, keyset on created_at/id).
CREATE INDEX IF NOT EXISTS idx_thread_messages_thread
    ON thread_messages (agent_id, thread_id, created_at, id);

-- Covers ListRunAssistantPayloads: every tool-outcome write pairs its
-- call id against the run's earlier assistant rows.
CREATE INDEX IF NOT EXISTS idx_thread_messages_run
    ON thread_messages (agent_id, run_id, created_at, id);
