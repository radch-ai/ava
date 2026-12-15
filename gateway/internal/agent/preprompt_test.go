package agent_test

// The pre-prompt automation end to end, through the real lane: the
// trigger matrix (compact unconditionally at the whole-context
// threshold, tool-mass shake below it, silent zero-elided exit), the
// single-commit prompt, restart replay, degraded paths, Stop/Send now
// during prep marking the entry queued again, the lane-status
// lifecycle, and command exemption.

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/coder/websocket"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
)

// countingThreadSource wraps the backend's thread read, counting every
// call — the one-fetch pin and the prep-read meter.
func countingThreadSource(svc *backend.RunService, reads *atomic.Int32) agent.AgentThreadSource {
	return func(ctx context.Context, agentID, threadID string) (backend.AgentThread, error) {
		reads.Add(1)
		return svc.GetAgentThread(ctx, agentID, threadID)
	}
}

// laneStatusUntil reads events until one lane_status satisfies pred and
// returns it; every status seen along the way is also appended to seen.
func laneStatusUntil(t *testing.T, c *websocket.Conn, pred func(wstypes.LaneStatus) bool, seen *[]wstypes.LaneStatus) wstypes.LaneStatus {
	t.Helper()
	for {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeLaneStatus {
			continue
		}
		status := eventPayload[wstypes.LaneStatus](t, ev)
		if seen != nil {
			*seen = append(*seen, status)
		}
		if pred(status) {
			return status
		}
	}
}

// parkedSummaryStack scripts the claim's prep on one registered fixture:
// the pre-prompt summarization call (the first request) parks on a gate,
// so it is genuinely in flight while the test acts. A non-empty summary
// answers once released; an empty one waits only for the client to go
// away, so a stop during prep serves no answer at all. The prompt run's
// streamed answer follows, and the returned entry is what the caller
// submits.
func parkedSummaryStack(t *testing.T, b *stackBackend, window int, answer, summary string) (apitypes.ModelEntry, chan struct{}, func()) {
	t.Helper()
	replies := []testprovider.Reply{testprovider.Gate("parked")}
	if summary != "" {
		replies = append(replies, testprovider.CompletedResponse("resp-sum", summary))
	}
	replies = append(replies, testprovider.TextStream("resp-run", "final_answer", answer))
	sess := windowedSession(t, window, replies...)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")

	// parked closes once the prep request has reached the mock and is
	// waiting on its gate.
	parked := make(chan struct{})
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
			}
			// The registration's listing probe is recorded too: wait for
			// the prep model call, not any request.
			if sess.ModelCallCount() > 0 {
				close(parked)
				return
			}
		}
	}()
	// An empty summary never answers: the gate stays shut for the test's
	// whole body, so the prep call ends only when the stop takes its
	// request away. Cleanup opens it so a parked handler can exit.
	release := func() {
		if summary != "" {
			sess.OpenGate("parked")
		}
	}
	t.Cleanup(func() {
		close(done)
		sess.OpenGate("parked")
	})
	return entry, parked, release
}

// ≥ 70% of the window compacts unconditionally: no shake runs first
// (every elided flag stays 0 — the in-memory reduction is the compact
// engine's own), the rotation commits with its divider and seeded
// summary, the prompt's user row lands once in the successor, and the
// model receives summary-then-prompt in transcript order.
func TestPrePromptCompactAtThresholdRotatesUnconditionally(t *testing.T) {
	bulk := strings.Repeat("measurement observation record ", 140)
	b := contextStack(t, "agent-ppcompact")
	sess := windowedSession(t, 1500, testprovider.CompletedResponse("resp-sum", "auto summary"), testprovider.TextStream("resp-run", "final_answer", "the answer"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs
	seedConversation(t, sqlDB, "agent-ppcompact", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: bulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: bulk},
	})
	mgr := laneCompactManager(t, svc, nil)
	before := activeThreadID(t, sqlDB, "agent-ppcompact")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-ppcompact", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "the answer", settled.Content)

	// The rotation committed: compact-kind successor, divider, seeded
	// summary, pointer moved.
	successor := activeThreadID(t, sqlDB, "agent-ppcompact")
	require.NotEqual(t, before, successor)
	var kind, previous string
	require.NoError(t, sqlDB.QueryRow(
		`SELECT kind, previous_thread_id FROM threads WHERE agent_id = 'agent-ppcompact' AND id = ?`,
		successor).Scan(&kind, &previous))
	require.Equal(t, "compact", kind)
	require.Equal(t, before, previous)
	divider := threadChangedDivider(t, svc, "agent-ppcompact", successor)
	require.NotNil(t, divider)
	require.Equal(t, "Compacted", divider.Content)

	// No shake ran before the compaction — every stored row keeps
	// its payload.
	require.Equal(t, map[string]int{"row-old": 0, "row-new": 0},
		toolStates(t, sqlDB, "agent-ppcompact"))

	// The prompt committed exactly once, into the successor, and the
	// answer followed it there.
	rows := compactRows(t, sqlDB, "agent-ppcompact", successor)
	require.Len(t, rows, 3)
	require.Equal(t, [2]string{"user", "auto summary"}, rows[0])
	require.Equal(t, [2]string{"user", "continue"}, rows[1])
	require.Equal(t, [2]string{"assistant", "the answer"}, rows[2])
	require.Equal(t, apitypes.ItemCompleted, itemStates(t, sqlDB, "agent-ppcompact")[prompt])

	// The provider saw the summarization first, then the run whose
	// transcript leads with the summary ahead of the prompt.
	bodies := llm.received()
	require.Len(t, bodies, 2)
	require.Contains(t, bodies[0], "compressing an agent conversation")
	require.Contains(t, bodies[1], "auto summary")
	require.Contains(t, bodies[1], "continue")
	require.Less(t, strings.Index(bodies[1], "auto summary"), strings.Index(bodies[1], "continue"),
		"the run's transcript carries summary before prompt")
}

// Pre-prompt compaction commits its successor before the one automatic
// recall runs. Recall observes that committed thread and the compacted
// history, not the old transcript.
func TestPrePromptCompactionFinishesBeforeRecall(t *testing.T) {
	bulk := strings.Repeat("measurement observation record ", 140)
	b := contextStack(t, "agent-pprecall")
	sess := windowedSession(t, 1500,
		testprovider.CompletedResponse("resp-sum", "auto summary"),
		testprovider.TextStream("resp-run", "final_answer", "the answer"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs
	seedConversation(t, sqlDB, "agent-pprecall", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: bulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: bulk},
	})
	block := "<ava_memories>\n[user] prefers concise answers\n</ava_memories>"
	mem := &fakeMemory{ready: true, block: apitypes.MemoryBlock{Text: block}}
	type observation struct {
		threadID string
		kind     string
		previous sql.NullString
		recent   []apitypes.MemoryTurn
		err      error
	}
	var (
		mu           sync.Mutex
		observations []observation
	)
	mem.observe = func(_ context.Context, agentID, _ string, recent []apitypes.MemoryTurn) {
		obs := observation{recent: append([]apitypes.MemoryTurn(nil), recent...)}
		obs.err = sqlDB.QueryRow(
			`SELECT t.id, t.kind, t.previous_thread_id
			 FROM agents a JOIN threads t ON t.id = a.active_thread_id
			 WHERE a.id = ?`, agentID).Scan(&obs.threadID, &obs.kind, &obs.previous)
		mu.Lock()
		observations = append(observations, obs)
		mu.Unlock()
	}
	mgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		Tools:          svc.AgentTools,
		GetAgentThread: svc.GetAgentThread,
		ActiveThreadID: svc.ActiveThreadID,
		Memory:         mem,
	}, &journalHook{LifecycleJournal: svc})
	before := activeThreadID(t, sqlDB, "agent-pprecall")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-pprecall", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome, "turn outcome: %s", terminal.Reason)

	mu.Lock()
	got := append([]observation(nil), observations...)
	mu.Unlock()
	require.Len(t, got, 1, "exactly one automatic recall runs for the turn")
	require.NoError(t, got[0].err)
	require.Equal(t, "compact", got[0].kind, "recall observes the already-committed compact successor")
	require.NotEqual(t, before, got[0].threadID)
	require.True(t, got[0].previous.Valid)
	require.Equal(t, before, got[0].previous.String)
	require.Equal(t, []apitypes.MemoryTurn{{Role: "assistant", Text: "auto summary"}}, got[0].recent,
		"recall receives the compacted summary history, not the old transcript")

	mem.mu.Lock()
	recalls := mem.recalls
	mem.mu.Unlock()
	require.Equal(t, 1, recalls, "one automatic recall stage per run")

	bodies := llm.received()
	require.Len(t, bodies, 2)
	summaryAt := strings.Index(bodies[1], "auto summary")
	blockAt := strings.Index(bodies[1], "prefers concise answers")
	promptAt := strings.Index(bodies[1], "continue")
	require.NotEqual(t, -1, summaryAt)
	require.NotEqual(t, -1, blockAt)
	require.NotEqual(t, -1, promptAt)
	require.Less(t, summaryAt, blockAt, "summary precedes the memory block")
	require.Less(t, blockAt, promptAt, "memory block precedes the prompt")
}

// Below the compact threshold with tool mass over the shake line, the
// durable shake runs: old oversized rows elide, the protected newest
// run keeps its payload, no rotation happens, and the run's request
// carries the restore placeholder instead of the elided payload.
func TestPrePromptShakeBelowCompactThreshold(t *testing.T) {
	oldBulk := strings.Repeat("measurement observation record ", 200)
	newBulk := strings.Repeat("fresh protected payload ", 200)
	b := contextStack(t, "agent-ppshake")
	sess := windowedSession(t, 3000, testprovider.TextStream("resp-run", "final_answer", "answer"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs
	seedConversation(t, sqlDB, "agent-ppshake", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: oldBulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: newBulk},
	})
	mgr := laneCompactManager(t, svc, nil)
	before := activeThreadID(t, sqlDB, "agent-ppshake")

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-ppshake", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "answer", settled.Content)

	require.Equal(t, map[string]int{"row-old": 1, "row-new": 0},
		toolStates(t, sqlDB, "agent-ppshake"),
		"the old row elides; the newest run is protected")
	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-ppshake"))
	require.Nil(t, threadChangedDivider(t, svc, "agent-ppshake", before),
		"no rotation below the compact threshold")

	bodies := llm.received()
	require.Len(t, bodies, 1, "no summarization below the compact threshold")
	require.Contains(t, bodies[0], "[elided tool output:")
	require.Contains(t, bodies[0], "read_tool_output")
	require.Contains(t, bodies[0], "row-old")
	require.NotContains(t, bodies[0], "measurement observation record",
		"the elided payload must not reach the model")
	require.Contains(t, bodies[0], "fresh protected payload",
		"the protected newest run keeps its payload in context")
}

// Tool mass over the line with nothing elidable — the mass sits in the
// protected newest run — is the silent exit: the shake runs, elides
// zero, and the prompt proceeds without events, rotation, or flags.
func TestPrePromptShakeNoElidableIsSilent(t *testing.T) {
	bulk := strings.Repeat("measurement observation record ", 400)
	b := contextStack(t, "agent-ppsilent")
	var shakes atomic.Int32
	hook := &journalHook{
		shakeAgent: func(ctx context.Context, agentID string) (int, error) {
			shakes.Add(1)
			return b.runs.ShakeAgentContext(ctx, agentID)
		},
	}
	sess := windowedSession(t, 3000, testprovider.TextStream("resp-run", "final_answer", "answer"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-ppsilent", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-only", name: "fetch", result: bulk},
	})
	mgr := laneCompactManager(t, b.runs, hook)
	before := activeThreadID(t, sqlDB, "agent-ppsilent")

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-ppsilent", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "answer", settled.Content)

	require.Equal(t, int32(1), shakes.Load(), "the shake ran once and elided zero")
	require.Equal(t, map[string]int{"row-only": 0}, toolStates(t, sqlDB, "agent-ppsilent"))
	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-ppsilent"))
	var changed int
	require.NoError(t, sqlDB.QueryRow(
		`SELECT COUNT(*) FROM lifecycle_journal WHERE agent_id = 'agent-ppsilent' AND kind = 'thread_changed'`).
		Scan(&changed))
	require.Zero(t, changed, "the silent exit journals nothing observable")
	bodies := llm.received()
	require.Len(t, bodies, 1)
	require.Contains(t, bodies[0], "measurement observation record",
		"the protected payload stays in context")
}

// A committed pre-prompt compaction is the stored truth a fresh
// process replays: the successor reads summary, prompt, answer, in
// that order.
func TestPrePromptRestartReplayCarriesSummaryPromptAnswer(t *testing.T) {
	bulk := strings.Repeat("measurement observation record ", 140)
	b := contextStack(t, "agent-ppcold")
	sess := windowedSession(t, 1500, testprovider.CompletedResponse("resp-sum", "carried summary"), testprovider.TextStream("resp-run", "final_answer", "the answer"))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-ppcold", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: bulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: bulk},
	})
	mgr := laneCompactManager(t, b.runs, nil)

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-ppcold", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "the answer", settled.Content)
	successor := activeThreadID(t, sqlDB, "agent-ppcold")

	// A fresh process over the same store: replay reads the successor.
	_, _, cold, err := backend.New(sqlDB, zerolog.Nop(), testKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	require.NoError(t, err)
	thread, err := cold.GetAgentThread(context.Background(), "agent-ppcold", successor)
	require.NoError(t, err)
	msgs := thread.Messages
	require.Len(t, msgs, 3)
	require.Equal(t, schema.AgenticRoleTypeUser, msgs[0].Role)
	require.Equal(t, "carried summary", messageText(msgs[0]))
	require.Equal(t, schema.AgenticRoleTypeUser, msgs[1].Role)
	require.Equal(t, "continue", messageText(msgs[1]))
	require.Equal(t, schema.AgenticRoleTypeAssistant, msgs[2].Role)
	require.Equal(t, "the answer", messageText(msgs[2]))

	// And the next run on the fresh lane reasons over the summary.
	freshSess := windowedSession(t, 128<<10, testprovider.TextStream("resp-run", "final_answer", "cold answer"))
	fresh := stackSessionMock(t, freshSess)
	entry = registerProvider(t, b, freshSess, apitypes.ProviderProtocolOpenAI, "sk-test")
	coldMgr := laneCompactManager(t, cold, nil)
	c2, sc2 := wsPair(t)
	next, err := admitItem(t, coldMgr, "agent-ppcold", "conn-2", sc2, "next", &entry, "")
	require.NoError(t, err)
	_, nextSettled := readUntilMessage(t, c2)
	require.Equal(t, "cold answer", nextSettled.Content)
	require.Equal(t, successor, activeThreadID(t, sqlDB, "agent-ppcold"))
	bodies := fresh.received()
	require.Len(t, bodies, 1)
	require.Contains(t, bodies[0], "carried summary")
	require.NotContains(t, bodies[0], "measurement observation record")
	require.Equal(t, apitypes.ItemCompleted, itemStates(t, sqlDB, "agent-ppcold")[next])
}

// A model nobody sized skips the automation entirely: no rotation, no
// shake, the prompt runs — and the whole claim performs exactly one
// projected thread read, the same records instance feeding estimator
// and model.
func TestPrePromptWindowUnresolvableSkipsAutomation(t *testing.T) {
	b := contextStack(t, "agent-ppzero")
	var reads atomic.Int32
	sess := windowedSession(t, 0, testprovider.TextStream("resp-run", "final_answer", "answer"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs
	seedConversation(t, sqlDB, "agent-ppzero", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-1", name: "fetch", result: "payload"},
	})
	mgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		Tools:          svc.AgentTools,
		GetAgentThread: countingThreadSource(svc, &reads),
		ActiveThreadID: svc.ActiveThreadID,
	}, &journalHook{LifecycleJournal: svc})
	before := activeThreadID(t, sqlDB, "agent-ppzero")

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-ppzero", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "answer", settled.Content)

	require.Equal(t, int32(1), reads.Load(),
		"the no-action path performs exactly one projected thread read")
	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-ppzero"))
	require.Equal(t, map[string]int{"row-1": 0}, toolStates(t, sqlDB, "agent-ppzero"))
	require.Len(t, llm.received(), 1)
}

// A summarization failure degrades: the prompt runs uncompacted in the
// original thread, the provider sees the run, and the item completes.
func TestPrePromptCompactFailureDegrades(t *testing.T) {
	bulk := strings.Repeat("measurement observation record ", 140)
	b := contextStack(t, "agent-ppdegrade")
	sess := windowedSession(t, 1500,
		// A 400 whose phrasing matches no overflow shape: a plain failure.
		testprovider.JSONReply(http.StatusBadRequest, `{"error":{"message":"the summarizer exploded"}}`),
		testprovider.TextStream("resp-run", "final_answer", "uncompacted answer"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-ppdegrade", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: bulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: bulk},
	})
	mgr := laneCompactManager(t, b.runs, nil)
	before := activeThreadID(t, sqlDB, "agent-ppdegrade")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-ppdegrade", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "uncompacted answer", settled.Content)

	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-ppdegrade"),
		"the degrade keeps the original thread")
	require.Equal(t, apitypes.ItemCompleted, itemStates(t, sqlDB, "agent-ppdegrade")[prompt],
		"an unrequested maintenance failure must not fail the prompt")
	bodies := llm.received()
	require.Len(t, bodies, 2, "the failed summarization and the run")
	require.Contains(t, bodies[0], "compressing an agent conversation",
		"the failed request was the summarization")
	require.Contains(t, bodies[1], "continue")
	require.Contains(t, bodies[1], "measurement observation record",
		"the uncompacted records still feed the run")
}

// A giant prompt on an empty history skips the compact branch — there
// is nothing to summarize — and runs as the one provider request.
func TestPrePromptEmptyHistorySkipsCompact(t *testing.T) {
	b := contextStack(t, "agent-ppempty")
	sess := windowedSession(t, 200, testprovider.TextStream("resp-run", "final_answer", "answer"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	mgr := laneCompactManager(t, b.runs, nil)
	before := activeThreadID(t, sqlDB, "agent-ppempty")

	c, sc := wsPair(t)
	giant := strings.Repeat("enormous prompt text ", 40)
	prompt, err := admitItem(t, mgr, "agent-ppempty", "conn-1", sc, giant, &entry, "")
	require.NoError(t, err)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "answer", settled.Content)

	bodies := llm.received()
	require.Len(t, bodies, 1, "exactly one provider request: the run")
	require.Contains(t, bodies[0], giant)
	require.Contains(t, bodies[0], `"stream":true`, "the one request is the run")
	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-ppempty"))
	var threads int
	require.NoError(t, sqlDB.QueryRow(
		`SELECT COUNT(*) FROM threads WHERE agent_id = 'agent-ppempty'`).Scan(&threads))
	require.Equal(t, 1, threads, "no summarization attempt, no rotation")
	require.Equal(t, apitypes.ItemCompleted, itemStates(t, sqlDB, "agent-ppempty")[prompt])
}

// A summary-only history is ineligible for the compact branch even
// above the threshold: the pressure sits in the prompt, not the
// history, so the one provider request is the run itself.
func TestPrePromptSummaryOnlyHistorySkipsCompact(t *testing.T) {
	b := contextStack(t, "agent-ppsummary")
	sess := windowedSession(t, 200, testprovider.TextStream("resp-run", "final_answer", "answer"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedSummaryOnlyThread(t, sqlDB, "agent-ppsummary", "prior summary of earlier work")
	mgr := laneCompactManager(t, b.runs, nil)
	before := activeThreadID(t, sqlDB, "agent-ppsummary")

	c, sc := wsPair(t)
	giant := strings.Repeat("enormous prompt text ", 40)
	prompt, err := admitItem(t, mgr, "agent-ppsummary", "conn-1", sc, giant, &entry, "")
	require.NoError(t, err)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "answer", settled.Content)

	bodies := llm.received()
	require.Len(t, bodies, 1, "exactly one provider request: the run")
	require.Contains(t, bodies[0], giant)
	require.Contains(t, bodies[0], `"stream":true`, "the one request is the run")
	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-ppsummary"))
	require.Equal(t, apitypes.ItemCompleted, itemStates(t, sqlDB, "agent-ppsummary")[prompt])
	var changed int
	require.NoError(t, sqlDB.QueryRow(
		`SELECT COUNT(*) FROM lifecycle_journal WHERE agent_id = 'agent-ppsummary' AND kind = 'thread_changed'`).
		Scan(&changed))
	require.Zero(t, changed, "no summarization attempt, no rotation")
}

// A heavy history compacts once; the successor projects a lone
// summary, so an oversized prompt cannot trigger a second rotation —
// it proceeds unchanged and the provider's own fit error is the
// backstop.
func TestPrePromptCompactsOnceThenProceedsOnOversizedPrompt(t *testing.T) {
	bulk := strings.Repeat("measurement observation record ", 140)
	b := contextStack(t, "agent-pponce")
	sess := windowedSession(t, 1500, testprovider.CompletedResponse("resp-sum", "auto summary"), testprovider.TextStream("resp-run", "final_answer", "the answer"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-pponce", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: bulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: bulk},
	})
	giant := strings.Repeat("enormous prompt text ", 220)
	mgr := laneCompactManager(t, b.runs, nil)
	before := activeThreadID(t, sqlDB, "agent-pponce")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-pponce", "conn-1", sc, giant, &entry, "")
	require.NoError(t, err)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "the answer", settled.Content)

	bodies := llm.received()
	require.Len(t, bodies, 2, "one summarization request, then the run")
	require.Contains(t, bodies[0], "compressing an agent conversation",
		"the first request was the summarization")
	require.Contains(t, bodies[1], giant, "the prompt runs unmodified")

	var successors int
	require.NoError(t, sqlDB.QueryRow(
		`SELECT COUNT(*) FROM threads WHERE agent_id = 'agent-pponce' AND kind = 'compact'`).
		Scan(&successors))
	require.Equal(t, 1, successors, "exactly one compact rotation")
	require.NotEqual(t, before, activeThreadID(t, sqlDB, "agent-pponce"))
	require.Equal(t, apitypes.ItemCompleted, itemStates(t, sqlDB, "agent-pponce")[prompt])
}

// The Compacting flag rides lane_status during prep's summarization:
// Working is true throughout because prep runs under the claim.
func TestPrePromptCompactingLaneStatusLifecycle(t *testing.T) {
	bulk := strings.Repeat("measurement observation record ", 140)
	b := contextStack(t, "agent-ppstatus")
	entry, parked, release := parkedSummaryStack(t, b, 1500, "the answer", "parked summary")
	sqlDB, svc := b.sqlDB, b.runs
	seedConversation(t, sqlDB, "agent-ppstatus", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: bulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: bulk},
	})
	mgr := laneCompactManager(t, svc, nil)

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-ppstatus", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	<-parked

	// Collect every status while the summarization is parked: prep
	// runs under the claim, so Working is true throughout.
	var during []wstypes.LaneStatus
	compacting := laneStatusUntil(t, c, func(s wstypes.LaneStatus) bool { return s.Compacting }, &during)
	require.True(t, compacting.Working, "prep runs under the claim")
	for _, s := range during {
		require.True(t, s.Working, "Working stays true throughout prep's summarization")
	}
	release()

	var after []wstypes.LaneStatus
	cleared := laneStatusUntil(t, c, func(s wstypes.LaneStatus) bool { return !s.Compacting }, &after)
	require.True(t, cleared.Active)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "the answer", settled.Content)
	require.Equal(t, "compact", threadKind(t, sqlDB, "agent-ppstatus", activeThreadID(t, sqlDB, "agent-ppstatus")))
}

// Command items never run prompt prep: a queued /shake and /compact run
// with no prompt prep pass — the thread-read count equals the lanes' own
// single read.
func TestPrePromptCommandItemsExempt(t *testing.T) {
	b := contextStack(t, "agent-ppcmd")
	var reads atomic.Int32
	sess := windowedSession(t, 128<<10, testprovider.CompletedResponse("resp-sum", "cmd summary"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs
	seedConversation(t, sqlDB, "agent-ppcmd", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "payload"},
	})
	mgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		Tools:          svc.AgentTools,
		GetAgentThread: countingThreadSource(svc, &reads),
		ActiveThreadID: svc.ActiveThreadID,
	}, &journalHook{LifecycleJournal: svc})

	c, sc := wsPair(t)
	shakeID, err := admitItem(t, mgr, "agent-ppcmd", "conn-1", sc, "/shake", nil, wstypes.QueueItemKindShake)
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, shakeID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	compactID, err := admitItem(t, mgr, "agent-ppcmd", "conn-1", sc, "/compact", &entry, wstypes.QueueItemKindCompact)
	require.NoError(t, err)
	terminal, _ = drainToTerminal(t, c, compactID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)

	require.Equal(t, int32(1), reads.Load(),
		"only the compact lane's own read; no prompt prep ran")
	require.Len(t, llm.received(), 1, "one summarization, no prompt prep")
}

// A stop that lands after prep committed a rotation keeps that commit:
// the entry is marked queued again (not paused), Stop sets the hold, and
// the next claim re-preps on the successor without rotating twice.
func TestPrePromptStopReturnsQueuedAfterRotation(t *testing.T) {
	const agentID = "agent-ppstopq"
	bulk := strings.Repeat("measurement observation record ", 140)
	b := contextStack(t, agentID)
	sess := windowedSession(t, 1500,
		testprovider.CompletedResponse("resp-sum", "auto summary"),
		testprovider.TextStream("resp-run", "final_answer", "the answer"))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs
	seedConversation(t, sqlDB, agentID, []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: bulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: bulk},
	})
	before := activeThreadID(t, sqlDB, agentID)

	var loads atomic.Int32
	reloadParked := make(chan struct{})
	var once sync.Once
	loader := func(ctx context.Context, agentID, threadID string) (backend.AgentThread, error) {
		if loads.Add(1) == 2 {
			once.Do(func() { close(reloadParked) })
			<-ctx.Done()
			return backend.AgentThread{}, ctx.Err()
		}
		return svc.GetAgentThread(ctx, agentID, threadID)
	}
	mgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		Tools:          svc.AgentTools,
		ActiveThreadID: svc.ActiveThreadID,
		GetAgentThread: loader,
	}, &journalHook{LifecycleJournal: svc})

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, agentID, "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	select {
	case <-reloadParked:
	case <-time.After(5 * time.Second):
		t.Fatalf("prep never reached the post-rotation reload (loads: %d)", loads.Load())
	}
	successor := activeThreadID(t, sqlDB, agentID)
	require.NotEqual(t, before, successor, "the rotation committed before the stop")

	mgr.Interrupt(agentID)
	snapshot := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return p.Held && len(p.Items) == 1 && p.Items[0].ID == prompt && p.Items[0].Status == "queued"
	})
	require.Empty(t, snapshot.Items[0].PauseReason, "an interrupt returns the entry queued, never paused")
	require.Equal(t, "accepted", itemStates(t, sqlDB, agentID)[prompt], "an interrupted preparation writes nothing")

	// Send now clears the hold and the next claim preps on the committed
	// successor; the summary-only history does not rotate again.
	require.NoError(t, mgr.SendNow(agentID, prompt))
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "the answer", settled.Content)
	require.Equal(t, successor, activeThreadID(t, sqlDB, agentID), "no second rotation on re-prep")
	var compacts int
	require.NoError(t, sqlDB.QueryRow(
		`SELECT COUNT(*) FROM threads WHERE agent_id = ? AND kind = 'compact'`, agentID).Scan(&compacts))
	require.Equal(t, 1, compacts, "the committed rotation was kept, not repeated")
	require.Equal(t, apitypes.ItemCompleted, itemStates(t, sqlDB, agentID)[prompt])
}

// Send now during a preparing entry cancels its prep, moves the chosen
// queued entry ahead of it, and the interrupted entry re-preps and runs
// after the chosen one — two runs, neither prompt lost, no pause.
func TestPrePromptSendNowDuringPrep(t *testing.T) {
	const agentID = "agent-ppsendnowprep"
	b := contextStack(t, agentID)
	sess := windowedSession(t, 128<<10,
		testprovider.TextStream("resp-b", "final_answer", "B answer"),
		testprovider.TextStream("resp-a", "final_answer", "A answer"))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs

	var loads atomic.Int32
	parked := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	loader := func(ctx context.Context, agentID, threadID string) (backend.AgentThread, error) {
		if loads.Add(1) == 1 {
			close(parked)
			select {
			case <-ctx.Done():
				return backend.AgentThread{}, ctx.Err()
			case <-release:
			}
		}
		return svc.GetAgentThread(ctx, agentID, threadID)
	}
	mgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		ActiveThreadID: svc.ActiveThreadID,
		GetAgentThread: loader,
	}, &journalHook{LifecycleJournal: svc})

	c, sc := wsPair(t)
	first, err := admitItem(t, mgr, agentID, "conn-1", sc, "first prompt", &entry, "")
	require.NoError(t, err)
	select {
	case <-parked:
	case <-time.After(5 * time.Second):
		t.Fatalf("the first item's prep never parked (loads: %d)", loads.Load())
	}
	second, err := admitItem(t, mgr, agentID, "conn-1", sc, "second prompt", &entry, "")
	require.NoError(t, err)
	require.NoError(t, mgr.SendNow(agentID, second))

	_, chosen := readUntilMessage(t, c)
	require.Equal(t, "B answer", chosen.Content, "the moved entry runs first")
	_, resumed := readUntilMessage(t, c)
	require.Equal(t, "A answer", resumed.Content, "the interrupted preparing entry runs after it")
	require.Equal(t, second, chosen.ID)
	require.Equal(t, first, resumed.ID)

	states := itemStates(t, sqlDB, agentID)
	require.Equal(t, apitypes.ItemCompleted, states[first])
	require.Equal(t, apitypes.ItemCompleted, states[second])
	final := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return !p.Held && len(p.Items) == 0
	})
	require.Empty(t, final.Items)
}

// threadKind reads one thread's kind column.
func threadKind(t *testing.T, sqlDB *sql.DB, agentID, threadID string) string {
	t.Helper()
	var kind string
	require.NoError(t, sqlDB.QueryRow(
		`SELECT kind FROM threads WHERE agent_id = ? AND id = ?`,
		agentID, threadID).Scan(&kind))
	return kind
}

// A prep summary is rendered text, and a call with no text of its own
// renders nothing: Ava's record is what tells the summary the call was
// made.
func TestPrePromptSummaryCarriesUnansweredCallWithNotice(t *testing.T) {
	bulk := strings.Repeat("measurement observation record ", 140)
	b := contextStack(t, "agent-ppnotice")
	sess := windowedSession(t, 1500,
		testprovider.CompletedResponse("resp-sum", "auto summary"),
		testprovider.TextStream("resp-run", "final_answer", "the answer"))
	// Inserted on the empty thread, so its stamp sorts it first.
	insertOrphanCall(t, b.sqlDB, "agent-ppnotice", "agent-ppnotice-t1", "orphan-call")
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	seedConversation(t, b.sqlDB, "agent-ppnotice", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: bulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: bulk},
	})
	mgr := laneCompactManager(t, b.runs, nil)

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-ppnotice", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "the answer", settled.Content)

	reqs := stackRequests(t, sess, http.MethodPost, "/responses")
	require.Len(t, reqs, 2, "summarization, then the run")
	require.Contains(t, reqs[0].Body, "[tool echo_tool] [tool call: outcome unknown]",
		"the summary transcript must carry Ava's record")
	require.Contains(t, reqs[0].Body, "Ava has no recorded result for this call.")
}

// The pre-prompt summary knows the summarization's own provider key:
// a short sealed value inside the key must not split it into a
// recoverable residue.
func TestPrePromptSummaryRedactsProviderKeyAroundShortKnownValue(t *testing.T) {
	const key = "tenant-secret-1-xyz987654"
	bulk := strings.Repeat("measurement observation record ", 140)
	b := contextStack(t, "agent-ppkey")
	sess := windowedSession(t, 1500,
		testprovider.CompletedResponse("resp-sum", "auto summary includes "+key),
		testprovider.TextStream("resp-run", "final_answer", "the answer"))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, key)
	sqlDB, svc := b.sqlDB, b.runs
	seedConversation(t, sqlDB, "agent-ppkey", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: bulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: bulk},
	})
	mgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel: svc.ResolveModel,
		Tools: func(ctx context.Context, agentID, trigger string, memoryEnabled bool) (backend.RunTools, error) {
			tools, err := svc.AgentTools(ctx, agentID, trigger, memoryEnabled)
			if err != nil {
				return backend.RunTools{}, err
			}
			tools.Scrubber = backend.NewScrubber([]string{"1"})
			return tools, nil
		},
		GetAgentThread: svc.GetAgentThread,
		ActiveThreadID: svc.ActiveThreadID,
	}, &journalHook{LifecycleJournal: svc})

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-ppkey", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	_, settled := readUntilMessage(t, c)
	require.Equal(t, "the answer", settled.Content)

	successor := activeThreadID(t, sqlDB, "agent-ppkey")
	rows := compactRows(t, sqlDB, "agent-ppkey", successor)
	require.Len(t, rows, 3)
	require.NotContains(t, rows[0][1], "tenant-secret", "the summary stored part of the provider credential")
	require.NotContains(t, rows[0][1], "xyz987654")
	require.Contains(t, rows[0][1], "[REDACTED:secret]")
}
