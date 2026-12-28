package agent_test

// Report delivery and the host-started run: a report that arrives while
// the parent is running is committed as a host message before the
// parent's next model call (after the current tool batch, never
// interrupting it); reports that finish together commit as one batch;
// and an idle parent's wake runs a host item whose rows are the host
// message then the answer.

import (
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
)

// TestReportMidRunIsInjectedBeforeNextModelCall: a report landing
// while the parent is inside a tool call reaches the parent before its
// next model call and nowhere earlier; the host row and the task run's
// state commit in the same write.
func TestReportMidRunIsInjectedBeforeNextModelCall(t *testing.T) {
	child := newChildFixture()
	stall := &gatedTool{name: "stall", entered: make(chan struct{}), release: make(chan struct{})}
	st := wireSubagentStack(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiTool("call-2", "stall", `{}`),
			modeldouble.Held("serve3", "done"),
		),
		stackLLM(t, modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())),
		stall,
	)
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-mid", "conn-1", sc, "go", &st.entry)

	select {
	case <-stall.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the parent never entered the stall tool")
	}
	waitCalls(t, st.parent, 2)
	executionID := taskID(t, st, itemID)

	// Release the child while the parent is inside the tool call: its
	// report becomes ready, but no parent request carries it.
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM subagent_task_runs WHERE finished_ms IS NOT NULL`)
	require.Equal(t, 2, st.parent.CallCount(), "the report must not start a request of its own")
	for _, call := range st.parent.Calls() {
		require.NotContains(t, conversationText(call), "Provider A wins")
	}
	require.Empty(t, hostRows(t, st.sqlDB, "agent-mid"), "the host row cannot commit before the next model call")
	require.Equal(t, "running", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID), "the run is not handed over yet")

	// Release the stall: the parent's next model request is held at the
	// provider, so the write that preceded it is observable before the
	// request is served.
	close(stall.release)
	require.Eventually(t, func() bool { return st.parent.CallCount() >= 3 }, 5*time.Second, 10*time.Millisecond)
	hostText := "[subagent result · Researcher · completed · execution " + executionID + "]\nProvider A wins"
	hosts := hostRows(t, st.sqlDB, "agent-mid")
	require.Len(t, hosts, 1)
	require.Equal(t, itemID, hosts[0].RunID, "the host row commits in the active run's item")
	require.Equal(t, hostText, hosts[0].Text)
	require.Equal(t, "completed", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID))

	st.parent.OpenGate("serve3")
	require.Equal(t, "done", parentAnswer(t, c))

	calls := st.parent.Calls()
	require.Len(t, calls, 3)
	items := conversation(calls[2])
	require.GreaterOrEqual(t, len(items), 2)
	last := items[len(items)-1]
	require.Equal(t, schema.AgenticRoleTypeUser, last.Role)
	require.Equal(t, hostText, messageText(last), "the host message is the last item")
	beforeHost := items[len(items)-2]
	require.Equal(t, schema.AgenticRoleTypeUser, beforeHost.Role)
	var outcome *schema.FunctionToolResult
	for _, b := range beforeHost.ContentBlocks {
		if b != nil && b.FunctionToolResult != nil {
			outcome = b.FunctionToolResult
		}
	}
	require.NotNil(t, outcome, "the host message follows the stall result")
	require.Equal(t, "call-2", outcome.CallID)
	require.Equal(t, "stalled result", toolResultText(outcome))
}

// TestTwoReportsInOneBatchCommitTogether: two reports landing during
// one tool batch commit as one batch of host rows and reach one model
// call together.
func TestTwoReportsInOneBatchCommitTogether(t *testing.T) {
	child := newChildFixture()
	stall := &gatedTool{name: "stall", entered: make(chan struct{}), release: make(chan struct{})}
	st := wireSubagentStack(t, child, everyAgent,
		stackLLM(t,
			openaiToolCalls(
				modelCall{"call-1", "task", `{"subagent":"Researcher","request":"look up a"}`},
				modelCall{"call-2", "task", `{"subagent":"Researcher","request":"look up b"}`},
			),
			openaiTool("call-3", "stall", `{}`),
			modeldouble.Held("serve3", "done"),
		),
		stackLLM(t,
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done()),
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done()),
		),
		stall,
	)
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-batch", "conn-1", sc, "go", &st.entry)

	select {
	case <-stall.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the parent never entered the stall tool")
	}
	waitCalls(t, st.parent, 2)
	require.Equal(t, 2, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_tasks WHERE parent_item_id = ?`, itemID))

	// Both children finish during the stall: one answer each.
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM subagent_task_runs WHERE finished_ms IS NOT NULL`)
	require.Empty(t, hostRows(t, st.sqlDB, "agent-batch"))

	close(stall.release)
	require.Eventually(t, func() bool { return st.parent.CallCount() >= 3 }, 5*time.Second, 10*time.Millisecond)

	// One lifecycle event carried both host rows; both share the run id.
	var hostEvents []apitypes.LifecycleEvent
	for _, ev := range lifecycleEvents(t, st.sqlDB, "agent-batch") {
		for _, row := range ev.Rows {
			if row.IsHost {
				hostEvents = append(hostEvents, ev)
				break
			}
		}
	}
	require.Len(t, hostEvents, 1, "two reports must commit as one batch")
	require.Len(t, hostEvents[0].Rows, 2)
	for _, row := range hostEvents[0].Rows {
		require.True(t, row.IsHost)
		require.NotNil(t, row.SubagentResult)
	}
	hosts := hostRows(t, st.sqlDB, "agent-batch")
	require.Len(t, hosts, 2)
	require.Equal(t, itemID, hosts[0].RunID)
	require.Equal(t, itemID, hosts[1].RunID)

	st.parent.OpenGate("serve3")
	require.Equal(t, "done", parentAnswer(t, c))

	calls := st.parent.Calls()
	require.Len(t, calls, 3)
	items := conversation(calls[2])
	require.GreaterOrEqual(t, len(items), 2)
	tail := []string{messageText(items[len(items)-2]), messageText(items[len(items)-1])}
	wantSet := map[string]bool{hosts[0].Text: true, hosts[1].Text: true}
	require.True(t, wantSet[tail[0]] && wantSet[tail[1]], "both host texts must end the same request: %q", tail)
	require.Equal(t, 2, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_task_runs WHERE state = 'completed'`))
}

// TestHostItemRunRowsAreHostRowThenAnswer: the idle wake's host item
// runs as a host-started run whose thread rows are the host message
// followed by the answer; the queue item's kind is host.
func TestHostItemRunRowsAreHostRowThenAnswer(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())})
	itemID, answer := st.run(t, "agent-hostitem", "conn-1", "go")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)

	st.parent.Load(openaiAnswer("noted"))
	st.child.OpenGate("never")
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state FROM queue_items WHERE agent_id = 'agent-hostitem' AND kind = 'host'`) == "completed"
	}, 5*time.Second, 10*time.Millisecond)

	hostID := hostItemID(t, st.sqlDB, "agent-hostitem")
	rows, err := st.sqlDB.Query(
		`SELECT json_extract(payload, '$.role'), is_host FROM thread_messages
		 WHERE agent_id = ? AND run_id = ? ORDER BY created_at, id`, "agent-hostitem", hostID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var roles []string
	var hostFlags []int
	for rows.Next() {
		var role string
		var isHost int
		require.NoError(t, rows.Scan(&role, &isHost))
		roles = append(roles, role)
		hostFlags = append(hostFlags, isHost)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"user", "assistant"}, roles)
	require.Equal(t, []int{1, 0}, hostFlags)
	require.Equal(t, "completed", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-hostitem")
	require.Len(t, hosts, 1)
	require.Equal(t, hostID, hosts[0].RunID)
	require.Contains(t, hosts[0].Text, "Provider A wins")
}

var _ tool.InvokableTool = (*gatedTool)(nil)
