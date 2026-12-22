package backend_test

// The subagent task sink: one child task's bookkeeping and its private
// conversation — the agent journal's transaction shell and row writer
// reused under a task owner, with the same state guards and none of
// the lifecycle feed.

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

type taskFixture struct {
	sqlDB *sql.DB
	svc   *backend.RunService
}

func newTaskFixture(t *testing.T) taskFixture {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "a", Name: "a", Icon: "globe",
		SoulPersonality: "p", SoulIdentity: "i",
		OperatingInstructions: "o", ToolsContext: "t",
	})
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "finds sources",
		SoulPersonality:         "patient", SoulIdentity: "shelves",
		OperatingInstructions: "cite", ToolsContext: "card",
	})
	// The parent agent may call the subagent: a membership is enabled,
	// as the task save path checks on every write.
	if _, err := sqlDB.Exec(
		`INSERT INTO agent_subagent_memberships (agent_id, subagent_id, enabled) VALUES ('a', 'librarian', 1)`); err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	_, _, svc, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	return taskFixture{sqlDB: sqlDB, svc: svc}
}

var (
	taskParent      = backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1", InvocationID: "inv-1"}
	taskSubagent    = "librarian"
	taskInstruction = "cite"
)

func (f taskFixture) start(t *testing.T) backend.SubagentTask {
	t.Helper()
	return f.startWith(t, "exec-fixture")
}

func (f taskFixture) startWith(t *testing.T, executionID string) backend.SubagentTask {
	t.Helper()
	task, err := f.svc.StartSubagentTask(context.Background(), executionID, taskParent, taskSubagent, "compare providers")
	if err != nil {
		t.Fatalf("start task %s: %v", executionID, err)
	}
	if task.RunNo != 1 {
		t.Fatalf("first run number = %d, want 1", task.RunNo)
	}
	return *task
}

func (f taskFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.sqlDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func (f taskFixture) scalar(t *testing.T, query string, args ...any) string {
	t.Helper()
	var out string
	if err := f.sqlDB.QueryRow(query, args...).Scan(&out); err != nil {
		t.Fatalf("read %q: %v", query, err)
	}
	return out
}

func (f taskFixture) taskThread(t *testing.T, executionID string) string {
	t.Helper()
	var threadID string
	if err := f.sqlDB.QueryRow(
		`SELECT thread_id FROM subagent_tasks WHERE execution_id = ?`, executionID).Scan(&threadID); err != nil {
		t.Fatalf("read task thread: %v", err)
	}
	return threadID
}

// A task's whole life lands in its own thread — request, call group,
// tool outcome, report — under its bookkeeping, and nothing of it
// reaches the parent agent's conversation, the lifecycle feed, or the
// agent journal tables.
func TestSubagentTaskLifecycleKeepsConversationPrivate(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	runID := task.RunID()

	// The header links the parent item and invocation and names the
	// subagent the task runs.
	var parentAgent, parentItem, parentInvocation, subagentID, threadID string
	if err := f.sqlDB.QueryRow(
		`SELECT parent_agent_id, parent_item_id, parent_invocation_id, subagent_id, thread_id
		 FROM subagent_tasks WHERE execution_id = ?`, task.ExecutionID,
	).Scan(&parentAgent, &parentItem, &parentInvocation, &subagentID, &threadID); err != nil {
		t.Fatalf("read header: %v", err)
	}
	if parentAgent != "a" || parentItem != "item-1" || parentInvocation != "inv-1" || subagentID != "librarian" {
		t.Fatalf("header links = %s/%s/%s/%s, want a/item-1/inv-1/librarian", parentAgent, parentItem, parentInvocation, subagentID)
	}
	var agentCol sql.NullString
	if err := f.sqlDB.QueryRow(`SELECT agent_id FROM threads WHERE id = ?`, threadID).Scan(&agentCol); err != nil {
		t.Fatalf("read thread owner: %v", err)
	}
	if agentCol.Valid {
		t.Errorf("task thread agent_id = %q, want NULL", agentCol.String)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ? AND thread_id = ?
		AND json_extract(payload, '$.role') = 'user'
		AND json_extract(payload, '$.content_blocks[0].user_input_text.text') = 'compare providers'
		AND run_id = ?`,
		task.ExecutionID, threadID, runID); n != 1 {
		t.Fatalf("request rows = %d, want 1", n)
	}

	// A tool round in recording order: the call group, the intent, the
	// outcome row.
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		groupDraft(t, runID, "looking", callSpec{ID: "call-1", Name: "ddg", Args: `{"q":"x"}`}),
	}); err != nil {
		t.Fatalf("append call group: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-a", "call-1", "ddg", `{"q":"x"}`); err != nil {
		t.Fatalf("record tool start: %v", err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM subagent_task_tool_invocations
		WHERE execution_id = ? AND run_no = 1 AND invocation_id = 'inv-a' AND state = 'open'`, task.ExecutionID); n != 1 {
		t.Fatalf("open intents = %d, want 1", n)
	}
	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "inv-a", `["result"]`, nil); err != nil {
		t.Fatalf("record tool finish: %v", err)
	}
	var outcomeRole, callID, toolName, result, outcomeRun string
	if err := f.sqlDB.QueryRow(
		`SELECT json_extract(payload, '$.role'),
		        COALESCE(json_extract(payload, '$.content_blocks[0].function_tool_result.call_id'), ''),
		        COALESCE(json_extract(payload, '$.content_blocks[0].function_tool_result.name'), ''),
		        COALESCE(json_extract(payload, '$.content_blocks[0].function_tool_result.content[0].text.text'), ''),
		        run_id
		 FROM thread_messages WHERE task_id = ? AND function_tool_result_call_id IS NOT NULL`,
		task.ExecutionID).Scan(&outcomeRole, &callID, &toolName, &result, &outcomeRun); err != nil {
		t.Fatalf("read tool row: %v", err)
	}
	if outcomeRole != "user" || callID != "call-1" || toolName != "ddg" || result != `["result"]` || outcomeRun != runID {
		t.Errorf("tool outcome = %s/%s/%s/%q/%s, want a user message for call-1 ddg with the result", outcomeRole, callID, toolName, result, outcomeRun)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM thread_messages
		WHERE task_id = ? AND function_tool_result_call_id IS NOT NULL
		  AND json_extract(payload, '$.extra.ava_tool_error') IS NOT NULL`, task.ExecutionID); n != 0 {
		t.Errorf("failed tool markers = %d, want 0", n)
	}

	// Settlement: the report row and the finish record commit while
	// the state stays running; the hand-over sets the outcome.
	if err := f.svc.EndSubagentTaskRun(ctx, task, "",
		[]backend.ThreadMessageDraft{{RunID: runID, Message: payloadMessage(t, "Provider A wins")}}); err != nil {
		t.Fatalf("end run: %v", err)
	}
	var state, report string
	if err := f.sqlDB.QueryRow(
		`SELECT state, final_report FROM subagent_task_runs WHERE execution_id = ? AND run_no = 1`,
		task.ExecutionID).Scan(&state, &report); err != nil {
		t.Fatalf("read run: %v", err)
	}
	if state != "running" || report != "Provider A wins" {
		t.Errorf("run = %s/%q, want running with the report recorded", state, report)
	}
	if err := f.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{task}); err != nil {
		t.Fatalf("hand over run: %v", err)
	}
	if err := f.sqlDB.QueryRow(
		`SELECT state, final_report FROM subagent_task_runs WHERE execution_id = ? AND run_no = 1`,
		task.ExecutionID).Scan(&state, &report); err != nil {
		t.Fatalf("read run: %v", err)
	}
	if state != "completed" || report != "Provider A wins" {
		t.Errorf("run = %s/%q, want completed with the report", state, report)
	}
	rows, err := f.sqlDB.Query(
		`SELECT json_extract(payload, '$.role') || ':' || COALESCE(function_tool_result_call_id, '-')
		 FROM thread_messages WHERE task_id = ? ORDER BY created_at, id`, task.ExecutionID)
	if err != nil {
		t.Fatalf("read rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var kinds []string
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			t.Fatalf("scan row kind: %v", err)
		}
		kinds = append(kinds, kind)
	}
	if got, want := strings.Join(kinds, ","), "user:-,assistant:-,user:call-1,assistant:-"; got != want {
		t.Errorf("task thread rows = %s, want %s", got, want)
	}

	// Nothing of the task reached the parent's conversation or the
	// agent journal tables.
	for _, table := range []string{"lifecycle_journal", "tool_invocations", "agent_sync_state", "queue_items"} {
		if n := f.count(t, `SELECT COUNT(*) FROM `+table); n != 0 {
			t.Errorf("%s rows = %d, want 0: the task must not feed the agent journal", table, n)
		}
	}
	if n := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'a'`); n != 0 {
		t.Errorf("agent thread rows = %d, want 0", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE agent_id IS NULL AND task_id IS NULL`); n != 0 {
		t.Errorf("ownerless rows = %d, want 0", n)
	}
}

// Every write applies the agent sink's guards under the task owner:
// an outcome needs a recorded intent, a mid-run write needs a running
// run, and settlement is terminal.
func TestSubagentTaskWritesAreGuarded(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	runID := task.RunID()

	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "missing", "x", nil); err == nil {
		t.Error("outcome without intent stored, want rejection")
	}
	if err := f.svc.AppendSubagentTaskMessages(ctx, backend.SubagentTask{ExecutionID: "missing", RunNo: 1},
		[]backend.ThreadMessageDraft{{RunID: runID, Message: payloadMessage(t, "x")}}); err == nil {
		t.Error("write to an unknown task stored, want rejection")
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-a", "call-1", "ddg", "{}"); err != nil {
		t.Fatalf("record tool start: %v", err)
	}
	// A quiet stop: the open invocation closes without a result row.
	if err := f.svc.StopSubagentTaskRun(ctx, task, "parent stopped"); err != nil {
		t.Fatalf("stop run: %v", err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM subagent_task_tool_invocations WHERE execution_id = ? AND state = 'finished'`,
		task.ExecutionID); n != 1 {
		t.Errorf("closed invocations = %d, want 1", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ? AND function_tool_result_call_id IS NOT NULL`, task.ExecutionID); n != 0 {
		t.Errorf("tool rows after a quiet stop = %d, want 0", n)
	}
	var reason string
	if err := f.sqlDB.QueryRow(`SELECT reason FROM subagent_task_runs WHERE execution_id = ?`, task.ExecutionID).Scan(&reason); err != nil {
		t.Fatalf("read reason: %v", err)
	}
	if reason != "parent stopped" {
		t.Errorf("reason = %q, want %q", reason, "parent stopped")
	}

	// Nothing more lands on a settled run.
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{{
		RunID: runID, Message: payloadMessage(t, "late"),
	}}); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("append after settlement err = %v, want not-running rejection", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-b", "call-2", "ddg", "{}"); err == nil {
		t.Error("intent after settlement stored, want rejection")
	}
	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "inv-a", "late", nil); err == nil {
		t.Error("outcome after settlement stored, want rejection")
	}
	if err := f.svc.EndSubagentTaskRun(ctx, task, "", nil); err == nil {
		t.Error("end after settlement stored, want rejection")
	}
	if err := f.svc.StopSubagentTaskRun(ctx, task, "again"); err == nil {
		t.Error("second stop stored, want rejection")
	}
}

// A draft the write path would treat as corruption is rejected before
// any row lands — the shared writer's contract, under the task owner.
func TestSubagentTaskRejectsCorruptRowsBeforeWriting(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)

	err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		{RunID: task.RunID(), Message: payloadMessage(t, "ok")},
		toolDraft(t, task.RunID(), "", "ddg", "", "x", nil),
	})
	if err == nil {
		t.Fatal("tool row without a call id stored, want rejection")
	}
	if n := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ?`, task.ExecutionID); n != 1 {
		t.Errorf("task rows after a rejected batch = %d, want 1 (the request alone)", n)
	}
}

// A mid-run rotation moves the running run into a successor thread
// inside the same task: the summary is seeded, the retained batch is
// referenced, every later write lands in the successor, and the replay
// projection reads the chain — the execution id never changes.
func TestSubagentTaskRotationKeepsExecutionAndChain(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	runID := task.RunID()
	source := f.taskThread(t, task.ExecutionID)

	// One completed tool round — the trailing batch a rolling rotation
	// retains — with a second call of the same group still open.
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		groupDraft(t, runID, "looking",
			callSpec{ID: "call-1", Name: "ddg", Args: `{"q":"x"}`},
			callSpec{ID: "call-2", Name: "ddg", Args: "{}"}),
	}); err != nil {
		t.Fatalf("append call group: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-a", "call-1", "ddg", `{"q":"x"}`); err != nil {
		t.Fatalf("record tool start: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "inv-a", `["result"]`, nil); err != nil {
		t.Fatalf("record tool finish: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-open", "call-2", "ddg", `{}`); err != nil {
		t.Fatalf("record second tool start: %v", err)
	}
	// A checkpoint may cross only a boundary where every dispatched
	// call has its outcome recorded.
	err := f.svc.RotateSubagentTaskThread(ctx, task, "rolling summary", backend.RetainLatestBatch)
	if err == nil || !strings.Contains(err.Error(), "open invocations") {
		t.Fatalf("rotation with an open call err = %v, want an open-invocation rejection", err)
	}
	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "inv-open", `["more"]`, nil); err != nil {
		t.Fatalf("record second tool finish: %v", err)
	}

	if err := f.svc.RotateSubagentTaskThread(ctx, task, "rolling summary", backend.RetainLatestBatch); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	successor := f.taskThread(t, task.ExecutionID)
	if successor == source {
		t.Fatal("the header still names the source thread")
	}
	if got := f.scalar(t,
		`SELECT COALESCE(previous_thread_id, '') || '|' || kind FROM threads WHERE id = ?`, successor); got != source+"|compact" {
		t.Errorf("successor = %s, want a compact boundary linked to %s", got, source)
	}
	if got := f.scalar(t,
		`SELECT is_summary || '|' || json_extract(payload, '$.extra.ava_is_summary') || '|' || json_extract(payload, '$.content_blocks[0].user_input_text.text')
		 FROM thread_messages WHERE thread_id = ? AND is_summary = 1`, successor); got != "1|1|rolling summary" {
		t.Errorf("seeded row = %s, want a marked user summary", got)
	}
	// The retained tail is the trailing batch alone, in native order.
	rows, err := f.sqlDB.Query(
		`SELECT json_extract(m.payload, '$.role') || ':' || COALESCE(m.function_tool_result_call_id, '-')
		 FROM thread_context_refs r JOIN thread_messages m ON m.id = r.message_id
		 WHERE r.task_id = ? AND r.thread_id = ? ORDER BY r.position`, task.ExecutionID, successor)
	if err != nil {
		t.Fatalf("read refs: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var refs []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			t.Fatalf("scan ref: %v", err)
		}
		refs = append(refs, ref)
	}
	if got, want := strings.Join(refs, ","), "assistant:-,user:call-1,user:call-2"; got != want {
		t.Errorf("referenced rows = %s, want %s", got, want)
	}
	// The request row stays physically in the source thread.
	if got := f.scalar(t,
		`SELECT thread_id FROM thread_messages WHERE task_id = ? AND json_extract(payload, '$.content_blocks[0].user_input_text.text') = 'compare providers'`,
		task.ExecutionID); got != source {
		t.Errorf("request row moved to %s, want it kept in %s", got, source)
	}
	// Later writes of the run land in the successor.
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{{
		RunID: runID, Message: payloadMessage(t, "after rotation"),
	}}); err != nil {
		t.Fatalf("append after rotation: %v", err)
	}
	if got := f.scalar(t,
		`SELECT thread_id FROM thread_messages WHERE task_id = ? AND json_extract(payload, '$.content_blocks[0].assistant_gen_text.text') = 'after rotation'`,
		task.ExecutionID); got != successor {
		t.Errorf("post-rotation row landed in %s, want the successor %s", got, successor)
	}

	// The replay projection reads the chain: summary, the referenced
	// batch, then the successor's own rows.
	records, err := f.svc.GetSubagentTaskThread(ctx, task.ExecutionID, "a", "librarian")
	if err != nil {
		t.Fatalf("read task thread: %v", err)
	}
	projected := make([]string, 0, len(records.Messages))
	for _, msg := range records.Messages {
		projected = append(projected, string(msg.Role))
	}
	if got, want := strings.Join(projected, ","), "user,assistant,user,user,assistant"; got != want {
		t.Fatalf("projection = %s, want %s", got, want)
	}
	if !summarySeedOf(records.Messages[0]) || userTextOf(records.Messages[0]) != "rolling summary" {
		t.Errorf("first record = %+v, want the seeded summary", records.Messages[0])
	}
	calls := payloadCalls(t, records.Messages[1])
	if len(calls) != 2 || calls[0].CallID != "call-1" || calls[1].CallID != "call-2" {
		t.Errorf("retained group = %+v, want call-1 and call-2", calls)
	}
	if got := resultText(toolOutcome(t, records.Messages, "call-1")); got != `["result"]` {
		t.Errorf("retained outcome call-1 = %q, want the stored result", got)
	}
	if got := resultText(toolOutcome(t, records.Messages, "call-2")); got != `["more"]` {
		t.Errorf("retained outcome call-2 = %q, want the stored result", got)
	}

	// The parent agent's conversation and the lifecycle feed are untouched.
	if n := f.count(t, `SELECT COUNT(*) FROM threads WHERE agent_id = 'a'`); n != 1 {
		t.Errorf("agent threads = %d, want 1", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM lifecycle_journal`); n != 0 {
		t.Errorf("lifecycle rows = %d, want 0", n)
	}
}

// An owned context read admits exactly the calling agent and the target
// subagent: another caller, another target, or an unknown id all get the
// same not-found outcome and no private row.
func TestOwnedSubagentTaskThreadReturnsOwnHistory(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	if err := f.svc.AppendSubagentTaskMessages(context.Background(), task, []backend.ThreadMessageDraft{{
		RunID: task.RunID(), Message: payloadMessage(t, "first report"),
	}}); err != nil {
		t.Fatalf("append: %v", err)
	}

	records, err := f.svc.GetSubagentTaskThread(context.Background(), task.ExecutionID, "a", "librarian")
	if err != nil {
		t.Fatalf("owned read: %v", err)
	}
	if got, want := len(records.Messages), 2; got != want {
		t.Fatalf("records = %d, want %d", got, want)
	}
	if userTextOf(records.Messages[0]) != "compare providers" || assistantTextOf(records.Messages[1]) != "first report" {
		t.Errorf("records = %+v, want the task's own conversation", records.Messages)
	}
}

func TestOwnedSubagentTaskThreadRejectsForeignCaller(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	records, err := f.svc.GetSubagentTaskThread(context.Background(), task.ExecutionID, "b", "librarian")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("foreign caller err = %v, want not-found; records = %+v", err, records.Messages)
	}
	if records.Messages != nil {
		t.Fatalf("foreign caller received %d private records", len(records.Messages))
	}
}

func TestOwnedSubagentTaskThreadRejectsWrongTarget(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	records, err := f.svc.GetSubagentTaskThread(context.Background(), task.ExecutionID, "a", "researcher")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("wrong target err = %v, want not-found; records = %+v", err, records.Messages)
	}
	if records.Messages != nil {
		t.Fatalf("wrong target received %d private records", len(records.Messages))
	}
}

func TestOwnedSubagentTaskThreadUnknownTask(t *testing.T) {
	f := newTaskFixture(t)
	records, err := f.svc.GetSubagentTaskThread(context.Background(), "missing", "a", "librarian")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown task err = %v, want not-found; records = %+v", err, records.Messages)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM subagent_tasks`); n != 0 {
		t.Errorf("tasks after unknown read = %d, want 0", n)
	}
}

// Unknown id, foreign caller, and wrong target produce one
// indistinguishable not-found outcome: no private row and no text that
// tells them apart.
func TestOwnedSubagentTaskErrorsAreIndistinguishable(t *testing.T) {
	ctx := context.Background()
	f := newTaskFixture(t)
	task := f.start(t)

	foreignRows, foreignErr := f.svc.GetSubagentTaskThread(ctx, task.ExecutionID, "b", "librarian")
	if foreignErr == nil || foreignRows.Messages != nil {
		t.Fatalf("foreign caller = (%v, %v), want a not-found error and no rows", foreignRows, foreignErr)
	}
	wrongRows, wrongErr := f.svc.GetSubagentTaskThread(ctx, task.ExecutionID, "a", "researcher")
	if wrongErr == nil || wrongRows.Messages != nil {
		t.Fatalf("wrong target = (%v, %v), want a not-found error and no rows", wrongRows, wrongErr)
	}
	other := newTaskFixture(t)
	unknownRows, unknownErr := other.svc.GetSubagentTaskThread(ctx, task.ExecutionID, "a", "librarian")
	if unknownErr == nil || unknownRows.Messages != nil {
		t.Fatalf("unknown id = (%v, %v), want a not-found error and no rows", unknownRows, unknownErr)
	}
	if foreignErr.Error() != wrongErr.Error() || foreignErr.Error() != unknownErr.Error() {
		t.Errorf("not-found texts differ: %q / %q / %q", foreignErr.Error(), wrongErr.Error(), unknownErr.Error())
	}
}

// rotateFixture moves the task's running run into a successor thread
// the way the mid-loop protection does, so continuation can be checked
// against the task's current thread rather than its first.
func (f taskFixture) rotateFixture(t *testing.T, task backend.SubagentTask) string {
	t.Helper()
	ctx := context.Background()
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		groupDraft(t, task.RunID(), "looking", callSpec{ID: "call-1", Name: "ddg", Args: "{}"}),
	}); err != nil {
		t.Fatalf("append call group: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-a", "call-1", "ddg", `{}`); err != nil {
		t.Fatalf("record tool start: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "inv-a", `["result"]`, nil); err != nil {
		t.Fatalf("record tool finish: %v", err)
	}
	if err := f.svc.RotateSubagentTaskThread(ctx, task, "rolling summary", backend.RetainLatestBatch); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	return f.taskThread(t, task.ExecutionID)
}

// Continuation starts the next run and commits its request once, in
// the task's current thread, under the new run id.
func TestContinueSubagentTaskStartsNextTurnInCurrentThread(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	successor := f.rotateFixture(t, task)
	before := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ?`, task.ExecutionID)

	next, err := f.svc.ContinueSubagentTask(ctx, task.ExecutionID, taskParent, "librarian", "follow up")
	if err != nil {
		t.Fatalf("continue: %v", err)
	}
	if next.RunNo != 2 {
		t.Fatalf("run = %d, want 2", next.RunNo)
	}
	if got := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ?`, task.ExecutionID); got != before+1 {
		t.Errorf("rows after continuation = %d, want one more than %d", got, before)
	}
	if got := f.scalar(t,
		`SELECT thread_id FROM thread_messages WHERE task_id = ? AND run_id = ? AND json_extract(payload, '$.role') = 'user'`,
		task.ExecutionID, task.ExecutionID+"/2"); got != successor {
		t.Errorf("run 2 request landed in %s, want the current thread %s", got, successor)
	}
	if got := f.count(t,
		`SELECT COUNT(*) FROM thread_messages WHERE task_id = ? AND run_id = ? AND json_extract(payload, '$.role') = 'user'`,
		task.ExecutionID, task.ExecutionID+"/2"); got != 1 {
		t.Errorf("run 2 request rows = %d, want 1", got)
	}
}

func TestContinueSubagentTaskRejectsForeignOwner(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	before := f.count(t, `SELECT COUNT(*) FROM subagent_task_runs`)

	_, err := f.svc.ContinueSubagentTask(context.Background(), task.ExecutionID,
		backend.SubagentTaskParent{AgentID: "b", ItemID: "item-2", InvocationID: "inv-2"}, "librarian", "follow up")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("foreign owner err = %v, want not-found", err)
	}
	if got := f.count(t, `SELECT COUNT(*) FROM subagent_task_runs`); got != before {
		t.Errorf("runs after foreign continue = %d, want %d", got, before)
	}
}

func TestContinueSubagentTaskRejectsWrongSubagent(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	before := f.count(t, `SELECT COUNT(*) FROM subagent_task_runs`)

	_, err := f.svc.ContinueSubagentTask(context.Background(), task.ExecutionID, taskParent, "researcher", "follow up")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("wrong subagent err = %v, want not-found", err)
	}
	if got := f.count(t, `SELECT COUNT(*) FROM subagent_task_runs`); got != before {
		t.Errorf("runs after wrong-target continue = %d, want %d", got, before)
	}
}

func TestContinueSubagentTaskUnknownTask(t *testing.T) {
	f := newTaskFixture(t)
	if _, err := f.svc.ContinueSubagentTask(context.Background(), "missing", taskParent, "librarian", "follow up"); err == nil ||
		!strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown task err = %v, want not-found", err)
	}
}

// A previous run's recorded state is history, not a lock: completed,
// failed and abandoned-running runs all admit the next one, and an
// abandoned running row is never rewritten.
func TestContinueSubagentTaskIgnoresPriorTurnState(t *testing.T) {
	ctx := context.Background()

	f := newTaskFixture(t)
	task := f.start(t)
	if err := f.svc.EndSubagentTaskRun(ctx, task, "", []backend.ThreadMessageDraft{{
		RunID: task.RunID(), Message: payloadMessage(t, "done"),
	}}); err != nil {
		t.Fatalf("end run: %v", err)
	}
	if err := f.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{task}); err != nil {
		t.Fatalf("hand over run: %v", err)
	}
	next, err := f.svc.ContinueSubagentTask(ctx, task.ExecutionID, taskParent, "librarian", "again")
	if err != nil || next.RunNo != 2 {
		t.Fatalf("continue after completed = %+v, %v", next, err)
	}

	failed := newTaskFixture(t)
	failedTask := failed.start(t)
	if err := failed.svc.EndSubagentTaskRun(ctx, failedTask, "boom", nil); err != nil {
		t.Fatalf("end failed run: %v", err)
	}
	if err := failed.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{failedTask}); err != nil {
		t.Fatalf("hand over failed run: %v", err)
	}
	next, err = failed.svc.ContinueSubagentTask(ctx, failedTask.ExecutionID, taskParent, "librarian", "again")
	if err != nil || next.RunNo != 2 {
		t.Fatalf("continue after failed = %+v, %v", next, err)
	}

	// A started task whose run never finished is the abandoned state
	// already: its running row is history, not a lock.
	abandoned := newTaskFixture(t)
	stale := abandoned.start(t)
	next, err = abandoned.svc.ContinueSubagentTask(ctx, stale.ExecutionID, taskParent, "librarian", "again")
	if err != nil || next.RunNo != 2 {
		t.Fatalf("continue after abandoned = %+v, %v", next, err)
	}
	if got := abandoned.scalar(t,
		`SELECT state FROM subagent_task_runs WHERE execution_id = ? AND run_no = 1`, stale.ExecutionID); got != "running" {
		t.Errorf("abandoned run 1 state = %s, want it left as recorded", got)
	}
}

// Each continuation links the parent call that asked for it, while the
// header keeps the task's original creating call.
func TestContinueSubagentTaskLinksCurrentParentInvocation(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	second := backend.SubagentTaskParent{AgentID: "a", ItemID: "item-2", InvocationID: "inv-2"}

	if _, err := f.svc.ContinueSubagentTask(ctx, task.ExecutionID, second, "librarian", "follow up"); err != nil {
		t.Fatalf("continue: %v", err)
	}
	if got := f.scalar(t,
		`SELECT parent_item_id || '|' || parent_invocation_id FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`,
		task.ExecutionID); got != "item-2|inv-2" {
		t.Errorf("run 2 parent link = %s, want item-2|inv-2", got)
	}
	if got := f.scalar(t,
		`SELECT parent_item_id || '|' || parent_invocation_id FROM subagent_task_runs WHERE execution_id = ? AND run_no = 1`,
		task.ExecutionID); got != "item-1|inv-1" {
		t.Errorf("run 1 parent link = %s, want the original", got)
	}
	if got := f.scalar(t,
		`SELECT parent_item_id || '|' || parent_invocation_id FROM subagent_tasks WHERE execution_id = ?`,
		task.ExecutionID); got != "item-1|inv-1" {
		t.Errorf("header link = %s, want the original", got)
	}
}

func TestSubagentTaskRunLookupsByParentInvocation(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	secondParent := backend.SubagentTaskParent{AgentID: "a", ItemID: "item-2", InvocationID: "inv-2"}
	next, err := f.svc.ContinueSubagentTask(ctx, task.ExecutionID, secondParent, "librarian", "follow up")
	require.NoError(t, err)
	require.Equal(t, int64(2), next.RunNo)

	got, ok, err := f.svc.SubagentTaskRunByParentInvocation(ctx, task.ExecutionID, "a", "librarian", "inv-2")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, *next, got)

	_, ok, err = f.svc.SubagentTaskRunByParentInvocation(ctx, task.ExecutionID, "a", "librarian", "missing")
	require.NoError(t, err)
	require.False(t, ok)

	_, _, err = f.svc.SubagentTaskRunByParentInvocation(ctx, task.ExecutionID, "b", "librarian", "inv-2")
	require.ErrorIs(t, err, backend.ErrUnknownTask)
	_, _, err = f.svc.SubagentTaskRunByParentInvocation(ctx, task.ExecutionID, "a", "researcher", "inv-2")
	require.ErrorIs(t, err, backend.ErrUnknownTask)

	latest, err := f.svc.LatestSubagentTaskRunNo(ctx, task.ExecutionID, "a", "librarian")
	require.NoError(t, err)
	require.Equal(t, int64(2), latest)

	_, err = f.svc.LatestSubagentTaskRunNo(ctx, "missing", "a", "librarian")
	require.ErrorIs(t, err, backend.ErrUnknownTask)
}

// The child's turn ends in two writes: report, reason and finished_ms
// land while the state stays running, and only the hand-over sets the
// outcome the parent is told.
func TestEndSubagentTaskRunKeepsRunningUntilHandOver(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	require.NoError(t, f.svc.EndSubagentTaskRun(context.Background(), task, "", []backend.ThreadMessageDraft{groupDraft(t, task.RunID(), "Provider A wins")}))
	require.Equal(t, "running|Provider A wins|1", f.scalar(t, `SELECT state || '|' || final_report || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE execution_id = ?`, task.ExecutionID))
	require.NoError(t, f.svc.HandOverSubagentTaskRuns(context.Background(), []backend.SubagentTask{task}))
	require.Equal(t, "completed", f.scalar(t, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, task.ExecutionID))
}

func TestHandOverSubagentTaskRunsSetsFailedWhenReasonSet(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, task, "model call failed", nil))
	require.Equal(t, "running|model call failed", f.scalar(t, `SELECT state || '|' || reason FROM subagent_task_runs WHERE execution_id = ?`, task.ExecutionID))
	require.NoError(t, f.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{task}))
	require.Equal(t, "failed|model call failed", f.scalar(t, `SELECT state || '|' || reason FROM subagent_task_runs WHERE execution_id = ?`, task.ExecutionID))
}

func TestHandOverSubagentTaskRunsRefusesUnfinishedRun(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	err := f.svc.HandOverSubagentTaskRuns(context.Background(), []backend.SubagentTask{task})
	require.Error(t, err)
	require.Equal(t, "running", f.scalar(t, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, task.ExecutionID))
}

func TestStopSubagentTaskRunClosesOpenInvocations(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	require.NoError(t, f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-a", "call-1", "ddg", "{}"))
	require.NoError(t, f.svc.StopSubagentTaskRun(ctx, task, "stopped by user"))
	require.Equal(t, "stopped|stopped by user|1", f.scalar(t, `SELECT state || '|' || reason || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE execution_id = ?`, task.ExecutionID))
	require.Equal(t, "finished", f.scalar(t, `SELECT state FROM subagent_task_tool_invocations WHERE execution_id = ? AND invocation_id = 'inv-a'`, task.ExecutionID))
}

func TestRecoverStaleSubagentTaskRunsInterruptsMidWorkOnly(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	midWork := f.startWith(t, "exec-mid")
	ended := f.startWith(t, "exec-ended")
	require.NoError(t, f.svc.EndSubagentTaskRun(ctx, ended, "", []backend.ThreadMessageDraft{groupDraft(t, ended.RunID(), "provider report")}))
	require.NoError(t, f.svc.RecoverStaleSubagentTaskRuns(ctx))
	require.Equal(t, "interrupted|interrupted by service restart|1", f.scalar(t, `SELECT state || '|' || reason || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE execution_id = ?`, midWork.ExecutionID))
	require.Equal(t, "running", f.scalar(t, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, ended.ExecutionID))
	pending, err := f.svc.PendingSubagentTaskResults(ctx)
	require.NoError(t, err)
	require.Equal(t, []backend.SubagentTaskResult{{
		ParentAgentID: "a", ExecutionID: "exec-ended", RunNo: 1, SubagentID: "librarian",
		Subagent: "Librarian", Status: "completed", Body: "provider report",
	}}, pending)
}

// TestSubagentTaskThreadRefusesDisabledSubagent: a committed run's
// thread is not loaded for a subagent whose membership was disabled
// before launch.
func TestSubagentTaskThreadRefusesDisabledSubagent(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	if _, err := f.svc.GetSubagentTaskThread(ctx, task.ExecutionID, "a", "librarian"); err != nil {
		t.Fatalf("enabled thread load: %v", err)
	}
	if _, err := f.sqlDB.Exec(`UPDATE agent_subagent_memberships SET enabled = 0 WHERE agent_id = 'a' AND subagent_id = 'librarian'`); err != nil {
		t.Fatalf("disable membership: %v", err)
	}
	if _, err := f.svc.GetSubagentTaskThread(ctx, task.ExecutionID, "a", "librarian"); !errors.Is(err, backend.ErrSubagentUnavailable) {
		t.Fatalf("disabled thread load err = %v, want ErrSubagentUnavailable", err)
	}
}

// TestTaskWritesRefuseDisabledSubagent: the membership is read on every
// save, so disabling the subagent stops a running child at its next
// write; the stop write still lands and records the run as stopped.
func TestTaskWritesRefuseDisabledSubagent(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	if _, err := f.sqlDB.Exec(`UPDATE agent_subagent_memberships SET enabled = 0 WHERE agent_id = 'a' AND subagent_id = 'librarian'`); err != nil {
		t.Fatalf("disable membership: %v", err)
	}
	err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{{
		RunID: task.RunID(), Message: payloadMessage(t, "late"),
	}})
	if !errors.Is(err, backend.ErrSubagentUnavailable) {
		t.Fatalf("append after disable err = %v, want ErrSubagentUnavailable", err)
	}
	if err := f.svc.EndSubagentTaskRun(ctx, task, "", nil); !errors.Is(err, backend.ErrSubagentUnavailable) {
		t.Fatalf("end after disable err = %v, want ErrSubagentUnavailable", err)
	}
	parent := backend.SubagentTaskParent{AgentID: "a", ItemID: "item-1", InvocationID: "inv-1"}
	if _, err := f.svc.ContinueSubagentTask(ctx, task.ExecutionID, parent, "librarian", "next"); !errors.Is(err, backend.ErrSubagentUnavailable) {
		t.Fatalf("continue after disable err = %v, want ErrSubagentUnavailable", err)
	}
	if _, err := f.svc.StartNextSubagentTaskTurn(ctx, task.ExecutionID, parent, "librarian", "joined", nil); !errors.Is(err, backend.ErrSubagentUnavailable) {
		t.Fatalf("next turn after disable err = %v, want ErrSubagentUnavailable", err)
	}
	if _, err := f.svc.StartSubagentTask(ctx, "exec-disabled-new", parent, "librarian", "fresh"); !errors.Is(err, backend.ErrSubagentUnavailable) {
		t.Fatalf("new task after disable err = %v, want ErrSubagentUnavailable", err)
	}
	if got := f.scalar(t, `SELECT COUNT(*) FROM subagent_task_runs WHERE execution_id = ?`, task.ExecutionID); got != "1" {
		t.Fatalf("runs after refused starts = %s, want 1", got)
	}
	if got := f.scalar(t, `SELECT COUNT(*) FROM subagent_tasks`); got != "1" {
		t.Fatalf("tasks after refused starts = %s, want 1", got)
	}
	if got := f.scalar(t, `SELECT COUNT(*) FROM threads WHERE task_id = 'exec-disabled-new'`); got != "0" {
		t.Fatalf("threads after refused new task = %s, want 0", got)
	}
	if err := f.svc.StopSubagentTaskRun(ctx, task, "subagent disabled"); err != nil {
		t.Fatalf("stop disabled run: %v", err)
	}
	if got := f.scalar(t, `SELECT state || '|' || COALESCE(reason, '') FROM subagent_task_runs WHERE execution_id = ? AND run_no = 1`, task.ExecutionID); got != "stopped|subagent disabled" {
		t.Fatalf("run = %q, want stopped|subagent disabled", got)
	}
}

// TestFinishedTaskRunRejectsMidRunWritesUntilHandOver: once the end write
// set finished_ms, the run is closed to joins, mid-run rows and a second
// end write until the hand-over moves its state; only the hand-over then
// completes it.
func TestFinishedTaskRunRejectsMidRunWritesUntilHandOver(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	if err := f.svc.EndSubagentTaskRun(ctx, task, "", []backend.ThreadMessageDraft{{
		RunID: task.RunID(), Message: payloadMessage(t, "first report"),
	}}); err != nil {
		t.Fatalf("end run: %v", err)
	}
	rows := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ?`, task.ExecutionID)
	parent := backend.SubagentTaskParent{AgentID: "a", ItemID: "item-2", InvocationID: "inv-2"}
	if err := f.svc.JoinSubagentTaskRun(ctx, task, parent, taskSubagent, "late join"); !errors.Is(err, backend.ErrTaskRunNotRunning) {
		t.Fatalf("join after finish err = %v, want ErrTaskRunNotRunning", err)
	}
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{{
		RunID: task.RunID(), Message: payloadMessage(t, "late"),
	}}); !errors.Is(err, backend.ErrTaskRunNotRunning) {
		t.Fatalf("append after finish err = %v, want ErrTaskRunNotRunning", err)
	}
	if err := f.svc.EndSubagentTaskRun(ctx, task, "second cause", nil); !errors.Is(err, backend.ErrTaskRunNotRunning) {
		t.Fatalf("second end err = %v, want ErrTaskRunNotRunning", err)
	}
	if got := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ?`, task.ExecutionID); got != rows {
		t.Fatalf("rows after refused writes = %d, want %d", got, rows)
	}
	if got := f.scalar(t,
		`SELECT COALESCE(final_report, '') || '|' || COALESCE(reason, '') || '|' || state FROM subagent_task_runs WHERE execution_id = ? AND run_no = 1`,
		task.ExecutionID); got != "first report||running" {
		t.Fatalf("run after refused writes = %q, want first report||running", got)
	}
	if err := f.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{task}); err != nil {
		t.Fatalf("hand over: %v", err)
	}
	if got := f.scalar(t,
		`SELECT state FROM subagent_task_runs WHERE execution_id = ? AND run_no = 1`, task.ExecutionID); got != "completed" {
		t.Fatalf("state after hand over = %q, want completed", got)
	}
	if err := f.svc.JoinSubagentTaskRun(ctx, task, parent, taskSubagent, "after hand over"); !errors.Is(err, backend.ErrTaskRunNotRunning) {
		t.Fatalf("join after hand over err = %v, want ErrTaskRunNotRunning", err)
	}
}

// TestSubagentTaskRotationRetainsNewestRowWhenRunHasNoOwnRows: a next
// turn started from a joined request row an earlier run saved has no row
// of its own yet; its first-call rotation keeps the thread's newest row
// (the saved request) in the successor instead of failing.
func TestSubagentTaskRotationRetainsNewestRowWhenRunHasNoOwnRows(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	first := f.start(t)
	parent := backend.SubagentTaskParent{AgentID: "a", ItemID: "item-2", InvocationID: "inv-2"}
	if err := f.svc.JoinSubagentTaskRun(ctx, first, parent, taskSubagent, "joined request"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if err := f.svc.EndSubagentTaskRun(ctx, first, "", nil); err != nil {
		t.Fatalf("end first run: %v", err)
	}
	if err := f.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{first}); err != nil {
		t.Fatalf("hand over first run: %v", err)
	}
	next, err := f.svc.StartNextSubagentTaskTurn(ctx, first.ExecutionID, parent, taskSubagent, "joined request", nil)
	if err != nil {
		t.Fatalf("start next turn: %v", err)
	}
	source := f.taskThread(t, first.ExecutionID)
	joinedRow := f.scalar(t,
		`SELECT id FROM thread_messages WHERE task_id = ? AND json_extract(payload, '$.content_blocks[0].user_input_text.text') = 'joined request'`,
		first.ExecutionID)
	if got := f.count(t, `SELECT COUNT(*) FROM thread_messages WHERE task_id = ? AND run_id = ?`, first.ExecutionID, next.RunID()); got != 0 {
		t.Fatalf("run 2 own rows before rotation = %d, want 0", got)
	}
	if err := f.svc.RotateSubagentTaskThread(ctx, *next, "first call summary", backend.RetainCurrentRun); err != nil {
		t.Fatalf("rotate on the first call of a saved-join turn: %v", err)
	}
	successor := f.taskThread(t, first.ExecutionID)
	if successor == source {
		t.Fatal("the header still names the source thread")
	}
	if got := f.scalar(t,
		`SELECT COALESCE(previous_thread_id, '') || '|' || kind FROM threads WHERE id = ?`, successor); got != source+"|compact" {
		t.Fatalf("successor = %s, want a compact boundary linked to %s", got, source)
	}
	if got := f.scalar(t,
		`SELECT json_extract(payload, '$.content_blocks[0].user_input_text.text') || '|' || is_summary
		 FROM thread_messages WHERE thread_id = ? AND is_summary = 1`, successor); got != "first call summary|1" {
		t.Fatalf("seeded row = %q, want the marked summary", got)
	}
	if got := f.scalar(t,
		`SELECT r.message_id FROM thread_context_refs r WHERE r.task_id = ? AND r.thread_id = ? ORDER BY r.position`,
		first.ExecutionID, successor); got != joinedRow {
		t.Fatalf("retained ref = %q, want the saved joined request row %q", got, joinedRow)
	}
}

// TestSubagentTaskRotationRetainsBoundJoinAfterEndRow: a joined request
// is saved before the interrupting turn's final answer, so the answer is
// the thread's newest stored row. Starting the continuation rebinds the
// request to the new run; its first-call rotation keeps that request,
// not the stale answer.
func TestSubagentTaskRotationRetainsBoundJoinAfterEndRow(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	first := f.start(t)
	parent := backend.SubagentTaskParent{AgentID: "a", ItemID: "item-2", InvocationID: "inv-2"}
	if err := f.svc.JoinSubagentTaskRun(ctx, first, parent, taskSubagent, "joined request"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if err := f.svc.EndSubagentTaskRun(ctx, first, "", []backend.ThreadMessageDraft{{
		RunID: first.RunID(), Message: payloadMessage(t, "first report"),
	}}); err != nil {
		t.Fatalf("end first run: %v", err)
	}
	if err := f.svc.HandOverSubagentTaskRuns(ctx, []backend.SubagentTask{first}); err != nil {
		t.Fatalf("hand over first run: %v", err)
	}
	next, err := f.svc.StartNextSubagentTaskTurn(ctx, first.ExecutionID, parent, taskSubagent, "joined request", []string{parent.InvocationID})
	if err != nil {
		t.Fatalf("start next turn: %v", err)
	}
	joinedRow := f.scalar(t,
		`SELECT id FROM thread_messages WHERE task_id = ? AND json_extract(payload, '$.extra.ava_parent_invocation') = ?`,
		first.ExecutionID, parent.InvocationID)
	if got := f.scalar(t, `SELECT thread_id FROM thread_messages WHERE id = ?`, joinedRow); got == "" {
		t.Fatal("joined request row missing")
	}
	if err := f.svc.RotateSubagentTaskThread(ctx, *next, "first call summary", backend.RetainCurrentRun); err != nil {
		t.Fatalf("rotate on the saved join turn: %v", err)
	}
	successor := f.taskThread(t, first.ExecutionID)
	if got := f.scalar(t,
		`SELECT r.message_id FROM thread_context_refs r WHERE r.task_id = ? AND r.thread_id = ? ORDER BY r.position`,
		first.ExecutionID, successor); got != joinedRow {
		t.Fatalf("retained ref = %q, want the joined request %q", got, joinedRow)
	}
}
