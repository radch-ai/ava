package agent_test

// The running pill's wire and the user's child stop: the registry's
// start and end signals reach the agent's subscribers as
// subagent_task_started and subagent_task_ended events, a socket
// syncing while children run gets one started event per running child
// after sync_ready, and the manager's stop cancels one child turn with
// reason "stopped by user".

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
	"github.com/radch-ai/ava/gateway/wstypes"
)

// seedParentAgent gives one agent its row and active thread — the shape
// the lazy journal seeds on admission.
func seedParentAgent(t *testing.T, sqlDB *sql.DB, agentID string) {
	t.Helper()
	threadID := agentID + "-t1"
	tx, err := sqlDB.Begin()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`INSERT INTO agents (id, name, icon, soul_personality, soul_identity,
		operating_instructions, tools_context, active_thread_id)
		VALUES (?, ?, 'globe', '', '', '', '', ?) ON CONFLICT(id) DO NOTHING`, agentID, agentID, threadID)
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO threads (id, agent_id) VALUES (?, ?) ON CONFLICT(id) DO NOTHING`, threadID, agentID)
	require.NoError(t, err)
	// Every subagent already seeded is enabled for the agent: the task
	// save path reads the membership on every write.
	_, err = tx.Exec(`INSERT OR IGNORE INTO agent_subagent_memberships (agent_id, subagent_id, enabled)
		SELECT ?, id, 1 FROM subagents`, agentID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
}

// TestManagerStopSubagentTaskStopsChildWithUserReason: the manager's
// stop cancels one running child under the user reason, the run row
// reads stopped by user, and no report follows.
func TestManagerStopSubagentTaskStopsChildWithUserReason(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{parked()})
	itemID, answer := st.run(t, "agent-stopuser", "conn-1", "go")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)

	require.False(t, st.mgr.StopSubagentTask("agent-stopuser", "nope"), "an unknown id stops nothing")
	require.True(t, st.mgr.StopSubagentTask("agent-stopuser", executionID))
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state || '|' || COALESCE(reason, '') FROM subagent_task_runs WHERE task_id = ?`,
			executionID) == "stopped|stopped by user"
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return !st.mgr.StopSubagentTask("agent-stopuser", executionID)
	}, 5*time.Second, 10*time.Millisecond, "a settled child cannot be stopped again")
	time.Sleep(60 * time.Millisecond)
	require.Empty(t, hostRows(t, st.sqlDB, "agent-stopuser"))
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-stopuser' AND kind = 'host'`))

	st.parent.Load(openaiAnswer("noted"))
	_, answer = st.run(t, "agent-stopuser", "conn-2", "next")
	require.Equal(t, "noted", answer)
	hosts := hostRows(t, st.sqlDB, "agent-stopuser")
	require.Len(t, hosts, 1)
	require.NotNil(t, hosts[0].Update)
	require.Equal(t, backend.TaskUpdateType, hosts[0].Update.Type)
	require.Equal(t, backend.TaskEventStopped, hosts[0].Update.Event)
	require.Equal(t, backend.ReasonStoppedByUser, hosts[0].Update.Payload.(map[string]any)["reason"])
}

// TestSubagentTaskEventsCarryPillData: the started event carries the
// pill's data — execution id, subagent identity and name, initial
// prompt, resolved model — and the ended event retires the same id.
func TestSubagentTaskEventsCarryPillData(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
			openaiAnswer("noted"),
		},
		[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-events", "conn-1", sc, "go", &st.entry)

	var started *wstypes.SubagentTaskStartedEvent
	for started == nil {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeSubagentTaskStarted {
			continue
		}
		payload := eventPayload[wstypes.SubagentTaskStartedEvent](t, ev)
		started = &payload
	}
	require.Equal(t, taskID(t, st, itemID), started.TaskID)
	require.Equal(t, backend.TaskKindSubagent, started.Kind)
	require.Equal(t, "Researcher", started.SubagentName)
	require.Equal(t, "compare providers", started.InitialPrompt)
	require.Equal(t, "child-model", started.Model)

	// Let the parent's run settle before the child finishes: a report
	// ready mid-run would be drained into the parent's next model call
	// instead of being delivered as a host item.
	require.Equal(t, "started it", parentAnswer(t, c))
	// Release the child: its turn settles, so the ended event retires
	// the same execution id.
	st.child.OpenGate("never")
	var ended *wstypes.SubagentTaskEndedEvent
	for ended == nil {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeSubagentTaskEnded {
			continue
		}
		payload := eventPayload[wstypes.SubagentTaskEndedEvent](t, ev)
		ended = &payload
	}
	require.Equal(t, started.TaskID, ended.TaskID)

	// Let the host-started run finish before the store closes.
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-events' AND kind = 'host' AND state = 'completed'`)
}

// TestSyncBacklogCarriesRunningSubagents: a socket syncing while
// children run receives, after sync_ready, one started event per
// running child, so the pill survives a reload.
func TestSyncBacklogCarriesRunningSubagents(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiToolCalls(
				modelCall{"call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"look up a"}}`},
				modelCall{"call-2", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"look up b"}}`},
			),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done()),
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done()),
		})
	_, answer := st.run(t, "agent-backlog", "conn-1", "two tasks")
	require.Equal(t, "started it", answer)
	waitCalls(t, st.child, 2)

	c2, sc2 := wsPair(t)
	readSyncReady(t, st.mgr, "agent-backlog", "conn-2", sc2, c2)
	var started []wstypes.SubagentTaskStartedEvent
	for len(started) < 2 {
		ev := readEvent(t, c2)
		if ev.Type != wstypes.EventTypeSubagentTaskStarted {
			continue
		}
		started = append(started, eventPayload[wstypes.SubagentTaskStartedEvent](t, ev))
	}
	require.NotEqual(t, started[0].TaskID, started[1].TaskID)
	for _, ev := range started {
		require.Equal(t, "Researcher", ev.SubagentName)
		require.Equal(t, "child-model", ev.Model)
	}
}

// TestDeliverPendingSubagentResultsWakesEachParentOnce: rows the
// previous process saved but never handed over — two tasks of one
// parent agent, one of another — become one host item per parent agent
// at boot; after both woken runs settle every run row reads completed
// and each parent thread holds one host row per result.
func TestDeliverPendingSubagentResultsWakesEachParentOnce(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{openaiAnswer("noted")}, nil)
	ctx := context.Background()
	_, err := st.sqlDB.Exec(`INSERT INTO subagents (id, name, icon, calling_agent_description,
		soul_personality, soul_identity, operating_instructions, tools_context)
		VALUES ('librarian', 'Librarian', 'globe', 'Finds sources', 'patient', 'shelves', 'cite', 'card')`)
	require.NoError(t, err)
	seedParentAgent(t, st.sqlDB, "agent-a")
	seedParentAgent(t, st.sqlDB, "agent-b")

	// What the ended-but-never-handed-over rows look like: the finish
	// record committed while no live registry held the report.
	end := func(executionID, agentID, request, report string) {
		t.Helper()
		task, err := st.runs.StartSubagentTask(ctx, executionID,
			backend.SubagentTaskParent{AgentID: agentID, ItemID: "item-" + executionID, InvocationID: "inv-" + executionID},
			"librarian", request)
		require.NoError(t, err)
		require.NoError(t, st.runs.EndSubagentTaskRun(ctx, *task, "", []backend.ThreadMessageDraft{{
			RunID: task.ThreadRunID(),
			Message: &schema.AgenticMessage{
				Role:          schema.AgenticRoleTypeAssistant,
				ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.AssistantGenText{Text: report})},
			},
		}}))
	}
	end("exec-a1", "agent-a", "first", "report one")
	end("exec-a2", "agent-a", "second", "report two")
	end("exec-b1", "agent-b", "third", "report three")

	st.parent.Load(openaiAnswer("noted"), openaiAnswer("noted"))
	require.NoError(t, st.mgr.DeliverPendingSubagentResults(ctx))

	// One accepted host item per parent agent, results grouped in order.
	require.Equal(t, 1, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-a' AND kind = 'host'`))
	require.Equal(t, 1, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-b' AND kind = 'host'`))
	require.Equal(t, "subagent results: Librarian, Librarian", scalar(t, st.sqlDB,
		`SELECT content FROM queue_items WHERE agent_id = 'agent-a' AND kind = 'host'`))
	require.Equal(t, "subagent results: Librarian", scalar(t, st.sqlDB,
		`SELECT content FROM queue_items WHERE agent_id = 'agent-b' AND kind = 'host'`))

	eventuallyCount(t, st.sqlDB, 3, `SELECT COUNT(*) FROM subagent_task_runs WHERE state = 'completed'`)
	require.Equal(t, 2, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-a' AND is_host = 1`))
	require.Equal(t, 1, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-b' AND is_host = 1`))

	hostsA := hostRows(t, st.sqlDB, "agent-a")
	require.Len(t, hostsA, 2)
	for i, want := range []struct{ taskID, report string }{
		{"exec-a1", "report one"},
		{"exec-a2", "report two"},
	} {
		require.NotNil(t, hostsA[i].Update)
		require.Equal(t, backend.TaskUpdateType, hostsA[i].Update.Type)
		require.Equal(t, backend.TaskEventFinished, hostsA[i].Update.Event)
		require.Equal(t, want.taskID, hostsA[i].Update.TaskID)
		require.Equal(t, want.report, hostsA[i].Update.Payload.(map[string]any)["report"])
	}
	hostsB := hostRows(t, st.sqlDB, "agent-b")
	require.Len(t, hostsB, 1)
	require.NotNil(t, hostsB[0].Update)
	require.Equal(t, backend.TaskUpdateType, hostsB[0].Update.Type)
	require.Equal(t, backend.TaskEventFinished, hostsB[0].Update.Event)
	require.Equal(t, "exec-b1", hostsB[0].Update.TaskID)
	require.Equal(t, "report three", hostsB[0].Update.Payload.(map[string]any)["report"])
}
