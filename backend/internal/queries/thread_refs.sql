-- Mid-loop compaction's durable carryover: ordered references from a
-- successor thread to the original rows its rotation retained, and the
-- reads that resolve them.

-- name: InsertThreadContextRef :exec
-- One ordered member of a successor's retained tail. position is the
-- successor's own ordering; the referenced row never moves or changes.
-- Exactly one owner column is set, as on thread_messages.
INSERT INTO thread_context_refs (agent_id, task_id, thread_id, position, message_id)
VALUES (?, ?, ?, ?, ?);

-- name: ListThreadContextRefs :many
-- One thread's references in retained order -- source row ids only;
-- the row columns come from the projection's own join.
SELECT position, message_id FROM thread_context_refs
 WHERE (agent_id = ? OR task_id = ?) AND thread_id = ? ORDER BY position;

-- name: ListItemRunRows :many
-- One item's physical rows in one thread, native order -- the retained
-- set a mid-run rotation selects from. No placement filtering: this
-- is the source of truth about what the run wrote and where. The
-- payload is the whole Eino message; the selection reads its blocks.
SELECT id, error, payload, created_at, run_id, thread_id, elided, is_summary,
       function_tool_result_call_id
  FROM thread_messages
 WHERE (agent_id = ? OR task_id = ?) AND thread_id = ? AND run_id = ?
 ORDER BY created_at, id;
