-- Subagent task bookkeeping: one child task's header, runs, and tool
-- invocations. The task's conversation is task-owned thread_messages
-- (threads.task_id) written through the same insertRows as every
-- other conversation; these statements never touch the lifecycle
-- journal or an agent's sync state.

-- name: CreateSubagentTask :exec
-- One task header. thread_id names the task's first thread, inserted
-- in the same transaction: the composite FK is deferred, so the header
-- may land first like an agent row does.
INSERT INTO subagent_tasks (execution_id, parent_agent_id, parent_item_id,
                            parent_invocation_id, subagent_id,
                            thread_id, created_ms)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: CreateTaskThread :exec
-- A task-owned conversation boundary. created_at is the writer's stamp,
-- so it sorts with the rows the same transaction writes.
INSERT INTO threads (id, task_id, created_at) VALUES (?, ?, ?);

-- name: NextSubagentTaskRunNo :one
-- The task's next run number: run numbers rise from 1 per task. The
-- task transaction's writer lock makes the read and the insert one
-- step.
SELECT COALESCE(MAX(run_no), 0) + 1 FROM subagent_task_runs WHERE execution_id = ?;

-- name: BindJoinedRequestRowToRun :execrows
-- Reassigns one saved joined request row from the turn that accepted it to
-- the continuation run that will read it. The row moves to the task's
-- current thread at the new run's start stamp, after prior rows, so shared
-- replay, inspection, and later rotations see it in causal order.
UPDATE thread_messages
SET run_id = sqlc.arg(run_id),
    thread_id = sqlc.arg(thread_id),
    created_at = sqlc.arg(created_at)
WHERE task_id = sqlc.arg(task_id)
  AND json_extract(payload, '$.extra.ava_parent_invocation') = sqlc.arg(parent_invocation_id);

-- name: DeleteJoinedRequestRefs :exec
-- A joined row moved into the current thread no longer needs any
-- predecessor-thread reference: the physical row now carries its placement.
DELETE FROM thread_context_refs
WHERE thread_context_refs.task_id = sqlc.arg(task_id)
  AND thread_context_refs.message_id IN (
    SELECT thread_messages.id FROM thread_messages
    WHERE thread_messages.task_id = sqlc.arg(task_id)
      AND json_extract(thread_messages.payload, '$.extra.ava_parent_invocation') = sqlc.arg(parent_invocation_id)
  );

-- name: StartSubagentTaskRun :exec
-- The task's next run, running. The parent call that asked for this
-- run is recorded with it.
INSERT INTO subagent_task_runs (execution_id, run_no, state, request,
                                parent_item_id, parent_invocation_id, started_ms)
VALUES (?, ?, 'running', ?, ?, ?, ?);

-- name: GetSubagentTask :one
-- The header: owner and the current thread every task write resolves.
-- sql.ErrNoRows means no such task. Trusted internal bookkeeping only,
-- not the lookup that admits a model-selected execution id.
SELECT * FROM subagent_tasks WHERE execution_id = ?;

-- name: GetOwnedSubagentTask :one
-- The header under the caller's authority: the task must belong to the
-- calling agent and to the subagent the call is addressed to.
-- sql.ErrNoRows covers an unknown id and a caller/target mismatch alike,
-- so no private history is ever read before admission.
SELECT * FROM subagent_tasks
WHERE execution_id = ?
  AND parent_agent_id = ?
  AND subagent_id = ?;

-- name: GetSubagentTaskRun :one
-- One run's state. sql.ErrNoRows means the task has no such run.
SELECT * FROM subagent_task_runs WHERE execution_id = ? AND run_no = ?;

-- name: GetSubagentTaskRunByParentInvocation :one
-- The run committed for one parent invocation, for the ambiguous-commit
-- recheck: an existing run means the start landed and must not be
-- inserted again.
SELECT run_no FROM subagent_task_runs
WHERE execution_id = ? AND parent_invocation_id = ?
ORDER BY run_no DESC LIMIT 1;

-- name: LatestSubagentTaskRunNo :one
-- The task's newest run number, zero before any run exists.
SELECT CAST(COALESCE(MAX(run_no), 0) AS INTEGER) FROM subagent_task_runs WHERE execution_id = ?;

-- name: InsertSubagentTaskToolInvocation :exec
-- One executing call's intent, keyed by the server-minted invocation id;
-- the provider's call id is metadata.
INSERT INTO subagent_task_tool_invocations (execution_id, run_no, invocation_id, call_id, name, args, state, started_ms)
VALUES (?, ?, ?, ?, ?, ?, 'open', ?);

-- name: GetSubagentTaskToolInvocation :one
-- The invocation's recorded intent: what was authorized to run.
SELECT * FROM subagent_task_tool_invocations WHERE execution_id = ? AND invocation_id = ?;

-- name: FinishSubagentTaskToolInvocation :execrows
-- open -> finished. The predicate makes a repeat a no-op.
UPDATE subagent_task_tool_invocations SET state = 'finished'
WHERE execution_id = ? AND invocation_id = ? AND state = 'open';

-- name: EndSubagentTaskRun :execrows
-- The child ended its work: report, reason and finished_ms land while
-- the state stays running. Only the hand-over changes the state, and
-- only the first end write lands (finished_ms IS NULL).
UPDATE subagent_task_runs
SET final_report = ?, finished_ms = ?, reason = ?
WHERE execution_id = ? AND run_no = ? AND state = 'running' AND finished_ms IS NULL;

-- name: SetSubagentTaskRunHandedOver :execrows
UPDATE subagent_task_runs
SET state = CASE WHEN reason IS NULL OR reason = '' THEN 'completed' ELSE 'failed' END
WHERE execution_id = ? AND run_no = ? AND state = 'running' AND finished_ms IS NOT NULL;

-- name: StopSubagentTaskRun :execrows
UPDATE subagent_task_runs
SET state = 'stopped', finished_ms = ?, reason = ?
WHERE execution_id = ? AND run_no = ? AND state = 'running';

-- name: InterruptSubagentTaskRun :execrows
UPDATE subagent_task_runs
SET state = 'interrupted', finished_ms = ?, reason = ?
WHERE execution_id = ? AND run_no = ? AND state = 'running' AND finished_ms IS NULL;

-- name: ListUnsettledSubagentTaskRuns :many
-- Every run still marked running, with its parents: finished_ms tells
-- mid-work from saved-but-never-handed-over.
SELECT r.execution_id, r.run_no, r.finished_ms, r.final_report, r.reason,
       t.parent_agent_id, t.subagent_id, s.name AS subagent_name
FROM subagent_task_runs r
JOIN subagent_tasks t ON t.execution_id = r.execution_id
JOIN subagents s ON s.id = t.subagent_id
WHERE r.state = 'running'
ORDER BY r.finished_ms, r.execution_id, r.run_no;

-- name: InterruptOpenSubagentTaskInvocations :execrows
-- A terminal run closes every invocation it still had open:
-- 'finished' with no recorded result is the honest bookkeeping for an
-- outcome nobody observed.
UPDATE subagent_task_tool_invocations SET state = 'finished'
WHERE execution_id = ? AND run_no = ? AND state = 'open';

-- name: CreateTaskThreadFromTask :one
-- A task's successor boundary, linked to the task's current thread as
-- its predecessor, in a single statement: the read and the insert
-- share the statement, so the chain cannot name a stale pointer.
-- sql.ErrNoRows means unknown task. created_at is the writer's stamp.
INSERT INTO threads (id, task_id, previous_thread_id, kind, created_at)
SELECT sqlc.arg(thread_id), t.execution_id, t.thread_id, sqlc.arg(kind), sqlc.arg(created_ms)
FROM subagent_tasks t WHERE t.execution_id = sqlc.arg(execution_id)
RETURNING previous_thread_id, created_at;

-- name: SetSubagentTaskThread :execrows
-- The header's thread pointer swap. The expected-source predicate makes
-- a stale or racing swap fail closed: zero rows means the task was not
-- writing in the thread the caller believed current.
UPDATE subagent_tasks SET thread_id = sqlc.arg(thread_id)
WHERE execution_id = sqlc.arg(execution_id) AND thread_id = sqlc.arg(source_thread_id);

-- name: CountOpenSubagentTaskInvocations :one
-- A mid-run rotation may cross only a boundary where every dispatched
-- invocation of the run has its outcome recorded. Zero is the only
-- admissible answer.
SELECT COUNT(*) FROM subagent_task_tool_invocations
WHERE execution_id = ? AND run_no = ? AND state = 'open';

-- name: GetOwnedSubagentTaskLatest :one
-- One task's newest run under the calling agent's authority: the
-- owner and latest outcome in one query, never reading rows from a
-- foreign task. sql.ErrNoRows covers an unknown id and a foreign
-- caller alike.
SELECT t.subagent_id, r.state, r.final_report, r.reason
FROM subagent_tasks t
JOIN subagent_task_runs r ON r.execution_id = t.execution_id
WHERE t.execution_id = ?
  AND t.parent_agent_id = ?
ORDER BY r.run_no DESC
LIMIT 1;

-- name: GetSubagentTaskForAgent :one
-- The task's recorded subagent under the calling agent's authority,
-- without naming a subagent: the shared inspection tool learns the task
-- first, then checks its recorded subagent against the run's enabled
-- set. sql.ErrNoRows covers an unknown id and a foreign caller alike,
-- so a foreign caller learns nothing about the task.
SELECT subagent_id FROM subagent_tasks
WHERE execution_id = ?
  AND parent_agent_id = ?;

-- name: ListSubagentTaskRuns :many
-- Every run of one task, oldest first: the per-run status and saved
-- report the inspection read reports beside its conversation window.
SELECT run_no, state, final_report, reason FROM subagent_task_runs
WHERE execution_id = ?
ORDER BY run_no;

-- name: ListTaskChainRows :many
-- One task's stored rows across every thread on its chain, newest
-- first, keyset-limited: the inspection read walks backward from a
-- position's stamp and id and keeps only the window's own
-- neighbourhood, so a long task never loads its whole chain to answer
-- one read. The read is owner-scoped by task_id alone, so a rotation
-- -- which never moves or rewrites rows -- cannot hide earlier rows
-- behind a successor thread. Reference rows are not read here: a
-- referenced row is already present once in the chain.
SELECT id, payload, error, function_tool_result_call_id, created_at, run_id, is_summary
FROM thread_messages
WHERE task_id = sqlc.arg(task_id)
  AND (created_at < sqlc.arg(before_created_at)
       OR (created_at = sqlc.arg(before_created_at) AND id < CAST(sqlc.arg(before_id) AS TEXT)))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit);

-- name: GetTaskThreadNewestRowID :one
-- The newest stored row of a task's thread: the retained tail a
-- rotation keeps when the current run has written no row of its own yet
-- (a next turn started from a request row an earlier run already saved).
SELECT id FROM thread_messages
WHERE task_id = sqlc.arg(task_id) AND thread_id = sqlc.arg(thread_id)
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: ListSubagentTaskIntents :many
-- One task's dispatched calls with no recorded outcome, newest first,
-- keyset-limited. The intent row is written before dispatch and survives
-- a run that ended before its outcome row existed; the inspection read
-- merges these with the stored rows by the same stamp order and reports
-- the unmatched ones as unconfirmed -- an outcome nobody observed is
-- neither success nor proof that the tool did not run. An outcome settles
-- only the invocation whose identity it carries, not every intent that
-- reused the provider's call id, and the exclusion reaches the whole
-- task so a cursor boundary never turns a settled call back into an
-- unconfirmed duplicate.
SELECT i.run_no, i.call_id, i.name, i.args, i.started_ms, i.invocation_id
FROM subagent_task_tool_invocations i
WHERE i.execution_id = sqlc.arg(execution_id)
  AND (i.started_ms < sqlc.arg(before_started_ms)
       OR (i.started_ms = sqlc.arg(before_started_ms) AND i.invocation_id < CAST(sqlc.arg(before_invocation_id) AS TEXT)))
  AND NOT EXISTS (
      SELECT 1 FROM thread_messages m
      WHERE m.task_id = i.execution_id
        AND m.agent_id IS NULL
        AND m.run_id = i.execution_id || '/' || CAST(i.run_no AS TEXT)
        AND m.function_tool_result_call_id = i.call_id
        AND json_extract(m.payload, '$.extra.ava_tool_invocation') = i.invocation_id
  )
ORDER BY i.started_ms DESC, i.invocation_id DESC
LIMIT sqlc.arg(row_limit);

-- name: GetTaskInspectAnchor :one
-- Resolves an inspection cursor's anchor while it still exists on this
-- task to the anchor's current stored stamp: a row or a recorded tool
-- intent. sql.ErrNoRows means the anchor is gone or belongs to another
-- task.
SELECT anchor_created_at FROM (
    SELECT 0 AS kind, m.created_at AS anchor_created_at
    FROM thread_messages m
    WHERE m.id = CAST(sqlc.arg(anchor_id) AS TEXT)
      AND m.task_id = CAST(sqlc.arg(task_id) AS TEXT)
    UNION ALL
    SELECT 1 AS kind, i.started_ms AS anchor_created_at
    FROM subagent_task_tool_invocations i
    WHERE i.invocation_id = CAST(sqlc.arg(anchor_id) AS TEXT)
      AND i.execution_id = CAST(sqlc.arg(task_id) AS TEXT)
)
ORDER BY kind
LIMIT 1;

-- name: SubagentEnabledForAgent :one
-- Whether the calling agent's membership for a subagent is enabled: an
-- absent pair reads as disabled, like every membership read. The task
-- save path asks this on every write, so a running child stops at its
-- next save once its subagent is disabled for the agent.
SELECT CAST(COALESCE((
    SELECT m.enabled FROM agent_subagent_memberships m
    WHERE m.agent_id = sqlc.arg(agent_id) AND m.subagent_id = sqlc.arg(subagent_id)
), 0) AS INTEGER);
