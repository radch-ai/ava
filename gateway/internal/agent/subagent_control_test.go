package agent_test

// The parent's wait and stop tools: wait blocks until the named tasks
// end (or the cap passes) and returns their envelopes as one result,
// taking each ready report exactly once; stop ends running tasks as
// stopped with no report. Both name the tool in every refusal.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
)

// waitArgs renders a wait/stop call's arguments: the execution ids in
// the order given.
func waitArgs(ids ...string) string {
	raw, err := json.Marshal(map[string]any{"execution_ids": ids})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// stopArgs is waitArgs for the stop tool.
func stopArgs(ids ...string) string { return waitArgs(ids...) }

// taskIDByCall reads the execution id the task call with the given
// provider call id started in a run.
func taskIDByCall(t *testing.T, st *subagentStack, itemID, callID string) string {
	t.Helper()
	var id string
	require.NoError(t, st.sqlDB.QueryRow(
		`SELECT t.execution_id FROM subagent_tasks t
		 JOIN tool_invocations i ON i.id = t.parent_invocation_id
		 WHERE t.parent_item_id = ? AND i.call_id = ?`, itemID, callID).Scan(&id))
	return id
}

// decodeReports decodes a wait or stop result: the JSON array of
// envelopes.
func decodeReports(t *testing.T, text string) []envelopeResult {
	t.Helper()
	var out []envelopeResult
	require.NoError(t, json.Unmarshal([]byte(text), &out))
	return out
}

// TestWaitReturnsEveryEndedTask: two tasks that end while the wait
// runs come back as one result in the named order with status and
// report; the outcome commit hands both runs over and no host row or
// host item follows.
func TestWaitReturnsEveryEndedTask(t *testing.T) {
	child := newChildFixture()
	stall := &gatedTool{name: "stall", entered: make(chan struct{}), release: make(chan struct{})}
	st := wireSubagentStack(t, child, everyAgent,
		stackLLM(t,
			openaiToolCalls(
				modelCall{"call-1", "task", `{"subagent":"Researcher","request":"look up a"}`},
				modelCall{"call-2", "task", `{"subagent":"Researcher","request":"look up b"}`},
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
		openaiTool("call-3", "wait", waitArgs(id1, id2)),
		openaiAnswer("done"),
	)
	close(stall.release)
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM tool_invocations WHERE agent_id = 'agent-wait' AND call_id = 'call-3'`)

	// Both tasks end after the wait began.
	st.child.OpenGate("never")
	require.Equal(t, "done", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-wait")
	out := decodeReports(t, outcomeText(t, rows, "wait"))
	require.Len(t, out, 2)
	require.Equal(t, id1, out[0].ExecutionID)
	require.Equal(t, id2, out[1].ExecutionID)
	for _, rep := range out {
		require.Equal(t, "Researcher", rep.Subagent)
		require.Equal(t, "completed", rep.Status)
		require.Equal(t, "done", rep.Response)
		require.Empty(t, rep.Reason)
	}
	// The outcome commit handed both runs over.
	require.Equal(t, []string{"1|completed"}, runStates(t, st.sqlDB, id1))
	require.Equal(t, []string{"1|completed"}, runStates(t, st.sqlDB, id2))
	pending, err := st.runs.PendingSubagentTaskResults(context.Background())
	require.NoError(t, err)
	require.Empty(t, pending)
	require.Empty(t, hostRows(t, st.sqlDB, "agent-wait"))
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-wait' AND kind = 'host'`))
}

// TestWaitAtCapReturnsRunningWithoutReport: a task still running when
// the cap passes comes back as running with no report; its report
// follows later as one host row.
func TestWaitAtCapReturnsRunningWithoutReport(t *testing.T) {
	child := newChildFixture()
	st := wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`)),
		stackLLM(t, modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())),
		func(opts *agent.UserAgentManagerOptions) { opts.SubagentWaitCap = 80 * time.Millisecond },
	)
	hold := st.holdNextOutcome()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-cap", "conn-1", sc, "go", &st.entry)
	hold.await(t)
	executionID := taskID(t, st, itemID)

	st.parent.Load(
		openaiTool("call-2", "wait", waitArgs(executionID)),
		openaiAnswer("first"),
		openaiAnswer("ack"),
	)
	hold.open()
	require.Equal(t, "first", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-cap")
	require.Equal(t, `[{"subagent":"Researcher","execution_id":"`+executionID+`","status":"running"}]`,
		outcomeText(t, rows, "wait"))
	require.Equal(t, "running|0", scalar(t, st.sqlDB,
		`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE execution_id = ?`, executionID))
	require.Empty(t, hostRows(t, st.sqlDB, "agent-cap"))

	// The report arrives later as one host row.
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-cap' AND is_host = 1`)
	hosts := hostRows(t, st.sqlDB, "agent-cap")
	require.Len(t, hosts, 1)
	require.Contains(t, hosts[0].Text, "Provider A wins")
	require.Equal(t, "completed", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID))
}

// TestWaitOnDeliveredTaskReturnsStatusWithoutReport: a task already
// ended whose report was delivered comes back with its status and no
// report — wait can be called again with the same ids.
func TestWaitOnDeliveredTaskReturnsStatusWithoutReport(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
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
			`SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID) == "completed"
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state FROM queue_items WHERE agent_id = 'agent-delivered' AND kind = 'host'`) == "completed"
	}, 5*time.Second, 10*time.Millisecond)

	// The next prompt's model calls wait with the delivered id.
	st.load([]modeldouble.Reply{
		openaiTool("call-2", "wait", waitArgs(executionID)),
		openaiAnswer("again"),
	})
	_, answer = st.run(t, "agent-delivered", "conn-2", "check")
	require.Equal(t, "again", answer)
	require.Equal(t, `[{"subagent":"Researcher","execution_id":"`+executionID+`","status":"completed"}]`,
		outcomeText(t, storedRows(t, st.sqlDB, "agent-delivered"), "wait"))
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
				modelCall{"call-1", "task", `{"subagent":"Researcher","request":"look up a"}`},
				modelCall{"call-2", "task", `{"subagent":"Researcher","request":"look up b"}`},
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
		openaiTool("call-3", "wait", waitArgs(ids...)),
		openaiAnswer("first"),
		openaiAnswer("second"),
	)
	close(stall.release)
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM tool_invocations WHERE agent_id = 'agent-midway' AND call_id = 'call-3'`)

	// One child ends while the wait is blocked; the other stays parked.
	st.child.OpenGate("child1")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM subagent_task_runs WHERE finished_ms IS NOT NULL`)
	endedID := scalar(t, st.sqlDB, `SELECT execution_id FROM subagent_task_runs WHERE finished_ms IS NOT NULL`)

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
	require.Equal(t, endedID, hosts[0].ExecutionID)
	require.Contains(t, hosts[0].Text, "ended report")
	require.Equal(t, "completed", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE execution_id = ?`, endedID))

	// The other child still runs and reports once too.
	st.child.OpenGate("child2")
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-midway' AND is_host = 1`)
	hosts = hostRows(t, st.sqlDB, "agent-midway")
	require.Len(t, hosts, 2)
	for _, id := range ids {
		require.Equal(t, "1|completed", strings.Join(runStates(t, st.sqlDB, id), ","))
		count := 0
		for _, host := range hosts {
			if host.ExecutionID == id {
				count++
			}
		}
		require.Equal(t, 1, count, "run %s must land exactly once", id)
	}
}

// TestStopEndsChildrenAsStoppedWithoutReport: stop ends the named
// child's turn as stopped with reason "stopped by model" and no report
// follows; the parent goes on.
func TestStopEndsChildrenAsStoppedWithoutReport(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
		},
		[]modeldouble.Reply{parked()})
	hold := st.holdNextOutcome()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-stop", "conn-1", sc, "go", &st.entry)
	hold.await(t)
	executionID := taskID(t, st, itemID)

	st.parent.Load(
		openaiTool("call-2", "stop", stopArgs(executionID)),
		openaiAnswer("done"),
	)
	hold.open()
	require.Equal(t, "done", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-stop")
	require.Equal(t, `[{"subagent":"Researcher","execution_id":"`+executionID+`","status":"stopped"}]`,
		outcomeText(t, rows, "stop"))
	require.Equal(t, "stopped|stopped by model", scalar(t, st.sqlDB,
		`SELECT state || '|' || COALESCE(reason, '') FROM subagent_task_runs WHERE execution_id = ?`, executionID))
	require.Empty(t, hostRows(t, st.sqlDB, "agent-stop"))
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-stop' AND kind = 'host'`))
}

// TestWaitAndStopNotFoundAreToolErrors: an unknown id is a failed
// outcome carrying the tool's own error text; the parent continues.
func TestWaitAndStopNotFoundAreToolErrors(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "wait", `{"execution_ids":["nope"]}`),
			openaiTool("call-2", "stop", `{"execution_ids":["nope"]}`),
			openaiAnswer("continued"),
		}, nil)
	_, answer := st.run(t, "agent-nope", "conn-1", "go")
	require.Equal(t, "continued", answer)

	var failures []string
	for _, row := range storedRows(t, st.sqlDB, "agent-nope") {
		result := toolResultOf(row)
		if result == nil || (result.Name != "wait" && result.Name != "stop") {
			continue
		}
		require.NotNil(t, row.Message.Extra[backend.ExtraToolError], "a refusal is an errored outcome")
		text, ok := row.Message.Extra[backend.ExtraToolError].(string)
		require.True(t, ok)
		failures = append(failures, text)
	}
	require.Equal(t, []string{
		`wait: execution "nope" not found for this agent`,
		`stop: execution "nope" not found for this agent`,
	}, failures)
}

// TestWaitWithoutIDsNamesRunningTasks: wait with no ids names every
// task running when the call starts, in registry order.
func TestWaitWithoutIDsNamesRunningTasks(t *testing.T) {
	child := newChildFixture()
	stall := &gatedTool{name: "stall", entered: make(chan struct{}), release: make(chan struct{})}
	st := wireSubagentStack(t, child, everyAgent,
		stackLLM(t,
			openaiToolCalls(
				modelCall{"call-1", "task", `{"subagent":"Researcher","request":"look up a"}`},
				modelCall{"call-2", "task", `{"subagent":"Researcher","request":"look up b"}`},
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
		openaiTool("call-3", "wait", `{}`),
		openaiAnswer("done"),
	)
	close(stall.release)
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM tool_invocations WHERE agent_id = 'agent-noargs' AND call_id = 'call-3'`)
	st.child.OpenGate("never")
	require.Equal(t, "done", parentAnswer(t, c))

	out := decodeReports(t, outcomeText(t, storedRows(t, st.sqlDB, "agent-noargs"), "wait"))
	require.Len(t, out, 2)
	// Registry order is the order the tasks were created in.
	regOrder := []string{
		scalar(t, st.sqlDB, `SELECT execution_id FROM subagent_tasks ORDER BY created_ms, execution_id LIMIT 1`),
		scalar(t, st.sqlDB, `SELECT execution_id FROM subagent_tasks ORDER BY created_ms DESC, execution_id DESC LIMIT 1`),
	}
	require.Equal(t, regOrder[0], out[0].ExecutionID)
	require.Equal(t, regOrder[1], out[1].ExecutionID)
	for _, rep := range out {
		require.Equal(t, "completed", rep.Status)
		require.Equal(t, "done", rep.Response)
	}
}

// TestWaitAndStopDefinitionsReadAsSpecified: the pinned descriptions
// reach the model with the exact text; the stop tool requires
// execution_ids and wait does not.
func TestWaitAndStopDefinitionsReadAsSpecified(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{openaiAnswer("ok")}, nil)
	_, answer := st.run(t, "agent-defs", "conn-1", "hello")
	require.Equal(t, "ok", answer)

	calls := st.parent.Calls()
	require.NotEmpty(t, calls)

	waitDesc, waitRequired := toolDefinition(t, calls[0], "wait")
	require.Equal(t, "Block until the given subagent tasks have ended or five minutes pass. "+
		"Returns each task's status and report. Use it only when you cannot continue without the results: "+
		"reports also arrive on their own. If the five minutes pass with tasks still running, call wait again "+
		"with the same ids to keep waiting.", waitDesc)
	require.NotContains(t, waitRequired, "execution_ids")

	stopDesc, stopRequired := toolDefinition(t, calls[0], "stop")
	require.Equal(t, "Stop subagent tasks that are still running. Their turns end as stopped and no report follows.", stopDesc)
	require.Equal(t, []string{"execution_ids"}, stopRequired)
}

// toolDefinition reads one advertised tool's description and required
// argument names from a recorded call's tools.
func toolDefinition(t *testing.T, call modeldouble.Call, name string) (string, []string) {
	t.Helper()
	for _, tool := range call.Tools {
		if tool.Name != name {
			continue
		}
		var required []string
		if tool.ParamsOneOf != nil {
			sc, err := tool.ToJSONSchema()
			require.NoError(t, err)
			required = sc.Required
		}
		return tool.Desc, required
	}
	t.Fatalf("no %q tool advertised in %v", name, callToolNames(call))
	return "", nil
}

// TestWaitReturnsWhenWatchedChildIsStopped: stopping a watched child —
// the user's pill stop or the model's stop — releases the wait at once
// with the stopped envelope and its reason; the lane is not held to the
// cap and the stopped task is never answered as running.
func TestWaitReturnsWhenWatchedChildIsStopped(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
		},
		[]modeldouble.Reply{parked()})
	hold := st.holdNextOutcome()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-waitstop", "conn-1", sc, "go", &st.entry)
	hold.await(t)
	waitCalls(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	st.parent.Load(
		openaiTool("call-2", "wait", waitArgs(executionID)),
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
		`[{"subagent":"Researcher","execution_id":"`+executionID+`","status":"stopped","reason":"stopped by user"}]`,
		outcomeText(t, storedRows(t, st.sqlDB, "agent-waitstop"), "wait"))
	require.Equal(t, "stopped|stopped by user", scalar(t, st.sqlDB,
		`SELECT state || '|' || COALESCE(reason, '') FROM subagent_task_runs WHERE execution_id = ?`, executionID))
	require.Empty(t, hostRows(t, st.sqlDB, "agent-waitstop"))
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
				modelCall{"call-1", "task", `{"subagent":"Researcher","request":"look up a"}`},
				modelCall{"call-2", "task", `{"subagent":"Researcher","request":"look up b"}`},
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
			modelCall{"call-3", "wait", waitArgs(id1)},
			modelCall{"call-4", "wait", waitArgs(id2)},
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
		if result == nil || result.Name != "wait" {
			continue
		}
		seen[result.CallID] = resultText(result)
	}
	// Each child took whichever scripted answer it was served; its own
	// wait must carry that child's report, not the other's.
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
	require.Equal(t, map[string]string{
		"call-3": `[{"subagent":"Researcher","execution_id":"` + id1 + `","status":"completed","response":"` + body1 + `"}]`,
		"call-4": `[{"subagent":"Researcher","execution_id":"` + id2 + `","status":"completed","response":"` + body2 + `"}]`,
	}, seen)
	require.Equal(t, []string{"1|completed"}, runStates(t, st.sqlDB, id1))
	require.Equal(t, []string{"1|completed"}, runStates(t, st.sqlDB, id2))
	require.Empty(t, hostRows(t, st.sqlDB, "agent-2wait"))
}
