package backend_test

// Host-written task updates: the lifecycle envelope, the host-message
// roll that carries it (host flag + exact JSON body, no marker), the
// hand-over inside the host-message commits, and the owner-scoped
// task lookup the shared actions read through.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/threadpage"
)

func testHostResult(task backend.SubagentTask, body string) backend.SubagentTaskResult {
	return backend.SubagentTaskResult{
		ParentAgentID: "a", TaskID: task.TaskID, RunID: task.RunID,
		Subagent: "librarian", Status: "completed", Body: body,
	}
}

func testHostUpdate(task backend.SubagentTask, body string) backend.TaskUpdate {
	return backend.FinishedUpdate(testHostResult(task, body))
}

// TestTaskUpdateMessageCarriesExactJSON pins every event's envelope and
// payload JSON.
func TestTaskUpdateMessageCarriesExactJSON(t *testing.T) {
	for name, tc := range map[string]struct {
		update backend.TaskUpdate
		want   string
	}{
		"started": {
			backend.StartedUpdate("t1"),
			`{"type":"task_update","kind":"subagent","event":"started","task_id":"t1","payload":{"status":"running"}}`,
		},
		"completed": {
			backend.FinishedUpdate(backend.SubagentTaskResult{TaskID: "t1", Status: "completed", Body: "A wins"}),
			`{"type":"task_update","kind":"subagent","event":"finished","task_id":"t1","payload":{"status":"completed","report":"A wins"}}`,
		},
		"failed": {
			backend.FinishedUpdate(backend.SubagentTaskResult{TaskID: "t1", Status: "failed", Body: "boom"}),
			`{"type":"task_update","kind":"subagent","event":"finished","task_id":"t1","payload":{"status":"failed","reason":"boom"}}`,
		},
		"stopped by user": {
			backend.StoppedUpdate("t1", backend.ReasonStoppedByUser),
			`{"type":"task_update","kind":"subagent","event":"stopped","task_id":"t1","payload":{"status":"stopped","reason":"stopped by user"}}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			msg := tc.update.Message()
			require.Equal(t, schema.AgenticRoleTypeUser, msg.Role)
			require.Equal(t, tc.want, userTextOf(msg))
		})
	}

	drafts := backend.HostTaskUpdateDrafts("run-1", []backend.TaskUpdate{backend.StartedUpdate("t1")})
	require.Len(t, drafts, 1)
	require.True(t, drafts[0].IsHost)
	require.Equal(t, "run-1", drafts[0].RunID)
	require.NotEmpty(t, drafts[0].ID)
}

// TestHostRowsCommitWithoutMarkerAndProjectAsHost: IsHost alone marks
// a host task_update row; the stored body is the exact update JSON, the
// display projection returns it as a host row, and a host draft that
// is not a user message is rejected before any write.
func TestHostRowsCommitWithoutMarkerAndProjectAsHost(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	_, err := f.svc.AcceptItem(ctx, "a", "host-1", "tasks", backend.ItemKindHost, nil)
	require.NoError(t, err)
	update := backend.StartedUpdate("t1")
	_, _, err = f.svc.StartHostItem(ctx, "a", "host-1", nil,
		backend.HostTaskUpdateDrafts("host-1", []backend.TaskUpdate{update}), nil)
	require.NoError(t, err)
	require.Equal(t, "1|"+userTextOf(update.Message()), f.scalar(t,
		`SELECT is_host || '|' || json_extract(payload, '$.content_blocks[0].user_input_text.text')
		 FROM thread_messages WHERE agent_id = 'a' AND is_host = 1`))

	rows, err := threadpage.DisplayRow("r1", "run-1", update.Message(), "", 1, false, true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, rows[0].IsHost)
	require.Equal(t, apitypes.ThreadRoleUser, rows[0].Role)
	require.Equal(t, userTextOf(update.Message()), rows[0].Content)

	// An assistant-role draft may not carry the host flag.
	before := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a'`)
	_, err = f.svc.AppendHostMessages(ctx, "a", "host-1",
		[]backend.ThreadMessageDraft{{RunID: "host-1", Message: payloadMessage(t, "assistant"), IsHost: true}}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "must be a user message")
	require.Equal(t, before, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a'`))

	// A plain user message with no host flag is no host row even when
	// its body happens to be a task_update envelope.
	_, err = f.svc.AppendHostMessages(ctx, "a", "host-1",
		[]backend.ThreadMessageDraft{{RunID: "host-1", Message: backend.StartedUpdate("t2").Message()}}, nil)
	require.NoError(t, err)
	require.Equal(t, 0, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a' AND is_host = 1 AND payload LIKE '%t2%'`))
}

func TestStartHostItemCommitsRowsAndEndStatesTogether(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, task, "", []backend.ThreadMessageDraft{groupDraft(t, task.ThreadRunID(), "Provider A wins")}))
	_, err := f.svc.AcceptItem(ctx, "a", "host-1", "subagent results: librarian", backend.ItemKindHost, nil)
	require.NoError(t, err)

	update := testHostUpdate(task, "Provider A wins")
	_, batch, err := f.svc.StartHostItem(ctx, "a", "host-1", nil,
		backend.HostTaskUpdateDrafts("host-1", []backend.TaskUpdate{update}),
		[]backend.SubagentTask{task})
	require.NoError(t, err)

	require.Equal(t, "1|host-1|"+userTextOf(update.Message()), f.scalar(t, `SELECT is_host || '|' || run_id || '|' || json_extract(payload, '$.content_blocks[0].user_input_text.text')
			FROM thread_messages WHERE agent_id = 'a' AND is_host = 1`))
	require.Equal(t, "completed", f.scalar(t, `SELECT state FROM subagent_task_runs WHERE task_id = ?`, task.TaskID))
	require.Equal(t, "started", f.scalar(t, `SELECT state FROM queue_items WHERE id = 'host-1'`))
	require.Len(t, batch.Events, 1)
	require.Len(t, batch.Events[0].Rows, 1)
	require.True(t, batch.Events[0].Rows[0].IsHost)
	require.Equal(t, apitypes.ThreadRoleUser, batch.Events[0].Rows[0].Role)
	require.Equal(t, userTextOf(update.Message()), batch.Events[0].Rows[0].Content)
}

func TestAppendHostMessagesHandsOverInTheSameWrite(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, task, "", []backend.ThreadMessageDraft{groupDraft(t, task.ThreadRunID(), "Provider A wins")}))
	_, err := f.svc.AcceptItem(ctx, "a", "prompt-1", "hello", "prompt", nil)
	require.NoError(t, err)
	_, _, err = f.svc.StartItem(ctx, "a", "prompt-1", nil, nil)
	require.NoError(t, err)

	_, err = f.svc.AppendHostMessages(ctx, "a", "prompt-1",
		backend.HostTaskUpdateDrafts("prompt-1", []backend.TaskUpdate{testHostUpdate(task, "Provider A wins")}),
		[]backend.SubagentTask{task})
	require.NoError(t, err)

	require.Equal(t, "1", f.scalar(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a' AND is_host = 1`))
	require.Equal(t, "completed", f.scalar(t, `SELECT state FROM subagent_task_runs WHERE task_id = ?`, task.TaskID))
}

func TestRecordToolFinishedWithHandOverCommitsOutcomeAndEndStateTogether(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, task, "", []backend.ThreadMessageDraft{groupDraft(t, task.ThreadRunID(), "Provider A wins")}))
	_, err := f.svc.AcceptItem(ctx, "a", "prompt-1", "hello", "prompt", nil)
	require.NoError(t, err)
	_, _, err = f.svc.StartItem(ctx, "a", "prompt-1", nil, nil)
	require.NoError(t, err)
	_, err = f.svc.AppendItemMessages(ctx, "a", "prompt-1", []backend.ThreadMessageDraft{
		groupDraft(t, "prompt-1", "", callSpec{ID: "call-1", Name: "task", Args: `{}`}),
	})
	require.NoError(t, err)
	_, err = f.svc.RecordToolStarted(ctx, "a", "prompt-1", "inv-1", "call-1", "task", `{}`)
	require.NoError(t, err)

	const result = `[{"task_id":"t1","status":"completed"}]`
	batch, err := f.svc.RecordToolFinishedWithHandOver(ctx, "a", "prompt-1", "inv-1", result, nil, []backend.SubagentTask{task})
	require.NoError(t, err)
	require.Equal(t, result, f.scalar(t, `SELECT json_extract(payload, '$.content_blocks[0].function_tool_result.content[0].text.text')
		FROM thread_messages WHERE agent_id = 'a' AND function_tool_result_call_id = 'call-1'`))
	require.Equal(t, 1, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a' AND function_tool_result_call_id = 'call-1'`))
	require.Equal(t, "completed", f.scalar(t, `SELECT state FROM subagent_task_runs WHERE task_id = ? AND run_id = ?`, task.TaskID, task.RunID))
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
		groupDraft(t, "prompt-1", "", callSpec{ID: "call-2", Name: "task", Args: `{}`}),
	})
	require.NoError(t, err)
	_, err = f.svc.RecordToolStarted(ctx, "a", "prompt-1", "inv-2", "call-2", "task", `{}`)
	require.NoError(t, err)

	_, err = f.svc.RecordToolFinishedWithHandOver(ctx, "a", "prompt-1", "inv-2", `{"status":"completed"}`, nil, []backend.SubagentTask{unfinished})
	require.ErrorIs(t, err, backend.ErrTaskRunNotRunning)
	require.Equal(t, 0, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a' AND function_tool_result_call_id = 'call-2'`))
	require.Equal(t, "open", f.scalar(t, `SELECT state FROM tool_invocations WHERE agent_id = 'a' AND item_id = 'prompt-1' AND id = 'inv-2'`))
	require.Equal(t, "running", f.scalar(t, `SELECT state FROM subagent_task_runs WHERE task_id = ? AND run_id = ?`, unfinished.TaskID, unfinished.RunID))
	require.Equal(t, 1, f.count(t, `SELECT COUNT(*) FROM subagent_task_runs WHERE task_id = ? AND run_id = ? AND finished_ms IS NULL`, unfinished.TaskID, unfinished.RunID))
	require.Equal(t, 0, f.count(t, `SELECT COUNT(*) FROM lifecycle_journal WHERE agent_id = 'a' AND kind = 'tool_finished'`))
}

func TestHostNoticeDraftsArePlainUserRows(t *testing.T) {
	notice := backend.HostNotice{
		TaskID: "exec-1", Subagent: "Researcher", Reason: "agent is at its subagent task cap",
	}
	drafts := backend.HostNoticeDrafts("prompt-1", []backend.HostNotice{notice})
	require.Len(t, drafts, 1)
	require.False(t, drafts[0].IsHost)
	require.Equal(t, "prompt-1", drafts[0].RunID)
	require.NotNil(t, drafts[0].Message)
	require.Equal(t, schema.AgenticRoleTypeUser, drafts[0].Message.Role)
	var text string
	for _, block := range drafts[0].Message.ContentBlocks {
		if block != nil && block.UserInputText != nil {
			text += block.UserInputText.Text
		}
	}
	wantText := "[subagent task notice · Researcher · task exec-1]\n" +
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
	require.Equal(t, "0|"+wantText, f.scalar(t, `SELECT is_host || '|' ||
		json_extract(payload, '$.content_blocks[0].user_input_text.text')
		FROM thread_messages WHERE agent_id = 'a' AND payload LIKE '%subagent task notice%'`))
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

func TestStartNextSubagentTaskTurnAddsNoRequestRow(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	before := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ?`, task.TaskID)

	next, err := f.svc.StartNextSubagentTaskTurn(ctx, task.TaskID, taskParent, "librarian", "also pricing")
	require.NoError(t, err)
	require.Greater(t, next.RunID, task.RunID)
	require.Equal(t, before, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ?`, task.TaskID))
	require.Equal(t, "also pricing", f.scalar(t, `SELECT request FROM subagent_task_runs WHERE run_id = ?`, next.RunID))
}

func TestLookupSubagentTaskIsOwnerScoped(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)

	got, err := f.svc.LookupSubagentTask(ctx, task.TaskID, "a")
	require.NoError(t, err)
	require.Equal(t, "librarian", got.SubagentID)
	require.Equal(t, "running", got.Latest.Status)

	_, foreignErr := f.svc.LookupSubagentTask(ctx, task.TaskID, "b")
	_, unknownErr := f.svc.LookupSubagentTask(ctx, "missing", "a")
	require.Error(t, foreignErr)
	require.Error(t, unknownErr)
	// A foreign task and an unknown id share one not-found wording and
	// differ only in the echoed id the caller asked about.
	require.Equal(t,
		strings.ReplaceAll(foreignErr.Error(), task.TaskID, "<id>"),
		strings.ReplaceAll(unknownErr.Error(), "missing", "<id>"))
}

// TestFinishedUpdateBoundsTheReportBody: the finished payload is the
// one choke point every delivery path passes through (in-run inbox,
// host item, wait result, boot check), and it bounds the serialized
// envelope after JSON escaping to the delivered-output ceiling.
func TestFinishedUpdateBoundsTheReportBody(t *testing.T) {
	over := backend.MaxDeliveredBytes + 1024
	reports := map[string]string{
		"plain":      strings.Repeat("x", over),
		"quotes":     strings.Repeat(`"`, over),
		"slashes":    strings.Repeat(`\`, over),
		"control":    strings.Repeat("\x01", over),
		"newlines":   strings.Repeat("\n", over),
		"html":       strings.Repeat("<>&", over),
		"utf8-multi": strings.Repeat("é", over),
	}
	for name, body := range reports {
		t.Run(name, func(t *testing.T) {
			update := backend.FinishedUpdate(backend.SubagentTaskResult{
				TaskID: "exec-1", Subagent: "librarian", Status: "completed", Body: body,
			})
			drafts := backend.HostTaskUpdateDrafts("host-1", []backend.TaskUpdate{update})
			require.Len(t, drafts, 1)
			require.True(t, drafts[0].IsHost)
			text := userTextOf(drafts[0].Message)
			require.LessOrEqual(t, len(text), backend.MaxDeliveredBytes,
				"the serialized host message respects the delivered-output ceiling")
			var envelope struct {
				Payload backend.TaskFinishedPayload `json:"payload"`
			}
			require.NoError(t, json.Unmarshal([]byte(text), &envelope))
			require.NotEmpty(t, envelope.Payload.Report, "the bounded report keeps a prefix")
			require.NotEqual(t, body, envelope.Payload.Report, "the oversized body was cut")
		})
	}
}

// TestHostCommitsSkipVanishedTaskRuns: a run row that no longer exists —
// its subagent was deleted after the saved outcome was taken — is
// skipped by the hand-over, so the saved update still commits as a host
// row; the row's state stays trusted to fail only on a real mismatch.
func TestHostCommitsSkipVanishedTaskRuns(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, task, "", []backend.ThreadMessageDraft{groupDraft(t, task.ThreadRunID(), "Provider A wins")}))
	if _, err := f.sqlDB.Exec(`DELETE FROM subagents WHERE id = 'librarian'`); err != nil {
		t.Fatalf("delete subagent: %v", err)
	}
	_, err := f.svc.AcceptItem(ctx, "a", "host-1", "subagent results: librarian", backend.ItemKindHost, nil)
	require.NoError(t, err)
	_, batch, err := f.svc.StartHostItem(ctx, "a", "host-1", nil,
		backend.HostTaskUpdateDrafts("host-1", []backend.TaskUpdate{testHostUpdate(task, "Provider A wins")}),
		[]backend.SubagentTask{task})
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Equal(t, 1, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a' AND is_host = 1`))
	require.Equal(t, "started", f.scalar(t, `SELECT state FROM queue_items WHERE agent_id = 'a' AND id = 'host-1'`))

	// A vanished run in a mid-run host-message commit is skipped too.
	_, err = f.svc.AppendHostMessages(ctx, "a", "host-1",
		backend.HostTaskUpdateDrafts("host-1", []backend.TaskUpdate{testHostUpdate(task, "second")}),
		[]backend.SubagentTask{{TaskID: "vanished", RunID: 1}})
	require.NoError(t, err)
	require.Equal(t, 2, f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a' AND is_host = 1`))
}
