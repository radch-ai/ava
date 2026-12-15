package agent_test

// Lifecycle pins: the pause gate arms only while work waits — a
// paused queue never drops or auto-runs pending work, and it
// releases its worker — while an empty-queue failure never pauses;
// the manager-owned state (pause flag, subscribers) survives the
// worker's exit, with an explicit selection restarting execution.

import (
	"context"
	"sync/atomic"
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

// failThenQuick resolver: fails until flipped, then serves through the
// real backend. (Resolver-side failure injection: the scenario needs
// resolution itself to fail while work queues behind it.)
type failThenQuick struct {
	quick atomic.Bool
	runs  *backend.RunService
}

func (f *failThenQuick) resolve(ctx context.Context, entry *apitypes.ModelEntry) (backend.ResolvedModel, error) {
	if f.quick.Load() {
		return f.runs.ResolveModel(ctx, entry)
	}
	return backend.ResolvedModel{}, context.DeadlineExceeded
}

func TestPausedPendingWorkStaysIntact(t *testing.T) {
	b := newStackBackend(t)
	quickSess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "resumed"))
	entry := registerProvider(t, b, quickSess, apitypes.ProviderProtocolOpenAI, "sk-test")
	r := &failThenQuick{runs: b.runs}

	mgr := stackLaneManager(t, b, r.resolve)

	c, sc := wsPair(t)

	// A claims and fails at message level while B already waits
	// behind it — the gate arms because work was queued before the
	// failure.
	submitStackEntry(t, mgr, "agent-paused", "conn-1", sc, "fails", &entry)
	bID, err := admitItem(t, mgr, "agent-paused", "conn-1", sc, "survivor", &entry, "")
	require.NoError(t, err)
	readUntilError(t, c)
	snapshot := readQueueState(t, c)
	require.True(t, snapshot.Paused)
	require.Len(t, snapshot.Items, 1)
	require.Equal(t, bID, snapshot.Items[0].ID, "B stays pending behind the gate")

	// The paused queue releases its worker — nothing may run — but
	// the manager-owned state keeps the items and the pause intact,
	// and no respawn loop spins against the gate.
	require.Eventually(t, func() bool {
		return agent.Worker(mgr, "agent-paused") == nil
	}, 2*time.Second, 5*time.Millisecond, "paused waiting work releases the worker")

	// The explicit selection resumes: B runs. The caller's current
	// selection rides the send-now — a paused rebind would otherwise
	// hand B default routing, and this stack has no default row.
	r.quick.Store(true)
	_, err = mgr.SendNow("agent-paused", bID, &entry)
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "resumed", p.Content)
}

func TestEmptyQueueFailureNeverPausesAndStateSurvivesEviction(t *testing.T) {
	b := newStackBackend(t)
	// Resolver-side failure injection: every resolution fails by
	// design, so no provider is registered and the model never runs.
	r := &failThenQuick{runs: b.runs}
	resolverCalls := atomic.Int32{}
	resolver := func(ctx context.Context, entry *apitypes.ModelEntry) (backend.ResolvedModel, error) {
		resolverCalls.Add(1)
		return r.resolve(ctx, entry)
	}

	mgr := stackLaneManager(t, b, resolver)

	c, sc := wsPair(t)

	// A message-level failure with nothing waiting never arms the
	// pause gate: the closing snapshot is unpaused.
	submit(t, mgr, "agent-evict", "conn-1", sc, "fails")
	readUntilError(t, c)
	snapshot := readQueueState(t, c)
	require.False(t, snapshot.Paused, "an empty queue never pauses")
	// The worker exits as soon as the failed run leaves nothing
	// runnable; the attached connection keeps the manager-owned
	// state alive past the exit.
	require.Eventually(t, func() bool {
		return agent.Worker(mgr, "agent-evict") == nil
	}, 2*time.Second, 5*time.Millisecond, "the quiet queue releases the worker")
	require.Equal(t, 1, agent.ConnCount(mgr, "agent-evict"))

	// A later prompt runs normally after the failure — no explicit
	// selection needed — respawning a worker: it fails too, and with
	// nothing behind it the queue still does not pause.
	_, err := admitItem(t, mgr, "agent-evict", "conn-1", sc, "after eviction", nil, "")
	require.NoError(t, err)
	readUntilError(t, c)
	// Two resolves per prompt: the checker's measurement (degraded by
	// the resolver error) and the run's own.
	require.Equal(t, int32(4), resolverCalls.Load(), "each prompt ran without an explicit selection")
	snapshot = readQueueState(t, c)
	require.False(t, snapshot.Paused)
	require.Empty(t, snapshot.Items)
}

func TestStopInterruptsAndHoldsQueue(t *testing.T) {
	b := newStackBackend(t)
	parkedSess := testprovidertest.Session(t, parkedText("slow "))
	parkedEntry := registerProvider(t, b, parkedSess, apitypes.ProviderProtocolOpenAI, "sk-test")
	quickSess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "quick answer"))
	quickEntry := registerProvider(t, b, quickSess, apitypes.ProviderProtocolOpenAI, "sk-test")

	var quickHits atomic.Int32
	resolver := func(ctx context.Context, entry *apitypes.ModelEntry) (backend.ResolvedModel, error) {
		if entry != nil && entry.ProviderID == quickEntry.ProviderID {
			quickHits.Add(1)
		}
		return b.runs.ResolveModel(ctx, entry)
	}
	mgr := stackLaneManager(t, b, resolver)

	c, sc := wsPair(t)

	// A parks mid-stream with B waiting behind it.
	submitStackEntry(t, mgr, "agent-stop", "conn-1", sc, "slow question", &parkedEntry)
	bID, err := admitItem(t, mgr, "agent-stop", "conn-1", sc, "b waits", &quickEntry, "")
	require.NoError(t, err)
	for {
		ev := readEvent(t, c)
		if ev.Type == wstypes.EventTypeMessageChunk {
			break
		}
	}

	// Stop: the gate arms first — the paused snapshot is on the wire
	// before the interrupted run settles.
	mgr.Interrupt("agent-stop")
	snapshot := readQueueState(t, c)
	require.True(t, snapshot.Paused)
	require.Len(t, snapshot.Items, 1)
	require.Equal(t, bID, snapshot.Items[0].ID)

	// The parked run settles its partial — a stop, not a failure —
	// and B does not run behind it.
	_, settled := readUntilSettled(t, c)
	require.Equal(t, "slow ", settled.Content)
	require.Equal(t, apitypes.ItemStopped, settled.Event.Outcome)
	require.Zero(t, quickHits.Load(), "the held queue ran nothing behind the stop")

	// Send immediately is the resume: B runs on its own selection.
	_, err = mgr.SendNow("agent-stop", bID, nil)
	require.NoError(t, err)
	_, resumed := readUntilMessage(t, c)
	require.Equal(t, "quick answer", resumed.Content)
	require.Equal(t, int32(1), quickHits.Load())
}
