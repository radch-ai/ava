package agent_test

// Lifecycle pins: a failure stamps same-model queued entries paused and
// leaves them in the list; a paused-only queue releases its worker but
// keeps its manager-owned state; Stop sets the lane hold and send-now
// clears it.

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

	// A's prep fails at message level while B waits behind it on the
	// same model: both entries stay in the list paused, with the hold
	// clear.
	submitStackEntry(t, mgr, "agent-paused", "conn-1", sc, "fails", &entry)
	bID, err := admitItem(t, mgr, "agent-paused", "conn-1", sc, "survivor", &entry, "")
	require.NoError(t, err)
	readUntilError(t, c)
	snapshot := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return len(p.Items) == 2 && p.Items[0].Status == "paused" && p.Items[1].Status == "paused"
	})
	require.False(t, snapshot.Held)
	require.Equal(t, bID, snapshot.Items[1].ID, "B stays in place behind the failed entry")
	require.Equal(t, "model failed", snapshot.Items[1].PauseReason)

	// The paused-only queue releases its worker — nothing may run — but
	// the manager-owned state keeps the items intact without respawn looping.
	require.Eventually(t, func() bool {
		return agent.Worker(mgr, "agent-paused") == nil
	}, 2*time.Second, 5*time.Millisecond, "paused waiting work releases the worker")

	// Edit resumes B in place on the now-working resolver; the failed
	// entry stays paused untouched.
	r.quick.Store(true)
	require.NoError(t, mgr.EditUpdate("agent-paused", bID, "survivor", wstypes.QueueItemKindPrompt, &entry))
	_, p := readUntilMessage(t, c)
	require.Equal(t, "resumed", p.Content)
	final := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return len(p.Items) == 1 && p.Items[0].ID != bID
	})
	require.Equal(t, "paused", final.Items[0].Status)
	require.False(t, final.Held)
}

func TestEmptyQueueFailureKeepsHoldClearAndStateSurvivesEviction(t *testing.T) {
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

	// A prep failure with nothing queued stamps only its own entry; the
	// hold stays clear.
	submit(t, mgr, "agent-evict", "conn-1", sc, "fails")
	readUntilError(t, c)
	snapshot := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return len(p.Items) == 1 && p.Items[0].Status == "paused"
	})
	require.False(t, snapshot.Held, "a failure never sets the hold")
	// The worker exits as soon as the failed entry is paused; the
	// attached connection keeps the manager-owned state alive past exit.
	require.Eventually(t, func() bool {
		return agent.Worker(mgr, "agent-evict") == nil
	}, 2*time.Second, 5*time.Millisecond, "the quiet queue releases the worker")
	require.Equal(t, 1, agent.ConnCount(mgr, "agent-evict"))

	// A later prompt runs normally after the failure — no explicit
	// selection needed — respawning a worker; it fails too, stamping
	// only itself (the earlier entry is already paused).
	_, err := admitItem(t, mgr, "agent-evict", "conn-1", sc, "after eviction", nil, "")
	require.NoError(t, err)
	readUntilError(t, c)
	snapshot = queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return len(p.Items) == 2 && p.Items[0].Status == "paused" && p.Items[1].Status == "paused"
	})
	require.False(t, snapshot.Held)
	require.Equal(t, int32(2), resolverCalls.Load(), "each prompt's prep resolves once")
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

	// Stop sets the hold first — the snapshot is on the wire before the
	// interrupted run settles.
	mgr.Interrupt("agent-stop")
	snapshot := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool { return p.Held })
	require.Len(t, snapshot.Items, 1)
	require.Equal(t, bID, snapshot.Items[0].ID)
	require.Equal(t, "queued", snapshot.Items[0].Status)

	// The parked run settles its partial — a stop, not a failure — and
	// B does not run behind it.
	_, settled := readUntilSettled(t, c)
	require.Equal(t, "slow ", settled.Content)
	require.Equal(t, apitypes.ItemStopped, settled.Event.Outcome)
	require.Zero(t, quickHits.Load(), "the held queue ran nothing behind the stop")

	// Send now is the resume: it clears the hold and runs B on its own
	// admitted selection.
	require.NoError(t, mgr.SendNow("agent-stop", bID))
	_, resumed := readUntilMessage(t, c)
	require.Equal(t, "quick answer", resumed.Content)
	require.Equal(t, int32(1), quickHits.Load())
}
