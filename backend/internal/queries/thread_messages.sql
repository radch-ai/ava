-- Thread display and replay reads, reference-aware.
--
-- A mid-loop rotation stores its retained tail as ordered references
-- (thread_context_refs) into the successor thread instead of moving
-- source rows: one source row has exactly one display location -- the
-- latest thread on the agent's active chain that carries it, or its
-- source thread when no successor carries it. Every query below
-- resolves that placement from the committed state alone.
--
-- The shared shape: `chain` walks the active thread's predecessor
-- lineage (depth = steps back from the active thread, so a smaller
-- depth is a later thread). A row the target would show -- its own, or
-- one its references carry -- is suppressed when a chain thread nearer
-- the head carries a reference to the same source row: the later
-- carrier displays it. The sort key is (sort_ms, band, sort_seq): the
-- seeded summary sorts first (its created_at, band 0), references
-- follow in position order (the seed's timestamp, band 1, zero-padded
-- position), and the thread's own new rows sort chronologically after
-- them (band 2) -- placement order, never source timestamps.
--
-- Rows carry the whole Eino message as one JSON payload; there is no
-- display-text column, so visibility is decided in Go: the page reads
-- return raw rows (an assistant message without visible text never
-- consumes a page slot once decoded) and the sort triple stays the
-- cursor anchor. Both the display read and ListActiveThreadRows -- the
-- model replay scope -- keep the reference placement.
--
-- sqlc's analyzer resolves the recursive CTE only from the statement's
-- top level, so the target's chain depth joins in as a second `chain`
-- alias (tc/tc2) instead of a nested subquery; the keyset walks the
-- sort triple as an explicit disjunction for the same reason.

-- name: ListThreadPageRows :many
-- One thread's raw rows, newest-first window starting at its newest
-- row. Result rows are filtered out (they never consume a page slot);
-- error rows stay and decode from the error column. Visibility of the
-- rest is a payload fact, decided in Go: the walk drops hidden
-- assistant rows and continues the keyset while the visible page is
-- short.
WITH RECURSIVE chain(thread_id, depth) AS (
    SELECT a.active_thread_id AS thread_id, 0 AS depth FROM agents a WHERE a.id = ?
    UNION ALL
    SELECT t.previous_thread_id AS thread_id, chain.depth + 1 AS depth
    FROM threads t JOIN chain ON t.id = chain.thread_id
    WHERE t.previous_thread_id IS NOT NULL
)
SELECT id, run_id, error, payload, created_at, is_summary, is_host,
       sort_ms AS placement_ms, band AS placement_band, CAST(sort_seq AS TEXT) AS placement_seq FROM (
    SELECT m.created_at AS sort_ms,
           CASE WHEN m.is_summary = 1 THEN 0 ELSE 2 END AS band,
           CASE WHEN m.is_summary = 1 THEN '' ELSE m.id END AS sort_seq,
           m.id AS id, m.run_id AS run_id, m.error AS error, m.payload AS payload,
           m.created_at AS created_at, m.is_summary AS is_summary, m.is_host AS is_host
    FROM thread_messages m
    WHERE m.agent_id = sqlc.arg(agent_id) AND m.thread_id = sqlc.arg(thread_id)
      AND m.function_tool_result_call_id IS NULL
      AND NOT EXISTS (
          SELECT 1 FROM thread_context_refs r
          JOIN chain c ON c.thread_id = r.thread_id
          JOIN chain tc ON tc.thread_id = m.thread_id
          WHERE r.message_id = m.id AND r.agent_id = sqlc.arg(agent_id) AND c.depth < tc.depth)
    UNION ALL
    SELECT (SELECT s.created_at FROM thread_messages s
             WHERE s.agent_id = sqlc.arg(agent_id) AND s.thread_id = sqlc.arg(thread_id)
               AND s.is_summary = 1
             ORDER BY s.created_at, s.id LIMIT 1),
           1, printf('%020d', r.position),
           src.id, src.run_id, src.error, src.payload, src.created_at, src.is_summary, src.is_host
    FROM thread_context_refs r
    JOIN thread_messages src ON src.agent_id = r.agent_id AND src.id = r.message_id
    WHERE r.agent_id = sqlc.arg(agent_id) AND r.thread_id = sqlc.arg(thread_id)
      AND src.function_tool_result_call_id IS NULL
      AND NOT EXISTS (
          SELECT 1 FROM thread_context_refs r2
          JOIN chain c2 ON c2.thread_id = r2.thread_id
          JOIN chain tc2 ON tc2.thread_id = r.thread_id
          WHERE r2.message_id = src.id AND r2.agent_id = sqlc.arg(agent_id) AND c2.depth < tc2.depth)
)
ORDER BY sort_ms DESC, band DESC, sort_seq DESC
LIMIT sqlc.arg(row_limit);

-- name: ListThreadPageRowsBefore :many
-- The same raw rows strictly older than an anchor row's placement key
-- (keyset continuation on the sort triple), so paging walks the union
-- -- own rows and references alike -- in display order; result rows
-- are filtered out like the initial page.
WITH RECURSIVE chain(thread_id, depth) AS (
    SELECT a.active_thread_id AS thread_id, 0 AS depth FROM agents a WHERE a.id = ?
    UNION ALL
    SELECT t.previous_thread_id AS thread_id, chain.depth + 1 AS depth
    FROM threads t JOIN chain ON t.id = chain.thread_id
    WHERE t.previous_thread_id IS NOT NULL
)
SELECT id, run_id, error, payload, created_at, is_summary, is_host,
       sort_ms AS placement_ms, band AS placement_band, CAST(sort_seq AS TEXT) AS placement_seq FROM (
    SELECT m.created_at AS sort_ms,
           CASE WHEN m.is_summary = 1 THEN 0 ELSE 2 END AS band,
           CASE WHEN m.is_summary = 1 THEN '' ELSE m.id END AS sort_seq,
           m.id AS id, m.run_id AS run_id, m.error AS error, m.payload AS payload,
           m.created_at AS created_at, m.is_summary AS is_summary, m.is_host AS is_host
    FROM thread_messages m
    WHERE m.agent_id = sqlc.arg(agent_id) AND m.thread_id = sqlc.arg(thread_id)
      AND m.function_tool_result_call_id IS NULL
      AND NOT EXISTS (
          SELECT 1 FROM thread_context_refs r
          JOIN chain c ON c.thread_id = r.thread_id
          JOIN chain tc ON tc.thread_id = m.thread_id
          WHERE r.message_id = m.id AND r.agent_id = sqlc.arg(agent_id) AND c.depth < tc.depth)
    UNION ALL
    SELECT (SELECT s.created_at FROM thread_messages s
             WHERE s.agent_id = sqlc.arg(agent_id) AND s.thread_id = sqlc.arg(thread_id)
               AND s.is_summary = 1
             ORDER BY s.created_at, s.id LIMIT 1),
           1, printf('%020d', r.position),
           src.id, src.run_id, src.error, src.payload, src.created_at, src.is_summary, src.is_host
    FROM thread_context_refs r
    JOIN thread_messages src ON src.agent_id = r.agent_id AND src.id = r.message_id
    WHERE r.agent_id = sqlc.arg(agent_id) AND r.thread_id = sqlc.arg(thread_id)
      AND src.function_tool_result_call_id IS NULL
      AND NOT EXISTS (
          SELECT 1 FROM thread_context_refs r2
          JOIN chain c2 ON c2.thread_id = r2.thread_id
          JOIN chain tc2 ON tc2.thread_id = r.thread_id
          WHERE r2.message_id = src.id AND r2.agent_id = sqlc.arg(agent_id) AND c2.depth < tc2.depth)
)
WHERE sort_ms < CAST(sqlc.arg(before_created_at) AS INTEGER)
   OR (sort_ms = sqlc.arg(before_created_at) AND band < CAST(sqlc.arg(before_band) AS INTEGER))
   OR (sort_ms = sqlc.arg(before_created_at) AND band = sqlc.arg(before_band)
       AND sort_seq < CAST(sqlc.arg(before_id) AS TEXT))
ORDER BY sort_ms DESC, band DESC, sort_seq DESC
LIMIT sqlc.arg(row_limit);

-- name: GetThreadMessageMeta :one
-- Cursor anchor validation: the message must be a raw row the target
-- thread holds -- physically stored there or carried by one of its
-- references. Visibility is decided in Go, so a hidden anchor places
-- like any other row. Returns the placement key the keyset read binds.
-- sql.ErrNoRows means invalid cursor.
WITH RECURSIVE chain(thread_id, depth) AS (
    SELECT a.active_thread_id AS thread_id, 0 AS depth FROM agents a WHERE a.id = ?
    UNION ALL
    SELECT t.previous_thread_id AS thread_id, chain.depth + 1 AS depth
    FROM threads t JOIN chain ON t.id = chain.thread_id
    WHERE t.previous_thread_id IS NOT NULL
)
SELECT sort_ms AS created_at, band, CAST(sort_seq AS TEXT) AS id FROM (
    SELECT m.created_at AS sort_ms,
           CASE WHEN m.is_summary = 1 THEN 0 ELSE 2 END AS band,
           CASE WHEN m.is_summary = 1 THEN '' ELSE m.id END AS sort_seq,
           m.id AS id
    FROM thread_messages m
    WHERE m.agent_id = sqlc.arg(agent_id) AND m.thread_id = sqlc.arg(thread_id)
      AND NOT EXISTS (
          SELECT 1 FROM thread_context_refs r
          JOIN chain c ON c.thread_id = r.thread_id
          JOIN chain tc ON tc.thread_id = m.thread_id
          WHERE r.message_id = m.id AND r.agent_id = sqlc.arg(agent_id) AND c.depth < tc.depth)
    AND m.id = sqlc.arg(anchor_id)
    UNION ALL
    SELECT (SELECT s.created_at FROM thread_messages s
             WHERE s.agent_id = sqlc.arg(agent_id) AND s.thread_id = sqlc.arg(thread_id)
               AND s.is_summary = 1
             ORDER BY s.created_at, s.id LIMIT 1),
           1, printf('%020d', r.position),
           src.id
    FROM thread_context_refs r
    JOIN thread_messages src ON src.agent_id = r.agent_id AND src.id = r.message_id
    WHERE r.agent_id = sqlc.arg(agent_id) AND r.thread_id = sqlc.arg(thread_id)
      AND NOT EXISTS (
          SELECT 1 FROM thread_context_refs r2
          JOIN chain c2 ON c2.thread_id = r2.thread_id
          JOIN chain tc2 ON tc2.thread_id = r.thread_id
          WHERE r2.message_id = src.id AND r2.agent_id = sqlc.arg(agent_id) AND c2.depth < tc2.depth)
) placed
WHERE placed.id = sqlc.arg(anchor_id);

-- name: ListActiveThreadRows :many
-- The given thread's rows -- model replay scope, fed the owner's
-- active pointer by the caller: the chain seeds from the agent's
-- active thread or the task's current thread, and the row predicate
-- binds the owner. Unfiltered: the model sees structure rows and
-- every message kind; placement follows the same reference rules as
-- the display projection, with the seeded summary first. The payload
-- is the whole Eino message; the replay read substitutes elision
-- placeholders in Go.
WITH RECURSIVE chain(thread_id, depth) AS (
    SELECT a.active_thread_id AS thread_id, 0 AS depth FROM agents a WHERE a.id = sqlc.arg(id)
    UNION ALL
    SELECT t.thread_id, 0 FROM subagent_tasks t WHERE t.execution_id = sqlc.arg(id)
    UNION ALL
    SELECT t.previous_thread_id AS thread_id, chain.depth + 1 AS depth
    FROM threads t JOIN chain ON t.id = chain.thread_id
    WHERE t.previous_thread_id IS NOT NULL
)
SELECT id, error, payload, elided FROM (
    SELECT m.created_at AS sort_ms,
           CASE WHEN m.is_summary = 1 THEN 0 ELSE 2 END AS band,
           CASE WHEN m.is_summary = 1 THEN '' ELSE m.id END AS sort_seq,
           m.id AS id, m.error AS error, m.payload AS payload, m.elided AS elided
    FROM thread_messages m
    WHERE (m.agent_id = sqlc.arg(agent_id) OR m.task_id = sqlc.arg(task_id)) AND m.thread_id = sqlc.arg(thread_id)
      AND NOT EXISTS (
          SELECT 1 FROM thread_context_refs r
          JOIN chain c ON c.thread_id = r.thread_id
          JOIN chain tc ON tc.thread_id = m.thread_id
          WHERE r.message_id = m.id AND (r.agent_id = sqlc.arg(agent_id) OR r.task_id = sqlc.arg(task_id)) AND c.depth < tc.depth)
    UNION ALL
    SELECT (SELECT s.created_at FROM thread_messages s
             WHERE (s.agent_id = sqlc.arg(agent_id) OR s.task_id = sqlc.arg(task_id)) AND s.thread_id = sqlc.arg(thread_id)
               AND s.is_summary = 1
             ORDER BY s.created_at, s.id LIMIT 1),
           1, printf('%020d', r.position),
           src.id, src.error, src.payload, src.elided
    FROM thread_context_refs r
    JOIN thread_messages src ON (src.agent_id = r.agent_id OR src.task_id = r.task_id) AND src.id = r.message_id
    WHERE (r.agent_id = sqlc.arg(agent_id) OR r.task_id = sqlc.arg(task_id)) AND r.thread_id = sqlc.arg(thread_id)
      AND NOT EXISTS (
          SELECT 1 FROM thread_context_refs r2
          JOIN chain c2 ON c2.thread_id = r2.thread_id
          JOIN chain tc2 ON tc2.thread_id = r.thread_id
          WHERE r2.message_id = src.id AND (r2.agent_id = sqlc.arg(agent_id) OR r2.task_id = sqlc.arg(task_id)) AND c2.depth < tc2.depth)
)
ORDER BY sort_ms ASC, band ASC, sort_seq ASC;

-- name: GetThreadProviderProtocol :one
-- The replay binding of one thread, scoped to its agent. NULL means
-- unbound. sql.ErrNoRows means the thread does not exist for this
-- agent.
SELECT provider_protocol FROM threads
WHERE agent_id = ? AND id = ?;

-- name: BindThreadProtocol :execrows
-- The first prompt's binding: stores the resolved model's protocol on
-- the thread in the same transaction that writes the prompt row. The
-- guard is the whole policy -- only an unbound thread with no
-- non-error, non-summary row may bind, so a raced or stale attempt
-- silently matches nothing and the caller proceeds unbound-or-checked.
UPDATE threads SET provider_protocol = ?
WHERE threads.agent_id = ? AND threads.id = ?
  AND provider_protocol IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM thread_messages m
      WHERE m.agent_id = threads.agent_id AND m.thread_id = threads.id
        AND m.error IS NULL AND m.is_summary = 0);

-- name: CopyThreadBinding :execrows
-- Inheritance for an automatic rotation's successor: the new thread
-- takes the predecessor's binding -- continuing the thread keeps its
-- protocol. A NULL predecessor binding clears nothing (the successor
-- starts NULL already); the row count is not interesting.
UPDATE threads
SET provider_protocol = (SELECT t.provider_protocol FROM threads t
                         WHERE t.agent_id = ? AND t.id = ?)
WHERE threads.agent_id = ? AND threads.id = ?;

-- name: ListRunMessagePayloads :many
-- One run's message rows that are neither tool outcomes nor errors,
-- oldest-first. Callers decode the payload to read assistant call
-- declarations (write validation and display pairing) and filter by
-- msg.Role themselves. created_at and id ride along as the placement
-- key: a tool outcome pairs with the latest declaration at or before
-- its own position. Scoped by owner and run alone -- run ids are item
-- ids, unique per owner, and a mid-run rotation places one run's rows
-- across linked threads, so a thread predicate would lose the
-- predecessor's declarations.
SELECT payload, created_at, id FROM thread_messages
WHERE (agent_id = ? OR task_id = ?) AND run_id = ?
  AND function_tool_result_call_id IS NULL AND error IS NULL
ORDER BY created_at ASC, id ASC;

-- name: ListToolResultsForCalls :many
-- One decoded page batch's tool lookup, in one query: the requested
-- function-tool-result rows plus every assistant message row of the
-- same runs that can own them, ordered by real row position so
-- duplicate call ids pair positionally across page boundaries. Scoped
-- by owner and run alone (no thread predicate) -- a mid-run rotation
-- places one run's rows across linked threads. Only assistant payloads
-- enter the declaration branch, so unrelated run rows are neither
-- returned nor decoded.
SELECT id, run_id, function_tool_result_call_id, created_at, payload
FROM thread_messages
WHERE (agent_id = ? OR task_id = ?)
  AND run_id IN (SELECT value FROM json_each(CAST(sqlc.arg('run_ids') AS TEXT)))
  AND (
    (
      function_tool_result_call_id IS NOT NULL
      AND function_tool_result_call_id IN (SELECT value FROM json_each(CAST(sqlc.arg('call_ids') AS TEXT)))
    )
    OR (
      function_tool_result_call_id IS NULL AND error IS NULL
      AND CASE WHEN json_valid(payload)
               THEN json_extract(payload, '$.role')
               ELSE NULL END = 'assistant'
    )
  )
ORDER BY created_at, id;

-- name: GetThreadNewestRun :one
-- /shake's protection anchor: the newest row's run, whatever kind of
-- row it is -- the active exchange is the thread's newest run, which
-- may carry no tool rows of its own. sql.ErrNoRows means the thread
-- has no rows, so there is nothing to protect or elide.
SELECT run_id FROM thread_messages
WHERE agent_id = ? AND thread_id = ?
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: ListShakeCandidateRows :many
-- /shake's selection prefilter: the thread's un-elided function tool
-- result rows whose payload reaches the byte floor, oldest-first.
-- octet_length counts bytes -- length() counts characters and would
-- drop multibyte payloads past the byte floor -- and the payload JSON
-- never shrinks below the result text it wraps, so no elidable row is
-- lost; the exact checks (a FunctionToolResult block; the model-facing
-- text at or above the floor) stay with the caller, which decodes the
-- payload.
SELECT id, run_id, payload FROM thread_messages
WHERE agent_id = ? AND thread_id = ?
  AND function_tool_result_call_id IS NOT NULL AND elided = 0
  AND octet_length(payload) >= CAST(sqlc.arg(min_bytes) AS INTEGER)
ORDER BY created_at ASC, id ASC;

-- name: MarkThreadRowElided :execrows
-- Flips one row to the elided placeholder. The elided = 0 predicate
-- makes the write idempotent: a repeat affects zero rows.
UPDATE thread_messages SET elided = 1
WHERE agent_id = ? AND id = ? AND elided = 0;

-- name: GetThreadToolRow :one
-- Retrieval read: one elided row's stored payload, scoped to this
-- agent. sql.ErrNoRows covers every unusable reference -- unknown,
-- another agent's, or a row whose payload is already in context. No
-- thread predicate is deliberate: a reference carried into a successor
-- thread by compaction must keep resolving, and one agent's threads
-- share one principal.
SELECT payload FROM thread_messages
WHERE agent_id = ? AND id = ? AND elided = 1;

-- name: InsertThreadMessage :exec
-- One run message; the caller mints the id and the ms timestamp.
-- run_id groups the queue item's rows; payload is the complete Eino
-- message as JSON (NULL on error rows), error is the journal's plain
-- failure text (NULL on message rows), and function_tool_result_call_id
-- names the call_id of a message's function_tool_result block; thread_id
-- is the active thread the sink resolves at write time; is_summary marks
-- a compaction successor's seeded summary row; is_host marks a
-- host-written subagent result row. Exactly one owner column is set:
-- agent_id for an agent's thread, task_id for a subagent task's.
-- elided keeps its column default: only the shake engine marks rows
-- elided, by id (MarkThreadRowElided).
INSERT INTO thread_messages (id, agent_id, task_id, thread_id, run_id, created_at, payload, error, function_tool_result_call_id, is_summary, is_host)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
