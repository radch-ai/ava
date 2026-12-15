package agent_test

// Send-immediately pins at the run level: promoting a pending item
// interrupts the active run, the interrupted run settles first,
// and the selected item executes next — once — before the remaining
// FIFO, which then continues on its own.

import (
	"context"
	"sync"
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

// TestClaimSnapshotPrecedesFirstChunk pins the ordering the UI
// depends on: the queue publishes the waiting→executing transition —
// the item's persisted user-row identity included — before any
// streamed output, so a subscriber shows the user's message
// immediately instead of waiting for the run to settle.
func TestClaimSnapshotPrecedesFirstChunk(t *testing.T) {
	b := newStackBackend(t)
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "quick answer"))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	itemID := submitStackEntry(t, mgr, "agent-claim-order", "conn-1", sc, "visible early", &entry)

	for {
		ev := readEvent(t, c)
		if ev.Type == wstypes.EventTypeMessageChunk {
			t.Fatal("the first chunk arrived before the claim snapshot")
		}
		if ev.Type != wstypes.EventTypeQueueState {
			continue
		}
		snapshot := eventPayload[wstypes.QueueStateEvent](t, ev)
		if snapshot.Active == nil {
			continue
		}
		require.Equal(t, itemID, snapshot.Active.ID)
		require.NotEmpty(t, snapshot.Active.UserMessageID,
			"the claim snapshot names the persisted user row")
		return
	}
}

func TestSendNowInterruptsActiveAndRunsSelectedNext(t *testing.T) {
	b := newStackBackend(t)
	parkedSess := testprovidertest.Session(t, parkedText("slow "))
	parkedEntry := registerProvider(t, b, parkedSess, apitypes.ProviderProtocolOpenAI, "sk-test")
	quickSess := testprovidertest.Session(t,
		testprovider.TextStream("resp-1", "final_answer", "quick answer"),
		testprovider.TextStream("resp-2", "final_answer", "quick answer"))
	quickEntry := registerProvider(t, b, quickSess, apitypes.ProviderProtocolOpenAI, "sk-test")

	var quickHits atomic.Int32
	resolve := func(ctx context.Context, entry *apitypes.ModelEntry) (backend.ResolvedModel, error) {
		if entry != nil && entry.ProviderID == quickEntry.ProviderID {
			quickHits.Add(1)
		}
		return b.runs.ResolveModel(ctx, entry)
	}

	mgr := stackLaneManager(t, b, resolve)

	c, sc := wsPair(t)

	// A parks mid-stream; B and C wait behind it, both quick.
	submitStackEntry(t, mgr, "agent-sendnow", "conn-1", sc, "slow question", &parkedEntry)
	_, err := admitItem(t, mgr, "agent-sendnow", "conn-1", sc, "b waits", &quickEntry, "")
	require.NoError(t, err)
	cID, err := admitItem(t, mgr, "agent-sendnow", "conn-1", sc, "c chosen", &quickEntry, "")
	require.NoError(t, err)

	// The parked run's first chunk is on the wire.
	for {
		ev := readEvent(t, c)
		if ev.Type == wstypes.EventTypeMessageChunk {
			break
		}
	}

	// Promote C: the reservation is acknowledged.
	promoted, err := mgr.SendNow("agent-sendnow", cID, nil)
	require.NoError(t, err)
	require.Equal(t, cID, promoted)

	// The parked run settles its partial as the stopped item's final
	// row — send-now is a stop, not a failure.
	_, settled := readUntilSettled(t, c)
	require.Equal(t, "slow ", settled.Content)
	require.Equal(t, apitypes.ItemStopped, settled.Event.Outcome)

	// C runs next — its quick answer arrives before B's — and the
	// queue then continues on its own: B follows with no further
	// control frame.
	_, chosen := readUntilMessage(t, c)
	require.Equal(t, "quick answer", chosen.Content)
	_, trailing := readUntilMessage(t, c)
	require.Equal(t, "quick answer", trailing.Content)
	require.Equal(t, int32(2), quickHits.Load(), "the selected item ran exactly once")
}

// A repeat send-now for the already-reserved item is an idempotent ack:
// with the selection unchanged, the reserved item's running pre-prompt
// checker keeps measuring instead of being cancelled.
func TestSendNowRepeatLeavesCheckerRunning(t *testing.T) {
	b := newStackBackend(t)
	parkedSess := testprovidertest.Session(t, parkedText("slow "))
	parkedEntry := registerProvider(t, b, parkedSess, apitypes.ProviderProtocolOpenAI, "sk-test")
	quickSess := testprovidertest.Session(t,
		testprovider.TextStream("resp-1", "final_answer", "quick answer"),
		testprovider.TextStream("resp-2", "final_answer", "quick answer"))
	quickEntry := registerProvider(t, b, quickSess, apitypes.ProviderProtocolOpenAI, "sk-test")

	entered := make(chan struct{})
	release := make(chan struct{})
	parkDone := make(chan error, 1)
	var free sync.Once
	unpark := func() { free.Do(func() { close(release) }) }
	defer unpark()
	var calls atomic.Int32
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		Tools: func(ctx context.Context, _, _ string, _ bool) (backend.RunTools, error) {
			if calls.Add(1) == 2 {
				close(entered)
				select {
				case <-release:
					parkDone <- nil
				case <-ctx.Done():
					parkDone <- ctx.Err()
				}
			}
			if ctx.Err() != nil {
				return backend.RunTools{}, ctx.Err()
			}
			return backend.RunTools{}, nil
		},
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-sendnow-ack", "conn-1", sc, "slow question", &parkedEntry)
	second := submitStackEntry(t, mgr, "agent-sendnow-ack", "conn-1", sc, "quick question", &quickEntry)
	for {
		ev := readEvent(t, c)
		if ev.Type == wstypes.EventTypeMessageChunk {
			break
		}
	}

	_, err := mgr.SendNow("agent-sendnow-ack", second, &quickEntry)
	require.NoError(t, err)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("the reserved item's checker never reached Tools (calls: %d)", calls.Load())
	}

	// The repeat carries the same selection on a healthy queue: an
	// idempotent ack, so the checker must not be cancelled.
	_, err = mgr.SendNow("agent-sendnow-ack", second, &quickEntry)
	require.NoError(t, err)
	select {
	case err := <-parkDone:
		t.Fatalf("a repeat send_now cancelled the reserved item's checker: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	unpark()
	_, msg := readUntilMessage(t, c)
	require.Equal(t, "quick answer", msg.Content)
}
