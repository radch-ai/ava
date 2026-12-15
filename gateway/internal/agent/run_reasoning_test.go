package agent_test

// Reasoning pins: reasoning is a lane fact. The streamed answer
// flips the worker's reasoning flag on at the first reasoning token
// and off when the answer or the stream ends, and the lane_status
// broadcasts carry the transitions — a join mid-thought reads the
// flag from its status reply. Reasoning text itself never rides the
// wire or lands in the thread.

import (
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// nextLaneStatus reads events until the next lane_status and returns
// its payload; queue traffic and committed lifecycle facts in between
// are fine, streamed chunks are expected mid-thought.
func nextLaneStatus(t *testing.T, c *websocket.Conn) wstypes.LaneStatus {
	t.Helper()
	for {
		ev := readEvent(t, c)
		switch ev.Type {
		case wstypes.EventTypeQueueState, wstypes.EventTypeQueueResult,
			wstypes.EventTypeLifecycle, wstypes.EventTypeMessageChunk:
			continue
		case wstypes.EventTypeLaneStatus:
			return eventPayload[wstypes.LaneStatus](t, ev)
		default:
			t.Fatalf("unexpected event %v", ev.Type)
		}
	}
}

// The same pin on the mock: a reasoning item, then an answer, flips
// the lane's reasoning flag on and off.
func TestRunSignalsReasoningPhasesOnTheMock(t *testing.T) {
	s := testprovidertest.Session(t,
		testprovider.ReasoningStream("resp-1", "rs-1", "enc-1", "pondering", "the answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, s, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-reason-mock", "conn-1", sc, "hi", &entry)

	started := nextLaneStatus(t, c)
	require.True(t, started.Working)
	require.False(t, started.Reasoning)

	thinking := nextLaneStatus(t, c)
	require.True(t, thinking.Reasoning)

	answering := nextLaneStatus(t, c)
	require.False(t, answering.Reasoning)

	_, settled := readUntilMessage(t, c)
	require.Equal(t, "the answer", settled.Content)

	ended := nextLaneStatus(t, c)
	require.False(t, ended.Working)
	require.False(t, ended.Reasoning)
}

func TestReasoningSignalResetsWhenTheStreamEndsUnanswered(t *testing.T) {
	// A response that closes after reasoning, without ever answering,
	// still lowers the flag — the run cannot end mid-thought.
	events := append([]testprovider.Event{testprovider.CreatedEvent("resp-1")},
		testprovider.ReasoningItemEvents(0, "rs-1", "enc-1", "only thinking")...)
	events = append(events, testprovider.CompletedEvent("resp-1", testprovider.Usage{Input: 12, Output: 3}))
	s := testprovidertest.Session(t, testprovider.Stream(events...))
	b := newStackBackend(t)
	entry := registerProvider(t, b, s, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)

	submitStackEntry(t, mgr, "agent-reason-end", "conn-1", sc, "hi", &entry)

	started := nextLaneStatus(t, c)
	require.True(t, started.Working)

	thinking := nextLaneStatus(t, c)
	require.True(t, thinking.Reasoning)

	// The run settles with an empty answer; the reasoning flag is
	// already down by then.
	ended := nextLaneStatus(t, c)
	require.False(t, ended.Reasoning)
	_, settled := readUntilMessage(t, c)
	require.Empty(t, settled.Content)

	final := nextLaneStatus(t, c)
	require.False(t, final.Working)
	require.False(t, final.Reasoning)
}
