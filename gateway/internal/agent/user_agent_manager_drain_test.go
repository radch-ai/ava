package agent_test

// Drain pins: shutdown must not kill an active run mid-persist —
// Drain interrupts every lane, and each interrupted run settles its
// partial answer into the thread before the process is free to exit.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

func TestDrainInterruptsAndSettlesRuns(t *testing.T) {
	b := newStackBackend(t)
	sess := testprovidertest.Session(t, parkedText("par "))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)
	sqlDB := b.sqlDB

	c, sc := wsPair(t)

	itemID := submitStackEntry(t, mgr, "agent-drain", "conn-1", sc, "hi", &entry)

	// The run is streaming its partial; wait for it to reach the
	// wire so there is something worth settling.
	for {
		ev := readEvent(t, c)
		if ev.Type == wstypes.EventTypeMessageChunk {
			break
		}
	}

	mgr.Drain(3 * time.Second)

	// The interrupted run settled: the partial became the stopped
	// item's final row, and it committed before Drain returned.
	_, p := readUntilSettled(t, c)
	require.Equal(t, itemID, p.ID)
	require.Equal(t, apitypes.ItemStopped, p.Event.Outcome)
	require.Equal(t, "par ", p.Content)

	rows := storedRows(t, sqlDB, "agent-drain")
	require.Len(t, rows, 2, describe(rows))
	require.Equal(t, apitypes.ThreadRoleUser, rows[0].Role)
	require.Equal(t, apitypes.ThreadRoleAssistant, rows[1].Role)
	require.Equal(t, "par ", rows[1].Content)
	require.Equal(t, itemID, rows[1].RunID)

	require.False(t, agent.LaneStatus(mgr, "agent-drain").Working)
}

// Drain cancels detached subagent children and waits for them to settle
// before returning, so storage never closes under a live child turn.
func TestDrainStopsAndWaitsForDetachedChildren(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		},
		[]testprovider.Reply{parked()})
	itemID, answer := st.run(t, "agent-drainchild", "conn-1", "go")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitForRequests(t, st.child, 1)

	st.mgr.Drain(2 * time.Second)

	require.Equal(t, "stopped|gateway shutting down", scalar(t, st.sqlDB,
		`SELECT state || '|' || COALESCE(reason, '') FROM subagent_task_runs WHERE execution_id = ?`, executionID),
		"the child settled before Drain returned")
	require.Zero(t, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE execution_id = ? AND state = 'running'`, executionID))
}

// Drain ends the queue for good: a drained worker exits with the
// manager's root context, and no replacement spawns behind it — the
// gate would hold every claim anyway.
func TestDrainStopsWorkersWithoutRespawn(t *testing.T) {
	b := newStackBackend(t)
	// Resolver-side failure injection: the scenario needs every run to
	// fail at message level, so the stub stands in for the real
	// resolver and the model is never reached.
	failing := func(context.Context, *apitypes.ModelEntry) (backend.ResolvedModel, error) {
		return backend.ResolvedModel{}, errors.New("no default model set")
	}
	mgr := stackLaneManager(t, b, failing)

	c, sc := wsPair(t)

	// The first run fails with the second item waiting; both are
	// stamped paused (same default model), so the queue releases its
	// worker without a respawn loop.
	submit(t, mgr, "agent-drainstop", "conn-1", sc, "hi")
	submit(t, mgr, "agent-drainstop", "conn-1", sc, "again")

	snapshot := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		if len(p.Items) != 2 {
			return false
		}
		for _, it := range p.Items {
			if it.Status != "paused" {
				return false
			}
		}
		return true
	})
	require.False(t, snapshot.Held)
	// The paused queue has already released its worker — nothing may
	// run — and its state waits for Drain without a respawn loop.
	require.Nil(t, agent.Worker(mgr, "agent-drainstop"),
		"a paused queue with waiting work holds no worker")

	mgr.Drain(time.Second)

	require.Eventually(t, func() bool {
		return agent.Worker(mgr, "agent-drainstop") == nil
	}, 2*time.Second, 20*time.Millisecond,
		"a drained worker exits with the manager root and no replacement spawns")
}
