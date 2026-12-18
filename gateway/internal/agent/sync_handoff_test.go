package agent_test

// Synchronization hand-off pins: a connection registered mid-run receives
// the runtime snapshot and the live run's prefix before the chunks still to
// come, the prefix's sequence is what the next chunk continues, and a
// hand-off never claims readiness for a position the committed head has
// already passed. This is the lane side of the protocol; the gateway's own
// tests drive the frames.
import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// readSyncReady performs one synchronization hand-off at the agent's
// committed head: the server end registers (the connection the
// gateway hands the lane) and the client end reads — the same split
// every other test uses, since wsPair's keep-alive loop already holds
// the server end's reader.
func readSyncReady(t *testing.T, mgr *agent.UserAgentManager, agentID, connID string, register, read *websocket.Conn) wstypes.SyncReadyEvent {
	t.Helper()
	journal := mgr.Journal()
	require.NotNil(t, journal)
	_, head, _, err := journal.JournalStatus(context.Background(), agentID)
	require.NoError(t, err)
	registered, _, err := mgr.HandOff(context.Background(), agentID, connID, register, head)
	require.NoError(t, err)
	require.True(t, registered)
	for {
		ev := readEvent(t, read)
		if ev.Type == wstypes.EventTypeSyncReady {
			return eventPayload[wstypes.SyncReadyEvent](t, ev)
		}
	}
}

func TestHandOffMidRunDeliversQueueThenPrefix(t *testing.T) {
	stream := testprovider.MessageItemEvents(0, "msg_1", "final_answer", "par ", "tial")
	stream[3].Hold = "mid" // the second delta waits: the prefix ends at "par "
	events := append([]testprovider.Event{testprovider.CreatedEvent("resp-1")}, stream...)
	events = append(events, testprovider.CompletedEvent("resp-1", testprovider.Usage{Input: 12, Output: 3}))
	sess := testprovidertest.Session(t, testprovider.Stream(events...))
	llm := stackSessionMock(t, sess)
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c1, sc1 := wsPair(t)
	c2, sc2 := wsPair(t)

	itemID := submitStackEntry(t, mgr, "agent-join", "conn-1", sc1, "hi", &entry)

	// conn-1 confirms the first chunk is on the wire; the prefix is now
	// replayable.
	var firstSeq int64
	for {
		ev := readEvent(t, c1)
		if ev.Type == wstypes.EventTypeMessageChunk {
			firstSeq = eventPayload[wstypes.MessageChunkEvent](t, ev).Seq
			break
		}
	}
	require.EqualValues(t, 1, firstSeq, "the stream's first chunk is sequence 1")

	ready := readSyncReady(t, mgr, "agent-join", "conn-2", sc2, c2)
	llm.OpenGate("mid")

	// The ready frame carries the running item's prefix, with the
	// persisted user row identity and prompt content, plus the sequence
	// that text ends at.
	require.Empty(t, ready.Queue.Items)
	require.False(t, ready.Queue.Held)
	var userMsgID string
	require.NoError(t, b.sqlDB.QueryRow(
		`SELECT user_message_id FROM queue_items WHERE agent_id = 'agent-join' AND id = ?`, itemID).Scan(&userMsgID))
	require.NotEmpty(t, userMsgID)
	require.NotNil(t, ready.Prefix)
	require.Equal(t, itemID, ready.Prefix.ItemID)
	require.Equal(t, userMsgID, ready.Prefix.UserMessageID,
		"the joiner can render the running prompt's user row")
	require.Equal(t, "hi", ready.Prefix.Content)
	require.Equal(t, "par ", ready.Prefix.Text)
	require.Equal(t, int64(1), ready.Prefix.LastSeq)

	// The live remainder follows the prefix: one more chunk, then the
	// terminal event.
	ev := readEvent(t, c2)
	require.Equal(t, wstypes.EventTypeMessageChunk, ev.Type)
	p := eventPayload[wstypes.MessageChunkEvent](t, ev)
	require.Equal(t, itemID, p.ID)
	require.Equal(t, "tial", p.Delta)
	require.Equal(t, int64(2), p.Seq, "the live chunk continues the prefix's sequence")

	_, msg := readUntilMessage(t, c2)
	require.Equal(t, "par tial", msg.Content)
	_ = c1
}

// A hand-off for a position the head already passed must say so, so the
// caller closes the connection instead of claiming readiness.
func TestHandOffRefusesStalePosition(t *testing.T) {
	b := newStackBackend(t)
	mgr := stackManager(t, b, nil)
	_, sc := wsPair(t)
	// An admission advances the committed head.
	require.NoError(t, mgr.Submit("agent-stale", newItemID(), "hello", nil, ""))

	journal := mgr.Journal()
	_, head, _, err := journal.JournalStatus(context.Background(), "agent-stale")
	require.NoError(t, err)
	require.Greater(t, head, int64(0))

	registered, _, err := mgr.HandOff(context.Background(), "agent-stale", "conn-1", sc, 0)
	require.NoError(t, err)
	require.False(t, registered, "a stale position must not register")
	require.Zero(t, agent.ConnCount(mgr, "agent-stale"))

	registered, _, err = mgr.HandOff(context.Background(), "agent-stale", "conn-1", sc, head)
	require.NoError(t, err)
	require.True(t, registered)
	require.Equal(t, 1, agent.ConnCount(mgr, "agent-stale"))
}

// Handing off to an agent with no worker and no work still subscribes: the
// queue outlives the worker.
func TestHandOffWithoutWorkerSubscribes(t *testing.T) {
	b := newStackBackend(t)
	mgr := stackManager(t, b, nil)
	c, sc := wsPair(t)
	ready := readSyncReady(t, mgr, "agent-nolane", "conn-1", sc, c)

	require.Nil(t, agent.Worker(mgr, "agent-nolane"), "the hand-off must not spawn a worker")
	require.Empty(t, ready.Queue.Items)
	require.False(t, ready.Queue.Held)
	require.Nil(t, ready.Prefix, "no run is in progress, so there is no prefix")
	require.Equal(t, 1, agent.ConnCount(mgr, "agent-nolane"))
}

// TestHandOffChunkContiguity pins the cut-and-registration atomicity: a
// stream flushing chunks continuously while connections join must hand
// each joiner a prefix whose last sequence the very next chunk on that
// connection continues — no gap (a chunk lost between cut and
// registration), no duplicate, no close.
func TestHandOffChunkContiguity(t *testing.T) {
	const contiguityChunks = 400
	deltas := make([]string, contiguityChunks)
	for i := range deltas {
		deltas[i] = "x"
	}
	stream := testprovider.MessageItemEvents(0, "msg_1", "final_answer", deltas...)
	for i := range contiguityChunks {
		stream[2+i].Hold = "chunk-" + strconv.Itoa(i)
	}
	stream[2+contiguityChunks].Hold = "end" // the answer closes only after the joins
	events := append([]testprovider.Event{testprovider.CreatedEvent("resp-1")}, stream...)
	events = append(events, testprovider.CompletedEvent("resp-1", testprovider.Usage{Input: 12, Output: 3}))
	sess := testprovidertest.Session(t, testprovider.Stream(events...))
	llm := stackSessionMock(t, sess)
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c1, sc1 := wsPair(t)
	submitStackEntry(t, mgr, "agent-join", "conn-1", sc1, "hi", &entry)
	next := 0
	openChunks := func(n int) {
		for range n {
			if next < contiguityChunks {
				llm.OpenGate("chunk-" + strconv.Itoa(next))
				next++
			}
		}
	}
	openChunks(1)
	for {
		if ev := readEvent(t, c1); ev.Type == wstypes.EventTypeMessageChunk {
			break // the stream is live and flushing
		}
	}
	journal := mgr.Journal()
	_, head, _, err := journal.JournalStatus(context.Background(), "agent-join")
	require.NoError(t, err)

	for i := range 50 {
		c2, sc2 := wsPair(t)
		registered, _, err := mgr.HandOff(context.Background(), "agent-join",
			fmt.Sprintf("join-%d", i), sc2, head)
		require.NoError(t, err)
		require.True(t, registered)
		openChunks(1) // supply the chunk the joiner must see next
		var prefix *wstypes.RunPrefix
		for prefix == nil {
			ev := readEvent(t, c2)
			if ev.Type == wstypes.EventTypeSyncReady {
				ready := eventPayload[wstypes.SyncReadyEvent](t, ev)
				prefix = ready.Prefix
			}
		}
		require.NotNil(t, prefix, "join %d: mid-run hand-off must carry a prefix", i)
		// The first chunk after ready must continue the prefix exactly.
		var chunk wstypes.MessageChunkEvent
		for {
			ev := readEvent(t, c2)
			if ev.Type != wstypes.EventTypeMessageChunk {
				continue
			}
			chunk = eventPayload[wstypes.MessageChunkEvent](t, ev)
			break
		}
		require.Equal(t, prefix.LastSeq+1, chunk.Seq,
			"join %d: chunk after prefix last_seq %d must be contiguous", i, prefix.LastSeq)
		// The pair's cleanup closes the client end; further writes to
		// the registered server end fail silently, as production does.
		require.NoError(t, c2.Close(websocket.StatusNormalClosure, "done"))
	}

	openChunks(contiguityChunks)
	llm.OpenGate("end")
	_, msg := readUntilMessage(t, c1)
	require.Equal(t, strings.Repeat("x", contiguityChunks), msg.Content)
}

// A stop that interrupts a run during its pre-start thread load leaves
// the entry queued under the hold with no row written; once the worker
// exits, a joining connection must not be handed a prefix naming the
// stopped preparation.
func TestHandOffAfterPreStartStopCarriesNoPrefix(t *testing.T) {
	b := contextStack(t, "agent-prestop")
	sess := testprovidertest.Session(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")

	started := make(chan struct{})
	replay := func(ctx context.Context, _ string, _ string) (backend.AgentThread, error) {
		close(started)
		<-ctx.Done()
		return backend.AgentThread{}, ctx.Err()
	}
	mgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   b.runs.ResolveModel,
		Tools:          b.runs.AgentTools,
		ActiveThreadID: b.runs.ActiveThreadID,
		GetAgentThread: replay,
	}, &journalHook{LifecycleJournal: b.runs})

	c, sc := wsPair(t)
	promptID, err := admitItem(t, mgr, "agent-prestop", "conn-1", sc, "hi", &entry, "")
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the run never reached the parked thread load")
	}

	mgr.Interrupt("agent-prestop")
	snapshot := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return p.Held && len(p.Items) == 1 && p.Items[0].ID == promptID && p.Items[0].Status == "queued"
	})
	require.Empty(t, snapshot.Items[0].PauseReason)
	require.Eventually(t, func() bool {
		return agent.Worker(mgr, "agent-prestop") == nil
	}, 2*time.Second, 10*time.Millisecond, "the held queue releases its worker")
	require.Equal(t, "accepted", itemStates(t, b.sqlDB, "agent-prestop")[promptID])
	require.Empty(t, storedRows(t, b.sqlDB, "agent-prestop"))

	c2, sc2 := wsPair(t)
	ready := readSyncReady(t, mgr, "agent-prestop", "conn-2", sc2, c2)
	require.Nil(t, ready.Prefix, "a stopped pre-start run must not leave a prefix")
	require.True(t, ready.Queue.Held)
	require.Len(t, ready.Queue.Items, 1)
	require.Equal(t, promptID, ready.Queue.Items[0].ID)
	require.Equal(t, "queued", ready.Queue.Items[0].Status)
}
