package backend_test

// Host-written subagent result rows and the host-started run that
// carries them into the parent's conversation: the marker, the two-write
// hand-over inside the host-message commits, join bookkeeping, and the
// owner-scoped lookup the shared tools read through.

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func testHostResult(task backend.SubagentTask, body string) backend.SubagentTaskResult {
	return backend.SubagentTaskResult{
		ParentAgentID: "a", ExecutionID: task.ExecutionID, RunNo: task.RunNo,
		Subagent: "librarian", Status: "completed", Body: body,
	}
}

func TestStartHostItemCommitsRowsAndEndStatesTogether(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, task, "", []backend.ThreadMessageDraft{groupDraft(t, task.RunID(), "Provider A wins")}))
	_, err := f.svc.AcceptItem(ctx, "a", "host-1", "subagent results: librarian", backend.ItemKindHost, nil)
	require.NoError(t, err)

	_, batch, err := f.svc.StartHostItem(ctx, "a", "host-1", nil,
		backend.HostResultDrafts("host-1", []backend.SubagentTaskResult{testHostResult(task, "Provider A wins")}),
		[]backend.SubagentTask{task})
	require.NoError(t, err)

	require.Equal(t,
		"1|host-1|[subagent result · librarian · completed · execution "+task.ExecutionID+"]\nProvider A wins|librarian|"+task.ExecutionID+"|completed",
		f.scalar(t, `SELECT is_host || '|' || run_id || '|' || json_extract(payload, '$.content_blocks[0].user_input_text.text') || '|' ||
			json_extract(payload, '$.extra.ava_subagent_result.subagent') || '|' ||
			json_extract(payload, '$.extra.ava_subagent_result.execution_id') || '|' ||
			json_extract(payload, '$.extra.ava_subagent_result.status')
			FROM thread_messages WHERE agent_id = 'a' AND is_host = 1`))
	require.Equal(t, "completed", f.scalar(t, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, task.ExecutionID))
	require.Equal(t, "started", f.scalar(t, `SELECT state FROM queue_items WHERE id = 'host-1'`))
	require.Len(t, batch.Events, 1)
	require.Len(t, batch.Events[0].Rows, 1)
	require.True(t, batch.Events[0].Rows[0].IsHost)
	require.NotNil(t, batch.Events[0].Rows[0].SubagentResult)
	require.Equal(t, "librarian", batch.Events[0].Rows[0].SubagentResult.Subagent)
	require.Equal(t, task.ExecutionID, batch.Events[0].Rows[0].SubagentResult.ExecutionID,
		"the host marker's execution id must survive the wire conversion")
}

func TestAppendHostMessagesHandsOverInTheSameWrite(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, task, "", []backend.ThreadMessageDraft{groupDraft(t, task.RunID(), "Provider A wins")}))
	_, err := f.svc.AcceptItem(ctx, "a", "prompt-1", "hello", "prompt", nil)
	require.NoError(t, err)
	_, _, err = f.svc.StartItem(ctx, "a", "prompt-1", nil, nil)
	require.NoError(t, err)

	_, err = f.svc.AppendHostMessages(ctx, "a", "prompt-1",
		backend.HostResultDrafts("prompt-1", []backend.SubagentTaskResult{testHostResult(task, "Provider A wins")}),
		[]backend.SubagentTask{task})
	require.NoError(t, err)

	require.Equal(t, "1", f.scalar(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a' AND is_host = 1`))
	require.Equal(t, "completed", f.scalar(t, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, task.ExecutionID))
}

func TestRecordToolFinishedWithHandOverCommitsOutcomeAndEndStateTogether(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, task, "", []backend.ThreadMessageDraft{groupDraft(t, task.RunID(), "Provider A wins")}))
	_, err := f.svc.AcceptItem(ctx, "a", "prompt-1", "hello", "prompt", nil)
	require.NoError(t, err)
	_, _, err = f.svc.StartItem(ctx, "a", "prompt-1", nil, nil)
	require.NoError(t, err)
	_, err = f.svc.AppendItemMessages(ctx, "a", "prompt-1", []backend.ThreadMessageDraft{
		groupDraft(t, "prompt-1", "", callSpec{ID: "call-1", Name: "wait", Args: `{}`}),
	})
	require.NoError(t, err)
	_, err = f.svc.RecordToolStarted(ctx, "a", "prompt-1", "inv-1", "call-1", "wait", `{}`)
	require.NoError(t, err)

	const result = `{"subagent":"Librarian","status":"completed"}`
	batch, err := f.svc.RecordToolFinishedWithHandOver(ctx, "a", "prompt-1", "inv-1", result, nil, []backend.SubagentTask{task})
	require.NoError(t, err)
	require.Equal(t, result, f.scalar(t, `SELECT json_extract(payload, '$.content_blocks[0].function_tool_result.content[0].text.text')
		FROM thread_messages WHERE agent_id = 'a' AND function_tool_result_call_id = 'call-1'`))
	require.Equal(t, 1, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a' AND function_tool_result_call_id = 'call-1'`))
	require.Equal(t, "completed", f.scalar(t, `SELECT state FROM subagent_task_runs WHERE execution_id = ? AND run_no = ?`, task.ExecutionID, task.RunNo))
	require.Len(t, batch.Events, 1)
	require.Equal(t, apitypes.LifecycleToolFinished, batch.Events[0].Kind)
	require.Len(t, batch.Events[0].Rows, 1)
}

func TestRecordToolFinishedWithHandOverRollsBackOutcomeWhenHandOverFails(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	unfinished := f.startWith(t, "exec-unfinished")
	_, err := f.svc.AcceptItem(ctx, "a", "prompt-1", "hello", "prompt", nil)
	require.NoError(t, err)
	_, _, err = f.svc.StartItem(ctx, "a", "prompt-1", nil, nil)
	require.NoError(t, err)
	_, err = f.svc.AppendItemMessages(ctx, "a", "prompt-1", []backend.ThreadMessageDraft{
		groupDraft(t, "prompt-1", "", callSpec{ID: "call-2", Name: "wait", Args: `{}`}),
	})
	require.NoError(t, err)
	_, err = f.svc.RecordToolStarted(ctx, "a", "prompt-1", "inv-2", "call-2", "wait", `{}`)
	require.NoError(t, err)

	_, err = f.svc.RecordToolFinishedWithHandOver(ctx, "a", "prompt-1", "inv-2", `{"status":"completed"}`, nil, []backend.SubagentTask{unfinished})
	require.ErrorIs(t, err, backend.ErrTaskRunNotRunning)
	require.Equal(t, 0, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a' AND function_tool_result_call_id = 'call-2'`))
	require.Equal(t, "open", f.scalar(t, `SELECT state FROM tool_invocations WHERE agent_id = 'a' AND item_id = 'prompt-1' AND id = 'inv-2'`))
	require.Equal(t, "running", f.scalar(t, `SELECT state FROM subagent_task_runs WHERE execution_id = ? AND run_no = ?`, unfinished.ExecutionID, unfinished.RunNo))
	require.Equal(t, 1, f.count(t, `SELECT COUNT(*) FROM subagent_task_runs WHERE execution_id = ? AND run_no = ? AND finished_ms IS NULL`, unfinished.ExecutionID, unfinished.RunNo))
	require.Equal(t, 0, f.count(t, `SELECT COUNT(*) FROM lifecycle_journal WHERE agent_id = 'a' AND kind = 'tool_finished'`))
}

func TestHostNoticeDraftsArePlainUserRows(t *testing.T) {
	notice := backend.HostNotice{
		ExecutionID: "exec-1", Subagent: "Researcher", Reason: "agent is at its subagent task cap",
	}
	drafts := backend.HostNoticeDrafts("prompt-1", []backend.HostNotice{notice})
	require.Len(t, drafts, 1)
	require.False(t, drafts[0].IsHost)
	require.Equal(t, "prompt-1", drafts[0].RunID)
	require.NotNil(t, drafts[0].Message)
	require.Equal(t, schema.AgenticRoleTypeUser, drafts[0].Message.Role)
	_, marked := drafts[0].Message.Extra[backend.ExtraSubagentResult]
	require.False(t, marked)
	var text string
	for _, block := range drafts[0].Message.ContentBlocks {
		if block != nil && block.UserInputText != nil {
			text += block.UserInputText.Text
		}
	}
	wantText := "[subagent task notice · Researcher · execution exec-1]\n" +
		"Follow-up saved but could not start: agent is at its subagent task cap. Continue task exec-1 to pick it up."
	require.Equal(t, wantText, text)

	f := newTaskFixture(t)
	ctx := context.Background()
	_, err := f.svc.AcceptItem(ctx, "a", "prompt-1", "hello", "prompt", nil)
	require.NoError(t, err)
	_, _, err = f.svc.StartItem(ctx, "a", "prompt-1", nil, nil)
	require.NoError(t, err)
	_, err = f.svc.AppendHostMessages(ctx, "a", "prompt-1", drafts, nil)
	require.NoError(t, err)
	require.Equal(t, "0||"+wantText, f.scalar(t, `SELECT is_host || '|' ||
		COALESCE(json_extract(payload, '$.extra.ava_subagent_result'), '') || '|' ||
		json_extract(payload, '$.content_blocks[0].user_input_text.text')
		FROM thread_messages WHERE agent_id = 'a' AND payload LIKE '%subagent task notice%'`))
}

func TestHostRowsNeedFlagAndMarker(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	_, err := f.svc.AcceptItem(ctx, "a", "prompt-1", "hello", "prompt", nil)
	require.NoError(t, err)
	_, _, err = f.svc.StartItem(ctx, "a", "prompt-1", nil, nil)
	require.NoError(t, err)
	before := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a'`)

	unmarked := schema.UserAgenticMessage("no marker")
	_, err = f.svc.AppendHostMessages(ctx, "a", "prompt-1",
		[]backend.ThreadMessageDraft{{RunID: "prompt-1", Message: unmarked, IsHost: true}}, nil)
	require.Error(t, err)

	marked := backend.SubagentResultMessage(backend.SubagentTaskResult{
		ExecutionID: "exec-x", RunNo: 1, Subagent: "librarian", Status: "completed", Body: "report",
	})
	_, err = f.svc.AppendItemMessages(ctx, "a", "prompt-1",
		[]backend.ThreadMessageDraft{{RunID: "prompt-1", Message: marked}})
	require.Error(t, err)

	require.Equal(t, before, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a'`))
}

func TestHostItemCancelledByRecoveryLeavesNoNotice(t *testing.T) {
	sqlDB := testdb.Open(t, false)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "a", Name: "a", Icon: "globe",
		SoulPersonality: "p", SoulIdentity: "i",
		OperatingInstructions: "o", ToolsContext: "t",
	})
	_, _, svc, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	require.NoError(t, err)
	ctx := context.Background()
	_, err = svc.AcceptItem(ctx, "a", "host-item", "subagent results: librarian", backend.ItemKindHost, nil)
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	reopenedDB := testdb.Open(t, false)
	_, _, reopened, err := backend.New(reopenedDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	require.NoError(t, err)
	var state string
	require.NoError(t, reopenedDB.QueryRow(`SELECT state FROM queue_items WHERE id = 'host-item'`).Scan(&state))
	require.Equal(t, "cancelled", state)

	snap, err := reopened.SyncSnapshot(ctx, "a", 50)
	require.NoError(t, err)
	for _, item := range snap.Page.Items {
		require.NotContains(t, item.Content, "cancelled (service_restart)")
	}
}

// JoinSubagentTaskRun enforces the caller's ownership before saving:
// another agent cannot append a request into this task's private thread.
func TestJoinSubagentTaskRunRejectsForeignCaller(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	foreign := backend.SubagentTaskParent{AgentID: "b", ItemID: "item-9", InvocationID: "inv-forged"}
	err := f.svc.JoinSubagentTaskRun(ctx, task, foreign, taskSubagent, "forged request")
	require.ErrorIs(t, err, backend.ErrUnknownTask)
	require.Zero(t, f.count(t,
		`SELECT COUNT(*) FROM thread_messages WHERE task_id = ?
		 AND json_extract(payload, '$.extra.ava_parent_invocation') = 'inv-forged'`,
		task.ExecutionID))
}

func TestJoinedRequestIsSavedWithItsParentInvocation(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	runsBefore := f.count(t, `SELECT COUNT(*) FROM subagent_task_runs`)

	require.NoError(t, f.svc.JoinSubagentTaskRun(ctx, task,
		backend.SubagentTaskParent{AgentID: "a", ItemID: "item-9", InvocationID: "inv-9"},
		taskSubagent, "also pricing"))

	require.Equal(t, "inv-9", f.scalar(t, `SELECT json_extract(payload, '$.extra.ava_parent_invocation')
		FROM thread_messages WHERE task_id = ? AND run_id = ?
		  AND json_extract(payload, '$.content_blocks[0].user_input_text.text') = 'also pricing'`,
		task.ExecutionID, task.RunID()))
	require.Equal(t, runsBefore, f.count(t, `SELECT COUNT(*) FROM subagent_task_runs`))
}

func TestStartNextSubagentTaskTurnAddsNoRequestRow(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	before := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ?`, task.ExecutionID)

	next, err := f.svc.StartNextSubagentTaskTurn(ctx, task.ExecutionID, taskParent, "librarian", "also pricing", nil)
	require.NoError(t, err)
	require.Equal(t, int64(2), next.RunNo)
	require.Equal(t, before, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ?`, task.ExecutionID))
	require.Equal(t, "also pricing", f.scalar(t, `SELECT request FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, task.ExecutionID))
}

func TestLookupSubagentTaskIsOwnerScoped(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)

	got, err := f.svc.LookupSubagentTask(ctx, task.ExecutionID, "a")
	require.NoError(t, err)
	require.Equal(t, "librarian", got.SubagentID)
	require.Equal(t, "running", got.Latest.Status)

	_, foreignErr := f.svc.LookupSubagentTask(ctx, task.ExecutionID, "b")
	_, unknownErr := f.svc.LookupSubagentTask(ctx, "missing", "a")
	require.Error(t, foreignErr)
	require.Error(t, unknownErr)
	// A foreign task and an unknown id share one not-found wording and
	// differ only in the echoed id the caller asked about.
	require.Equal(t,
		strings.ReplaceAll(foreignErr.Error(), task.ExecutionID, "<id>"),
		strings.ReplaceAll(unknownErr.Error(), "missing", "<id>"))
}

// TestHostResultDraftsBoundTheReportBody: the host-message renderer is
// the one choke point every delivery path passes through (in-run inbox,
// host item, boot check), and it bounds the body to the delivered-output
// ceiling.
func TestHostResultDraftsBoundTheReportBody(t *testing.T) {
	body := strings.Repeat("x", backend.MaxDeliveredBytes+1024)
	drafts := backend.HostResultDrafts("host-1", []backend.SubagentTaskResult{{
		Subagent: "librarian", Status: "completed", ExecutionID: "exec-1", Body: body,
	}})
	require.Len(t, drafts, 1)
	require.True(t, drafts[0].IsHost)
	var text strings.Builder
	for _, block := range drafts[0].Message.ContentBlocks {
		if block != nil && block.UserInputText != nil {
			text.WriteString(block.UserInputText.Text)
		}
	}
	header := "[subagent result · librarian · completed · execution exec-1]\n"
	require.True(t, strings.HasPrefix(text.String(), header))
	require.LessOrEqual(t, len(text.String())-len(header), backend.MaxDeliveredBytes,
		"every delivered host message is bounded to the delivered-output ceiling")
	require.NotEqual(t, body, text.String()[len(header):], "the oversized body was cut")
}

// TestHostCommitsSkipVanishedTaskRuns: a run row that no longer exists —
// its subagent was deleted after the saved outcome was taken — is
// skipped by the hand-over, so the saved report still commits as a host
// row; the row's state stays trusted to fail only on a real mismatch.
func TestHostCommitsSkipVanishedTaskRuns(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, task, "", []backend.ThreadMessageDraft{groupDraft(t, task.RunID(), "Provider A wins")}))
	if _, err := f.sqlDB.Exec(`DELETE FROM subagents WHERE id = 'librarian'`); err != nil {
		t.Fatalf("delete subagent: %v", err)
	}
	_, err := f.svc.AcceptItem(ctx, "a", "host-1", "subagent results: librarian", backend.ItemKindHost, nil)
	require.NoError(t, err)
	_, batch, err := f.svc.StartHostItem(ctx, "a", "host-1", nil,
		backend.HostResultDrafts("host-1", []backend.SubagentTaskResult{testHostResult(task, "Provider A wins")}),
		[]backend.SubagentTask{task})
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Equal(t, 1, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a' AND is_host = 1`))
	require.Equal(t, "started", f.scalar(t, `SELECT state FROM queue_items WHERE agent_id = 'a' AND id = 'host-1'`))

	// A vanished run in a mid-run host-message commit is skipped too.
	_, err = f.svc.AppendHostMessages(ctx, "a", "host-1",
		backend.HostResultDrafts("host-1", []backend.SubagentTaskResult{testHostResult(task, "second")}),
		[]backend.SubagentTask{{ExecutionID: "vanished", RunNo: 1}})
	require.NoError(t, err)
	require.Equal(t, 2, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a' AND is_host = 1`))
}
