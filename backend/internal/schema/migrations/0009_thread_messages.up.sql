-- One row per message in a thread; the complete schema.AgenticMessage
-- as one JSON payload — role, ordered blocks, response metadata, and
-- message and block extras — so replay unmarshals the whole message
-- and nothing is projected or reassembled. Journal failure rows are
-- the one exception: they carry plain failure text in `error` and a
-- NULL payload, and never feed the model. Only the gateway's
-- conversation runs write here; scheduled runs live in agent_activity.
--
-- Working-context structure: run_id — a run's id — groups a queue
-- item's rows (the stream id). Tool outcomes are user-role messages
-- carrying a FunctionToolResult block; function_tool_result_call_id
-- records that block's call_id so /shake selection and the page
-- lookup never decode a row to classify it. Replay reads the message
-- role from the JSON; the nullable error column identifies journal
-- failures. The persona is never a stored row: each run rebuilds it
-- from the agent config.
--
-- Ownership: a row belongs to exactly one conversation owner -- an
-- agent (agent_id) or a subagent task (task_id) -- and can only name a
-- thread of that same owner; the task index below is the replay read's
-- for task-owned threads.
CREATE TABLE IF NOT EXISTS thread_messages (
    id         TEXT NOT NULL PRIMARY KEY,
    agent_id   TEXT REFERENCES agents(id) ON DELETE CASCADE,
    task_id    TEXT REFERENCES subagent_tasks(execution_id) ON DELETE CASCADE,
    created_at BIGINT NOT NULL
        DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    run_id     TEXT NOT NULL,
    thread_id  TEXT NOT NULL,
    -- Complete AgenticMessage JSON; NULL on journal failure rows.
    payload    TEXT,
    -- Journal failure text; NULL on message rows.
    error      TEXT,
    -- call_id when this row's message carries a function_tool_result
    -- block; NULL otherwise.
    function_tool_result_call_id TEXT,
    -- /shake's working-context elision flag: 1 means the model replay
    -- projection replaces this row's payload with a placeholder naming
    -- it. The stored content is never rewritten.
    elided     INTEGER NOT NULL DEFAULT 0 CHECK (elided IN (0, 1)),
    -- Marks a compaction thread's seeded summary row — the identity
    -- range detection and the successor projection's sort band key on.
    is_summary INTEGER NOT NULL DEFAULT 0 CHECK (is_summary IN (0,1)),
    -- Marks a host-written row (a subagent result); the display
    -- projection keys on it.
    is_host INTEGER NOT NULL DEFAULT 0 CHECK (is_host IN (0,1)),
    -- Exactly one row kind: a message (payload) or a journal failure (error).
    CHECK ((payload IS NULL) != (error IS NULL)),
    CHECK ((agent_id IS NULL) <> (task_id IS NULL)),
    -- Composite ownership: a row can never name another owner's
    -- thread. Cascade on owner deletion, like the direct FKs above.
    FOREIGN KEY (agent_id, thread_id) REFERENCES threads(agent_id, id)
        ON DELETE CASCADE,
    FOREIGN KEY (task_id, thread_id) REFERENCES threads(task_id, id)
        ON DELETE CASCADE
);

-- Covers ListActiveThreadRows' exact predicate and ordering — also
-- the display page read (same columns, keyset on created_at/id).
CREATE INDEX IF NOT EXISTS idx_thread_messages_thread
    ON thread_messages (agent_id, thread_id, created_at, id);

-- The task-owner twin of the index above.
CREATE INDEX IF NOT EXISTS idx_thread_messages_task_thread
    ON thread_messages (task_id, thread_id, created_at, id);

-- The task-owner inspection scan: ListTaskChainRows' exact predicate
-- and keyset order across the task's whole chain.
CREATE INDEX IF NOT EXISTS idx_thread_messages_task_created
    ON thread_messages (task_id, created_at, id);

-- One run's rows in native order: call declarations for validation and
-- display, and mid-loop rotation's retained tail.
CREATE INDEX IF NOT EXISTS idx_thread_messages_run
    ON thread_messages (agent_id, run_id, created_at, id);

-- Tool-result lookup by run and call id: only rows carrying a
-- function_tool_result_call_id (tool-outcome rows).
CREATE INDEX IF NOT EXISTS idx_thread_messages_tool_result
    ON thread_messages (agent_id, run_id, function_tool_result_call_id);
