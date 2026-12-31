package schema_test

// Subagent task ownership: a task is the second conversation owner
// beside agents. Its thread, messages, and references are task-owned
// rows that never name an agent's rows (nor the reverse); the
// bookkeeping cascades with its parent agent or subagent configuration
// and survives parent queue-item pruning. Raw SQL — the schema rules
// are under test.

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// seedTask seeds the circular pair the way the sink does: the header
// first (its thread pointer is deferred), then the task's thread, in
// one transaction.
func seedTask(t *testing.T, sqlDB *sql.DB, agent, taskID, subagentID, threadID string) {
	t.Helper()
	tx, err := sqlDB.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO subagent_tasks (task_id, parent_agent_id, parent_item_id,
		                             parent_invocation_id, subagent_id,
		                             thread_id, created_ms)
		 VALUES (?, ?, 'item-1', 'inv-1', ?, ?, 1)`,
		taskID, agent, subagentID, threadID); err != nil {
		_ = tx.Rollback()
		t.Fatalf("insert task: %v", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO threads (id, task_id, created_at) VALUES (?, ?, 1)`,
		threadID, taskID); err != nil {
		_ = tx.Rollback()
		t.Fatalf("insert task thread: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func seedTaskParents(t *testing.T, sqlDB *sql.DB) {
	t.Helper()
	seedAgentRow(t, sqlDB, "a")
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "finds sources",
		SoulPersonality:         "patient", SoulIdentity: "shelves",
		OperatingInstructions: "cite", ToolsContext: "card",
	})
}

func countRows(t *testing.T, sqlDB *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := sqlDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

// A thread names exactly one owner: neither is a CHECK failure, and
// so is both.
func TestThreadOwnerIsExactlyOne(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedTaskParents(t, sqlDB)
	seedTask(t, sqlDB, "a", "exec-1", "librarian", "task-t1")

	if _, err := sqlDB.Exec(`INSERT INTO threads (id, created_at) VALUES ('none', 1)`); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Fatalf("ownerless thread err = %v, want CHECK rejection", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO threads (id, agent_id, task_id, created_at) VALUES ('both', 'a', 'exec-1', 1)`); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Fatalf("dual-owner thread err = %v, want CHECK rejection", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO threads (id, task_id, created_at) VALUES ('ghost', 'missing', 1)`); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("unknown task err = %v, want foreign key rejection", err)
	}
}

// A message belongs to exactly one owner and can only name that
// owner's thread.
func TestTaskMessageCannotNameAgentThread(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedTaskParents(t, sqlDB)
	seedTask(t, sqlDB, "a", "exec-1", "librarian", "task-t1")

	if _, err := sqlDB.Exec(
		`INSERT INTO thread_messages (id, payload, run_id, thread_id)
		 VALUES ('ownerless', '{}', '', 'task-t1')`); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Fatalf("ownerless message err = %v, want CHECK rejection", err)
	}
	// An agent row cannot land in a task thread, nor a task row in an
	// agent thread: the composite FKs bind owner and thread together.
	if _, err := sqlDB.Exec(
		`INSERT INTO thread_messages (id, agent_id, payload, run_id, thread_id)
		 VALUES ('leak', 'a', '{}', '', 'task-t1')`); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("agent row in task thread err = %v, want foreign key rejection", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO thread_messages (id, task_id, payload, run_id, thread_id)
		 VALUES ('leak', 'exec-1', '{}', '', 'a-t1')`); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("task row in agent thread err = %v, want foreign key rejection", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO thread_messages (id, task_id, payload, run_id, thread_id)
		 VALUES ('ok', 'exec-1', '{}', '', 'task-t1')`); err != nil {
		t.Fatalf("task row in its own thread: %v", err)
	}
}

// A context reference can only name a row and a thread of its own
// owner.
func TestTaskContextRefCannotNameAgentRow(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedTaskParents(t, sqlDB)
	seedTask(t, sqlDB, "a", "exec-1", "librarian", "task-t1")
	for _, stmt := range []string{
		`INSERT INTO thread_messages (id, agent_id, payload, run_id, thread_id)
		 VALUES ('agent-row', 'a', '{}', '', 'a-t1')`,
		`INSERT INTO thread_messages (id, task_id, payload, run_id, thread_id)
		 VALUES ('task-row', 'exec-1', '{}', '', 'task-t1')`,
	} {
		if _, err := sqlDB.Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO thread_context_refs (task_id, thread_id, position, message_id)
		 VALUES ('exec-1', 'task-t1', 0, 'agent-row')`); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("task ref to agent row err = %v, want foreign key rejection", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO thread_context_refs (task_id, thread_id, position, message_id)
		 VALUES ('exec-1', 'task-t1', 0, 'task-row')`); err != nil {
		t.Fatalf("task ref to own row: %v", err)
	}
}

// Deleting either owner removes the entire private task tree, including
// rotated threads and retained context references, but not unrelated work.
func TestTaskCascadesWithParentAgentAndSubagent(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deleteSQL     string
		extraAgent    string
		extraSubagent string
		otherAgent    string
		otherSubagent string
	}{
		{"parent agent", `DELETE FROM agents WHERE id = 'a'`, "a", "researcher", "b", "librarian"},
		{"subagent", `DELETE FROM subagents WHERE id = 'librarian'`, "b", "librarian", "a", "researcher"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB := testdb.Open(t, true)
			seedTaskParents(t, sqlDB)
			seedAgentRow(t, sqlDB, "b")
			testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
				ID: "researcher", Name: "Researcher", Icon: "globe",
				CallingAgentDescription: "researches",
				SoulPersonality:         "p", SoulIdentity: "i",
				OperatingInstructions: "o", ToolsContext: "t",
			})
			seedTask(t, sqlDB, "a", "exec-1", "librarian", "task-t1")
			seedTask(t, sqlDB, "a", "exec-2", "librarian", "task-t2")
			seedTask(t, sqlDB, tc.extraAgent, "exec-3", tc.extraSubagent, "task-t3")
			seedTask(t, sqlDB, tc.otherAgent, "exec-other", tc.otherSubagent, "task-other")
			for _, stmt := range []string{
				`INSERT INTO subagent_task_runs (task_id, state, request, parent_item_id, parent_invocation_id, final_report, started_ms)
				 VALUES ('exec-1', 'completed', 'do', 'item-1', 'inv-1', 'report', 1)`,
				`INSERT INTO subagent_task_tool_invocations (run_id, invocation_id, call_id, name, args, state, started_ms)
				 VALUES (1, 'inv-1', 'call-1', 'tool', '{}', 'finished', 1)`,
				`INSERT INTO thread_messages (id, task_id, payload, run_id, thread_id)
				 VALUES ('m1', 'exec-1', '{}', '1', 'task-t1')`,
				`INSERT INTO threads (id, task_id, previous_thread_id, kind)
				 VALUES ('task-next', 'exec-1', 'task-t1', 'compact')`,
				`INSERT INTO thread_context_refs (task_id, thread_id, position, message_id)
				 VALUES ('exec-1', 'task-next', 0, 'm1')`,
				`UPDATE subagent_tasks SET thread_id = 'task-next' WHERE task_id = 'exec-1'`,
			} {
				if _, err := sqlDB.Exec(stmt); err != nil {
					t.Fatalf("seed %q: %v", stmt, err)
				}
			}

			if _, err := sqlDB.Exec(tc.deleteSQL); err != nil {
				t.Fatalf("delete: %v", err)
			}
			for _, table := range []string{"subagent_task_runs", "subagent_task_tool_invocations", "thread_context_refs"} {
				if n := countRows(t, sqlDB, `SELECT COUNT(*) FROM `+table); n != 0 {
					t.Errorf("%s rows after delete = %d, want 0", table, n)
				}
			}
			if n := countRows(t, sqlDB, `SELECT COUNT(*) FROM subagent_tasks`); n != 1 {
				t.Errorf("tasks after delete = %d, want 1 unrelated task", n)
			}
			if n := countRows(t, sqlDB, `SELECT COUNT(*) FROM subagent_tasks WHERE task_id = 'exec-other'`); n != 1 {
				t.Errorf("unrelated task after delete = %d, want 1", n)
			}
			if n := countRows(t, sqlDB, `SELECT COUNT(*) FROM threads WHERE task_id IS NOT NULL`); n != 1 {
				t.Errorf("task threads after delete = %d, want 1 unrelated thread", n)
			}
			if n := countRows(t, sqlDB, `SELECT COUNT(*) FROM threads WHERE task_id = 'exec-other'`); n != 1 {
				t.Errorf("unrelated task thread after delete = %d, want 1", n)
			}
			if n := countRows(t, sqlDB, `SELECT COUNT(*) FROM thread_messages WHERE task_id IS NOT NULL`); n != 0 {
				t.Errorf("task messages after delete = %d, want 0", n)
			}
			if n := countRows(t, sqlDB, `SELECT COUNT(*) FROM threads WHERE agent_id = 'b'`); n != 1 {
				t.Errorf("unrelated agent thread after delete = %d, want 1", n)
			}
		})
	}
}

func TestTaskRequiresExistingSubagent(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedTaskParents(t, sqlDB)
	tx, err := sqlDB.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(
		`INSERT INTO subagent_tasks (task_id, parent_agent_id, parent_item_id,
			parent_invocation_id, subagent_id, thread_id, created_ms)
		 VALUES ('exec-missing', 'a', 'item-1', 'inv-1', 'missing', 'task-missing', 1)`,
	); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("task for missing subagent err = %v, want foreign key rejection", err)
	}
}

// Parent queue-item pruning never reaches the task: the reference is
// plain, on purpose.
func TestParentItemDeletionKeepsTask(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedTaskParents(t, sqlDB)
	seedTask(t, sqlDB, "a", "exec-1", "librarian", "task-t1")
	if _, err := sqlDB.Exec(
		`INSERT INTO queue_items (id, agent_id, kind, content, state, accepted_ms)
		 VALUES ('item-1', 'a', 'prompt', 'x', 'completed', 1)`); err != nil {
		t.Fatalf("seed queue item: %v", err)
	}

	if _, err := sqlDB.Exec(`DELETE FROM queue_items WHERE id = 'item-1'`); err != nil {
		t.Fatalf("delete queue item: %v", err)
	}
	if n := countRows(t, sqlDB, `SELECT COUNT(*) FROM subagent_tasks WHERE task_id = 'exec-1'`); n != 1 {
		t.Errorf("tasks after parent item delete = %d, want 1", n)
	}
}

// Run and invocation bookkeeping: states are enumerated, run ids are
// database-assigned, an invocation names a real run, and deleting a
// run takes its invocations with it.
func TestTaskRunAndInvocationRules(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedTaskParents(t, sqlDB)
	seedTask(t, sqlDB, "a", "exec-1", "librarian", "task-t1")

	insertRun := func(taskID, state string) error {
		_, err := sqlDB.Exec(
			`INSERT INTO subagent_task_runs (task_id, state, request, parent_item_id, parent_invocation_id, started_ms)
			 VALUES (?, ?, 'do', 'item-1', 'inv-1', 1)`, taskID, state)
		return err
	}
	if err := insertRun("exec-1", "running"); err != nil {
		t.Fatalf("insert running run: %v", err)
	}
	if err := insertRun("exec-1", "interrupted"); err != nil {
		t.Fatalf("insert interrupted run: %v", err)
	}
	for name, err := range map[string]error{
		"bad state":    insertRun("exec-1", "paused"),
		"no such task": insertRun("missing", "running"),
	} {
		if err == nil {
			t.Errorf("%s: stored, want rejection", name)
		}
	}

	var firstRunID int64
	if err := sqlDB.QueryRow(
		`SELECT MIN(run_id) FROM subagent_task_runs WHERE task_id = 'exec-1'`).Scan(&firstRunID); err != nil {
		t.Fatalf("read first run id: %v", err)
	}
	if firstRunID < 1 {
		t.Fatalf("first run id = %d, want >= 1", firstRunID)
	}

	insertInvocation := func(runID any, state string) error {
		_, err := sqlDB.Exec(
			`INSERT INTO subagent_task_tool_invocations (run_id, invocation_id, call_id, name, args, state, started_ms)
			 VALUES (?, ?, 'call-1', 'tool', '{}', ?, 1)`,
			runID, fmt.Sprintf("inv-%s-%v", state, runID), state)
		return err
	}
	if err := insertInvocation(firstRunID, "open"); err != nil {
		t.Fatalf("insert open invocation: %v", err)
	}
	if err := insertInvocation(firstRunID, "done"); err == nil {
		t.Error("unknown invocation state stored, want CHECK rejection")
	}
	if err := insertInvocation(firstRunID+1000, "open"); err == nil {
		t.Error("invocation for a missing run stored, want foreign key rejection")
	}

	if _, err := sqlDB.Exec(`DELETE FROM subagent_task_runs WHERE run_id = ?`, firstRunID); err != nil {
		t.Fatalf("delete run: %v", err)
	}
	if n := countRows(t, sqlDB, `SELECT COUNT(*) FROM subagent_task_tool_invocations`); n != 0 {
		t.Errorf("invocations after run delete = %d, want 0", n)
	}
}

// The durable follow-up inbox: one position per task, and the task
// delete cascades its unread prompts. A run delete cascades its tool
// invocations.
func TestSubagentTaskInboxCascadeAndKey(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedTaskParents(t, sqlDB)
	seedTask(t, sqlDB, "a", "exec-1", "librarian", "task-t1")

	insert := func(position int) error {
		_, err := sqlDB.Exec(
			`INSERT INTO subagent_task_inbox (task_id, position, request, parent_item_id, parent_invocation_id, accepted_ms)
			 VALUES ('exec-1', ?, 'again', 'item-1', 'inv-2', 2)`, position)
		return err
	}
	if err := insert(1); err != nil {
		t.Fatalf("insert inbox prompt: %v", err)
	}
	if err := insert(1); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("duplicate inbox position err = %v, want UNIQUE rejection", err)
	}
	if err := insert(2); err != nil {
		t.Fatalf("insert second inbox prompt: %v", err)
	}

	if _, err := sqlDB.Exec(`DELETE FROM subagent_tasks WHERE task_id = 'exec-1'`); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	if n := countRows(t, sqlDB, `SELECT COUNT(*) FROM subagent_task_inbox`); n != 0 {
		t.Errorf("inbox rows after task delete = %d, want 0", n)
	}
}

// The subagent effective-tool view is the subagent twin of the agent
// one: the global switch, the server gate, and the owner's opt-out
// fold per subagent, never across subagents.
func TestSubagentEffectiveToolsView(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedSubagentAndBuiltin(t, sqlDB, "ddg")
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "scout", Name: "Scout", Icon: "globe",
		CallingAgentDescription: "scouts",
		SoulPersonality:         "quick", SoulIdentity: "paths",
		OperatingInstructions: "look", ToolsContext: "none",
	})
	serverID := seedMcpServer(t, sqlDB, "srv")
	upsertMcpTool(t, sqlDB, serverID+":remote", serverID)

	type fold struct {
		toolEnabled, gateOn, locallyDisabled int
	}
	read := func(subagentID, toolID string) fold {
		t.Helper()
		var f fold
		if err := sqlDB.QueryRow(
			`SELECT tool_enabled, gate_on, locally_disabled
			 FROM subagent_effective_tools WHERE subagent_id = ? AND id = ?`,
			subagentID, toolID).Scan(&f.toolEnabled, &f.gateOn, &f.locallyDisabled); err != nil {
			t.Fatalf("read fold %s/%s: %v", subagentID, toolID, err)
		}
		return f
	}

	// Built-in: no server, no gate -- the global switch alone.
	if got := read("librarian", "ddg"); got != (fold{toolEnabled: 1, gateOn: 1}) {
		t.Errorf("librarian/ddg fold = %+v, want enabled builtin", got)
	}
	// MCP: off until this subagent enables the server.
	if got := read("librarian", serverID+":remote"); got.toolEnabled != 1 || got.gateOn != 0 {
		t.Errorf("librarian/srv fold = %+v, want gated off", got)
	}
	if _, err := db.New(sqlDB).SetSubagentMcpEnabled(t.Context(), db.SetSubagentMcpEnabledParams{
		SubagentID: "librarian", ServerID: serverID, Enabled: 1,
	}); err != nil {
		t.Fatalf("enable gate: %v", err)
	}
	if got := read("librarian", serverID+":remote"); got.gateOn != 1 {
		t.Errorf("librarian/srv fold after gate = %+v, want gate on", got)
	}
	if got := read("scout", serverID+":remote"); got.gateOn != 0 {
		t.Errorf("scout/srv fold = %+v, want gate still off for the other subagent", got)
	}
	// The opt-out is the owner's alone.
	if err := db.New(sqlDB).AddSubagentDisabledTool(t.Context(), db.AddSubagentDisabledToolParams{
		SubagentID: "librarian", ToolID: "ddg",
	}); err != nil {
		t.Fatalf("opt out: %v", err)
	}
	if got := read("librarian", "ddg"); got.locallyDisabled != 1 {
		t.Errorf("librarian/ddg fold after opt-out = %+v, want locally disabled", got)
	}
	if got := read("scout", "ddg"); got.locallyDisabled != 0 {
		t.Errorf("scout/ddg fold = %+v, want not disabled", got)
	}
	// The global switch is folded for every owner.
	if _, err := sqlDB.Exec(`UPDATE tools SET enabled = 0 WHERE id = 'ddg'`); err != nil {
		t.Fatalf("disable tool: %v", err)
	}
	if got := read("scout", "ddg"); got.toolEnabled != 0 {
		t.Errorf("scout/ddg fold after global disable = %+v, want tool disabled", got)
	}
}
