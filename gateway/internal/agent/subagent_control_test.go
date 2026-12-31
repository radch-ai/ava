package agent_test

// The task tool's wait and stop actions: wait blocks until the named
// tasks end (or the cap passes) and returns one entry per task, taking
// a report exactly once; stop ends running tasks as stopped with no
// report. Both name the tool in every refusal.

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
)

// taskIDByCall reads the task id the task call with the given provider
// call id started in a run.
func taskIDByCall(t *testing.T, st *subagentStack, itemID, callID string) string {
	t.Helper()
	var id string
	require.NoError(t, st.sqlDB.QueryRow(
		`SELECT t.task_id FROM subagent_tasks t
		 JOIN tool_invocations i ON i.id = t.parent_invocation_id
		 WHERE t.parent_item_id = ? AND i.call_id = ?`, itemID, callID).Scan(&id))
	return id
}

// decodeEntriesAsUpdate parses one array entry as a lifecycle update.
func decodeEntriesAsUpdate(t *testing.T, raw json.RawMessage) backend.TaskUpdate {
	t.Helper()
	var out backend.TaskUpdate
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotEmpty(t, out.Type, "entry %s is not an update", raw)
	return out
}

// decodeEntriesAsStatus parses one array entry as a status-only answer.
func decodeEntriesAsStatus(t *testing.T, raw json.RawMessage) backend.TaskStatus {
	t.Helper()
	var probe struct {
		Type string `json:"type"`
	}
	require.NoError(t, json.Unmarshal(raw, &probe))
	require.Empty(t, probe.Type, "entry %s is an update, not a status", raw)
	var out backend.TaskStatus
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// TestWaitReturnsEveryEndedTask: two tasks that end while the wait
// runs come back as one result in the named order with finished updates
// carrying their reports; the outcome commit hands both runs over and
// no host row or host item follows.
func TestWaitReturnsEveryEndedTask(t *testing.T) {
	child := newChildFixture()
	stall := &gatedTool{name: "stall", entered: make(chan struct{}), release: make(chan struct{})}
	st := wireSubagentStack(t, child, everyAgent,
		stackLLM(t,
			openaiToolCalls(
				modelCall{"call-1", "task", runTaskArgs(t, "Researcher", "look up a")},
				modelCall{"call-2", "task", runTaskArgs(t, "Researcher", "look up b")},
				modelCall{"call-0", "stall", `{}`},
			)),
		stackLLM(t,
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("done"), modeldouble.Done()),
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("done"), modeldouble.Done()),
		),
		stall,
	)
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-wait", "conn-1", sc, "two tasks", &st.entry)
	select {
	case <-stall.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the parent never entered the stall tool")
	}
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM subagent_tasks WHERE parent_item_id = ?`, itemID)
	id1 := taskIDByCall(t, st, itemID, "call-1")
	id2 := taskIDByCall(t, st, itemID, "call-2")

	st.parent.Load(
		openaiTool("call-3", "task", waitTaskArgs(t, id1, id2)),
		openaiAnswer("done"),
	)
	close(stall.release)
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM tool_invocations WHERE agent_id = 'agent-wait' AND call_id = 'call-3'`)

	// Both tasks end after the wait began.
	st.child.OpenGate("never")
	require.Equal(t, "done", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-wait")
	entries := decodeEntries(t, resultText(toolResultForCall(t, rows, "task", "call-3")))
	require.Len(t, entries, 2)
	for i, id := range []string{id1, id2} {
		upd := decodeEntriesAsUpdate(t, entries[i])
		require.Equal(t, backend.TaskEventFinished, upd.Event)
		require.Equal(t, id, upd.TaskID)
		payload, ok := upd.Payload.(map[string]any)
		require.True(t, ok)
		require.Equal(t, "completed", payload["status"])
		require.Equal(t, "done", payload["report"])
	}
	// The outcome commit handed both runs over.
	for _, id := range []string{id1, id2} {
		require.Equal(t, "completed", scalar(t, st.sqlDB,
			`SELECT state FROM subagent_task_runs WHERE task_id = ?`, id))
	}
	pending, err := st.runs.PendingSubagentTaskResults(context.Background())
	require.NoError(t, err)
	require.Empty(t, pending)
	require.Empty(t, hostRows(t, st.sqlDB, "agent-wait"))
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-wait' AND kind = 'host'`))
}

// TestWaitAtCapReturnsRunningWithoutReport: a task still running when
// the cap passes comes back as a plain running entry with no report;
// its report follows later as one host row.
func TestWaitAtCapReturnsRunningWithoutReport(t *testing.T) {
	child := newChildFixture()
	st := wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "task", runTaskArgs(t, "Researcher", "compare providers"))),
		stackLLM(t, modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())),
		func(opts *agent.UserAgentManagerOptions) { opts.SubagentWaitCap = 80 * time.Millisecond },
	)
	hold := st.holdNextOutcome()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-cap", "conn-1", sc, "go", &st.entry)
	hold.await(t)
	executionID := taskID(t, st, itemID)

	st.parent.Load(
		openaiTool("call-2", "task", waitTaskArgs(t, executionID)),
		openaiAnswer("first"),
		openaiAnswer("ack"),
	)
	hold.open()
	require.Equal(t, "first", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-cap")
	require.Equal(t, `[{"task_id":"`+executionID+`","status":"running"}]`,
		resultText(toolResultForCall(t, rows, "task", "call-2")))
	require.Equal(t, "running|0", scalar(t, st.sqlDB,
		`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE task_id = ?`, executionID))
	require.Empty(t, hostRows(t, st.sqlDB, "agent-cap"))

	// The report arrives later as one host row.
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-cap' AND is_host = 1`)
	hosts := hostRows(t, st.sqlDB, "agent-cap")
	require.Len(t, hosts, 1)
	require.NotNil(t, hosts[0].Update)
	require.Equal(t, backend.TaskEventFinished, hosts[0].Update.Event)
	require.Contains(t, hosts[0].Text, "Provider A wins")
	require.Equal(t, "completed", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE task_id = ?`, executionID))
}

// TestWaitOnDeliveredTaskReturnsStatusWithoutReport: a task already
// ended whose report was delivered comes back with its status and no
// report — wait can be called again with the same ids.
func TestWaitOnDeliveredTaskReturnsStatusWithoutReport(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", runTaskArgs(t, "Researcher", "compare providers")),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())})
	itemID, answer := st.run(t, "agent-delivered", "conn-1", "go")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)

	st.parent.Load(openaiAnswer("ack"))
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-delivered' AND is_host = 1`)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state FROM subagent_task_runs WHERE task_id = ?`, executionID) == "completed"
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state FROM queue_items WHERE agent_id = 'agent-delivered' AND kind = 'host'`) == "completed"
	}, 5*time.Second, 10*time.Millisecond)

	// The next prompt's model calls wait with the delivered id.
	st.load([]modeldouble.Reply{
		openaiTool("call-2", "task", waitTaskArgs(t, executionID)),
		openaiAnswer("again"),
	})
	_, answer = st.run(t, "agent-delivered", "conn-2", "check")
	require.Equal(t, "again", answer)
	require.Equal(t, `[{"task_id":"`+executionID+`","status":"completed"}]`,
		resultText(toolResultForCall(t, storedRows(t, st.sqlDB, "agent-delivered"), "task", "call-2")))
	require.Len(t, hostRows(t, st.sqlDB, "agent-delivered"), 1, "the delivered report must not be delivered twice")
}

// TestWaitStoppedMidwayReturnsCollectedToDelivery: stopping the parent
// while it waits cancels the wait, not the children; a report the wait
// already collected is returned to delivery and written once.
func TestWaitStoppedMidwayReturnsCollectedToDelivery(t *testing.T) {
	child := newChildFixture()
	stall := &gatedTool{name: "stall", entered: make(chan struct{}), release: make(chan struct{})}
	st := wireSubagentStack(t, child, everyAgent,
		stackLLM(t,
			openaiToolCalls(
				modelCall{"call-1", "task", runTaskArgs(t, "Researcher", "look up a")},
				modelCall{"call-2", "task", runTaskArgs(t, "Researcher", "look up b")},
				modelCall{"call-0", "stall", `{}`},
			)),
		stackLLM(t,
			modeldouble.Turn(modeldouble.Hold("child1"), modeldouble.Text("ended report"), modeldouble.Done()),
			modeldouble.Turn(modeldouble.Hold("child2"), modeldouble.Text("second report"), modeldouble.Done()),
		),
		stall,
	)
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-midway", "conn-1", sc, "two tasks", &st.entry)
	select {
	case <-stall.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the parent never entered the stall tool")
	}
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM subagent_tasks WHERE parent_item_id = ?`, itemID)
	ids := []string{taskIDByCall(t, st, itemID, "call-1"), taskIDByCall(t, st, itemID, "call-2")}

	st.parent.Load(
		openaiTool("call-3", "task", waitTaskArgs(t, ids...)),
		openaiAnswer("first"),
		openaiAnswer("second"),
	)
	close(stall.release)
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM tool_invocations WHERE agent_id = 'agent-midway' AND call_id = 'call-3'`)

	// One child ends while the wait is blocked; the other stays parked.
	st.child.OpenGate("child1")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM subagent_task_runs WHERE finished_ms IS NOT NULL`)
	endedID := scalar(t, st.sqlDB, `SELECT task_id FROM subagent_task_runs WHERE finished_ms IS NOT NULL`)

	// Stop cancels the parent's wait, not the children.
	st.mgr.Interrupt("agent-midway")
	require.Equal(t, apitypes.ItemStopped, readTerminal(t, c, itemID).Outcome)

	// The stopped wait's outcome row carries no report text.
	var payload string
	require.NoError(t, st.sqlDB.QueryRow(
		`SELECT payload FROM thread_messages WHERE agent_id = 'agent-midway' AND function_tool_result_call_id = 'call-3'`).Scan(&payload))
	var outcomeMsg schema.AgenticMessage
	require.NoError(t, json.Unmarshal([]byte(payload), &outcomeMsg))
	var outcomeResult string
	for _, block := range outcomeMsg.ContentBlocks {
		if block != nil && block.FunctionToolResult != nil {
			for _, part := range block.FunctionToolResult.Content {
				if part != nil && part.Text != nil {
					outcomeResult += part.Text.Text
				}
			}
		}
	}
	require.Empty(t, outcomeResult, "the stopped run's outcome row carries no report text")

	// Once the lane is idle the ended child's run is handed over by its
	// host row — exactly one host row names it.
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-midway' AND is_host = 1`)
	hosts := hostRows(t, st.sqlDB, "agent-midway")
	require.Len(t, hosts, 1)
	require.NotNil(t, hosts[0].Update)
	require.Equal(t, endedID, hosts[0].Update.TaskID)
	require.Contains(t, hosts[0].Text, "ended report")
	require.Equal(t, "completed", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE task_id = ?`, endedID))

	// The other child still runs and reports once too.
	st.child.OpenGate("child2")
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-midway' AND is_host = 1`)
	hosts = hostRows(t, st.sqlDB, "agent-midway")
	require.Len(t, hosts, 2)
	for _, id := range ids {
		require.Equal(t, "completed", scalar(t, st.sqlDB,
			`SELECT state FROM subagent_task_runs WHERE task_id = ?`, id))
		count := 0
		for _, host := range hosts {
			if host.Update != nil && host.Update.TaskID == id {
				count++
			}
		}
		require.Equal(t, 1, count, "run %s must land exactly once", id)
	}
}

// TestStopEndsChildrenAsStoppedWithoutReport: stop ends the named
// child's run as stopped with reason "stopped by model" and no report
// follows; the parent goes on.
func TestStopEndsChildrenAsStoppedWithoutReport(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", runTaskArgs(t, "Researcher", "compare providers")),
		},
		[]modeldouble.Reply{parked()})
	hold := st.holdNextOutcome()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-stop", "conn-1", sc, "go", &st.entry)
	hold.await(t)
	executionID := taskID(t, st, itemID)

	st.parent.Load(
		openaiTool("call-2", "task", stopTaskArgs(t, executionID)),
		openaiAnswer("done"),
	)
	hold.open()
	require.Equal(t, "done", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-stop")
	require.Equal(t,
		`[{"type":"task_update","kind":"subagent","event":"stopped","task_id":"`+executionID+`","payload":{"status":"stopped","reason":"stopped by model"}}]`,
		resultText(toolResultForCall(t, rows, "task", "call-2")))
	require.Equal(t, "stopped|stopped by model", scalar(t, st.sqlDB,
		`SELECT state || '|' || COALESCE(reason, '') FROM subagent_task_runs WHERE task_id = ?`, executionID))
	require.Empty(t, hostRows(t, st.sqlDB, "agent-stop"))
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-stop' AND kind = 'host'`))
}

// TestWaitAndStopNotFoundAreToolErrors: an unknown id is a failed
// outcome carrying the tool's own error text; the parent continues.
func TestWaitAndStopNotFoundAreToolErrors(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", waitTaskArgs(t, "nope")),
			openaiTool("call-2", "task", stopTaskArgs(t, "nope")),
			openaiAnswer("continued"),
		}, nil)
	_, answer := st.run(t, "agent-nope", "conn-1", "go")
	require.Equal(t, "continued", answer)

	var failures []string
	for _, row := range storedRows(t, st.sqlDB, "agent-nope") {
		result := toolResultOf(row)
		if result == nil || result.Name != "task" {
			continue
		}
		require.NotNil(t, row.Message.Extra[backend.ExtraToolError], "a refusal is an errored outcome")
		text, ok := row.Message.Extra[backend.ExtraToolError].(string)
		require.True(t, ok)
		failures = append(failures, text)
	}
	require.Equal(t, []string{
		`task: task_id "nope" not found for this agent`,
		`task: task_id "nope" not found for this agent`,
	}, failures)
}

// TestWaitWithoutIDsNamesRunningTasks: wait with no ids names every
// task running when the call starts, in registry order; with none
// running it answers [] at once.
func TestWaitWithoutIDsNamesRunningTasks(t *testing.T) {
	child := newChildFixture()
	stall := &gatedTool{name: "stall", entered: make(chan struct{}), release: make(chan struct{})}
	st := wireSubagentStack(t, child, everyAgent,
		stackLLM(t,
			openaiToolCalls(
				modelCall{"call-1", "task", runTaskArgs(t, "Researcher", "look up a")},
				modelCall{"call-2", "task", runTaskArgs(t, "Researcher", "look up b")},
				modelCall{"call-0", "stall", `{}`},
			)),
		stackLLM(t,
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("done"), modeldouble.Done()),
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("done"), modeldouble.Done()),
		),
		stall,
	)
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-noargs", "conn-1", sc, "two tasks", &st.entry)
	select {
	case <-stall.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the parent never entered the stall tool")
	}
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM subagent_tasks WHERE parent_item_id = ?`, itemID)

	st.parent.Load(
		openaiTool("call-3", "task", waitTaskArgs(t)),
		openaiAnswer("done"),
	)
	close(stall.release)
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM tool_invocations WHERE agent_id = 'agent-noargs' AND call_id = 'call-3'`)
	st.child.OpenGate("never")
	require.Equal(t, "done", parentAnswer(t, c))

	entries := decodeEntries(t, resultText(toolResultForCall(t, storedRows(t, st.sqlDB, "agent-noargs"), "task", "call-3")))
	require.Len(t, entries, 2)
	// Registry order is the order the tasks were created in.
	regOrder := []string{
		scalar(t, st.sqlDB, `SELECT task_id FROM subagent_tasks ORDER BY created_ms, task_id LIMIT 1`),
		scalar(t, st.sqlDB, `SELECT task_id FROM subagent_tasks ORDER BY created_ms DESC, task_id DESC LIMIT 1`),
	}
	for i, id := range regOrder {
		upd := decodeEntriesAsUpdate(t, entries[i])
		require.Equal(t, backend.TaskEventFinished, upd.Event)
		require.Equal(t, id, upd.TaskID)
		payload := upd.Payload.(map[string]any)
		require.Equal(t, "completed", payload["status"])
		require.Equal(t, "done", payload["report"])
	}

	// A wait with no running task answers [] immediately.
	st.parent.Load(
		openaiTool("call-4", "task", waitTaskArgs(t)),
		openaiAnswer("empty"),
	)
	_, answer := st.run(t, "agent-noargs", "conn-2", "again")
	require.Equal(t, "empty", answer)
	require.Equal(t, `[]`, lastToolOutcomeText(t, st.sqlDB, "agent-noargs", "task"))
}

// lastToolOutcomeText is the last stored outcome text of one tool.
func lastToolOutcomeText(t *testing.T, sqlDB *sql.DB, agentID, name string) string {
	t.Helper()
	out := ""
	for _, row := range storedRows(t, sqlDB, agentID) {
		if result := toolResultOf(row); result != nil && result.Name == name {
			out = resultText(result)
		}
	}
	return out
}

// TestTaskDefinitionCarriesPerActionBranches: the one task definition
// carries the exact per-action branch descriptions and ID requirements.
func TestTaskDefinitionCarriesPerActionBranches(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{openaiAnswer("ok")}, nil)
	_, answer := st.run(t, "agent-defs", "conn-1", "hello")
	require.Equal(t, "ok", answer)

	calls := st.parent.Calls()
	require.NotEmpty(t, calls)
	desc, branches := taskDefinition(t, calls[0])
	require.Contains(t, desc, "task_id")
	require.Contains(t, desc, "wait")
	require.NotContains(t, desc, "execution_id")

	wait := branchByTitle(t, branches, "subagent · wait")
	require.Equal(t, "Block for outcomes you cannot proceed without. At the time limit a still-running task comes back as a status entry.", wait.Description)
	require.Equal(t, []string{"action", "kind"}, wait.Required)
	require.NotNil(t, wait.prop("task_ids"), "wait declares optional task_ids")

	stop := branchByTitle(t, branches, "subagent · stop")
	require.Equal(t, "Stop running tasks.", stop.Description)
	require.Equal(t, []string{"action", "kind", "task_ids"}, stop.Required)

	run := branchByTitle(t, branches, "subagent · run")
	require.Equal(t, []string{"action", "kind", "payload"}, run.Required)
	cont := branchByTitle(t, branches, "subagent · continue")
	require.Equal(t, []string{"action", "kind", "task_id", "payload"}, cont.Required)
	require.Equal(t, []string{"prompt"}, cont.prop("payload").Required)
}

type branchSchema struct {
	Title       string
	Description string
	Required    []string
	raw         *jsonschema.Schema
}

func (b *branchSchema) prop(key string) *jsonschema.Schema {
	v, _ := b.raw.Properties.Get(key)
	return v
}

// taskDefinition reads the task tool's description and oneOf branches.
func taskDefinition(t *testing.T, call modeldouble.Call) (string, []*branchSchema) {
	t.Helper()
	for _, tool := range call.Tools {
		if tool.Name != "task" {
			continue
		}
		sc, err := tool.ToJSONSchema()
		require.NoError(t, err)
		out := make([]*branchSchema, 0, len(sc.OneOf))
		for _, raw := range sc.OneOf {
			out = append(out, &branchSchema{
				Title: raw.Title, Description: raw.Description, Required: raw.Required, raw: raw,
			})
		}
		return tool.Desc, out
	}
	t.Fatalf("no task tool advertised in %v", callToolNames(call))
	return "", nil
}

// branchByTitle finds the oneOf branch whose title is title.
func branchByTitle(t *testing.T, branches []*branchSchema, title string) *branchSchema {
	t.Helper()
	for _, branch := range branches {
		if branch.Title == title {
			return branch
		}
	}
	t.Fatalf("no branch %q among %d", title, len(branches))
	return nil
}

// TestWaitReturnsWhenWatchedChildIsStopped: a user stop of a watched
// child releases the wait at once with a status-only entry, and the
// stopped update (reason "stopped by user") reaches the parent's next
// model request.
func TestWaitReturnsWhenWatchedChildIsStopped(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", runTaskArgs(t, "Researcher", "compare providers")),
		},
		[]modeldouble.Reply{parked()})
	hold := st.holdNextOutcome()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-waitstop", "conn-1", sc, "go", &st.entry)
	hold.await(t)
	waitCalls(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	st.parent.Load(
		openaiTool("call-2", "task", waitTaskArgs(t, executionID)),
		openaiAnswer("done"),
	)
	hold.open()
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM tool_invocations WHERE agent_id = 'agent-waitstop' AND call_id = 'call-2'`)

	require.True(t, st.mgr.StopSubagentTask("agent-waitstop", executionID))
	stoppedAt := time.Now()
	require.Equal(t, "done", parentAnswer(t, c))
	require.Less(t, time.Since(stoppedAt), 4*time.Second, "the wait must return at the stop, not at the five-minute cap")

	require.Equal(t,
		`[{"task_id":"`+executionID+`","status":"stopped"}]`,
		resultText(toolResultForCall(t, storedRows(t, st.sqlDB, "agent-waitstop"), "task", "call-2")))
	require.Equal(t, "stopped|stopped by user", scalar(t, st.sqlDB,
		`SELECT state || '|' || COALESCE(reason, '') FROM subagent_task_runs WHERE task_id = ?`, executionID))

	// The user stop queued a stopped update with wakeIfIdle false; the
	// parent's next model call received it as a host row after the wait.
	hosts := hostRows(t, st.sqlDB, "agent-waitstop")
	require.Len(t, hosts, 1)
	require.NotNil(t, hosts[0].Update)
	require.Equal(t, backend.TaskEventStopped, hosts[0].Update.Event)
	require.Equal(t, executionID, hosts[0].Update.TaskID)
	payload := hosts[0].Update.Payload.(map[string]any)
	require.Equal(t, "stopped by user", payload["reason"])
}

// TestParallelWaitsInOneTurnEachGetTheirReport: two wait calls in one
// model turn (tool calls run in parallel) each watch their own task and
// each receive its report; neither is displaced by the other's waiter.
func TestParallelWaitsInOneTurnEachGetTheirReport(t *testing.T) {
	child := newChildFixture()
	stall := &gatedTool{name: "stall", entered: make(chan struct{}), release: make(chan struct{})}
	st := wireSubagentStack(t, child, everyAgent,
		stackLLM(t,
			openaiToolCalls(
				modelCall{"call-1", "task", runTaskArgs(t, "Researcher", "look up a")},
				modelCall{"call-2", "task", runTaskArgs(t, "Researcher", "look up b")},
				modelCall{"call-0", "stall", `{}`},
			)),
		stackLLM(t,
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("report a"), modeldouble.Done()),
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("report b"), modeldouble.Done()),
		),
		stall,
	)
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-2wait", "conn-1", sc, "two tasks", &st.entry)
	select {
	case <-stall.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the parent never entered the stall tool")
	}
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM subagent_tasks WHERE parent_item_id = ?`, itemID)
	id1 := taskIDByCall(t, st, itemID, "call-1")
	id2 := taskIDByCall(t, st, itemID, "call-2")

	st.parent.Load(
		openaiToolCalls(
			modelCall{"call-3", "task", waitTaskArgs(t, id1)},
			modelCall{"call-4", "task", waitTaskArgs(t, id2)},
		),
		openaiAnswer("done"),
	)
	close(stall.release)
	eventuallyCount(t, st.sqlDB, 2,
		`SELECT COUNT(*) FROM tool_invocations WHERE agent_id = 'agent-2wait' AND call_id IN ('call-3', 'call-4')`)

	st.child.OpenGate("never")
	require.Equal(t, "done", parentAnswer(t, c))

	seen := map[string]string{}
	for _, row := range storedRows(t, st.sqlDB, "agent-2wait") {
		result := toolResultOf(row)
		if result == nil || result.Name != "task" {
			continue
		}
		seen[result.CallID] = resultText(result)
	}
	reportOf := func(executionID string) string {
		text := ""
		for _, row := range taskRows(t, st.sqlDB, executionID) {
			if row.Role == apitypes.ThreadRoleAssistant && row.Content != "" {
				text = row.Content
			}
		}
		return text
	}
	body1, body2 := reportOf(id1), reportOf(id2)
	require.ElementsMatch(t, []string{"report a", "report b"}, []string{body1, body2})
	for callID, want := range map[string]struct{ id, body string }{
		"call-3": {id1, body1},
		"call-4": {id2, body2},
	} {
		entries := decodeEntries(t, seen[callID])
		require.Len(t, entries, 1)
		upd := decodeEntriesAsUpdate(t, entries[0])
		require.Equal(t, backend.TaskEventFinished, upd.Event)
		require.Equal(t, want.id, upd.TaskID)
		require.Equal(t, want.body, upd.Payload.(map[string]any)["report"])
	}
	for _, id := range []string{id1, id2} {
		require.Equal(t, "completed", scalar(t, st.sqlDB,
			`SELECT state FROM subagent_task_runs WHERE task_id = ?`, id))
	}
	require.Empty(t, hostRows(t, st.sqlDB, "agent-2wait"))
}

// TestWaitDoesNotReclaimAnUncommittedClaim: two parallel waits naming
// one pending task never both take the report — one receives the
// finished update, the other the status entry, and the outcome is
// handed over once.
func TestWaitDoesNotReclaimAnUncommittedClaim(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", runTaskArgs(t, "Researcher", "compare providers")),
		},
		[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("report"), modeldouble.Text("one report"), modeldouble.Done())})
	hold := st.holdNextOutcome()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-claim", "conn-1", sc, "go", &st.entry)
	hold.await(t)
	waitCalls(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	// Both waits are in flight before the child ends, so the report lands
	// on the waiters instead of being drained by the next model call.
	st.parent.Load(
		openaiToolCalls(
			modelCall{"call-2", "task", waitTaskArgs(t, executionID)},
			modelCall{"call-3", "task", waitTaskArgs(t, executionID)},
		),
		openaiAnswer("done"))
	hold.open()
	eventuallyCount(t, st.sqlDB, 2,
		`SELECT COUNT(*) FROM tool_invocations WHERE agent_id = 'agent-claim' AND call_id IN ('call-2', 'call-3')`)
	time.Sleep(25 * time.Millisecond)
	st.child.OpenGate("report")
	require.Equal(t, "done", parentAnswer(t, c))

	outcomes := map[string]string{}
	for _, row := range storedRows(t, st.sqlDB, "agent-claim") {
		result := toolResultOf(row)
		if result == nil || result.Name != "task" {
			continue
		}
		outcomes[result.CallID] = resultText(result)
	}
	var finished, statuses int
	for _, callID := range []string{"call-2", "call-3"} {
		entries := decodeEntries(t, outcomes[callID])
		require.Len(t, entries, 1)
		var probe backend.TaskUpdate
		if err := json.Unmarshal(entries[0], &probe); err == nil && probe.Type == backend.TaskUpdateType {
			finished++
			require.Equal(t, backend.TaskEventFinished, probe.Event)
			require.Equal(t, executionID, probe.TaskID)
			require.Equal(t, "one report", probe.Payload.(map[string]any)["report"])
			continue
		}
		statuses++
		st := decodeEntriesAsStatus(t, entries[0])
		require.Equal(t, executionID, st.TaskID)
		require.Equal(t, "completed", st.Status)
	}
	require.Equal(t, 1, finished, "exactly one wait carries the report")
	require.Equal(t, 1, statuses, "the other wait gets the status entry, never the claim")
	require.Equal(t, []string{"1|completed"}, runStates(t, st.sqlDB, executionID))
	require.Empty(t, hostRows(t, st.sqlDB, "agent-claim"))
}

// delayedFollowUpTasks fails the first StartNextSubagentTaskTurn with a
// transient class and holds the call until the test releases it, so a
// test can let the parent's host run drain the earlier update before
// the follow-up started update is queued.
type delayedFollowUpTasks struct {
	agent.TaskStore
	attempted chan struct{}
	release   chan struct{}
	once      sync.Once
	mu        sync.Mutex
	calls     int
}

func (s *delayedFollowUpTasks) StartNextSubagentTaskTurn(ctx context.Context, taskID string,
	parent backend.SubagentTaskParent, subagentID, request string) (*backend.SubagentTask, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if call == 1 {
		s.once.Do(func() { close(s.attempted) })
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return nil, busyStartError{}
	}
	return s.TaskStore.StartNextSubagentTaskTurn(ctx, taskID, parent, subagentID, request)
}

// TestWaitLeavesOutcomeWhoseStartIsStillQueued: a started update queued
// ahead of an outcome keeps a wait from returning that outcome; the
// wait answers a status entry, and the next model request receives the
// started then the finished update in order.
func TestWaitLeavesOutcomeWhoseStartIsStillQueued(t *testing.T) {
	child := newChildFixture()
	var st *subagentStack
	var tasks *delayedFollowUpTasks
	st = wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "task", runTaskArgs(t, "Researcher", "compare providers")),
			openaiAnswer("started it"),
		),
		stackLLM(t,
			modeldouble.Turn(modeldouble.Hold("first"), modeldouble.Text("first report"), modeldouble.Done()),
			openaiAnswer("second report"),
		),
		func(opts *agent.UserAgentManagerOptions) {
			tasks = &delayedFollowUpTasks{
				TaskStore: opts.Tasks,
				attempted: make(chan struct{}),
				release:   make(chan struct{}),
			}
			opts.Tasks = tasks
			opts.SubagentWake = 10 * time.Millisecond
		},
	)
	itemID, answer := st.run(t, "agent-waitstarted", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)

	// The parent joins the live child: the accepted prompt waits in the
	// durable inbox for the child's next model call.
	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also pricing")),
		openaiAnswer("continued"),
	)
	_, answer = st.run(t, "agent-waitstarted", "conn-2", "also")
	require.Equal(t, "continued", answer)
	require.Equal(t, `{"task_id":"`+executionID+`","status":"accepted"}`,
		lastToolOutcomeText(t, st.sqlDB, "agent-waitstarted", "task"))

	// Release the child's first answer: the first run settles, the
	// automatic follow-up takes the unread prompt, and its start attempt
	// parks on the transient failure.
	st.parent.Load(
		modeldouble.Turn(modeldouble.Hold("wait-call"), modeldouble.Tool("call-3", "task", waitTaskArgs(t, executionID)), modeldouble.Done()),
		openaiAnswer("done"),
	)
	st.child.OpenGate("first")
	select {
	case <-tasks.attempted:
	case <-time.After(5 * time.Second):
		t.Fatal("the follow-up start was never attempted")
	}
	// The idle wake delivers the first run's finished update to a host
	// run (the parent's model call is parked on its gate); the host run's
	// hook drains it before the follow-up's started update is queued.
	// Calls so far: 1 run call, 2 run answer, 3 continue, 4 answer; the
	// host run is call 5.
	require.Eventually(t, func() bool {
		return st.parent.CallCount() >= 5
	}, 5*time.Second, 5*time.Millisecond, "the host run started for the first finished update")
	hosts := hostRows(t, st.sqlDB, "agent-waitstarted")
	require.Len(t, hosts, 1)
	require.NotNil(t, hosts[0].Update)
	require.Equal(t, backend.TaskEventFinished, hosts[0].Update.Event)

	// The retry starts the follow-up run; its started update queues after
	// the parent's hook ran, and the run finishes before the wait call.
	close(tasks.release)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT COUNT(*) FROM subagent_task_runs WHERE task_id = ? AND run_id = 2 AND finished_ms IS NOT NULL`,
			executionID) == "1"
	}, 5*time.Second, 5*time.Millisecond, "the follow-up run finished with its started update still queued")
	st.parent.OpenGate("wait-call")
	require.Eventually(t, func() bool {
		return st.parent.CallCount() >= 6 &&
			scalarQuiet(st.sqlDB,
				`SELECT COUNT(*) FROM tool_invocations WHERE agent_id = 'agent-waitstarted' AND call_id = 'call-3' AND state = 'finished'`) == "1"
	}, 5*time.Second, 5*time.Millisecond, "the wait call and its follow-up model request completed")
	// The sixth parent model call is the one after the wait result: it
	// carries the queued started then finished updates.
	calls := st.parent.Calls()
	require.GreaterOrEqual(t, len(calls), 6)
	last := calls[5]

	// The wait left the outcome to the inbox: a plain status entry, no
	// report, no hand-over through the wait.
	require.Equal(t, `[{"task_id":"`+executionID+`","status":"completed"}]`,
		resultText(toolResultForCall(t, storedRows(t, st.sqlDB, "agent-waitstarted"), "task", "call-3")))

	// The next model call received the queued started then finished in
	// order, after the wait result, and the hook handed the run over.
	msgs := conversation(last)
	require.GreaterOrEqual(t, len(msgs), 2)
	startedText := hostUpdateText(t, backend.StartedUpdate(executionID))
	finishedText := hostUpdateText(t, backend.FinishedUpdate(backend.SubagentTaskResult{
		TaskID: executionID, RunID: 2, Subagent: "Researcher",
		Status: backend.TaskStatusCompleted, Body: "second report",
	}))
	require.Equal(t, startedText, messageText(msgs[len(msgs)-2]), "the queued started arrives before the finished update")
	require.Equal(t, finishedText, messageText(msgs[len(msgs)-1]))
	require.Equal(t, []string{"1|completed", "2|completed"}, runStates(t, st.sqlDB, executionID))

	hosts = hostRows(t, st.sqlDB, "agent-waitstarted")
	require.Len(t, hosts, 3, "first finished, then the follow-up started and finished")
	require.Equal(t, backend.TaskEventStarted, hosts[1].Update.Event)
	require.Equal(t, backend.TaskEventFinished, hosts[2].Update.Event)
	require.Equal(t, "second report", hosts[2].Update.Payload.(map[string]any)["report"])
}
