package agent_test

// Run pins: a submitted prompt drives one run end to end — register,
// resolve, query, answer broadcast — and failures surface as error
// events without killing the worker. A message-level failure pauses
// the queue; an explicit selection resumes it. Tests run the provider
// stack: the fixture session registers through the real API and runs
// resolve through the real backend — only the remote provider is the
// in-process mock. Resolver-failure sites keep their seam stubs,
// each with its reason in a comment.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// settledRun is a completed run's committed outcome in the shape these
// tests assert on: the item id and its terminal answer text.
type settledRun struct {
	ID      string
	Content string
	Event   apitypes.LifecycleEvent
}

// terminalText is the answer text a terminal event committed: its last
// assistant row.
func terminalText(rows []apitypes.ThreadMessage) string {
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Role == apitypes.ThreadRoleAssistant {
			return rows[i].Content
		}
	}
	return ""
}

// readUntilMessage drains mid-run frames until the run's terminal
// lifecycle event and reports the settled answer.
func readUntilMessage(t *testing.T, c *websocket.Conn) (wstypes.Event, settledRun) {
	t.Helper()
	for {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeLifecycle {
			continue
		}
		for _, lifecycle := range lifecycleBatch(t, ev) {
			if lifecycle.Kind != apitypes.LifecycleItemFinished || lifecycle.Outcome != apitypes.ItemCompleted {
				continue
			}
			return ev, settledRun{
				ID:      lifecycle.ItemID,
				Content: terminalText(lifecycle.Rows),
				Event:   lifecycle,
			}
		}
	}
}

// readUntilError drains frames until a run failure is reported: the
// transient error frame (tool-attributed failures, unpersisted
// outcomes), or a failed item's terminal event, whose error row
// carries the message.
func readUntilError(t *testing.T, c *websocket.Conn) wstypes.Event {
	t.Helper()
	for {
		ev := readEvent(t, c)
		switch ev.Type {
		case wstypes.EventTypeError:
			return ev
		case wstypes.EventTypeLifecycle:
			for _, lifecycle := range lifecycleBatch(t, ev) {
				if lifecycle.Kind != apitypes.LifecycleItemFinished {
					continue
				}
				if lifecycle.Outcome != apitypes.ItemFailed || len(lifecycle.Rows) == 0 {
					// A stop is not a failure; a tool-attributed
					// failure carries its own row and keeps the
					// transient bubble, which follows.
					continue
				}
				return wstypes.Event{
					Type:    wstypes.EventTypeError,
					AgentID: ev.AgentID,
					Data: wstypes.ErrorEvent{
						RunID:   lifecycle.ItemID,
						Message: lifecycle.Rows[len(lifecycle.Rows)-1].Content,
					},
				}
			}
		}
	}
}

// lifecycleBatch decodes every event carried by one lifecycle frame.
func lifecycleBatch(t *testing.T, ev wstypes.Event) []apitypes.LifecycleEvent {
	t.Helper()
	batch := eventPayload[wstypes.LifecycleBatchEvent](t, ev)
	out := make([]apitypes.LifecycleEvent, 0, len(batch.Events))
	for _, raw := range batch.Events {
		var lifecycle apitypes.LifecycleEvent
		require.NoError(t, json.Unmarshal(raw, &lifecycle))
		out = append(out, lifecycle)
	}
	return out
}

// readUntilSettled drains mid-run frames until the run's terminal
// lifecycle event — any outcome, a stop included — and reports the
// settled run.
func readUntilSettled(t *testing.T, c *websocket.Conn) (wstypes.Event, settledRun) {
	t.Helper()
	for {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeLifecycle {
			continue
		}
		for _, lifecycle := range lifecycleBatch(t, ev) {
			if lifecycle.Kind != apitypes.LifecycleItemFinished {
				continue
			}
			return ev, settledRun{
				ID:      lifecycle.ItemID,
				Content: terminalText(lifecycle.Rows),
				Event:   lifecycle,
			}
		}
	}
}

// readQueueState drains until the next queue snapshot and returns
// its payload.
func readQueueState(t *testing.T, c *websocket.Conn) wstypes.QueueStateEvent {
	t.Helper()
	for {
		ev := readEvent(t, c)
		if ev.Type == wstypes.EventTypeQueueState {
			return eventPayload[wstypes.QueueStateEvent](t, ev)
		}
	}
}

// submit accommodates one prompt on a subscribed connection and returns the
// admitted item's stable id — the run's stream id on the wire.
func submit(t *testing.T, mgr *agent.UserAgentManager, agentID, connID string, conn *websocket.Conn, content string) string {
	t.Helper()
	subscribe(mgr, agentID, connID, conn)
	id, err := mgr.Submit(agentID, content, nil, "")
	require.NoError(t, err)
	return id
}

// waitForStackPosts blocks until the session has served n model calls — the
// listing probe a registration causes never counts.
func waitForStackPosts(t *testing.T, sess *testprovidertest.Provider, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for sess.ModelCallCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("the model served %d generation requests, want %d", sess.ModelCallCount(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// wsPair dials a mock server and returns the client and server ends
// of one connection — the shape the gateway hands to lanes.
func wsPair(t *testing.T) (client, server *websocket.Conn) {
	t.Helper()
	serverCh := make(chan *websocket.Conn, 1)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer closeConn(c)
		serverCh <- c
		for { // keep the connection alive
			if _, _, err := c.Read(context.Background()); err != nil {
				return
			}
		}
	}))
	t.Cleanup(s.Close)
	client = connectWS(t, s.URL)
	t.Cleanup(func() { closeConn(client) })
	select {
	case server = <-serverCh:
	case <-time.After(2 * time.Second):
		t.Fatal("server end never accepted")
	}
	return client, server
}

// readEvent reads one server-to-client event from the connection. The
// deadline is generous enough for race-instrumented calls.
func readEvent(t *testing.T, c *websocket.Conn) wstypes.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var ev wstypes.Event
	require.NoError(t, wsjson.Read(ctx, c, &ev))
	return ev
}

// eventPayload decodes an event's Data into the payload type.
func eventPayload[T any](t *testing.T, ev wstypes.Event) T {
	t.Helper()
	raw, err := json.Marshal(ev.Data)
	require.NoError(t, err)
	var p T
	require.NoError(t, json.Unmarshal(raw, &p))
	return p
}

func TestRunStreamsChunks(t *testing.T) {
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "hello ", "streamed ", "world"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)

	itemID := submitStackEntry(t, mgr, "agent-stream", "conn-1", sc, "hi", &entry)

	var deltas strings.Builder
	sawFinal := false
	for !sawFinal {
		ev := readEvent(t, c)
		switch ev.Type {
		case wstypes.EventTypeLaneStatus, wstypes.EventTypeQueueState,
			wstypes.EventTypeQueueResult:
			continue
		case wstypes.EventTypeMessageChunk:
			p := eventPayload[wstypes.MessageChunkEvent](t, ev)
			require.Equal(t, itemID, p.ID)
			require.Positive(t, p.Seq, "chunks carry the stream's own sequence")
			deltas.WriteString(p.Delta)
		case wstypes.EventTypeLifecycle:
			for _, lifecycle := range lifecycleBatch(t, ev) {
				if lifecycle.Kind != apitypes.LifecycleItemFinished ||
					lifecycle.Outcome != apitypes.ItemCompleted {
					continue
				}
				require.Equal(t, itemID, lifecycle.ItemID)
				require.Equal(t, "hello streamed world", terminalText(lifecycle.Rows))
				require.Equal(t, "hello streamed world", deltas.String())
				sawFinal = true
			}
		default:
			t.Fatalf("unexpected event %v", ev.Type)
		}
	}
}

func TestRunBroadcastsAnswer(t *testing.T) {
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "hello from the model"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)

	itemID := submitStackEntry(t, mgr, "agent-run", "conn-1", sc, "hi", &entry)

	ev, p := readUntilMessage(t, c)
	require.Equal(t, "agent-run", ev.AgentID)

	require.Equal(t, itemID, p.ID)
	require.Equal(t, "hello from the model", p.Content)
}

func TestRunResolverErrorPausesUntilExplicitSelection(t *testing.T) {
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "recovered"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")

	var resolveCalls atomic.Int32
	// The failures ride a wrapper over the real resolver: the scenario
	// injects resolver-side failures to arm the pause gate, and every
	// later resolution runs the registered provider. Each call reports
	// the selection it ran on: the routing choice is not projected on
	// the wire, so the rebind is proven where it takes effect. The
	// first two calls fail — the pre-prompt checker's measurement
	// first, then the run's own resolve — so the failure the pause gate
	// records is the run's, not the checker's degraded one.
	resolved := make(chan string, 8)
	// Both submissions must be admitted before the first resolution
	// fails, or the gated item could land after the pause armed (and a
	// missing gate would be a test artifact, not the behavior).
	admitted := make(chan struct{})
	resolver := func(ctx context.Context, sel *apitypes.ModelEntry) (backend.ResolvedModel, error) {
		<-admitted
		selection := ""
		if sel != nil {
			selection = sel.ID
		}
		resolved <- selection
		if resolveCalls.Add(1) <= 2 {
			return backend.ResolvedModel{}, errors.New("read default model: no rows")
		}
		return b.runs.ResolveModel(ctx, sel)
	}
	mgr := stackLaneManager(t, b, resolver)
	sqlDB := b.sqlDB

	c, sc := wsPair(t)

	// The first item claims on default routing; a second waits behind
	// it, so the resolver failure arms the pause with work to gate.
	item1 := submit(t, mgr, "agent-rerr", "conn-1", sc, "hi")
	item2 := submit(t, mgr, "agent-rerr", "conn-1", sc, "again")
	close(admitted)

	// The failure is transient: the item never started, so no row can
	// carry the cause — the error frame is the report and the pause
	// gate holds the queued work behind it.
	failure := eventPayload[wstypes.ErrorEvent](t, readUntilError(t, c))
	require.Equal(t, item1, failure.RunID)
	require.Contains(t, failure.Message, "no rows")

	// The message-level failure paused the queue with item2 gated;
	// the silence is probed on a disposable conn, because a timed-out
	// read closes a coder/websocket connection.
	snapshot := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool { return p.Paused })
	require.Len(t, snapshot.Items, 1)
	require.Equal(t, item2, snapshot.Items[0].ID)
	_, probe := wsPair(t)
	quiet := time.Now().Add(250 * time.Millisecond)
	for {
		ev, arrived := readEventMaybe(t, probe, time.Until(quiet))
		if !arrived {
			break
		}
		if ev.Type != wstypes.EventTypeQueueState && ev.Type != wstypes.EventTypeLaneStatus {
			t.Fatalf("paused queue emitted %v", ev.Type)
		}
	}

	// The explicit selection resumes — and, paused, carries the
	// recovery rebind: item2 was captured on default routing like the
	// failed run, so the caller's current selection replaces it
	// before the claim.
	_, err := mgr.SendNow("agent-rerr", item2, &entry)
	require.NoError(t, err)
	snapshot = readQueueState(t, c)
	require.NotNil(t, snapshot.Next)
	require.Equal(t, item2, snapshot.Next.ID)
	_, p2 := readUntilMessage(t, c)
	require.Equal(t, "recovered", p2.Content)
	require.Equal(t, "", <-resolved, "the checker measured the first item on default routing")
	require.Equal(t, "", <-resolved, "the failed run ran on default routing")
	require.Equal(t, entry.ID, <-resolved, "the paused rebind replaced the gated item's selection")

	// The failed item left nothing: its failure preceded the durable
	// start, so the thread holds only the recovered run's rows.
	rows := storedRows(t, sqlDB, "agent-rerr")
	require.Len(t, rows, 2, describe(rows))
	for _, row := range rows {
		require.Equal(t, item2, row.RunID, "no row may name the failed item: "+describe(rows))
	}
}

// A send-now rebind while the pre-prompt checker is running aborts the
// stale measurement: the claimed run resolves the rebound selection, and
// the model the checker measured is never called.
func TestSendNowRebindAbortsStaleChecker(t *testing.T) {
	oldSess := testprovidertest.Session(t,
		testprovider.JSONReply(http.StatusInternalServerError, ""),
		testprovider.JSONReply(http.StatusInternalServerError, ""),
		testprovider.JSONReply(http.StatusInternalServerError, ""))
	newSess := testprovidertest.Session(t, testprovider.TextStream("resp-2", "final_answer", "rebound"))
	b := newStackBackend(t)
	oldEntry := registerProvider(t, b, oldSess, apitypes.ProviderProtocolOpenAI, "sk-old")
	newEntry := registerProvider(t, b, newSess, apitypes.ProviderProtocolOpenAI, "sk-new")

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		Tools: func(ctx context.Context, _, _ string, _ bool) (backend.RunTools, error) {
			// The first call is the failing item's own checker (its run
			// reuses that resolution); the second is the queued item's
			// checker, which parks until the send-now rebind cancels it.
			if calls.Add(1) == 2 {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			if ctx.Err() != nil {
				return backend.RunTools{}, ctx.Err()
			}
			return backend.RunTools{}, nil
		},
	})
	defer close(release)

	c, sc := wsPair(t)

	// The first item fails on the old selection after it started,
	// arming the pause gate with the second item waiting behind it —
	// both captured on the same selection.
	failed := submitStackEntry(t, mgr, "agent-rebindq", "conn-1", sc, "fail first", &oldEntry)
	queued := submitStackEntry(t, mgr, "agent-rebindq", "conn-1", sc, "behind", &oldEntry)
	terminal := readTerminal(t, c, failed)
	require.Equal(t, apitypes.ItemFailed, terminal.Outcome)

	// Send immediately reserves the gated item on the old selection;
	// its checker starts and parks inside the tools fetch.
	_, err := mgr.SendNow("agent-rebindq", queued, &oldEntry)
	require.NoError(t, err)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatalf("the pre-prompt checker never reached the parked fetch (tools calls: %d)", calls.Load())
	}

	// The rebind lands while the checker still measures: the checker is
	// aborted and the claim runs the new selection.
	_, err = mgr.SendNow("agent-rebindq", queued, &newEntry)
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "rebound", p.Content)

	require.Len(t, stackRequests(t, newSess, http.MethodPost, "/responses"), 1,
		"the rebound selection must answer the run")
	require.Len(t, stackRequests(t, oldSess, http.MethodPost, "/responses"), 3,
		"the stale selection's only calls are the first item's failed run and its SDK retries")
	require.Equal(t, "completed", itemStates(t, b.sqlDB, "agent-rebindq")[queued])
}

func TestRunInterruptCancelsQuery(t *testing.T) {
	sess := testprovidertest.Session(t,
		testprovider.Gate("first"), // hold the first query open
		testprovider.TextStream("resp-2", "final_answer", "after interrupt"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)

	submitStackEntry(t, mgr, "agent-int", "conn-1", sc, "hi", &entry)

	waitForStackPosts(t, sess, 1)

	mgr.Interrupt("agent-int")

	// The stopped run winds down through status and queue traffic
	// only — an error would turn the stop into a failure.
	for idle := false; !idle; {
		ev := readEvent(t, c)
		switch ev.Type {
		case wstypes.EventTypeQueueState, wstypes.EventTypeMessageChunk,
			wstypes.EventTypeLifecycle:
		case wstypes.EventTypeLaneStatus:
			if !eventPayload[wstypes.LaneStatus](t, ev).Working {
				idle = true
			}
		case wstypes.EventTypeError:
			t.Fatalf("a stop must not emit an error event: %+v", ev.Data)
		default:
			t.Fatalf("unexpected event %v", ev.Type)
		}
	}

	// ...and, a stop not being a failure, the queue is free to run
	// the next item.
	submitStackEntry(t, mgr, "agent-int", "conn-1", sc, "again", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "after interrupt", p.Content)
}

// The durable copies of the model's own text scrub at persistence:
// the settled terminal row and an interrupted run's partial carry the
// static marker, while the live chunk stream stays the model's text.
func TestAssistantTextScrubbedAtPersistence(t *testing.T) {
	secret := "sk_live_QX9SLYN1SZV7wxyz0"
	sess := testprovidertest.Session(t,
		testprovider.TextStream("resp-1", "final_answer", "the key is "+secret),
		heldText("second", "the key is "+secret))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-scrub", "conn-1", sc, "hi", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "the key is [REDACTED:api_key]", p.Content, "the terminal frame rides the scrubbed durable copy")

	submitStackEntry(t, mgr, "agent-scrub", "conn-1", sc, "again", &entry)
	waitForStackPosts(t, sess, 2)

	// The chunk on the wire proves the answer already holds text, so
	// the stop lands mid-answer instead of racing an empty partial.
	for chunked := false; !chunked; {
		chunked = readEvent(t, c).Type == wstypes.EventTypeMessageChunk
	}
	mgr.Interrupt("agent-scrub")

	// The stopped run's terminal batch carries the partial row: wait
	// for it instead of an idle status — the lane's trailing frames
	// from run one would satisfy an idle check before run two
	// settles.
	_, stopped := readUntilSettled(t, c)
	require.Equal(t, apitypes.ItemStopped, stopped.Event.Outcome)
	require.NotContains(t, stopped.Content, secret, "the broadcast partial leaked the secret")
	require.Contains(t, stopped.Content, "[REDACTED:api_key]", "the stopped run's partial")

	rows := storedRows(t, b.sqlDB, "agent-scrub")
	for _, row := range rows {
		if row.Role != apitypes.ThreadRoleAssistant {
			continue
		}
		require.NotContains(t, row.Content, secret, "durable assistant copy leaked the secret")
		require.Contains(t, row.Content, "[REDACTED:api_key]", describe(rows))
	}
}

// A resolved scrubber owns the observable copies even when the toolset
// is empty: an empty Impls list is still a resolved seam, and its
// scrubber — here a zero scrubber that redacts nothing — must ride the
// run instead of the nil fallback's pattern battery.
func TestEmptyToolsetKeepsResolvedScrubber(t *testing.T) {
	secret := "sk_live_QX9SLYN1SZV7wxyz0"
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "the key is "+secret))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		Tools: func(context.Context, string, string, bool) (backend.RunTools, error) {
			// Zero tools, but the scrubber is resolved: the seam
			// owns scrub policy for this run.
			return backend.RunTools{Scrubber: new(backend.Scrubber)}, nil
		},
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-scrub-seam", "conn-1", sc, "hi", &entry)

	_, p := readUntilMessage(t, c)
	require.Contains(t, p.Content, secret,
		"the resolved scrubber owns the durable copy; the pattern battery must not re-apply")
}

// A prompt run never consumed a context window: a resolution that
// answers zero — nothing declared, cataloged, or listed, and a listing
// that states no window — must not fail the run. Only window-aware
// paths (the compact lane) name the failure.
func TestPromptRunWorksOnUnresolvedWindow(t *testing.T) {
	// The session's listing names the model without any capacity, so
	// every resolution tier comes up empty and the window stays zero.
	sess := testprovidertest.StartSession(t, testprovider.SessionConfig{
		Models:  []testprovider.ModelSpec{{ID: "test-model"}},
		Replies: []testprovider.Reply{testprovider.TextStream("resp", "final_answer", "still answering")},
	})
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-zerowin", "conn-1", sc, "hi", &entry)
	_, p := readUntilMessage(t, c)
	require.Contains(t, p.Content, "still answering",
		"a zero-window resolution must not fail a prompt run")
}

// A stop during the pre-start resolve is the quiet stop: nothing was
// persisted, so nothing settles, nothing pauses, and the item stays
// accepted for restart recovery — the classification still goes by the
// run's context, which has exactly one cancel source.
func TestRunCanceledDuringResolveSettlesAsStop(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	resolver := func(ctx context.Context, entry *apitypes.ModelEntry) (backend.ResolvedModel, error) {
		// Resolver-failure stub, kept off the stack: the scenario parks
		// the run's own resolve to stop it mid-resolve.
		// The checker resolves first and must degrade quickly; the
		// parked call below is the run's own — the stop-during-
		// resolve scenario under test.
		if calls.Add(1) == 1 {
			return backend.ResolvedModel{}, errors.New("no default model set")
		}
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
		case <-release:
		}
		// A short-circuit failure that is not context.Canceled.
		return backend.ResolvedModel{}, errors.New("no default model set")
	}

	mgr, sqlDB := journaledLane(t,
		&agent.UserAgentManagerOptions{GetAgentThread: emptyThread, ActiveThreadID: fixedThreadID, ResolveModel: resolver})

	c, sc := wsPair(t)

	submit(t, mgr, "agent-cancel-stop", "conn-1", sc, "hi")

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("a run never reached the resolver")
	}

	// Stop with nothing waiting: interrupt only.
	mgr.Interrupt("agent-cancel-stop")

	for idle := false; !idle; {
		ev := readEvent(t, c)
		switch ev.Type {
		case wstypes.EventTypeQueueState, wstypes.EventTypeQueueResult,
			wstypes.EventTypeMessageChunk, wstypes.EventTypeLifecycle:
		case wstypes.EventTypeLaneStatus:
			if !eventPayload[wstypes.LaneStatus](t, ev).Working {
				idle = true
			}
		case wstypes.EventTypeError:
			t.Fatalf("a canceled run must not emit an error: %+v", ev.Data)
		default:
			t.Fatalf("unexpected event %v", ev.Type)
		}
	}

	// Nothing was persisted: the stop preceded the durable start, so
	// no row exists and the item stays accepted for recovery.
	require.Empty(t, storedRows(t, sqlDB, "agent-cancel-stop"), "the stopped run committed nothing")
	stoppedID := itemStates(t, sqlDB, "agent-cancel-stop")
	require.Len(t, stoppedID, 1)
	for id, state := range stoppedID {
		require.Equal(t, "accepted", state, "item %s never settled", id)
	}
}

// A fast stream coalesces: the answer costs fewer frames than it has
// chunks, and content and order are unchanged.
func TestStreamCoalescesFastChunks(t *testing.T) {
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "a", "b", "c", "d", "e"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)

	itemID := submitStackEntry(t, mgr, "agent-coalesce", "conn-1", sc, "hi", &entry)

	chunks := 0
	var deltas strings.Builder
	for {
		ev := readEvent(t, c)
		switch ev.Type {
		case wstypes.EventTypeLaneStatus, wstypes.EventTypeQueueState,
			wstypes.EventTypeQueueResult:
			continue
		case wstypes.EventTypeMessageChunk:
			p := eventPayload[wstypes.MessageChunkEvent](t, ev)
			require.Equal(t, itemID, p.ID)
			chunks++
			deltas.WriteString(p.Delta)
		case wstypes.EventTypeLifecycle:
			for _, lifecycle := range lifecycleBatch(t, ev) {
				if lifecycle.Kind != apitypes.LifecycleItemFinished ||
					lifecycle.Outcome != apitypes.ItemCompleted {
					continue
				}
				require.Equal(t, "abcde", terminalText(lifecycle.Rows))
				require.Equal(t, "abcde", deltas.String())
				require.Less(t, chunks, 5, "a fast stream coalesces: fewer frames than chunks")
				return
			}
		default:
			t.Fatalf("unexpected event %v", ev.Type)
		}
	}
}

func TestInterruptMidStreamSettlesPartial(t *testing.T) {
	sess := testprovidertest.Session(t, heldText("mid", "partial ", "answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)

	itemID := submitStackEntry(t, mgr, "agent-stop", "conn-1", sc, "hi", &entry)

	// Wait until the streamed partial reached this client — a stop
	// only preserves what the user has actually seen. Durable facts
	// (the start) may interleave; they are not stream output.
	var got strings.Builder
	for got.String() != "partial answer" {
		ev := readEvent(t, c)
		switch ev.Type {
		case wstypes.EventTypeLaneStatus, wstypes.EventTypeQueueState,
			wstypes.EventTypeQueueResult, wstypes.EventTypeLifecycle:
			continue
		case wstypes.EventTypeMessageChunk:
			p := eventPayload[wstypes.MessageChunkEvent](t, ev)
			require.Equal(t, itemID, p.ID)
			got.WriteString(p.Delta)
		default:
			t.Fatalf("unexpected event %v", ev.Type)
		}
	}

	mgr.Interrupt("agent-stop")

	// A deliberate stop keeps what was said: the partial settles as
	// the stopped item's final row — no error event.
	_, p := readUntilSettled(t, c)
	require.Equal(t, itemID, p.ID)
	require.Equal(t, apitypes.ItemStopped, p.Event.Outcome)
	require.Equal(t, "partial answer", p.Content)

	// The run bracket closes and nothing else follows.
	for ended := (wstypes.LaneStatus{Working: true}); ended.Working; {
		last := readEvent(t, c)
		if last.Type != wstypes.EventTypeLaneStatus {
			continue
		}
		ended = eventPayload[wstypes.LaneStatus](t, last)
		require.False(t, ended.Reasoning, "the bracket lowers reasoning with the run")
	}
	// Queue traffic may trail the bracket; further run output may not.
	quiet := time.Now().Add(250 * time.Millisecond)
	for {
		ev, ok := readEventMaybe(t, c, time.Until(quiet))
		if !ok {
			break
		}
		if ev.Type != wstypes.EventTypeLaneStatus && ev.Type != wstypes.EventTypeQueueState &&
			ev.Type != wstypes.EventTypeQueueResult {
			t.Fatalf("unexpected event after stop: %v", ev.Type)
		}
	}

	rows := storedRows(t, b.sqlDB, "agent-stop")
	require.Len(t, rows, 2, describe(rows))
	require.Equal(t, apitypes.ThreadRoleUser, rows[0].Role)
	require.Equal(t, apitypes.ThreadRoleAssistant, rows[1].Role)
	require.Equal(t, "partial answer", rows[1].Content)
	require.Equal(t, itemID, rows[1].RunID)
}

// A stop before any output is a quiet stop: no error, no assistant
// row — the user message stands alone until the next prompt.
func TestInterruptBeforeOutputEmitsNothing(t *testing.T) {
	// Two registered providers: the held first query, then the quick
	// one the recovery prompt selects.
	held := testprovidertest.Session(t, testprovider.Gate("held"))
	fast := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "quick reply"))
	b := newStackBackend(t)
	heldEntry := registerProvider(t, b, held, apitypes.ProviderProtocolOpenAI, "sk-test")
	fastEntry := registerProvider(t, b, fast, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)

	submitStackEntry(t, mgr, "agent-stop2", "conn-1", sc, "hi", &heldEntry)

	waitForStackPosts(t, held, 1)

	mgr.Interrupt("agent-stop2")

	// The run winds down through status and queue traffic only; an
	// error event here would turn the stop into a failure.
	for idle := false; !idle; {
		ev := readEvent(t, c)
		switch ev.Type {
		case wstypes.EventTypeQueueState, wstypes.EventTypeMessageChunk,
			wstypes.EventTypeLifecycle:
		case wstypes.EventTypeLaneStatus:
			if !eventPayload[wstypes.LaneStatus](t, ev).Working {
				idle = true
			}
		case wstypes.EventTypeError:
			t.Fatalf("a stop must not emit an error event: %+v", ev.Data)
		default:
			t.Fatalf("unexpected event %v", ev.Type)
		}
	}

	// The user row stands alone — no assistant draft, no error row.
	rows := storedRows(t, b.sqlDB, "agent-stop2")
	require.Len(t, rows, 1, describe(rows))
	require.Equal(t, apitypes.ThreadRoleUser, rows[0].Role)

	// The lane keeps serving: the next prompt runs and settles.
	c2, sc2 := wsPair(t)
	submitStackEntry(t, mgr, "agent-stop2", "conn-2", sc2, "again", &fastEntry)
	_, p := readUntilMessage(t, c2)
	require.Equal(t, "quick reply", p.Content)
}

func TestRunSurvivesSubmittingConnectionLoss(t *testing.T) {
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "survivor"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)

	submitStackEntry(t, mgr, "agent-outlive", "conn-1", sc, "hi", &entry)

	// The submitting connection dies mid-run: the worker owns the
	// run's lifetime, not the connection that submitted it.
	closeConn(sc)
	closeConn(c)

	require.Eventually(t, func() bool {
		rows := storedRows(t, b.sqlDB, "agent-outlive")
		return len(rows) == 2 && rows[1].Content == "survivor"
	}, 5*time.Second, 10*time.Millisecond, "the run must settle despite the submitter's loss")

	require.Eventually(t, func() bool {
		return agent.Worker(mgr, "agent-outlive") == nil
	}, 2*time.Second, 10*time.Millisecond,
		"the settled, connection-less queue releases its worker cleanly")
}

// readEventMaybe reads one event, or reports false when the wait
// elapsed first — the "nothing arrived" probe.
func readEventMaybe(t *testing.T, c *websocket.Conn, wait time.Duration) (wstypes.Event, bool) {
	t.Helper()
	if wait <= 0 {
		return wstypes.Event{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var ev wstypes.Event
	if err := wsjson.Read(ctx, c, &ev); err != nil {
		return wstypes.Event{}, false
	}
	return ev, true
}

// parkedFinish parks the journal's first FinishItem call — the answer
// row's write — until released, then commits it against the wrapped
// journal: the mid-write window the persist-before-emit probes read
// through. Durable assertions read the store, so nothing is recorded.
type parkedFinish struct {
	agent.LifecycleJournal
	blocked     chan struct{} // closed when the parked write starts
	release     chan struct{}
	parkOnce    sync.Once
	releaseOnce sync.Once
}

func (p *parkedFinish) FinishItem(ctx context.Context, agentID, itemID, outcome, reason string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error) {
	p.parkOnce.Do(func() {
		close(p.blocked)
		<-p.release
	})
	return p.LifecycleJournal.FinishItem(ctx, agentID, itemID, outcome, reason, msgs)
}

// unblock lets a parked write finish; safe whether or not the write
// ever parked, and safe to call twice.
func (p *parkedFinish) unblock() {
	p.releaseOnce.Do(func() { close(p.release) })
}

// failingStart makes the journal's StartItem fail like a sick database
// — the required user-row write, before any model work.
type failingStart struct {
	agent.LifecycleJournal
	err error
}

func (f *failingStart) StartItem(_ context.Context, _, _ string, _ *apitypes.ProviderProtocol) (*backend.ItemStart, *backend.JournalBatch, error) {
	return nil, nil, f.err
}

// errJournalWrite names the journal-write failure in tests.
var errJournalWrite = errors.New("journal write unavailable")

func TestQueuedPromptsRunOnePerRun(t *testing.T) {
	sess := testprovidertest.Session(t, testprovider.TextStream("resp-1", "final_answer", "same reply"), testprovider.TextStream("resp-2", "final_answer", "same reply"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)

	first := submitStackEntry(t, mgr, "agent-persist", "conn-1", sc, "hello", &entry)
	second := submitStackEntry(t, mgr, "agent-persist", "conn-1", sc, "again", &entry)

	// Two prompts, two runs: each is one model call with exactly
	// its own text — never a joined batch. Each prompt's user row
	// rides its own item_started, under the id the backend minted.
	started1 := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleItemStarted && ev.ItemID == first
	})
	_, p := readUntilMessage(t, c)
	require.Equal(t, first, p.ID)
	require.Equal(t, "same reply", p.Content)
	started2 := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleItemStarted && ev.ItemID == second
	})
	_, p = readUntilMessage(t, c)
	require.Equal(t, second, p.ID)

	rows := storedRows(t, b.sqlDB, "agent-persist")
	require.Len(t, rows, 4, "user+assistant rows per run, one run per item: "+describe(rows))
	require.Equal(t, apitypes.ThreadRoleUser, rows[0].Role)
	require.Equal(t, "hello", rows[0].Content)
	require.Equal(t, apitypes.ThreadRoleAssistant, rows[1].Role)
	require.Equal(t, "same reply", rows[1].Content)
	require.Equal(t, apitypes.ThreadRoleUser, rows[2].Role)
	require.Equal(t, "again", rows[2].Content)
	require.Equal(t, apitypes.ThreadRoleAssistant, rows[3].Role)
	require.Equal(t, first, rows[0].RunID)
	require.Equal(t, second, rows[2].RunID)
	require.NotEmpty(t, rows[0].ID)
	require.Equal(t, rows[0].ID, started1.UserMessageID, "the started user row rides item_started")
	require.Equal(t, rows[2].ID, started2.UserMessageID)
}

func TestRunPersistsAssistantBeforeFinalEvent(t *testing.T) {
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "ordered"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")

	// Park the answer row's journal write: the terminal event and the
	// row are one transaction, so while the write is parked neither
	// can exist. The parked hook wraps the stack's own journal; every
	// other seam stays the real backend's.
	journal := &lazyJournal{RunService: b.runs, sqlDB: b.sqlDB, seen: make(map[string]struct{})}
	parked := &parkedFinish{
		LifecycleJournal: journal,
		blocked:          make(chan struct{}),
		release:          make(chan struct{}),
	}
	defer parked.unblock() // a write parked past the body drains at teardown
	mgr := hookedManager(t,
		&agent.UserAgentManagerOptions{
			GetAgentThread: b.runs.GetAgentThread,
			ActiveThreadID: b.runs.ActiveThreadID,
			ResolveModel:   b.runs.ResolveModel,
		}, &journalHook{LifecycleJournal: parked})

	c, sc := wsPair(t)

	submitStackEntry(t, mgr, "agent-order", "conn-1", sc, "hi", &entry)

	select {
	case <-parked.blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the answer write never reached the journal")
	}

	// A passive second connection joins the broadcaster; its only
	// possible delivery while the write is parked is runtime traffic,
	// never the terminal event — so it doubles as the ordering probe.
	// It submits nothing: the assertion must not race a second item's
	// own rows. (A short-timeout read closes a coder/websocket conn —
	// the probe conn is disposable on purpose; the submitting conn is
	// never touched.)
	_, probe := wsPair(t)
	subscribe(mgr, "agent-order", "conn-2", probe)

	deadline := time.Now().Add(150 * time.Millisecond)
	for {
		ev, arrived := readEventMaybe(t, probe, time.Until(deadline))
		if !arrived {
			break
		}
		switch ev.Type {
		case wstypes.EventTypeLifecycle:
			for _, lifecycle := range lifecycleBatch(t, ev) {
				require.NotEqual(t, apitypes.LifecycleItemFinished, lifecycle.Kind,
					"the terminal event outran the answer write")
			}
		case wstypes.EventTypeError:
			t.Fatalf("an error event outran the answer write: %+v", ev.Data)
		}
	}

	parked.unblock()
	_, p := readUntilMessage(t, c)
	require.Equal(t, "ordered", p.Content)
	rows := storedRows(t, b.sqlDB, "agent-order")
	require.Len(t, rows, 2, describe(rows))
	require.Equal(t, apitypes.ThreadRoleAssistant, rows[1].Role)
	require.Equal(t, "ordered", rows[1].Content)
}

func TestRunResolveErrorSettlesItemBeforeStart(t *testing.T) {
	// Resolver-failure stub, kept off the stack: the scenario injects a
	// resolver-side failure, which the real resolver cannot produce
	// on demand.
	resolver := func(ctx context.Context, entry *apitypes.ModelEntry) (backend.ResolvedModel, error) {
		return backend.ResolvedModel{}, errors.New("read provider p-1: no rows")
	}
	mgr, sqlDB := journaledLane(t,
		&agent.UserAgentManagerOptions{
			GetAgentThread: emptyThread,
			ActiveThreadID: fixedThreadID,
			ResolveModel:   resolver,
		})

	c, sc := wsPair(t)

	itemID := submit(t, mgr, "agent-errrow", "conn-1", sc, "hello")

	// The resolve failure precedes the durable start: no thread row can
	// carry it, so the transient error frame is the report — and the
	// item settles failed rather than staying accepted for a restart
	// to resurrect.
	failure := eventPayload[wstypes.ErrorEvent](t, readUntilError(t, c))
	require.Equal(t, itemID, failure.RunID)
	require.Equal(t, "read provider p-1: no rows", failure.Message)

	// Nothing was written to the thread; the item is terminal.
	require.Empty(t, storedRows(t, sqlDB, "agent-errrow"), "a pre-start failure must write no row")
	require.Equal(t, "failed", itemStates(t, sqlDB, "agent-errrow")[itemID])
}

func TestRunErrorPersistsBeforeEvent(t *testing.T) {
	// A model that answers 500 fails the run after its item started:
	// the error row and the failed outcome are one transaction, so
	// neither exists while the write is parked and the terminal event
	// never outruns it.
	sess := testprovidertest.Session(t,
		testprovider.JSONReply(http.StatusInternalServerError, ""),
		testprovider.JSONReply(http.StatusInternalServerError, ""),
		testprovider.JSONReply(http.StatusInternalServerError, ""))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")

	journal := &lazyJournal{RunService: b.runs, sqlDB: b.sqlDB, seen: make(map[string]struct{})}
	parked := &parkedFinish{
		LifecycleJournal: journal,
		blocked:          make(chan struct{}),
		release:          make(chan struct{}),
	}
	defer parked.unblock()
	mgr := hookedManager(t,
		&agent.UserAgentManagerOptions{
			ResolveModel:   b.runs.ResolveModel,
			GetAgentThread: b.runs.GetAgentThread,
			ActiveThreadID: b.runs.ActiveThreadID,
		}, &journalHook{LifecycleJournal: parked})

	c, sc := wsPair(t)

	itemID := submitStackEntry(t, mgr, "agent-errorder", "conn-1", sc, "hello", &entry)

	select {
	case <-parked.blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the failed outcome never reached the journal")
	}
	// While the settlement write is parked, the failure must not be on
	// the wire — a client acting on the frame would outrun the write
	// the lane still owes. The probe is a disposable subscribed
	// connection: a timed-out read closes a coder/websocket conn, and
	// the submitting conn still has to deliver the settlement.
	_, probe := wsPair(t)
	subscribe(mgr, "agent-errorder", "conn-2", probe)
	deadline := time.Now().Add(150 * time.Millisecond)
	for {
		ev, arrived := readEventMaybe(t, probe, time.Until(deadline))
		if !arrived {
			break
		}
		switch ev.Type {
		case wstypes.EventTypeLifecycle:
			for _, lifecycle := range lifecycleBatch(t, ev) {
				require.NotEqual(t, apitypes.LifecycleItemFinished, lifecycle.Kind,
					"the terminal event outran the error write")
			}
		case wstypes.EventTypeError:
			t.Fatalf("an error event outran the error write: %+v", ev.Data)
		}
	}

	parked.unblock()
	terminal := readTerminal(t, c, itemID)
	require.Equal(t, apitypes.ItemFailed, terminal.Outcome)

	rows := storedRows(t, b.sqlDB, "agent-errorder")
	require.Len(t, rows, 2, describe(rows))
	require.Equal(t, apitypes.ThreadRoleUser, rows[0].Role)
	require.Equal(t, apitypes.ThreadRoleError, rows[1].Role)
	require.Equal(t, itemID, rows[1].RunID, "the error row names its run like every other row")
	require.NotEmpty(t, rows[1].Content)
	require.Equal(t, "failed", itemStates(t, b.sqlDB, "agent-errorder")[itemID])
}

func TestRunErrorSinkFailureStaysTransient(t *testing.T) {
	// The started run's outcome write fails like a sick database:
	// nothing durable can settle the item, so the failure must stay
	// transient — the user row stands and the item waits for recovery.
	sess := testprovidertest.Session(t,
		testprovider.JSONReply(http.StatusInternalServerError, ""),
		testprovider.JSONReply(http.StatusInternalServerError, ""),
		testprovider.JSONReply(http.StatusInternalServerError, ""))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")

	hook := &journalHook{LifecycleJournal: &lazyJournal{RunService: b.runs, sqlDB: b.sqlDB, seen: make(map[string]struct{})}}
	hook.finishItem = func(ctx context.Context, agentID, itemID, outcome, reason string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error) {
		return nil, errJournalWrite
	}
	mgr := hookedManager(t,
		&agent.UserAgentManagerOptions{
			ResolveModel:   b.runs.ResolveModel,
			GetAgentThread: b.runs.GetAgentThread,
			ActiveThreadID: b.runs.ActiveThreadID,
		}, hook)

	c, sc := wsPair(t)

	itemID := submitStackEntry(t, mgr, "agent-errsink", "conn-1", sc, "hello", &entry)

	// The outcome's failed write leaves the failure transient: the event
	// keeps the original cause, not a generic placeholder.
	p := eventPayload[wstypes.ErrorEvent](t, readUntilError(t, c))
	require.Contains(t, p.Message, "500", "the transient event must keep the provider's failure cause")
	require.Equal(t, itemID, p.RunID)

	// The start's user row stands; nothing claims the failure, so the
	// item stays started for recovery to settle.
	rows := storedRows(t, b.sqlDB, "agent-errsink")
	require.Len(t, rows, 1, describe(rows))
	require.Equal(t, apitypes.ThreadRoleUser, rows[0].Role)
	require.Equal(t, "started", itemStates(t, b.sqlDB, "agent-errsink")[itemID])
}

func TestRunStreamErrorPersistsErrorRow(t *testing.T) {
	// A model that answers 500 fails the query itself — a later
	// failure exit than the resolver.
	sess := testprovidertest.Session(t,
		testprovider.JSONReply(http.StatusInternalServerError, ""),
		testprovider.JSONReply(http.StatusInternalServerError, ""),
		testprovider.JSONReply(http.StatusInternalServerError, ""))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)

	itemID := submitStackEntry(t, mgr, "agent-errstream", "conn-1", sc, "hello", &entry)

	terminal := readTerminal(t, c, itemID)
	require.Equal(t, apitypes.ItemFailed, terminal.Outcome)
	rows := storedRows(t, b.sqlDB, "agent-errstream")
	require.Len(t, rows, 2, describe(rows))
	require.Equal(t, apitypes.ThreadRoleError, rows[1].Role)
	require.Equal(t, itemID, rows[1].RunID, "the error row names its run like every other row")
	require.Equal(t, terminal.Rows[0].Content, rows[1].Content)
	require.Equal(t, terminal.Rows[0].ID, rows[1].ID, "the terminal event names the stored error row")
	require.NotEmpty(t, rows[1].Content)
}

func TestUserRowSinkFailureFailsRunBeforeModel(t *testing.T) {
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "never reached"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")

	// The user-row write fails like a sick database: a prompt that
	// cannot become durable never reaches the model. The failing hook
	// wraps the stack's own journal; every other seam stays the real
	// backend's.
	journal := &lazyJournal{RunService: b.runs, sqlDB: b.sqlDB, seen: make(map[string]struct{})}
	mgr := hookedManager(t,
		&agent.UserAgentManagerOptions{
			GetAgentThread: b.runs.GetAgentThread,
			ActiveThreadID: b.runs.ActiveThreadID,
			ResolveModel:   b.runs.ResolveModel,
		}, &journalHook{LifecycleJournal: &failingStart{
			LifecycleJournal: journal, err: errJournalWrite,
		}})

	c, sc := wsPair(t)

	itemID := submitStackEntry(t, mgr, "agent-sinkfail", "conn-1", sc, "hi", &entry)

	// The run fails at message level naming the write — transiently:
	// the item never started, so no durable outcome exists to carry
	// the failure — and the model is never called.
	p := eventPayload[wstypes.ErrorEvent](t, readUntilError(t, c))
	require.Contains(t, p.Message, "persist item start")
	require.Contains(t, p.Message, errJournalWrite.Error())
	require.Empty(t, stackRequests(t, sess, http.MethodPost, "/responses"), "the model must not be called")

	// Nothing durable: the user row rolled back with the failed start.
	rows := storedRows(t, b.sqlDB, "agent-sinkfail")
	require.Empty(t, rows, describe(rows))
	require.Equal(t, "accepted", itemStates(t, b.sqlDB, "agent-sinkfail")[itemID],
		"the never-started item stays accepted for restart recovery")
}

// A provider credential the pattern battery cannot recognize is still a
// known value for the run: an endpoint that echoes it in an error body
// never gets it into a stored or streamed failure.
func TestProviderKeyEchoScrubsFromRunError(t *testing.T) {
	const key = "tenant-custom-key-7f2c9"
	body := `{"error":{"message":"credentials ` + key + ` rejected"}}`
	sess := testprovidertest.Session(t,
		testprovider.JSONReply(http.StatusInternalServerError, body),
		testprovider.JSONReply(http.StatusInternalServerError, body),
		testprovider.JSONReply(http.StatusInternalServerError, body))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, key)
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-keyecho", "conn-1", sc, "hi", &entry)

	failure := eventPayload[wstypes.ErrorEvent](t, readUntilError(t, c))
	require.Contains(t, failure.Message, "rejected", "the endpoint's body must reach the failure")
	require.NotContains(t, failure.Message, key, "the run's credential must be redacted")
	for _, row := range storedRows(t, b.sqlDB, "agent-keyecho") {
		require.NotContains(t, row.Payload, key, "no stored row may carry the credential: "+row.Payload)
	}
}
