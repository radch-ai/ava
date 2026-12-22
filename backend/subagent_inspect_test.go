package backend_test

// The bounded inspection read: a parent agent reads a saved subagent
// task's own conversation through one shared tool. The read is
// owner-scoped, windowed backwards by an opaque cursor, and capped as
// one result. It never goes through the replay projection: a tool row
// is returned exactly as stored, elided or not.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
)

// inspect runs one read over the fixture's store.
func inspect(t *testing.T, f taskFixture, executionID string, window backend.SubagentTaskWindow) *backend.SubagentTaskInspection {
	t.Helper()
	out, err := f.svc.InspectSubagentTask(context.Background(), executionID, taskParent.AgentID, taskSubagent, window)
	if err != nil {
		t.Fatalf("inspect %q: %v", executionID, err)
	}
	return out
}

// appendAssistant commits one nonterminal assistant text row to the
// task's running run.
func appendAssistant(t *testing.T, f taskFixture, task backend.SubagentTask, text string) {
	t.Helper()
	if err := f.svc.AppendSubagentTaskMessages(context.Background(), task,
		[]backend.ThreadMessageDraft{{RunID: task.RunID(), Message: payloadMessage(t, text)}}); err != nil {
		t.Fatalf("append assistant row: %v", err)
	}
}

// appendUserRow commits one nonterminal user text row to the task's
// running run.
func appendUserRow(t *testing.T, f taskFixture, task backend.SubagentTask, text string) {
	t.Helper()
	if err := f.svc.AppendSubagentTaskMessages(context.Background(), task,
		[]backend.ThreadMessageDraft{{RunID: task.RunID(), Message: schema.UserAgenticMessage(text)}}); err != nil {
		t.Fatalf("append user row: %v", err)
	}
}

// finish commits the run's report and hands its outcome over.
func finish(t *testing.T, f taskFixture, task backend.SubagentTask, report string) {
	t.Helper()
	if err := f.svc.EndSubagentTaskRun(context.Background(), task, "",
		[]backend.ThreadMessageDraft{{RunID: task.RunID(), Message: payloadMessage(t, report)}}); err != nil {
		t.Fatalf("finish run: %v", err)
	}
	if err := f.svc.HandOverSubagentTaskRuns(context.Background(), []backend.SubagentTask{task}); err != nil {
		t.Fatalf("hand over run: %v", err)
	}
}

// twoRuns seeds a completed first run and a completed second run.
func twoTurns(t *testing.T, f taskFixture) (backend.SubagentTask, backend.SubagentTask) {
	t.Helper()
	first := f.start(t)
	finish(t, f, first, "first report")
	second, err := f.svc.ContinueSubagentTask(context.Background(), first.ExecutionID, taskParent,
		taskSubagent, "again")
	if err != nil {
		t.Fatalf("continue task: %v", err)
	}
	finish(t, f, *second, "second report")
	return first, *second
}

func entryContents(in *backend.SubagentTaskInspection) []string {
	out := make([]string, 0, len(in.Entries))
	for _, e := range in.Entries {
		out = append(out, e.Content)
	}
	return out
}

// The default read is the latest window in order, never the whole
// transcript, and every entry names its run's recorded status.
func TestInspectSubagentTaskReturnsLatestWindow(t *testing.T) {
	f := newTaskFixture(t)
	twoTurns(t, f)

	out := inspect(t, f, "exec-fixture", backend.SubagentTaskWindow{Limit: 2})
	if got, want := strings.Join(entryContents(out), "|"), "again|second report"; got != want {
		t.Fatalf("entries = %q, want %q", got, want)
	}
	if out.Cursor == "" {
		t.Fatal("a partial window carries no cursor: the earlier entries are unreachable")
	}
	if out.Latest.Status != "completed" || out.Latest.Report != "second report" {
		t.Errorf("latest = %+v, want the newest run's status and report", out.Latest)
	}
	for _, e := range out.Entries {
		if e.Run != 2 || e.Status != "completed" {
			t.Errorf("entry %+v, want run 2 completed", e)
		}
	}
}

// The cursor walks backwards: one window per call, no overlap, no gap.
func TestInspectSubagentTaskCursorWalksBackwards(t *testing.T) {
	f := newTaskFixture(t)
	twoTurns(t, f)

	page := inspect(t, f, "exec-fixture", backend.SubagentTaskWindow{Limit: 2})
	seen := append([]string(nil), entryContents(page)...)
	for page.Cursor != "" {
		page = inspect(t, f, "exec-fixture", backend.SubagentTaskWindow{Cursor: page.Cursor, Limit: 2})
		seen = append(entryContents(page), seen...)
	}
	if got, want := strings.Join(seen, "|"), "compare providers|first report|again|second report"; got != want {
		t.Fatalf("paged entries = %q, want %q: the whole task once, in order", got, want)
	}
}

// A cursor names a row of one task: another task's cursor is refused.
func TestInspectSubagentTaskRejectsForeignCursor(t *testing.T) {
	f := newTaskFixture(t)
	twoTurns(t, f)
	other, err := f.svc.StartSubagentTask(context.Background(), "exec-other", taskParent, taskSubagent, "other")
	if err != nil {
		t.Fatalf("start other task: %v", err)
	}
	appendAssistant(t, f, *other, "other report")
	finish(t, f, *other, "other report")

	foreign := inspect(t, f, "exec-other", backend.SubagentTaskWindow{Limit: 1})
	if foreign.Cursor == "" {
		t.Fatal("the other task's window carried no cursor")
	}
	_, err = f.svc.InspectSubagentTask(context.Background(), "exec-fixture", taskParent.AgentID,
		taskSubagent, backend.SubagentTaskWindow{Cursor: foreign.Cursor})
	if !errors.Is(err, backend.ErrInvalidCursor) {
		t.Fatalf("foreign cursor err = %v, want invalid cursor", err)
	}
}

// A cursor whose row is gone is refused, never resolved to a neighbour.
func TestInspectSubagentTaskRejectsVanishedCursor(t *testing.T) {
	f := newTaskFixture(t)
	twoTurns(t, f)
	page := inspect(t, f, "exec-fixture", backend.SubagentTaskWindow{Limit: 1})
	if page.Cursor == "" {
		t.Fatal("no cursor to invalidate")
	}
	// Delete only the cursor's own row and keep its neighbours, so an
	// implementation that resolved a missing anchor to a neighbour would
	// be visible.
	if _, err := f.sqlDB.Exec(
		`DELETE FROM thread_messages WHERE task_id = ?
		   AND json_extract(payload, '$.content_blocks[0].assistant_gen_text.text') = ?`,
		"exec-fixture", "second report"); err != nil {
		t.Fatalf("delete row: %v", err)
	}
	var remaining int
	if err := f.sqlDB.QueryRow(`SELECT COUNT(*) FROM thread_messages WHERE task_id = ?`,
		"exec-fixture").Scan(&remaining); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if remaining == 0 {
		t.Fatal("the neighbour rows are gone: this test proves nothing")
	}
	_, err := f.svc.InspectSubagentTask(context.Background(), "exec-fixture", taskParent.AgentID,
		taskSubagent, backend.SubagentTaskWindow{Cursor: page.Cursor})
	if !errors.Is(err, backend.ErrInvalidCursor) {
		t.Fatalf("vanished cursor err = %v, want invalid cursor", err)
	}
}

// A cursor issued before a continuation stays valid: appended rows sort
// after it, so it still names the same entry and the same preceding
// window.
func TestInspectSubagentTaskCursorSurvivesAnAppendedTurn(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	twoTurns(t, f)

	page := inspect(t, f, "exec-fixture", backend.SubagentTaskWindow{Limit: 1})
	if page.Cursor == "" {
		t.Fatal("a partial window carried no cursor")
	}
	before := inspect(t, f, "exec-fixture", backend.SubagentTaskWindow{Cursor: page.Cursor, Limit: 10})

	next, err := f.svc.ContinueSubagentTask(ctx, "exec-fixture", taskParent, taskSubagent, "third")
	if err != nil {
		t.Fatalf("continue task: %v", err)
	}
	finish(t, f, *next, "third report")

	after := inspect(t, f, "exec-fixture", backend.SubagentTaskWindow{Cursor: page.Cursor, Limit: 10})
	if got, want := strings.Join(entryContents(after), "|"), strings.Join(entryContents(before), "|"); got != want {
		t.Fatalf("page after the appended run = %q, want %q", got, want)
	}
}

// An unknown id and a foreign caller are the same not-found outcome:
// the caller learns nothing about a task it does not own.
func TestInspectSubagentTaskRejectsForeignCaller(t *testing.T) {
	f := newTaskFixture(t)
	f.start(t)
	ctx := context.Background()

	_, foreign := f.svc.InspectSubagentTask(ctx, "exec-fixture", "b", taskSubagent, backend.SubagentTaskWindow{})
	_, wrongTarget := f.svc.InspectSubagentTask(ctx, "exec-fixture", taskParent.AgentID, "researcher", backend.SubagentTaskWindow{})
	if foreign == nil || wrongTarget == nil {
		t.Fatalf("foreign err = %v, wrong-target err = %v, want both refused", foreign, wrongTarget)
	}
	if foreign.Error() != wrongTarget.Error() {
		t.Errorf("foreign err %q, wrong-target err %q: the two must be indistinguishable", foreign, wrongTarget)
	}
	if !strings.Contains(foreign.Error(), "not found") {
		t.Errorf("err = %q, want not-found", foreign)
	}
	// An unknown id is refused the same way, naming only the caller's own
	// input.
	_, unknown := f.svc.InspectSubagentTask(ctx, "missing", taskParent.AgentID, taskSubagent, backend.SubagentTaskWindow{})
	if unknown == nil || !strings.Contains(unknown.Error(), "not found") {
		t.Fatalf("unknown err = %v, want not-found", unknown)
	}
}

// The model's limit never exceeds the server cap.
func TestInspectSubagentTaskClampsLimit(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	drafts := make([]backend.ThreadMessageDraft, 0, 60)
	for i := range 60 {
		drafts = append(drafts, backend.ThreadMessageDraft{
			RunID: task.RunID(), Message: payloadMessage(t, fmt.Sprintf("row %02d", i)),
		})
	}
	if err := f.svc.AppendSubagentTaskMessages(context.Background(), task, drafts); err != nil {
		t.Fatalf("append rows: %v", err)
	}
	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{Limit: 10_000})
	if got := len(out.Entries); got != backend.MaxInspectEntries {
		t.Fatalf("entries = %d, want the server cap %d", got, backend.MaxInspectEntries)
	}
	// A cursorless read is the small server default, never the whole
	// transcript.
	defaultOut := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{})
	if got := len(defaultOut.Entries); got != backend.DefaultInspectEntries {
		t.Fatalf("default window = %d entries, want %d", got, backend.DefaultInspectEntries)
	}
}

// Many entries that fit individually but not together are reduced to
// the newest that fit, with a marker and a cursor to the rest.
func TestInspectSubagentTaskCapsWholeWindow(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	big := strings.Repeat("x", 1_000)
	for i := range 40 {
		appendAssistant(t, f, task, fmt.Sprintf("%02d %s", i, big))
	}
	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{Limit: 40})
	if len(out.Entries) >= 40 {
		t.Fatalf("entries = %d, want fewer than requested under the result cap", len(out.Entries))
	}
	if len(out.Entries) == 0 {
		t.Fatal("the whole window was dropped")
	}
	if !out.Truncated {
		t.Error("a reduced window carries no truncation marker")
	}
	if out.Cursor == "" || !strings.HasPrefix(out.Entries[len(out.Entries)-1].Content, "39 ") {
		t.Errorf("window = %d entries ending %q, want the newest entries and a cursor to the rest",
			len(out.Entries), out.Entries[len(out.Entries)-1].Content[:3])
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if len(encoded) > backend.MaxInspectBytes {
		t.Fatalf("result = %d bytes, want at most MaxInspectBytes (%d)", len(encoded), backend.MaxInspectBytes)
	}
}

// One oversized entry is truncated in the window; its stored row is
// untouched.
func TestInspectSubagentTaskTruncatesOversizedEntry(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	long := strings.Repeat("y", 10_000)
	appendAssistant(t, f, task, long)

	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{MaxChars: 100})
	entry := out.Entries[len(out.Entries)-1]
	if !entry.Truncated {
		t.Fatal("the oversized entry is not marked truncated")
	}
	if got := utf8.RuneCountInString(entry.Content); got != 100 || !strings.HasSuffix(entry.Content, backend.InspectTruncationMarker) {
		t.Fatalf("entry = %d characters, want exactly max_chars (100) with the marker", got)
	}
	var stored int
	if err := f.sqlDB.QueryRow(
		`SELECT length(json_extract(payload, '$.content_blocks[0].assistant_gen_text.text'))
		 FROM thread_messages
		 WHERE task_id = ? AND json_extract(payload, '$.content_blocks[0].assistant_gen_text.text') LIKE 'yyy%'`,
		task.ExecutionID).Scan(&stored); err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	if stored != len(long) {
		t.Errorf("stored text = %d bytes, want the full %d: the read must not rewrite it", stored, len(long))
	}
}

// An oversized saved report is truncated with its own marker; there is
// no full-report mode.
func TestInspectSubagentTaskTruncatesOversizedReport(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	report := strings.Repeat("z", 10_000)
	finish(t, f, task, report)

	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{MaxChars: 100})
	if !out.TruncatedReport {
		t.Fatal("the oversized report is not marked truncated")
	}
	if got := utf8.RuneCountInString(out.Latest.Report); got != 100 || !strings.HasSuffix(out.Latest.Report, backend.InspectTruncationMarker) {
		t.Fatalf("report = %d characters, want exactly max_chars (100) with the marker", got)
	}
}

// A failure reason is diagnostic text like the report: it rides the same
// per-text budget instead of escaping it.
func TestInspectSubagentTaskTruncatesReason(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	reason := strings.Repeat("r", 10_000)
	if err := f.svc.EndSubagentTaskRun(context.Background(), task, reason, nil); err != nil {
		t.Fatalf("end run: %v", err)
	}
	if err := f.svc.HandOverSubagentTaskRuns(context.Background(), []backend.SubagentTask{task}); err != nil {
		t.Fatalf("hand over run: %v", err)
	}

	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{MaxChars: 100})
	if got := utf8.RuneCountInString(out.Latest.Reason); got != 100 || !strings.HasSuffix(out.Latest.Reason, backend.InspectTruncationMarker) {
		t.Fatalf("reason = %d characters, want exactly max_chars (100) with the marker", got)
	}
}

// The total cap holds for the floor case — one entry plus the saved
// report at the caller's maximum text budget: the read shrinks the
// per-text budget rather than let the result pass the cap (or trip the
// 64 KiB delivery denial, which would drop the window entirely).
func TestInspectSubagentTaskFitsResultCap(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	// Markup-dense text: JSON escaping makes it several times its raw
	// size, which is what pushes a maximal window over the cap.
	long := strings.Repeat("<b>w</b>", 1_600)
	finish(t, f, task, long)

	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{
		Limit: 1, MaxChars: backend.MaxInspectChars,
	})
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if len(encoded) > backend.MaxInspectBytes {
		t.Fatalf("result = %d bytes, want at most MaxInspectBytes (%d)", len(encoded), backend.MaxInspectBytes)
	}
	if len(out.Entries) != 1 {
		t.Fatalf("entries = %d, want the newest entry kept", len(out.Entries))
	}
	if !out.Truncated || !out.TruncatedReport {
		t.Errorf("truncated = %v, truncated_report = %v, want both marked", out.Truncated, out.TruncatedReport)
	}
}

// max_chars is a character budget: a multi-byte message keeps the same
// number of characters as an ASCII one, cut on a rune boundary.
func TestInspectSubagentTaskCutsCharactersNotBytes(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	appendAssistant(t, f, task, strings.Repeat("実", 300))

	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{MaxChars: 100})
	entry := out.Entries[len(out.Entries)-1]
	if got := utf8.RuneCountInString(entry.Content); got != 100 {
		t.Fatalf("content = %d characters, want exactly 100", got)
	}
	if !utf8.ValidString(entry.Content) {
		t.Fatal("the cut split a multi-byte character")
	}
}

// A caller-supplied max_chars never exceeds the server ceiling.
func TestInspectSubagentTaskClampsMaxChars(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	appendAssistant(t, f, task, strings.Repeat("y", 10_000))

	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{MaxChars: 1_000_000})
	entry := out.Entries[len(out.Entries)-1]
	if got := utf8.RuneCountInString(entry.Content); got != backend.MaxInspectChars {
		t.Fatalf("content = %d characters, want the server cap %d", got, backend.MaxInspectChars)
	}
}

// A rotation never moves rows: the read spans the whole chain, the
// summary is an entry of its own, and a referenced row appears once.
func TestInspectSubagentTaskSpansRotatedChain(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		groupDraft(t, task.RunID(), "looking", callSpec{ID: "call-1", Name: "ddg", Args: `{"q":"x"}`}),
	}); err != nil {
		t.Fatalf("append call group: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-a", "call-1", "ddg", `{"q":"x"}`); err != nil {
		t.Fatalf("tool start: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "inv-a", `["result"]`, nil); err != nil {
		t.Fatalf("tool finish: %v", err)
	}
	if err := f.svc.RotateSubagentTaskThread(ctx, task, "rolling summary", backend.RetainLatestBatch); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	appendAssistant(t, f, task, "after rotation")
	finish(t, f, task, "final")

	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{Limit: 50})
	var summary, toolRows int
	for _, e := range out.Entries {
		if e.Kind == "summary" && e.Content == "rolling summary" {
			summary++
		}
		if e.Kind == "tool" {
			toolRows++
			if e.ToolName != "ddg" || e.Result != `["result"]` {
				t.Errorf("tool entry = %+v, want the recorded call", e)
			}
		}
	}
	if summary != 1 {
		t.Errorf("summary entries = %d, want exactly 1", summary)
	}
	if toolRows != 1 {
		t.Errorf("tool entries = %d, want exactly 1 (a referenced row is read once)", toolRows)
	}
	if got := strings.Join(entryContents(out), "|"); !strings.Contains(got, "after rotation") ||
		!strings.Contains(got, "rolling summary") {
		t.Errorf("entries = %q, want the pre- and post-rotation rows", got)
	}
}

// Elision is a replay-time substitution; a direct read returns the
// stored result and never a read_tool_output reference.
func TestInspectSubagentTaskReturnsStoredToolOutput(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		groupDraft(t, task.RunID(), "looking", callSpec{ID: "call-1", Name: "ddg", Args: `{"q":"x"}`}),
	}); err != nil {
		t.Fatalf("append call group: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-a", "call-1", "ddg", `{"q":"x"}`); err != nil {
		t.Fatalf("tool start: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "inv-a", `["stored result"]`, nil); err != nil {
		t.Fatalf("tool finish: %v", err)
	}
	// Mark the row elided exactly as /shake would.
	if _, err := f.sqlDB.Exec(`UPDATE thread_messages SET elided = 1 WHERE task_id = ? AND function_tool_result_call_id IS NOT NULL`,
		task.ExecutionID); err != nil {
		t.Fatalf("elide row: %v", err)
	}

	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{})
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(encoded), "read_tool_output") || strings.Contains(string(encoded), "[elided tool output") {
		t.Fatalf("read emitted an elision placeholder: %s", encoded)
	}
	var found bool
	for _, e := range out.Entries {
		if e.Kind == "tool" {
			found = true
			if e.Result != `["stored result"]` {
				t.Errorf("tool result = %q, want the stored text", e.Result)
			}
		}
	}
	if !found {
		t.Fatal("no tool entry in the window")
	}
}

// Each tool entry carries the name, arguments, and result the parent
// needs to judge the call.
func TestInspectSubagentTaskShowsToolNameArgsAndResult(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		groupDraft(t, task.RunID(), "", callSpec{ID: "call-1", Name: "ddg", Args: `{"q":"providers"}`}),
	}); err != nil {
		t.Fatalf("append call group: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-a", "call-1", "ddg", `{"q":"providers"}`); err != nil {
		t.Fatalf("tool start: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "inv-a", `["found"]`, nil); err != nil {
		t.Fatalf("tool finish: %v", err)
	}
	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{})
	if len(out.Entries) == 0 {
		t.Fatal("no entries")
	}
	entry := out.Entries[len(out.Entries)-1]
	if entry.Kind != "tool" || entry.ToolName != "ddg" || !strings.Contains(entry.Args, "providers") || entry.Result != `["found"]` {
		t.Fatalf("entry = %+v, want name, args, and result", entry)
	}
	if entry.Unconfirmed {
		t.Fatal("a settled call was reported as unconfirmed")
	}
}

// The tool name is model-authored too: the same inspect cap bounds it
// and marks the entry truncated.
func TestInspectSubagentTaskTruncatesToolName(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	longName := strings.Repeat("named-tool-", 40)
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		groupDraft(t, task.RunID(), "", callSpec{ID: "call-1", Name: longName, Args: `{}`}),
	}); err != nil {
		t.Fatalf("append call group: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-a", "call-1", longName, `{}`); err != nil {
		t.Fatalf("tool start: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "inv-a", `"ok"`, nil); err != nil {
		t.Fatalf("tool finish: %v", err)
	}
	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{MaxChars: 100})
	entry := out.Entries[len(out.Entries)-1]
	if entry.Kind != "tool" || !entry.Truncated {
		t.Fatalf("entry = %+v, want truncated tool entry", entry)
	}
	if got := utf8.RuneCountInString(entry.ToolName); got != 100 {
		t.Fatalf("tool name length = %d, want exactly max_chars (100)", got)
	}
	if !strings.HasSuffix(entry.ToolName, backend.InspectTruncationMarker) {
		t.Fatalf("tool name = %q, want truncation marker", entry.ToolName)
	}
}

// A dispatched call whose outcome was never recorded keeps its intent
// row: the parent sees the call with no result, marked unconfirmed —
// never as success and never as proof the tool did not run.
func TestInspectSubagentTaskReportsUnconfirmedToolCall(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-a", "call-1", "send_email", `{"to":"a@b"}`); err != nil {
		t.Fatalf("tool start: %v", err)
	}
	if err := f.svc.StopSubagentTaskRun(ctx, task, "parent stopped"); err != nil {
		t.Fatalf("stop run: %v", err)
	}
	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{})
	last := out.Entries[len(out.Entries)-1]
	if !last.Unconfirmed || last.Kind != "tool" || last.ToolName != "send_email" ||
		!strings.Contains(last.Args, "a@b") || last.Result != "" || last.Error != "" ||
		last.Status != "stopped" || last.Run != 1 {
		t.Fatalf("entry = %+v, want the unconfirmed send_email call", last)
	}
}

// A provider may reuse a call id on a later tool turn. An outcome
// settles only the invocation that produced it; a later same-id intent
// with no recorded outcome still surfaces as unconfirmed.
func TestInspectSubagentTaskKeepsLaterRepeatedCallIDUnconfirmed(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		groupDraft(t, task.RunID(), "", callSpec{ID: "call-1", Name: "first_tool", Args: `{"q":"first"}`}),
	}); err != nil {
		t.Fatalf("append first call group: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-1", "call-1", "first_tool", `{"q":"first"}`); err != nil {
		t.Fatalf("first tool start: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "inv-1", `["first result"]`, nil); err != nil {
		t.Fatalf("first tool finish: %v", err)
	}
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		groupDraft(t, task.RunID(), "", callSpec{ID: "call-1", Name: "second_tool", Args: `{"q":"second"}`}),
	}); err != nil {
		t.Fatalf("append second call group: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-2", "call-1", "second_tool", `{"q":"second"}`); err != nil {
		t.Fatalf("second tool start: %v", err)
	}
	if err := f.svc.StopSubagentTaskRun(ctx, task, "parent stopped"); err != nil {
		t.Fatalf("stop run: %v", err)
	}

	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{Limit: 50})
	var tools []backend.SubagentTaskEntry
	for _, entry := range out.Entries {
		if entry.Kind == "tool" {
			tools = append(tools, entry)
		}
	}
	if len(tools) != 2 {
		t.Fatalf("tool entries = %+v, want both dispatches", tools)
	}
	if tools[0].Unconfirmed || tools[0].ToolName != "first_tool" || tools[0].Result != `["first result"]` {
		t.Fatalf("first tool entry = %+v, want the settled first dispatch", tools[0])
	}
	if !tools[1].Unconfirmed || tools[1].ToolName != "second_tool" ||
		!strings.Contains(tools[1].Args, "second") || tools[1].Result != "" {
		t.Fatalf("second tool entry = %+v, want the unconfirmed later dispatch with the reused call id", tools[1])
	}
}

// One code path builds every window: paging backward from the
// cursorless window reaches every entry exactly once, in order, and
// terminates at the task's first entry.
func TestInspectSubagentTaskPagesBackwardWithoutGap(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	for i := range 5 {
		appendUserRow(t, f, task, fmt.Sprintf("row %d", i))
	}
	finish(t, f, task, "report")

	all := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{Limit: 50})
	want := make([]string, 0, len(all.Entries))
	for _, e := range all.Entries {
		want = append(want, e.Kind+":"+e.Content)
	}
	var got []string
	cursor := ""
	for steps := 0; ; steps++ {
		if steps > len(want)+2 {
			t.Fatal("backward walk did not terminate")
		}
		window := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{Cursor: cursor, Limit: 2})
		part := make([]string, 0, len(window.Entries))
		for _, e := range window.Entries {
			part = append(part, e.Kind+":"+e.Content)
		}
		got = append(part, got...)
		if window.Cursor == "" {
			break
		}
		cursor = window.Cursor
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("walked entries = %q, want %q", got, want)
	}
}

// A settled tool call split across a cursor boundary (its outcome on the
// newer page, its intent older than the cursor) stays one settled entry:
// the older page never emits the intent again as unconfirmed.
func TestInspectSubagentTaskDoesNotDuplicateSettledToolAcrossPages(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	task := f.start(t)
	appendUserRow(t, f, task, "before the call")
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		groupDraft(t, task.RunID(), "", callSpec{ID: "call-1", Name: "ddg", Args: `{"q":"providers"}`}),
	}); err != nil {
		t.Fatalf("append call group: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, task, "inv-a", "call-1", "ddg", `{"q":"providers"}`); err != nil {
		t.Fatalf("tool start: %v", err)
	}
	if err := f.svc.RecordSubagentTaskToolFinished(ctx, task, "inv-a", `["found"]`, nil); err != nil {
		t.Fatalf("tool finish: %v", err)
	}
	finish(t, f, task, "done")

	all := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{Limit: 50})
	var walked []backend.SubagentTaskEntry
	cursor := ""
	for steps := 0; ; steps++ {
		if steps > 10 {
			t.Fatal("backward walk did not terminate")
		}
		window := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{Cursor: cursor, Limit: 2})
		walked = append(append([]backend.SubagentTaskEntry(nil), window.Entries...), walked...)
		if window.Cursor == "" {
			break
		}
		cursor = window.Cursor
	}
	if len(walked) != len(all.Entries) {
		t.Fatalf("walked %d entries, want %d: %+v", len(walked), len(all.Entries), walked)
	}
	for i := range all.Entries {
		if walked[i] != all.Entries[i] {
			t.Fatalf("entry %d = %+v, want %+v", i, walked[i], all.Entries[i])
		}
	}
	toolEntries := 0
	for _, entry := range walked {
		if entry.Kind != "tool" {
			continue
		}
		toolEntries++
		if entry.Unconfirmed {
			t.Fatalf("settled tool call reported as unconfirmed: %+v", entry)
		}
		if entry.ToolName != "ddg" || entry.Result != `["found"]` {
			t.Fatalf("tool entry = %+v, want the settled call", entry)
		}
	}
	if toolEntries != 1 {
		t.Fatalf("tool entries = %d, want exactly 1", toolEntries)
	}
}

// Threads hold conversation only: no instruction, model, or tool
// inventory is in them, so the read cannot return any.
func TestInspectSubagentTaskReturnsNoConfiguration(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	finish(t, f, task, "done")
	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{})
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, forbidden := range []string{taskInstruction, "ddg"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Errorf("result contains %q: the read returned configuration", forbidden)
		}
	}
}

// A contentless assistant row is a call-group carrier, not an entry: its
// tool entries come from the outcome rows.
func TestInspectSubagentTaskSkipsEmptyCarrierRows(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	ctx := context.Background()
	if err := f.svc.AppendSubagentTaskMessages(ctx, task, []backend.ThreadMessageDraft{
		groupDraft(t, task.RunID(), "", callSpec{ID: "call-1", Name: "ddg", Args: "{}"}),
	}); err != nil {
		t.Fatalf("append carrier: %v", err)
	}
	finish(t, f, task, "done")

	out := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{})
	for _, entry := range out.Entries {
		if entry.Kind == "assistant" && entry.Content == "" {
			t.Fatalf("empty carrier row became an entry: %+v", entry)
		}
	}
	if len(out.Entries) == 0 {
		t.Fatal("no entries")
	}
}

// fakeInspectSource stands in for the task store in tool tests.
type fakeInspectSource struct {
	subagentID string
	inspection *backend.SubagentTaskInspection
	inspectErr error
	window     backend.SubagentTaskWindow
	called     bool
}

func (f *fakeInspectSource) GetSubagentTaskOwner(context.Context, string, string) (string, error) {
	return f.subagentID, nil
}

func (f *fakeInspectSource) InspectSubagentTask(_ context.Context, _, _, _ string, window backend.SubagentTaskWindow) (*backend.SubagentTaskInspection, error) {
	f.called = true
	f.window = window
	return f.inspection, f.inspectErr
}

func runReadTool(t *testing.T, impl tool.InvokableTool, args string) string {
	t.Helper()
	out, err := impl.InvokableRun(context.Background(), args)
	if err != nil {
		t.Fatalf("read tool returned a run error: %v", err)
	}
	return out
}

func runReadToolErr(t *testing.T, impl tool.InvokableTool, args string) error {
	t.Helper()
	out, err := impl.InvokableRun(context.Background(), args)
	if err == nil {
		t.Fatalf("read tool returned result %q, want an error", out)
	}
	return err
}

// fakeLiveness stands in for the registry in tool tests.
type fakeLiveness struct {
	tasks   []backend.LiveTask
	running bool
	pending bool
}

func (f *fakeLiveness) LiveTasks(string) []backend.LiveTask { return f.tasks }
func (f *fakeLiveness) TaskState(string) (bool, bool)       { return f.running, f.pending }

func TestReadExecutionToolWithoutIDListsLiveAndUndelivered(t *testing.T) {
	src := &fakeInspectSource{subagentID: "librarian"}
	live := &fakeLiveness{tasks: []backend.LiveTask{
		{ExecutionID: "exec-1", Subagent: "librarian", SubagentID: "librarian", Running: true},
		{ExecutionID: "exec-2", Subagent: "librarian", SubagentID: "librarian", Running: false},
	}}
	impl := backend.NewReadExecutionTool(src, live, "a", []string{"librarian"})
	if got, want := runReadTool(t, impl, `{}`),
		`{"tasks":[{"execution_id":"exec-1","subagent":"librarian","running":true},{"execution_id":"exec-2","subagent":"librarian","running":false}]}`; got != want {
		t.Fatalf("result = %s, want %s", got, want)
	}
	if src.called {
		t.Fatal("the list read consulted the task store")
	}
}

// The no-id list answers under the same enabled-subagent boundary as a
// by-id read: a task whose subagent is not enabled in this turn's
// registered toolset is left out, never named.
func TestReadExecutionToolWithoutIDScopesToEnabledSubagents(t *testing.T) {
	src := &fakeInspectSource{subagentID: "librarian"}
	live := &fakeLiveness{tasks: []backend.LiveTask{
		{ExecutionID: "exec-1", Subagent: "librarian", SubagentID: "librarian", Running: true},
		{ExecutionID: "exec-2", Subagent: "disabled", SubagentID: "disabled-sub", Running: true},
	}}
	impl := backend.NewReadExecutionTool(src, live, "a", []string{"librarian"})
	if got, want := runReadTool(t, impl, `{}`),
		`{"tasks":[{"execution_id":"exec-1","subagent":"librarian","running":true}]}`; got != want {
		t.Fatalf("result = %s, want %s", got, want)
	}

	// Only a disabled task live: the list is empty, not an error.
	impl = backend.NewReadExecutionTool(src, live, "a", []string{"other"})
	if got, want := runReadTool(t, impl, `{}`), `{"tasks":[]}`; got != want {
		t.Fatalf("disabled-only result = %s, want %s", got, want)
	}
}

func TestReadExecutionToolAnswersMalformedArguments(t *testing.T) {
	src := &fakeInspectSource{subagentID: "librarian"}
	impl := backend.NewReadExecutionTool(src, &fakeLiveness{}, "a", []string{"librarian"})
	for _, args := range []string{`{`, `null`, `[]`, `"x"`} {
		err := runReadToolErr(t, impl, args)
		if !strings.HasPrefix(err.Error(), "read_subagent_execution: decode arguments:") {
			t.Fatalf("args = %s err = %q, want the decode prefix", args, err)
		}
	}
	err := runReadToolErr(t, impl, fmt.Sprintf(`{"execution_id":%q}`, strings.Repeat("x", 257)))
	require.Error(t, err)
	require.Contains(t, err.Error(), "execution_id exceeds 256 bytes")
	err = runReadToolErr(t, impl, fmt.Sprintf(`{"execution_id":"exec-1","cursor":%q}`, strings.Repeat("A", 513)))
	require.Error(t, err)
	require.Contains(t, err.Error(), "cursor exceeds 512 bytes")
}

func TestInspectSubagentTaskRejectsOversizedCursor(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	_, err := f.svc.InspectSubagentTask(context.Background(), task.ExecutionID, "a", taskSubagent,
		backend.SubagentTaskWindow{Cursor: strings.Repeat("A", 513)})
	if !errors.Is(err, backend.ErrInvalidCursor) {
		t.Fatalf("oversized cursor err = %v, want ErrInvalidCursor", err)
	}
}

// A valid call returns the window JSON the inspection produced.
func TestReadExecutionToolReturnsInspectionJSON(t *testing.T) {
	src := &fakeInspectSource{
		subagentID: "librarian",
		inspection: &backend.SubagentTaskInspection{
			Entries: []backend.SubagentTaskEntry{{Run: 1, Kind: "assistant", Content: "done"}},
			Latest:  backend.SubagentTaskLatest{Status: "completed", Report: "done"},
		},
	}
	impl := backend.NewReadExecutionTool(src, &fakeLiveness{}, "a", []string{"librarian"})
	got := runReadTool(t, impl, `{"execution_id":"exec-1","limit":7,"max_chars":90}`)
	var out backend.SubagentTaskInspection
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("result is not JSON: %v (%q)", err, got)
	}
	if len(out.Entries) != 1 || out.Entries[0].Content != "done" || out.Latest.Status != "completed" {
		t.Fatalf("result = %+v, want the inspection", out)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(got), &raw); err != nil {
		t.Fatalf("result is not JSON: %v", err)
	}
	if running, ok := raw["running"]; !ok || running != false {
		t.Errorf("result = %s, want running false present", got)
	}
	if src.window.Limit != 7 || src.window.MaxChars != 90 {
		t.Errorf("window = %+v, want the decoded arguments", src.window)
	}
}

func TestReadExecutionToolReportsRunningAndPendingReport(t *testing.T) {
	src := &fakeInspectSource{subagentID: "librarian", inspection: &backend.SubagentTaskInspection{}}

	running := backend.NewReadExecutionTool(src, &fakeLiveness{running: true}, "a", []string{"librarian"})
	var raw map[string]any
	if err := json.Unmarshal([]byte(runReadTool(t, running, `{"execution_id":"exec-1"}`)), &raw); err != nil {
		t.Fatalf("result is not JSON: %v", err)
	}
	if raw["running"] != true {
		t.Errorf("running result = %v, want running true", raw)
	}

	pending := backend.NewReadExecutionTool(src, &fakeLiveness{pending: true}, "a", []string{"librarian"})
	raw = nil
	if err := json.Unmarshal([]byte(runReadTool(t, pending, `{"execution_id":"exec-1"}`)), &raw); err != nil {
		t.Fatalf("result is not JSON: %v", err)
	}
	if raw["running"] != false || raw["report_pending"] != true {
		t.Errorf("pending result = %v, want running false and report_pending true", raw)
	}
}

// A task whose subagent is not enabled in this run is indistinguishable
// from an unknown task. Both sides run the real service, so the
// equality does not depend on a copied message.
func TestReadExecutionToolRejectsDisabledSubagent(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	disabled := backend.NewReadExecutionTool(f.svc, &fakeLiveness{}, taskParent.AgentID, []string{"other"})
	unknown := backend.NewReadExecutionTool(f.svc, &fakeLiveness{}, taskParent.AgentID, []string{taskSubagent})

	gotDisabled := runReadToolErr(t, disabled, fmt.Sprintf(`{"execution_id":%q}`, task.ExecutionID)).Error()
	gotUnknown := runReadToolErr(t, unknown, `{"execution_id":"missing"}`).Error()

	// The two calls carry different ids, so the messages differ only in
	// the caller's own input; nothing else may distinguish them.
	normalize := func(text, id string) string { return strings.ReplaceAll(text, id, "<execution-id>") }
	if a, b := normalize(gotDisabled, task.ExecutionID), normalize(gotUnknown, "missing"); a != b {
		t.Fatalf("disabled = %q, unknown = %q: the two must differ only by the caller's id", gotDisabled, gotUnknown)
	}
	if !strings.Contains(gotDisabled, "not found") {
		t.Fatalf("result = %q, want not-found", gotDisabled)
	}
}

// An inspection failure — an invalid cursor, a store error — is the
// tool's own error, never a JSON result.
func TestReadExecutionToolAnswersInspectFailure(t *testing.T) {
	src := &fakeInspectSource{subagentID: "librarian", inspectErr: backend.ErrInvalidCursor}
	impl := backend.NewReadExecutionTool(src, &fakeLiveness{}, "a", []string{"librarian"})
	err := runReadToolErr(t, impl, `{"execution_id":"exec-1","cursor":"bad"}`)
	if got, want := err.Error(), "read_subagent_execution: invalid cursor"; got != want {
		t.Fatalf("err = %q, want %q", got, want)
	}
}

// The parent is told when to look and that continuation needs only the
// id, never the child's history resent.
func TestReadExecutionToolDescribesInspectionUse(t *testing.T) {
	info, err := backend.NewReadExecutionTool(&fakeInspectSource{}, &fakeLiveness{}, "a", []string{"librarian"}).Info(context.Background())
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	if info.Desc != backend.ReadExecutionDescription {
		t.Fatalf("description = %q, want the pinned text", info.Desc)
	}
	if info.ParamsOneOf == nil {
		t.Fatal("no parameter schema")
	}
	sc, err := info.ToJSONSchema()
	if err != nil {
		t.Fatalf("params schema: %v", err)
	}
	if _, ok := sc.Properties.Get("execution_id"); !ok {
		t.Fatal("execution_id parameter missing")
	}
	for _, req := range sc.Required {
		if req == "execution_id" {
			t.Fatal("execution_id is required")
		}
	}
}

// Without an enabled set the tool admits nothing and never consults the
// store, whatever it would answer.
func TestReadExecutionToolEmptyEnabledSetAdmitsNothing(t *testing.T) {
	src := &fakeInspectSource{subagentID: "librarian", inspection: &backend.SubagentTaskInspection{}}
	impl := backend.NewReadExecutionTool(src, &fakeLiveness{}, "a", nil)
	if err := runReadToolErr(t, impl, `{"execution_id":"exec-1"}`); !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %q, want not-found", err)
	}
	if src.called {
		t.Fatal("the store was consulted after an empty enabled set")
	}
}

// An unconfirmed call surfaces at its own stamp: an older unconfirmed
// intent is not pushed to the window's tail by later turns.
func TestInspectSubagentTaskOrdersUnconfirmedIntentAtItsStamp(t *testing.T) {
	f := newTaskFixture(t)
	ctx := context.Background()
	first := f.start(t)
	if err := f.svc.RecordSubagentTaskToolStarted(ctx, first, "inv-late", "call-1", "send_email", `{"to":"a@b"}`); err != nil {
		t.Fatalf("tool start: %v", err)
	}
	if err := f.svc.StopSubagentTaskRun(ctx, first, "parent stopped"); err != nil {
		t.Fatalf("stop run: %v", err)
	}
	second, err := f.svc.ContinueSubagentTask(ctx, first.ExecutionID, taskParent, taskSubagent, "again")
	if err != nil {
		t.Fatalf("continue task: %v", err)
	}
	finish(t, f, *second, "second report")

	out := inspect(t, f, first.ExecutionID, backend.SubagentTaskWindow{Limit: 50})
	got := make([]string, 0, len(out.Entries))
	for _, e := range out.Entries {
		if e.Kind == "tool" {
			got = append(got, fmt.Sprintf("tool:%s:unconfirmed=%t:run=%d", e.ToolName, e.Unconfirmed, e.Run))
			continue
		}
		got = append(got, e.Kind+":"+e.Content)
	}
	want := []string{
		"user:compare providers",
		"tool:send_email:unconfirmed=true:run=1",
		"user:again",
		"assistant:second report",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("entries = %q, want %q", got, want)
	}
}

// The cursorless read is the newest window and shares one code path
// with a cursor's read: the cursor names the oldest returned entry, and
// passing it back returns the window just before that entry.
func TestInspectSubagentTaskCursorlessReadIsTheNewestWindow(t *testing.T) {
	f := newTaskFixture(t)
	task := f.start(t)
	for i := range 5 {
		appendUserRow(t, f, task, fmt.Sprintf("row %d", i))
	}
	finish(t, f, task, "report")

	page := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{Limit: 3})
	if got, want := strings.Join(entryContents(page), "|"), "row 3|row 4|report"; got != want {
		t.Fatalf("cursorless window = %q, want the newest three %q", got, want)
	}
	if page.Cursor == "" {
		t.Fatal("a partial window carries no cursor")
	}
	before := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{Cursor: page.Cursor, Limit: 10})
	if got, want := strings.Join(entryContents(before), "|"), "compare providers|row 0|row 1|row 2"; got != want {
		t.Fatalf("cursor window = %q, want %q", got, want)
	}
	if before.Cursor != "" {
		t.Fatal("the first window was reached: it carries no cursor")
	}
	all := inspect(t, f, task.ExecutionID, backend.SubagentTaskWindow{Limit: 10})
	if got, want := strings.Join(entryContents(all), "|"), strings.Join(append(entryContents(before), entryContents(page)...), "|"); got != want {
		t.Fatalf("full read = %q, want the two windows joined %q", got, want)
	}
	if all.Cursor != "" {
		t.Fatal("a read that reaches the first entry carries no cursor")
	}
}
