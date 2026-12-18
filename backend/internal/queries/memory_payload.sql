-- The retained conversation slice for one finished item: its original
-- input rows and its terminal answer row, in creation order. The SQL
-- read pins the item's agent and run scope and excludes journal error
-- rows and seeded compaction summaries. Tool outcomes are user-role
-- messages carrying FunctionToolResult blocks, while mixed assistant
-- call+text preludes and reasoning blocks live inside the AgenticMessage
-- payload, so the Go projection retains only visible input text and the
-- terminal assistant answer.

-- name: ListMemoryPayloadRows :many
SELECT id, payload, created_at
FROM thread_messages
WHERE agent_id = sqlc.arg(agent_id)
  AND run_id = sqlc.arg(run_id)
  AND error IS NULL
  AND json_extract(payload, '$.role') IN ('user', 'assistant')
  AND is_summary = 0
ORDER BY created_at, id;
