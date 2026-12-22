package backend_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
)

// TestSavedJoinMovesToEndForLaterReplay: consuming a saved joined
// request moves its durable row to the new run's tail, so later turns
// and inspection keep it after the prior answer instead of replaying it
// before the answer it followed.
func TestSavedJoinMovesToEndForLaterReplay(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	first := f.start(t)
	parent := backend.SubagentTaskParent{AgentID: "a", ItemID: "item-2", InvocationID: "inv-2"}
	require.NoError(t, f.svc.JoinSubagentTaskRun(ctx, first, parent, taskSubagent, "joined request"))
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, first, "", []backend.ThreadMessageDraft{{
		RunID: first.RunID(), Message: payloadMessage(t, "first report"),
	}}))
	require.NoError(t, f.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{first}))

	next, err := f.svc.StartNextSubagentTaskTurn(ctx, first.ExecutionID, parent, taskSubagent, "joined request", []string{parent.InvocationID})
	require.NoError(t, err)
	joinedRow := f.scalar(t,
		`SELECT id FROM thread_messages WHERE task_id = ? AND json_extract(payload, '$.extra.ava_parent_invocation') = ?`,
		first.ExecutionID, parent.InvocationID)
	require.Equal(t, next.RunID(), f.scalar(t, `SELECT run_id FROM thread_messages WHERE id = ?`, joinedRow))
	require.Equal(t, f.taskThread(t, first.ExecutionID), f.scalar(t, `SELECT thread_id FROM thread_messages WHERE id = ?`, joinedRow))

	thread, err := f.svc.GetSubagentTaskThread(ctx, first.ExecutionID, "a", taskSubagent)
	require.NoError(t, err)
	require.Len(t, thread.Messages, 3)
	require.Equal(t, "compare providers", userTextOf(thread.Messages[0]))
	require.Equal(t, "first report", assistantTextOf(thread.Messages[1]))
	require.Equal(t, "joined request", userTextOf(thread.Messages[2]))

	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, *next, "", []backend.ThreadMessageDraft{{
		RunID: next.RunID(), Message: payloadMessage(t, "second report"),
	}}))
	require.NoError(t, f.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{*next}))
	parent3 := backend.SubagentTaskParent{AgentID: "a", ItemID: "item-3", InvocationID: "inv-3"}
	_, err = f.svc.ContinueSubagentTask(ctx, first.ExecutionID, parent3, taskSubagent, "third request")
	require.NoError(t, err)
	thread, err = f.svc.GetSubagentTaskThread(ctx, first.ExecutionID, "a", taskSubagent)
	require.NoError(t, err)
	require.Len(t, thread.Messages, 5)
	require.Equal(t, "compare providers", userTextOf(thread.Messages[0]))
	require.Equal(t, "first report", assistantTextOf(thread.Messages[1]))
	require.Equal(t, "joined request", userTextOf(thread.Messages[2]))
	require.Equal(t, "second report", assistantTextOf(thread.Messages[3]))
	require.Equal(t, "third request", userTextOf(thread.Messages[4]))

	inspection, err := f.svc.InspectSubagentTask(ctx, first.ExecutionID, "a", taskSubagent, backend.SubagentTaskWindow{})
	require.NoError(t, err)
	require.Len(t, inspection.Entries, 5)
	require.Equal(t, "user", inspection.Entries[0].Kind)
	require.Equal(t, "assistant", inspection.Entries[1].Kind)
	require.Equal(t, "joined request", inspection.Entries[2].Content)
}

// TestSavedJoinMovesOutOfPredecessorThreadForRotation: a joined row
// saved before run 1 rotated must be moved into the current thread on
// continuation binding, so the continuation's rotation retains it.
func TestSavedJoinMovesOutOfPredecessorThreadForRotation(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	first := f.start(t)
	parent := backend.SubagentTaskParent{AgentID: "a", ItemID: "item-2", InvocationID: "inv-2"}
	require.NoError(t, f.svc.JoinSubagentTaskRun(ctx, first, parent, taskSubagent, "joined request"))
	require.NoError(t, f.svc.RotateSubagentTaskThread(ctx, first, "run one summary", backend.RetainCurrentRun))
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, first, "", []backend.ThreadMessageDraft{{
		RunID: first.RunID(), Message: payloadMessage(t, "first report"),
	}}))
	require.NoError(t, f.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{first}))

	before := f.taskThread(t, first.ExecutionID)
	next, err := f.svc.StartNextSubagentTaskTurn(ctx, first.ExecutionID, parent, taskSubagent, "joined request", []string{parent.InvocationID})
	require.NoError(t, err)
	joinedRow := f.scalar(t,
		`SELECT id FROM thread_messages WHERE task_id = ? AND json_extract(payload, '$.extra.ava_parent_invocation') = ?`,
		first.ExecutionID, parent.InvocationID)
	require.Equal(t, before, f.scalar(t, `SELECT thread_id FROM thread_messages WHERE id = ?`, joinedRow),
		"the bound joined row moved into the current thread")
	require.Zero(t, f.count(t,
		`SELECT COUNT(*) FROM thread_context_refs WHERE task_id = ? AND message_id = ?`,
		first.ExecutionID, joinedRow), "old reference was removed before moving the row")

	require.NoError(t, f.svc.RotateSubagentTaskThread(ctx, *next, "run two summary", backend.RetainCurrentRun))
	successor := f.taskThread(t, first.ExecutionID)
	require.Equal(t, joinedRow, f.scalar(t,
		`SELECT message_id FROM thread_context_refs WHERE task_id = ? AND thread_id = ? ORDER BY position LIMIT 1`,
		first.ExecutionID, successor))
	thread, err := f.svc.GetSubagentTaskThread(ctx, first.ExecutionID, "a", taskSubagent)
	require.NoError(t, err)
	var joinedCount int
	for _, msg := range thread.Messages {
		if userTextOf(msg) == "joined request" {
			joinedCount++
		}
	}
	require.Equal(t, 1, joinedCount, "the active replay carries the joined request exactly once")
}

// TestInspectionCursorSurvivesSavedJoinMove: an inspection cursor stays
// valid while its entry exists even when a continuation/attach moves
// the saved joined row to the new turn's tail.
func TestInspectionCursorSurvivesSavedJoinMove(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	first := f.start(t)
	parent := backend.SubagentTaskParent{AgentID: "a", ItemID: "item-2", InvocationID: "inv-2"}
	require.NoError(t, f.svc.JoinSubagentTaskRun(ctx, first, parent, taskSubagent, "joined request"))
	page := inspect(t, f, first.ExecutionID, backend.SubagentTaskWindow{Limit: 1})
	require.NotEmpty(t, page.Cursor, "the newest entry anchors a cursor")
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, first, "", []backend.ThreadMessageDraft{{
		RunID: first.RunID(), Message: payloadMessage(t, "first report"),
	}}))
	require.NoError(t, f.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{first}))
	next, err := f.svc.StartNextSubagentTaskTurn(ctx, first.ExecutionID, parent, taskSubagent, "other request", nil)
	require.NoError(t, err)
	require.NoError(t, f.svc.AttachSavedJoinedRequest(ctx, *next, parent, taskSubagent))

	_, err = f.svc.InspectSubagentTask(ctx, first.ExecutionID, "a", taskSubagent,
		backend.SubagentTaskWindow{Cursor: page.Cursor, Limit: 10})
	require.NoError(t, err, "the cursor must stay valid after the joined row moves")
}

// TestAttachSavedJoinedRequestMovesRowToLiveRun: a saved join attached
// to a later live turn moves to that run's current tail, so childInbox
// can consume it as the current request without duplicating it.
func TestAttachSavedJoinedRequestMovesRowToLiveRun(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	first := f.start(t)
	parent := backend.SubagentTaskParent{AgentID: "a", ItemID: "item-2", InvocationID: "inv-2"}
	require.NoError(t, f.svc.JoinSubagentTaskRun(ctx, first, parent, taskSubagent, "joined request"))
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, first, "", []backend.ThreadMessageDraft{{
		RunID: first.RunID(), Message: payloadMessage(t, "first report"),
	}}))
	require.NoError(t, f.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{first}))

	next, err := f.svc.StartNextSubagentTaskTurn(ctx, first.ExecutionID, parent, taskSubagent, "other request", nil)
	require.NoError(t, err)
	joinedRow := f.scalar(t,
		`SELECT id FROM thread_messages WHERE task_id = ? AND json_extract(payload, '$.extra.ava_parent_invocation') = ?`,
		first.ExecutionID, parent.InvocationID)
	oldCreatedAt := f.scalar(t, `SELECT CAST(created_at AS TEXT) FROM thread_messages WHERE id = ?`, joinedRow)
	require.NoError(t, f.svc.AttachSavedJoinedRequest(ctx, *next, parent, taskSubagent))
	require.Equal(t, next.RunID(), f.scalar(t, `SELECT run_id FROM thread_messages WHERE id = ?`, joinedRow))
	require.Equal(t, f.taskThread(t, first.ExecutionID), f.scalar(t, `SELECT thread_id FROM thread_messages WHERE id = ?`, joinedRow))
	require.Greater(t, f.scalar(t, `SELECT CAST(created_at AS TEXT) FROM thread_messages WHERE id = ?`, joinedRow), oldCreatedAt)
	thread, err := f.svc.GetSubagentTaskThread(ctx, first.ExecutionID, "a", taskSubagent)
	require.NoError(t, err)
	require.Len(t, thread.Messages, 3)
	require.Equal(t, "first report", assistantTextOf(thread.Messages[1]))
	require.Equal(t, "joined request", userTextOf(thread.Messages[2]))
}
