package agent_test

// Send-now pins at the run level: moving a queued entry to the front
// interrupts the active run, the interrupted run settles first, and the
// selected item executes next — once — before the remaining FIFO, which
// continues on its own.

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// The preparing snapshot hides the claimed entry and the durable
// started event names its user row before any streamed output, so a
// subscriber sees the prompt land at the point of no return.
func TestClaimHidesEntryAndStartedPrecedesFirstChunk(t *testing.T) {
	b := newStackBackend(t)
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "quick answer"))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	itemID := submitStackEntry(t, mgr, "agent-claim-order", "conn-1", sc, "visible early", &entry)

	sawHidden, sawStarted := false, false
	for {
		ev := readEvent(t, c)
		if ev.Type == wstypes.EventTypeMessageChunk {
			require.True(t, sawHidden, "the claim published the preparing-hidden snapshot first")
			require.True(t, sawStarted, "the started event's user row reached the wire before the first chunk")
			return
		}
		switch ev.Type {
		case wstypes.EventTypeQueueState:
			snapshot := eventPayload[wstypes.QueueStateEvent](t, ev)
			if len(snapshot.Items) == 0 && !snapshot.Held {
				sawHidden = true
			}
		case wstypes.EventTypeLifecycle:
			for _, lifecycle := range lifecycleBatch(t, ev) {
				if lifecycle.Kind == apitypes.LifecycleItemStarted && lifecycle.ItemID == itemID {
					require.NotEmpty(t, lifecycle.UserMessageID,
						"the started event names the persisted user row")
					require.Equal(t, 1, len(lifecycle.Rows))
					sawStarted = true
				}
			}
		}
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

	// Promote C: the moved entry is the only one addressed.
	require.NoError(t, mgr.SendNow("agent-sendnow", cID))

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
	require.Equal(t, cID, chosen.ID)
	_, trailing := readUntilMessage(t, c)
	require.Equal(t, "quick answer", trailing.Content)
	require.Equal(t, int32(2), quickHits.Load(), "each selected prompt's prep resolved once")
}
