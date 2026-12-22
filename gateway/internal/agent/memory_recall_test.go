package agent_test

// Automatic memory: one bounded wait, one recall, and a request-local
// block immediately before the current input. The block never enters
// the persisted thread and never replaces the conversation.

import (
	"context"
	"errors"
	"strings"
	"sync"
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

type fakeMemory struct {
	enabled  bool
	ready    bool
	queuedAt time.Time
	block    apitypes.MemoryBlock
	err      error
	observe  func(context.Context, string, string, []apitypes.MemoryTurn)

	mu        sync.Mutex
	statuses  int
	recalls   int
	enqueues  []string
	documents []string
}

func (f *fakeMemory) MemoryStatus(context.Context) (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses++
	return f.enabled || f.ready, f.ready
}

func (f *fakeMemory) LatestPendingMemoryQueuedAt(context.Context, string) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queuedAt, nil
}

func (f *fakeMemory) RecallForTurn(ctx context.Context, agentID, prompt string, recent []apitypes.MemoryTurn) (apitypes.MemoryBlock, error) {
	f.mu.Lock()
	f.recalls++
	observe := f.observe
	block, err := f.block, f.err
	f.mu.Unlock()
	if observe != nil {
		observe(ctx, agentID, prompt, recent)
	}
	return block, err
}

func (f *fakeMemory) EnqueueRetention(_ context.Context, _ string, trigger, itemID, documentID string) error {
	f.mu.Lock()
	f.enqueues = append(f.enqueues, trigger+"/"+itemID)
	f.documents = append(f.documents, documentID)
	f.mu.Unlock()
	return nil
}

// memoryLane boots one real stack — store, API, run service — with one
// registered OpenAI-protocol fixture session and a lane wired to mem.
// replies serve the session's model calls in order; with none, a
// default text answer is scripted.
func memoryLane(t *testing.T, mem agent.MemorySeam, opts *agent.UserAgentManagerOptions,
	replies ...testprovider.Reply,
) (*agent.UserAgentManager, *mockLLM, apitypes.ModelEntry, *stackBackend) {
	t.Helper()
	if len(replies) == 0 {
		replies = []testprovider.Reply{testprovider.TextStream("resp-mem", "final_answer", "hi")}
	}
	sess := testprovidertest.Session(t, replies...)
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	if opts == nil {
		opts = &agent.UserAgentManagerOptions{}
	}
	opts.Memory = mem
	mgr := stackManager(t, b, opts)
	return mgr, stackSessionMock(t, sess), entry, b
}

func runOneMemoryTurn(t *testing.T, mgr *agent.UserAgentManager, entry *apitypes.ModelEntry) string {
	t.Helper()
	c, sc := wsPair(t)
	id, err := admitItem(t, mgr, "agent-memory", "conn-1", sc, "what do I prefer?", entry, "")
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, id)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome, "turn outcome: %s", terminal.Reason)
	return id
}

// wireItemText is one replayed input item's visible text: message
// content only — tool calls and outcomes carry their fields elsewhere.
func wireItemText(t *testing.T, item responsesInput) string {
	t.Helper()
	if len(item.Content) == 0 {
		return ""
	}
	return contentText(t, item.Content)
}

// memoryWireContents lists the visible message text of one request in order.
func memoryWireContents(t *testing.T, req responsesRequest) []string {
	t.Helper()
	out := make([]string, 0, len(req.Input))
	for _, item := range req.Input {
		if len(item.Content) == 0 {
			continue
		}
		out = append(out, contentText(t, item.Content))
	}
	return out
}

// memoryMidLoopManager wires the mid-loop lane over one real backend:
// the registered provider's window, the real thread seams and journal,
// one fake tool, and the caller's memory seam.
func memoryMidLoopManager(t *testing.T, svc *backend.RunService, echo *fakeTool, mem agent.MemorySeam) *agent.UserAgentManager {
	t.Helper()
	hook := &journalHook{}
	hook.LifecycleJournal = svc
	return hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		ActiveThreadID: svc.ActiveThreadID,
		GetAgentThread: svc.GetAgentThread,
		Tools:          fixedTools(echo),
		Memory:         mem,
	}, hook)
}

func TestMemoryRetainsOnlySuccessfulTurns(t *testing.T) {
	mem := &fakeMemory{ready: true}
	mgr, _, entry, _ := memoryLane(t, mem, nil)
	itemID := runOneMemoryTurn(t, mgr, &entry)

	mem.mu.Lock()
	enqueues := append([]string(nil), mem.enqueues...)
	statuses := mem.statuses
	mem.mu.Unlock()
	require.Equal(t, []string{"user/" + itemID}, enqueues,
		"a successful turn queues exactly one retention under its item id")
	require.Equal(t, 1, statuses,
		"the turn makes one memory decision and reuses it for recall and tools")
}

func TestMemoryFailedTurnRetainsNothing(t *testing.T) {
	mem := &fakeMemory{ready: true}
	b := newStackBackend(t)
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		ResolveModel: func(context.Context, *apitypes.ModelEntry) (backend.ResolvedModel, error) {
			return backend.ResolvedModel{}, errors.New("no model")
		},
		Memory: mem,
	})

	c, sc := wsPair(t)
	subscribe(mgr, "agent-memory-fail", "conn-1", sc)
	id := newItemID()
	require.NoError(t, mgr.Submit("agent-memory-fail", id, "prompt", nil, ""))
	// Prep fails under the claim, before the durable start: the turn
	// reports an error for the item and never reaches a terminal row.
	failure := eventPayload[wstypes.ErrorEvent](t, readUntilError(t, c))
	require.Equal(t, id, failure.RunID)

	mem.mu.Lock()
	enqueues := append([]string(nil), mem.enqueues...)
	mem.mu.Unlock()
	require.Empty(t, enqueues, "a failed turn retains nothing, not even its input")
}

func TestMemoryBlockSitsImmediatelyBeforeThePrompt(t *testing.T) {
	block := "<ava_memories>\n[user] prefers concise answers\n</ava_memories>"
	mem := &fakeMemory{ready: true, block: apitypes.MemoryBlock{Text: block}}
	mgr, llm, entry, _ := memoryLane(t, mem, nil)
	_ = runOneMemoryTurn(t, mgr, &entry)

	reqs := llm.recorded()
	require.Len(t, reqs, 1)
	contents := memoryWireContents(t, reqs[0])
	require.GreaterOrEqual(t, len(contents), 2)
	require.Equal(t, block, contents[len(contents)-2], "memory block must sit immediately before the prompt")
	require.Equal(t, "what do I prefer?", contents[len(contents)-1])
	mem.mu.Lock()
	recalls := mem.recalls
	mem.mu.Unlock()
	require.Equal(t, 1, recalls, "one recall stage per request")
}

func TestMemoryOffInjectsNothing(t *testing.T) {
	mgr, llm, entry, _ := memoryLane(t, nil, nil)
	_ = runOneMemoryTurn(t, mgr, &entry)

	reqs := llm.recorded()
	require.Len(t, reqs, 1)
	contents := memoryWireContents(t, reqs[0])
	require.NotEmpty(t, contents)
	require.NotContains(t, contents[len(contents)-1], "<ava_memories>")
	for _, content := range contents {
		require.NotContains(t, content, "<ava_memories>")
	}
}

func TestMemoryEmptyBlockInjectsNothing(t *testing.T) {
	mem := &fakeMemory{ready: true}
	mgr, llm, entry, _ := memoryLane(t, mem, nil)
	_ = runOneMemoryTurn(t, mgr, &entry)

	for _, content := range memoryWireContents(t, llm.recorded()[0]) {
		require.NotContains(t, content, "<ava_memories>")
	}
}

func TestMemoryRecallAfterQueueWindowExpires(t *testing.T) {
	block := "<ava_memories>\n[user] prefers concise answers\n</ava_memories>"
	mem := &fakeMemory{
		ready:    true,
		queuedAt: time.Now().Add(-3 * time.Second),
		block:    apitypes.MemoryBlock{Text: block},
	}
	var (
		observerAgent string
		observerErr   error
	)
	mem.observe = func(ctx context.Context, agentID, _ string, _ []apitypes.MemoryTurn) {
		observerAgent, observerErr = agentID, ctx.Err()
	}
	mgr, llm, entry, _ := memoryLane(t, mem, nil)
	_ = runOneMemoryTurn(t, mgr, &entry)

	require.NoError(t, observerErr, "recall runs on the live turn context, not the wait child")
	require.Equal(t, "agent-memory", observerAgent)
	mem.mu.Lock()
	recalls := mem.recalls
	mem.mu.Unlock()
	require.Equal(t, 1, recalls, "one automatic recall runs even after the window expired")
	reqs := llm.recorded()
	require.Len(t, reqs, 1)
	contents := memoryWireContents(t, reqs[0])
	require.Contains(t, contents, block)
	require.Equal(t, "what do I prefer?", contents[len(contents)-1])
}

func TestMemoryBlockIsNotPersistedDurable(t *testing.T) {
	block := "<ava_memories>\n[user] recalled fact\n</ava_memories>"
	mem := &fakeMemory{ready: true, block: apitypes.MemoryBlock{Text: block}}
	mgr, _, entry, b := memoryLane(t, mem, nil)

	c, sc := wsPair(t)
	id, err := admitItem(t, mgr, "agent-memory-d", "conn-1", sc, "prompt", &entry, "")
	require.NoError(t, err)
	drainToTerminal(t, c, id)

	var n int
	require.NoError(t, b.sqlDB.QueryRow(
		`SELECT COUNT(*) FROM thread_messages WHERE payload LIKE '%<ava_memories>%'`,
	).Scan(&n))
	require.Zero(t, n, "the injected block must never become a durable row")
}

// One tool round: recall runs once per run, and both outgoing model
// requests carry the block in front of the prompt — the run's input
// state itself never holds it. The tool outcome is also a user-role
// message, and the block must never land between its call and result.
func TestMemoryBlockIsProjectedNotInjected(t *testing.T) {
	block := "<ava_memories>\n[user] prefers concise answers\n</ava_memories>"
	const prompt = "what do I prefer?"
	mem := &fakeMemory{ready: true, block: apitypes.MemoryBlock{Text: block}}
	echo := &fakeTool{name: "echo_tool", result: "tool result"}
	mgr, llm, entry, _ := memoryLane(t, mem,
		&agent.UserAgentManagerOptions{Tools: fixedTools(echo)},
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"preferences"}`),
		testprovider.TextStream("resp-2", "final_answer", "hi"))
	_ = runOneMemoryTurn(t, mgr, &entry)

	reqs := llm.recorded()
	require.Len(t, reqs, 2, "one tool round plus the answer")
	for i, req := range reqs {
		blockAt, promptAt := -1, -1
		for j, m := range req.Input {
			text := wireItemText(t, m)
			if text == block {
				require.Equal(t, -1, blockAt, "request %d carries more than one block", i)
				blockAt = j
			}
			if text == prompt {
				promptAt = j
			}
		}
		require.NotEqual(t, -1, promptAt, "request %d carries the prompt", i)
		require.Equal(t, promptAt-1, blockAt,
			"request %d: the block sits immediately before the prompt", i)
		if i == 1 {
			callAt, resultAt := -1, -1
			for j, m := range req.Input {
				switch m.Type {
				case "function_call":
					callAt = j
				case "function_call_output":
					resultAt = j
				}
			}
			require.NotEqual(t, -1, callAt, "the continuation request carries the tool call")
			require.NotEqual(t, -1, resultAt, "the continuation request carries the tool outcome")
			require.Greater(t, resultAt, callAt, "the tool outcome follows its call")
			require.False(t, callAt < blockAt && blockAt < resultAt,
				"the block must never sit between a tool call and its user-role result")
		}
	}
	mem.mu.Lock()
	recalls := mem.recalls
	mem.mu.Unlock()
	require.Equal(t, 1, recalls, "one recall stage per run, not per model call")
}

// A rolling mid-loop rewrite never reads the recalled block into its
// selected range, and the post-rotation request still carries the
// run's recall result in front of the continuation frame.
func TestMidLoopCompactionNeverSeesMemory(t *testing.T) {
	block := "<ava_memories>\n[user] recalled record\n</ava_memories>"
	big := strings.Repeat("measurement observation record ", 40)
	echo := &fakeTool{name: "echo_tool", result: big}
	b := contextStack(t, "agent-mlmemory")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1000), // 50%: no trigger
		mlToolTurn("echo_tool", []string{"call-2"}, 1700), // 85%: rolling rotation
		mlSummary("rolling summary"),
		mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs
	seedSummaryOnlyThread(t, sqlDB, "agent-mlmemory", "prior summary")
	mem := &fakeMemory{ready: true, block: apitypes.MemoryBlock{Text: block}}
	mgr := memoryMidLoopManager(t, svc, echo, mem)

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlmemory", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome, "turn outcome: %s", terminal.Reason)
	require.Contains(t, kinds, apitypes.LifecycleConversationRefresh)

	// The summarizer's own request never carries recalled text; the
	// model requests carry tools, the summarizer carries none.
	bodies := llm.received()
	reqs := llm.recorded()
	require.Len(t, reqs, 4, "two tool rounds, one summarizer, and the final answer")
	var modelReqs []responsesRequest
	for i, req := range reqs {
		if len(req.Tools) == 0 {
			require.NotContains(t, bodies[i], "recalled record",
				"the rolling summary request must never see the memory block")
			continue
		}
		modelReqs = append(modelReqs, req)
	}
	// Neither does any durable row.
	var n int
	require.NoError(t, sqlDB.QueryRow(
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-mlmemory' AND payload LIKE '%recalled record%'`).Scan(&n))
	require.Zero(t, n, "recalled text never becomes a durable row")

	// The cut is the trailing batch alone — memory did not move it.
	successor := activeThreadID(t, sqlDB, "agent-mlmemory")
	require.Len(t, threadRefs(t, sqlDB, "agent-mlmemory", successor), 2)

	// The post-rotation model request reuses the run's block, still in
	// front of the user-side continuation frame.
	require.Len(t, modelReqs, 3, "two tool rounds plus the final answer")
	last := modelReqs[2].Input
	require.GreaterOrEqual(t, len(last), 2)
	require.Equal(t, "user", last[1].Role, "the rolling checkpoint rides as a user-side frame")
	require.Equal(t, "rolling summary", contentText(t, last[1].Content))
	require.Equal(t, block, contentText(t, last[0].Content), "the block precedes the continuation frame")
	mem.mu.Lock()
	recalls := mem.recalls
	mem.mu.Unlock()
	require.Equal(t, 1, recalls, "the rotation reuses the run's recall result")
}

// The ordinary mid-loop rewrite — a real history prefix, not a seeded
// summary — never reads the recalled block into its summary range, and
// the post-rotation request still carries the run's block before the
// prompt.
func TestMidLoopOrdinaryCompactionNeverSeesMemory(t *testing.T) {
	block := "<ava_memories>\n[user] recalled record\n</ava_memories>"
	big := strings.Repeat("measurement observation record ", 40)
	echo := &fakeTool{name: "echo_tool", result: big}
	b := contextStack(t, "agent-mlordmemory")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1", "call-2"}, 1560), // 78% + delta crosses
		mlSummary("mid summary"),
		mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs
	seedConversation(t, sqlDB, "agent-mlordmemory", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mem := &fakeMemory{ready: true, block: apitypes.MemoryBlock{Text: block}}
	mgr := memoryMidLoopManager(t, svc, echo, mem)

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlordmemory", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome, "turn outcome: %s", terminal.Reason)
	require.Contains(t, kinds, apitypes.LifecycleConversationRefresh)

	// The summarizer's own request never carries recalled text.
	bodies := llm.received()
	reqs := llm.recorded()
	var modelReqs []responsesRequest
	for i, req := range reqs {
		if len(req.Tools) == 0 {
			require.NotContains(t, bodies[i], "recalled record",
				"the ordinary summary request must never see the memory block")
			continue
		}
		modelReqs = append(modelReqs, req)
	}
	// Neither does any durable row.
	var n int
	require.NoError(t, sqlDB.QueryRow(
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-mlordmemory' AND payload LIKE '%recalled record%'`).Scan(&n))
	require.Zero(t, n, "recalled text never becomes a durable row")

	// Every outgoing model request carries the block immediately before
	// the prompt; the ordinary rotation does not recall again.
	require.Len(t, modelReqs, 2, "one tool round plus the final answer")
	for i, req := range modelReqs {
		blockAt, promptAt := -1, -1
		for j, m := range req.Input {
			text := wireItemText(t, m)
			if text == block {
				blockAt = j
			}
			if text == "continue" {
				promptAt = j
			}
		}
		require.NotEqual(t, -1, promptAt, "request %d carries the prompt", i)
		require.Equal(t, promptAt-1, blockAt,
			"request %d: the block sits immediately before the prompt", i)
	}
	mem.mu.Lock()
	recalls := mem.recalls
	mem.mu.Unlock()
	require.Equal(t, 1, recalls, "the ordinary rotation reuses the run's recall result")
}

// A compaction command never runs the memory hooks: no recall, no
// retention, no memory tools.
func TestCompactCommandNeverTouchesMemory(t *testing.T) {
	b := contextStack(t, "agent-compactmemory")
	sess := windowedSession(t, 128<<10,
		testprovider.TextStream("resp-compact-run", "final_answer", "first answer"),
		testprovider.CompletedResponse("resp-compact-summary", "summary"))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	svc := b.runs
	mem := &fakeMemory{ready: true, block: apitypes.MemoryBlock{Text: "<ava_memories>\n[]\n</ava_memories>"}}
	hook := &journalHook{}
	hook.LifecycleJournal = svc
	mgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		GetAgentThread: svc.GetAgentThread,
		ActiveThreadID: svc.ActiveThreadID,
		Tools:          svc.AgentTools,
		Memory:         mem,
	}, hook)

	c, sc := wsPair(t)
	first, err := admitItem(t, mgr, "agent-compactmemory", "conn-1", sc, "run one", &entry, "")
	require.NoError(t, err)
	drainToTerminal(t, c, first)
	mem.mu.Lock()
	recalls := mem.recalls
	mem.mu.Unlock()

	compactID, err := admitItem(t, mgr, "agent-compactmemory", "conn-1", sc, "/compact", &entry, wstypes.QueueItemKindCompact)
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, compactID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)

	mem.mu.Lock()
	after := mem.recalls
	enqueues := append([]string(nil), mem.enqueues...)
	mem.mu.Unlock()
	require.Equal(t, recalls, after, "a compaction command starts no recall")
	require.Equal(t, []string{"user/" + first}, enqueues,
		"only the prompt turn retains; a compaction retains nothing")
}

// recordingTools captures the assembly-time memory decision each tool
// resolution carried.
type recordingTools struct {
	mu    sync.Mutex
	flags []bool
}

func (r *recordingTools) resolve(_ context.Context, _, _ string, memoryEnabled bool) (backend.RunTools, error) {
	r.mu.Lock()
	r.flags = append(r.flags, memoryEnabled)
	r.mu.Unlock()
	return backend.RunTools{}, nil
}

func (r *recordingTools) decisions() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bool(nil), r.flags...)
}

// Off tells the tool resolution memory is off; the turn still runs.
func TestMemoryOffAssemblyTellsToolsOff(t *testing.T) {
	rec := &recordingTools{}
	mgr, _, entry, _ := memoryLane(t, nil, &agent.UserAgentManagerOptions{Tools: rec.resolve})
	_ = runOneMemoryTurn(t, mgr, &entry)

	flags := rec.decisions()
	require.NotEmpty(t, flags)
	for _, flag := range flags {
		require.False(t, flag, "an off assembly must not advertise memory tools")
	}
}

// A failed recall does not retract the tool set: the mode decided the
// advertisement, and the turn runs with no block.
func TestMemoryEnabledStillAdvertisesWhenRecallFails(t *testing.T) {
	rec := &recordingTools{}
	mem := &fakeMemory{ready: true, err: errors.New("hindsight down")}
	mgr, llm, entry, _ := memoryLane(t, mem, &agent.UserAgentManagerOptions{Tools: rec.resolve})
	_ = runOneMemoryTurn(t, mgr, &entry)

	flags := rec.decisions()
	require.NotEmpty(t, flags)
	for _, flag := range flags {
		require.True(t, flag, "an enabled assembly advertises memory tools regardless of recall")
	}
	for _, content := range memoryWireContents(t, llm.recorded()[0]) {
		require.NotContains(t, content, "<ava_memories>", "a failed recall adds no block")
	}
	mem.mu.Lock()
	recalls := mem.recalls
	mem.mu.Unlock()
	require.Equal(t, 1, recalls)
}

// A tiny window omits the block from the wire while the turn and the
// one recall run normally.
func TestSmallWindowOmitsMemoryFromTheWire(t *testing.T) {
	block := "<ava_memories>\nLong-term memories recalled for this request.\n[user] prefers concise answers\n</ava_memories>"
	mem := &fakeMemory{ready: true, block: apitypes.MemoryBlock{Text: block}}
	sess := windowedSession(t, 5, testprovider.TextStream("resp-mem", "final_answer", "hi"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	llm := stackSessionMock(t, sess)
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Memory: mem})
	_ = runOneMemoryTurn(t, mgr, &entry)

	reqs := llm.recorded()
	require.Len(t, reqs, 1)
	for _, content := range memoryWireContents(t, reqs[0]) {
		require.NotContains(t, content, "<ava_memories>", "a block that cannot fit must be omitted")
	}
	mem.mu.Lock()
	recalls := mem.recalls
	mem.mu.Unlock()
	require.Equal(t, 1, recalls)
}

// A queue-write failure never fails the turn: the reply is already
// saved, and only the learning is lost.
func TestQueueWriteFailureLeavesReplySaved(t *testing.T) {
	mem := &queueFailingMemory{fakeMemory: &fakeMemory{ready: true}}
	mgr, _, entry, b := memoryLane(t, mem, nil,
		testprovider.TextStream("resp-mem", "final_answer", "the saved answer"))
	c, sc := wsPair(t)
	id, err := admitItem(t, mgr, "agent-memory", "conn-1", sc, "prompt", &entry, "")
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, id)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome, "turn outcome: %s", terminal.Reason)

	replies := 0
	for _, row := range storedRows(t, b.sqlDB, "agent-memory") {
		if row.RunID == id && row.Role == apitypes.ThreadRoleAssistant {
			replies++
		}
	}
	require.Equal(t, 1, replies, "the reply stays in history despite the queue failure")
}

func TestMemoryRetentionUsesFinalThreadAsDocument(t *testing.T) {
	mem := &fakeMemory{ready: true}
	mgr, _, entry, b := memoryLane(t, mem, nil)
	c, sc := wsPair(t)
	id, err := admitItem(t, mgr, "agent-memdoc", "conn-1", sc, "prompt", &entry, "")
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, id)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)

	mem.mu.Lock()
	docs := append([]string(nil), mem.documents...)
	mem.mu.Unlock()
	require.Equal(t, []string{terminal.ThreadID}, docs)
	require.Equal(t, itemThreadOfLane(t, b.sqlDB, "agent-memdoc", id), terminal.ThreadID)
}

func TestMemoryRetentionFollowsMidRunCompaction(t *testing.T) {
	big := strings.Repeat("measurement observation record ", 40)
	echo := &fakeTool{name: "echo_tool", result: big}
	b := contextStack(t, "agent-mldoc")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1000),
		mlToolTurn("echo_tool", []string{"call-2"}, 1700),
		mlSummary("rolling summary"),
		mlFinal("the answer", 0))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	seedSummaryOnlyThread(t, b.sqlDB, "agent-mldoc", "prior summary")
	mem := &fakeMemory{ready: true}
	mgr := memoryMidLoopManager(t, b.runs, echo, mem)
	source := activeThreadID(t, b.sqlDB, "agent-mldoc")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mldoc", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	refresh := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleConversationRefresh && ev.ItemID == prompt
	})
	require.NotEqual(t, source, refresh.ThreadID)
	terminal, _ := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, refresh.ThreadID, terminal.ThreadID)

	mem.mu.Lock()
	docs := append([]string(nil), mem.documents...)
	mem.mu.Unlock()
	require.Equal(t, []string{terminal.ThreadID}, docs)
}

func TestMemoryRetentionFollowsNewThread(t *testing.T) {
	mem := &fakeMemory{ready: true}
	mgr, _, entry, _ := memoryLane(t, mem, nil,
		testprovider.TextStream("resp-mem", "final_answer", "one"),
		testprovider.TextStream("resp-mem", "final_answer", "two"))
	c, sc := wsPair(t)
	first, err := admitItem(t, mgr, "agent-memnew", "conn-1", sc, "one", &entry, "")
	require.NoError(t, err)
	firstDone, _ := drainToTerminal(t, c, first)
	require.Equal(t, apitypes.ItemCompleted, firstDone.Outcome)

	_, err = admitItem(t, mgr, "agent-memnew", "conn-1", sc, "/new", nil, wstypes.QueueItemKindNewThread)
	require.NoError(t, err)
	readUntilCommandCompleted(t, c)

	second, err := admitItem(t, mgr, "agent-memnew", "conn-1", sc, "two", &entry, "")
	require.NoError(t, err)
	secondDone, _ := drainToTerminal(t, c, second)
	require.Equal(t, apitypes.ItemCompleted, secondDone.Outcome)
	require.NotEqual(t, firstDone.ThreadID, secondDone.ThreadID)

	mem.mu.Lock()
	docs := append([]string(nil), mem.documents...)
	mem.mu.Unlock()
	require.Equal(t, []string{firstDone.ThreadID, secondDone.ThreadID}, docs)
}

func TestMemoryStoppedTurnRetainsNothing(t *testing.T) {
	sess := testprovidertest.Session(t,
		testprovider.Gate("first"),
		testprovider.TextStream("resp-2", "final_answer", "after interrupt"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mem := &fakeMemory{ready: true}
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Memory: mem})
	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-memstop", "conn-1", sc, "hi", &entry)
	waitForStackPosts(t, sess, 1)
	mgr.Interrupt("agent-memstop")
	_, stopped := readUntilSettled(t, c)
	require.Equal(t, apitypes.ItemStopped, stopped.Event.Outcome)
	mem.mu.Lock()
	enqueues := append([]string(nil), mem.enqueues...)
	mem.mu.Unlock()
	require.Empty(t, enqueues, "a stopped turn retains nothing")
}

type queueFailingMemory struct {
	*fakeMemory
}

func (f *queueFailingMemory) EnqueueRetention(context.Context, string, string, string, string) error {
	return errors.New("queue unavailable")
}

// pointOfUseMemory flips Off inside the recall stage — the mid-run Save
// — and answers retention from the state at the call, so the enqueue
// no-ops without touching the completed turn.
type pointOfUseMemory struct {
	*fakeMemory
}

func (f *pointOfUseMemory) RecallForTurn(ctx context.Context, agentID, prompt string, recent []apitypes.MemoryTurn) (apitypes.MemoryBlock, error) {
	block, err := f.fakeMemory.RecallForTurn(ctx, agentID, prompt, recent)
	f.mu.Lock()
	f.ready = false
	f.mu.Unlock()
	return block, err
}

func (f *pointOfUseMemory) EnqueueRetention(ctx context.Context, agentID, trigger, itemID, documentID string) error {
	f.mu.Lock()
	ready := f.ready
	f.mu.Unlock()
	if !ready {
		return nil
	}
	return f.fakeMemory.EnqueueRetention(ctx, agentID, trigger, itemID, documentID)
}

func TestMidRunSwitchUsesPointOfUseState(t *testing.T) {
	mem := &pointOfUseMemory{fakeMemory: &fakeMemory{ready: true, block: apitypes.MemoryBlock{Text: "<ava_memories>\n[user] fact\n</ava_memories>"}}}
	mgr, _, entry, _ := memoryLane(t, mem, nil,
		testprovider.TextStream("resp-mem", "final_answer", "unchanged answer"))
	c, sc := wsPair(t)
	id, err := admitItem(t, mgr, "agent-memory", "conn-1", sc, "prompt", &entry, "")
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, id)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome, "turn outcome: %s", terminal.Reason)

	mem.mu.Lock()
	enqueues := append([]string(nil), mem.enqueues...)
	recalls := mem.recalls
	mem.mu.Unlock()
	require.Equal(t, 1, recalls, "the run recalled while still enabled")
	require.Empty(t, enqueues, "retention resolves the setup at the call: off means nothing enqueued")
}

// A saved Local mode with a stopped runtime is enabled but not ready:
// the memory tools stay advertised while the live recall is skipped.
func TestLocalRuntimeDownStillAdvertisesTools(t *testing.T) {
	rec := &recordingTools{}
	mem := &fakeMemory{enabled: true}
	mgr, _, entry, _ := memoryLane(t, mem, &agent.UserAgentManagerOptions{Tools: rec.resolve})
	_ = runOneMemoryTurn(t, mgr, &entry)

	flags := rec.decisions()
	require.NotEmpty(t, flags)
	for _, flag := range flags {
		require.True(t, flag, "an enabled local mode advertises memory tools while down")
	}
	mem.mu.Lock()
	recalls := mem.recalls
	mem.mu.Unlock()
	require.Equal(t, 0, recalls, "a stopped local runtime skips the live recall")
}

// Host items deliver subagent reports to the parent internally; they are
// not user prompts and must not reach any memory surface on their own:
// no status read, recall, projected block, memory tool, or retention.
func TestHostItemRunSkipsMemory(t *testing.T) {
	child := newChildFixture()
	rec := &recordingTools{}
	mem := &fakeMemory{
		enabled: true, ready: true,
		block: apitypes.MemoryBlock{Text: "<ava_memories>\n[user] remembered-fact\n</ava_memories>"},
	}
	st := wireSubagentStackConfigured(t, child, everyAgent,
		openaiSession(t,
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
			openaiAnswer("noted"),
		),
		openaiSession(t, parked()),
		func(opts *agent.UserAgentManagerOptions) {
			opts.Memory = mem
			opts.Tools = rec.resolve
		},
	)
	_, answer := st.run(t, "agent-host-memory", "conn-1", "go")
	require.Equal(t, "started it", answer)

	// The user prompt run was memory-enabled; snapshot before releasing
	// the parked child so the host run is the only later memory caller.
	mem.mu.Lock()
	statuses, recalls := mem.statuses, mem.recalls
	enqueues := append([]string(nil), mem.enqueues...)
	mem.mu.Unlock()
	require.Equal(t, 1, statuses)
	require.Equal(t, 1, recalls)
	require.Len(t, enqueues, 1)
	flagsBefore := len(rec.decisions())

	st.child.Load(openaiAnswer("Provider A wins"))
	st.child.OpenGate("never")
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state FROM queue_items WHERE agent_id = 'agent-host-memory' AND kind = 'host'`) == "completed"
	}, 5*time.Second, 10*time.Millisecond)

	mem.mu.Lock()
	require.Equal(t, statuses, mem.statuses, "host run must not read memory status")
	require.Equal(t, recalls, mem.recalls, "host run must not recall memory")
	require.Equal(t, enqueues, append([]string(nil), mem.enqueues...), "host run must not enqueue retention")
	mem.mu.Unlock()

	flags := rec.decisions()
	require.NotEmpty(t, flags[flagsBefore:], "host run must resolve its tools")
	for _, flag := range flags[flagsBefore:] {
		require.False(t, flag, "host run must not advertise memory tools")
	}
	requests := st.parent.received()
	require.NotEmpty(t, requests)
	require.NotContains(t, requests[len(requests)-1], "remembered-fact",
		"host run must not project a recalled block")
}
