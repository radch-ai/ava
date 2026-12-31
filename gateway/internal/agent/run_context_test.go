package agent_test

// Working-context pins over one real store: the next run's model
// call carries the prior runs' replay-eligible history — user,
// assistant, and tool turns with paired call ids — and the prompt
// appears exactly once, live or across a restart. Required writes
// fail the run at message level; a stop during the history load is
// a quiet stop.

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
	"github.com/radch-ai/ava/gateway/wstypes"
)

// contextStack boots one real stack — store, control-plane API and run
// service — and seeds the named agent's row and first thread: the real
// append/replay path the gateway binds, with the provider a test
// registers through the same backend's API.
func contextStack(t *testing.T, agentID string) *stackBackend {
	t.Helper()
	b := newStackBackend(t)
	threadID := agentID + "-t1"
	tx, err := b.sqlDB.Begin()
	require.NoError(t, err)
	_, err = tx.Exec(
		`INSERT INTO agents (id, name, icon, soul_personality, soul_identity, operating_instructions, tools_context, active_thread_id)
		 VALUES (?, 'Context', 'globe', '', '', '', '', ?)`, agentID, threadID)
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO threads (id, agent_id) VALUES (?, ?)`, threadID, agentID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	return b
}

// contextBackend is contextStack for callers that need only the store
// and the run service.
func contextBackend(t *testing.T, agentID string) (*sql.DB, *backend.RunService) {
	t.Helper()
	b := contextStack(t, agentID)
	return b.sqlDB, b.runs
}

// submitStackEntry is submit carrying an explicit model selection: the
// lane resolves the registered provider row the entry names.
func submitStackEntry(t *testing.T, mgr *agent.UserAgentManager, agentID, connID string, conn *websocket.Conn, content string, model *apitypes.ModelEntry) string {
	t.Helper()
	subscribe(mgr, agentID, connID, conn)
	id := newItemID()
	require.NoError(t, mgr.Submit(agentID, id, content, model, ""))
	return id
}

var errSink = errors.New("sink unavailable")

// queueStateUntil drains frames until a queue snapshot satisfies the
// predicate.
func queueStateUntil(t *testing.T, c *websocket.Conn, done func(wstypes.QueueStateEvent) bool) wstypes.QueueStateEvent {
	t.Helper()
	for {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeQueueState {
			continue
		}
		p := eventPayload[wstypes.QueueStateEvent](t, ev)
		if done(p) {
			return p
		}
	}
}

// contextManager wires a manager whose resolution, persistence and
// replay are the real backend's own methods, with llm serving the model
// calls; an optional sink override injects failures.
func contextManager(t *testing.T, svc *backend.RunService, llm *double,
	hook *journalHook, tools ...tool.InvokableTool) *agent.UserAgentManager {
	t.Helper()
	opts := &agent.UserAgentManagerOptions{
		ModelFactory:   llm.Factory(),
		ResolveModel:   svc.ResolveModel,
		GetAgentThread: svc.GetAgentThread,
		ActiveThreadID: svc.ActiveThreadID,
	}
	if len(tools) > 0 {
		opts.Tools = fixedTools(tools...)
	}
	if hook == nil {
		hook = &journalHook{}
	}
	hook.LifecycleJournal = svc
	return hookedManager(t, opts, hook)
}

// threadRows reads one agent's stored rows through the shared scan —
// the assertions here read the same fields every lane test does.
func threadRows(t *testing.T, sqlDB *sql.DB, agentID string) []threadRow {
	t.Helper()
	return storedRows(t, sqlDB, agentID)
}

// draftHasCalls reports whether a draft's message declares a function
// call — the write the racing-stop test parks on.
func draftHasCalls(t *testing.T, draft backend.ThreadMessageDraft) bool {
	t.Helper()
	if draft.Message == nil {
		return false
	}
	for _, b := range draft.Message.ContentBlocks {
		if b.FunctionToolCall != nil {
			return true
		}
	}
	return false
}

// inputToolCall returns the message's function call block, or nil.
func inputToolCall(msg *schema.AgenticMessage) *schema.FunctionToolCall {
	for _, b := range msg.ContentBlocks {
		if b != nil && b.FunctionToolCall != nil {
			return b.FunctionToolCall
		}
	}
	return nil
}

// inputToolResult returns the message's tool result block, or nil.
func inputToolResult(msg *schema.AgenticMessage) *schema.FunctionToolResult {
	for _, b := range msg.ContentBlocks {
		if b != nil && b.FunctionToolResult != nil {
			return b.FunctionToolResult
		}
	}
	return nil
}

func TestNextRunReceivesPriorContext(t *testing.T) {
	llm := stackLLM(t, modeldouble.Say("answer one"), modeldouble.Say("answer two"))
	b := contextStack(t, "agent-ctx")
	entry := registerLLM(t, b, llm, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	sqlDB := b.sqlDB
	mgr := contextManager(t, b.runs, llm, nil)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-ctx", "conn-1", sc, "first", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "answer one", p.Content)
	submitStackEntry(t, mgr, "agent-ctx", "conn-1", sc, "second", &entry)
	_, p2 := readUntilMessage(t, c)
	require.Equal(t, "answer two", p2.Content)

	calls := llm.Calls()
	require.Len(t, calls, 2)

	// The first run carries its prompt alone — the committed user row
	// came back from the store and was not appended a second time.
	require.Len(t, calls[0].Input, 1)
	require.Equal(t, schema.AgenticRoleTypeUser, calls[0].Input[0].Role)
	require.Equal(t, "first", messageText(calls[0].Input[0]))

	// The second run receives A before B — prompt, answer, prompt.
	require.Len(t, calls[1].Input, 3)
	require.Equal(t, "first", messageText(calls[1].Input[0]))
	require.Equal(t, "answer one", messageText(calls[1].Input[1]))
	require.Equal(t, "second", messageText(calls[1].Input[2]))

	// One durable row per run message: no duplicated prompt.
	var users int
	for _, row := range threadRows(t, sqlDB, "agent-ctx") {
		if row.Role == apitypes.ThreadRoleUser {
			users++
		}
	}
	require.Equal(t, 2, users)
}

func TestQueuedSubmissionsShareContext(t *testing.T) {
	llm := stackLLM(t, modeldouble.Say("a"), modeldouble.Say("b"))
	b := contextStack(t, "agent-q")
	entry := registerLLM(t, b, llm, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	mgr := contextManager(t, b.runs, llm, nil)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-q", "conn-1", sc, "queued first", &entry)
	_, err := admitItem(t, mgr, "agent-q", "conn-1", sc, "queued second", &entry, "")
	require.NoError(t, err)
	for range 2 {
		_, p := readUntilMessage(t, c)
		require.NotEmpty(t, p.Content)
	}

	calls := llm.Calls()
	require.Len(t, calls, 2)
	require.Equal(t, "queued first", messageText(calls[0].Input[0]))
	require.Len(t, calls[1].Input, 3)
	require.Equal(t, "a", messageText(calls[1].Input[1]))
	require.Equal(t, "queued second", messageText(calls[1].Input[2]))
}

func TestToolContextReplayedWithCallIDs(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
	llm := stackLLM(t,
		modeldouble.ToolCall("call-1", "echo_tool", `{"query":"plush otters"}`),
		modeldouble.Say("after tool"),
		modeldouble.Say("done"))
	b := contextStack(t, "agent-tctx")
	entry := registerLLM(t, b, llm, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	sqlDB := b.sqlDB
	mgr := contextManager(t, b.runs, llm, nil, echo)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-tctx", "conn-1", sc, "search for otters", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "after tool", p.Content)
	submitStackEntry(t, mgr, "agent-tctx", "conn-1", sc, "what did it say", &entry)
	_, p2 := readUntilMessage(t, c)
	require.Equal(t, "done", p2.Content)

	calls := llm.Calls()
	require.Len(t, calls, 3, "a tool run makes two model calls, the follow-up one")

	// The react loop itself carries the turn within run one: its
	// second model call sees the assistant call and its outcome.
	inRun := calls[1].Input
	require.Len(t, inRun, 3)
	require.Equal(t, schema.AgenticRoleTypeAssistant, inRun[1].Role)
	call := inputToolCall(inRun[1])
	require.NotNil(t, call, "the assistant message carries the tool call")
	require.Equal(t, "call-1", call.CallID)
	require.Equal(t, "echo_tool", call.Name)
	require.Equal(t, `{"query":"plush otters"}`, call.Arguments)
	require.Equal(t, schema.AgenticRoleTypeUser, inRun[2].Role)
	result := inputToolResult(inRun[2])
	require.NotNil(t, result, "the outcome rides a user-role message")
	require.Equal(t, "call-1", result.CallID)
	require.Equal(t, "tool says hi", toolResultText(result))

	// The follow-up carries the tool turn before the new prompt,
	// rebuilt from the durable rows.
	second := calls[2].Input
	require.Len(t, second, 5)
	require.Equal(t, schema.AgenticRoleTypeUser, second[0].Role)
	require.Equal(t, "search for otters", messageText(second[0]))
	require.Equal(t, schema.AgenticRoleTypeAssistant, second[1].Role)
	call = inputToolCall(second[1])
	require.NotNil(t, call, "the replayed call group follows the prompt")
	require.Equal(t, "call-1", call.CallID)
	require.Equal(t, "echo_tool", call.Name)
	require.Equal(t, `{"query":"plush otters"}`, call.Arguments)
	require.Equal(t, schema.AgenticRoleTypeUser, second[2].Role)
	result = inputToolResult(second[2])
	require.NotNil(t, result, "the replayed outcome follows the call")
	require.Equal(t, "call-1", result.CallID)
	require.Equal(t, "tool says hi", toolResultText(result))
	require.Equal(t, schema.AgenticRoleTypeAssistant, second[3].Role)
	require.Equal(t, "after tool", messageText(second[3]))
	require.Equal(t, schema.AgenticRoleTypeUser, second[4].Role)
	require.Equal(t, "what did it say", messageText(second[4]))

	// The durable rows — the tool outcome included — belong to the
	// thread the run wrote in, resolved by the sink at write time.
	// A tool outcome is a user-role message carrying its result block;
	// the display-only "tool" role never appears in the stored table.
	toolRows := 0
	for _, row := range threadRows(t, sqlDB, "agent-tctx") {
		require.Equal(t, "agent-tctx-t1", row.ThreadID)
		if toolResultOf(row) != nil {
			toolRows++
		}
	}
	require.Equal(t, 1, toolRows, "one durable tool outcome row")
}

// The reasoning block a run stored comes back with its identity — the
// encrypted signature — rebuilt from the durable rows. (The item ID and
// status the wire item carried are the bridge's own framing.)
func TestReasoningIdentityReplayedAfterReload(t *testing.T) {
	llm := stackLLM(t,
		modeldouble.Reasoning("Thinking", "enc-1", "the answer"),
		modeldouble.Say("done"))
	b := contextStack(t, "agent-reason-replay")
	entry := registerLLM(t, b, llm, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	mgr := contextManager(t, b.runs, llm, nil)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-reason-replay", "conn-1", sc, "think", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "the answer", p.Content)
	submitStackEntry(t, mgr, "agent-reason-replay", "conn-1", sc, "again", &entry)
	_, p2 := readUntilMessage(t, c)
	require.Equal(t, "done", p2.Content)

	calls := llm.Calls()
	require.Len(t, calls, 2, "one model call per run")

	var reasoning *schema.Reasoning
	for _, m := range calls[1].Input {
		for _, b := range m.ContentBlocks {
			if b != nil && b.Reasoning != nil {
				reasoning = b.Reasoning
			}
		}
	}
	require.NotNil(t, reasoning, "the stored reasoning block is replayed")
	require.Equal(t, "enc-1", reasoning.Signature)
}

func TestColdRestartRebuildsContextFromReplay(t *testing.T) {
	llm := stackLLM(t, modeldouble.Say("first answer"), modeldouble.Say("second answer"))
	b := contextStack(t, "agent-restart")
	entry := registerLLM(t, b, llm, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	sqlDB := b.sqlDB
	mgr := contextManager(t, b.runs, llm, nil)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-restart", "conn-1", sc, "old prompt", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "first answer", p.Content)

	// A fresh backend over the same store: the read is cold, exactly
	// as after a restart.
	_, _, cold, err := backend.New(sqlDB, zerolog.Nop(), testKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	require.NoError(t, err)
	coldMgr := contextManager(t, cold, llm, nil)
	submitStackEntry(t, coldMgr, "agent-restart", "conn-1", sc, "new prompt", &entry)
	_, p2 := readUntilMessage(t, c)
	require.Equal(t, "second answer", p2.Content)

	calls := llm.Calls()
	require.Len(t, calls, 2)
	require.Len(t, calls[1].Input, 3)
	require.Equal(t, "old prompt", messageText(calls[1].Input[0]))
	require.Equal(t, "first answer", messageText(calls[1].Input[1]))
	require.Equal(t, "new prompt", messageText(calls[1].Input[2]))
}

func TestStopDuringReplayLoadIsQuietStop(t *testing.T) {
	llm := stackLLM(t, modeldouble.Say("never reached"))
	b := contextStack(t, "agent-stopload")
	entry := registerLLM(t, b, llm, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	sqlDB := b.sqlDB

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	replay := func(ctx context.Context, _ string, _ string) (backend.AgentThread, error) {
		once.Do(func() { close(started) })
		<-release
		return backend.AgentThread{}, ctx.Err()
	}
	// The first prep resolves the model and then parks on the replay
	// load; no separate pre-prompt pass runs ahead of it.
	mgr := hookedManager(t, withLLM(&agent.UserAgentManagerOptions{
		ResolveModel:   b.runs.ResolveModel,
		ActiveThreadID: b.runs.ActiveThreadID,
		GetAgentThread: replay,
	}, llm), &journalHook{LifecycleJournal: b.runs})

	c, sc := wsPair(t)
	runID, err := admitItem(t, mgr, "agent-stopload", "conn-1", sc, "hi", &entry, "")
	require.NoError(t, err)
	<-started
	mgr.Interrupt("agent-stopload")
	close(release)

	// The interrupted preparing entry is marked queued again, Stop sets
	// the hold (it counts as waiting), and nothing is paused.
	snapshot := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return p.Held && len(p.Items) == 1
	})
	require.Equal(t, runID, snapshot.Items[0].ID)
	require.Equal(t, "queued", snapshot.Items[0].Status)
	require.Empty(t, snapshot.Items[0].PauseReason, "a stop never stamps a pause")

	// Nothing was persisted: the stop preceded the durable start, so
	// no row stands — not the user's, not an error's.
	require.Empty(t, threadRows(t, sqlDB, "agent-stopload"),
		"a stop before the start writes nothing: no user row, no error row")
	require.Equal(t, "accepted", itemStates(t, sqlDB, "agent-stopload")[runID],
		"the stopped item stays accepted for restart recovery")
	require.Zero(t, llm.CallCount(), "the model was never called")
}

func TestToolRowPersistFailureFailsRun(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
	llm := stackLLM(t,
		modeldouble.ToolCall("call-1", "echo_tool", `{"query":"plush otters"}`),
		modeldouble.Say("never shown"))
	b := contextStack(t, "agent-tsink")
	entry := registerLLM(t, b, llm, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	sqlDB := b.sqlDB

	var sawTool bool
	var mu sync.Mutex
	hook := &journalHook{toolFinished: func(context.Context, string, string, string, string, *string) (*backend.JournalBatch, error) {
		mu.Lock()
		sawTool = true
		mu.Unlock()
		return nil, errSink
	}}
	mgr := contextManager(t, b.runs, llm, hook, echo)

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-tsink", "conn-1", sc, "search", &entry, "")
	require.NoError(t, err)
	_, err = admitItem(t, mgr, "agent-tsink", "conn-1", sc, "waits behind", &entry, "")
	require.NoError(t, err)

	p := eventPayload[wstypes.ErrorEvent](t, readUntilError(t, c))
	require.Contains(t, p.Message, "persist run message")
	mu.Lock()
	require.True(t, sawTool, "the wire still reported the invocation")
	mu.Unlock()

	snapshot := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return len(p.Items) == 1 && p.Items[0].Status == "paused"
	})
	require.False(t, snapshot.Held)
	require.Equal(t, "model failed", snapshot.Items[0].PauseReason)

	// The follow-up never reaches the model; the durable rows hold
	// the user, the recorded group, and the error row — no outcome.
	for _, call := range llm.Calls() {
		last := call.Input[len(call.Input)-1]
		require.NotEqual(t, "waits behind", messageText(last))
	}
	var roles []apitypes.ThreadRole
	for _, row := range threadRows(t, sqlDB, "agent-tsink") {
		roles = append(roles, row.Role)
		// Every row — tool group and terminal error included — belongs
		// to the thread the run ran in.
		require.Equal(t, "agent-tsink-t1", row.ThreadID)
	}
	require.Equal(t, []apitypes.ThreadRole{
		apitypes.ThreadRoleUser, apitypes.ThreadRoleAssistant, apitypes.ThreadRoleError,
	}, roles)
}

// A failing tool whose outcome row cannot be written fails the run on
// the write: the error is not converted, and the model is not called
// again.
func TestToolErrorOutcomeWriteFailureFailsRun(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", err: errors.New("search backend down")}
	llm := stackLLM(t,
		modeldouble.ToolCall("call-1", "echo_tool", `{"query":"plush otters"}`),
		modeldouble.Say("never reached"))
	b := contextStack(t, "agent-capwrite")
	entry := registerLLM(t, b, llm, apitypes.ProviderProtocolOpenAIResponses, "sk-test")

	hook := &journalHook{toolFinished: func(context.Context, string, string, string, string, *string) (*backend.JournalBatch, error) {
		return nil, errSink
	}}
	mgr := contextManager(t, b.runs, llm, hook, echo)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-capwrite", "conn-1", sc, "search", &entry)

	p := eventPayload[wstypes.ErrorEvent](t, readUntilError(t, c))
	require.Contains(t, p.Message, "persist run message")
	require.Equal(t, 1, llm.CallCount(), "the model is not called again")
}

// One run executes per agent at a time: A runs in T1, B and /new wait
// behind it; Stop settles A stopped and holds them; Send now promotes
// /new to the front, it commits the new thread, and B runs in the new
// thread — thread selection is execution-time, never admission-time.
func TestThreadSwitchIsolatesModelContext(t *testing.T) {
	llm := stackLLM(t, modeldouble.Held("first"), modeldouble.Say("answer B"))
	b := contextStack(t, "agent-switch")
	entry := registerLLM(t, b, llm, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs
	mgr := hookedManager(t, withLLM(&agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		GetAgentThread: svc.GetAgentThread,
		ActiveThreadID: svc.ActiveThreadID,
	}, llm), &journalHook{LifecycleJournal: svc})

	c, sc := wsPair(t)
	first, err := admitItem(t, mgr, "agent-switch", "conn-1", sc, "prompt A", &entry, "")
	require.NoError(t, err)
	// Wait until A is durably started and model-bound in T1.
	startedEv := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleItemStarted && ev.ItemID == first
	})
	require.Equal(t, "agent-switch-t1", startedEv.ThreadID)
	// A has reached the gated model request before B and /new queue: the
	// gate is never opened, so cancellation alone must release A without
	// consuming B's scripted reply.
	waitCalls(t, llm, 1)
	bID, err := admitItem(t, mgr, "agent-switch", "conn-1", sc, "prompt B", &entry, "")
	require.NoError(t, err)
	cmdID, err := admitItem(t, mgr, "agent-switch", "conn-1", sc, "/new", nil, wstypes.QueueItemKindNewThread)
	require.NoError(t, err)

	mgr.Interrupt("agent-switch")
	_, stopped := readUntilSettled(t, c)
	require.Equal(t, apitypes.ItemStopped, stopped.Event.Outcome)
	held := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return p.Held && len(p.Items) == 2
	})
	require.Equal(t, bID, held.Items[0].ID)
	require.Equal(t, cmdID, held.Items[1].ID)

	// Send now promotes the command through the hold; it commits the
	// new thread and B follows in that thread.
	require.NoError(t, mgr.SendNow("agent-switch", cmdID))
	switched := readUntilCommandCompleted(t, c)
	fresh := switched.ThreadID
	require.NotEmpty(t, fresh)
	require.Equal(t, "agent-switch-t1", switched.PreviousThreadID)

	_, p := readUntilMessage(t, c)
	require.Equal(t, "answer B", p.Content)
	require.Equal(t, bID, p.ID)

	// The new thread's first model request carries its own prompt
	// alone — A's T1 rows never reach it.
	calls := llm.Calls()
	require.NotEmpty(t, calls)
	last := calls[len(calls)-1]
	require.Len(t, last.Input, 1)
	require.Equal(t, schema.AgenticRoleTypeUser, last.Input[0].Role)
	require.Equal(t, "prompt B", messageText(last.Input[0]))

	rows := threadRows(t, sqlDB, "agent-switch")
	require.Len(t, rows, 3, describe(rows))
	require.Equal(t, "prompt A", rows[0].Content)
	require.Equal(t, "agent-switch-t1", rows[0].ThreadID)
	require.Equal(t, "prompt B", rows[1].Content)
	require.Equal(t, fresh, rows[1].ThreadID)
	require.Equal(t, "answer B", rows[2].Content)
	require.Equal(t, fresh, rows[2].ThreadID)
}

func TestAssistantSettleFailureFailsRun(t *testing.T) {
	llm := stackLLM(t, modeldouble.Say("streamed but not durable"))
	b := contextStack(t, "agent-asink")
	entry := registerLLM(t, b, llm, apitypes.ProviderProtocolOpenAIResponses, "sk-test")

	hook := &journalHook{finishItem: func(context.Context, string, string, string, string, []backend.ThreadMessageDraft) (*backend.JournalBatch, error) {
		return nil, errSink
	}}
	mgr := contextManager(t, b.runs, llm, hook)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-asink", "conn-1", sc, "hi", &entry)

	var p wstypes.ErrorEvent
	for {
		ev := readEvent(t, c)
		if ev.Type == wstypes.EventTypeError {
			p = eventPayload[wstypes.ErrorEvent](t, ev)
			break
		}
	}
	require.Contains(t, p.Message, "persist assistant message")
}

// A required-write failure racing a user stop is still a message
// failure: the persist classification wins over the cancel check.
func TestPersistFailureRacingStopIsMessageFailure(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
	llm := stackLLM(t,
		modeldouble.ToolCall("call-1", "echo_tool", `{"query":"plush otters"}`),
		modeldouble.Say("never shown"))
	b := contextStack(t, "agent-race")
	entry := registerLLM(t, b, llm, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs

	var once sync.Once
	inWrite := make(chan struct{})
	releaseWrite := make(chan struct{})
	hook := &journalHook{appendMessages: func(ctx context.Context, agentID, itemID string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error) {
		for _, m := range msgs {
			if m.Message != nil && m.Message.Role == schema.AgenticRoleTypeAssistant && draftHasCalls(t, m) {
				once.Do(func() { close(inWrite) })
				<-releaseWrite
				return nil, errSink
			}
		}
		return svc.AppendItemMessages(ctx, agentID, itemID, msgs)
	}}
	mgr := contextManager(t, svc, llm, hook, echo)

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-race", "conn-1", sc, "search", &entry, "")
	require.NoError(t, err)

	// The stop is issued while the failing write is still parked: its
	// cancel lands at once, so the failure below races a stop that has
	// already taken effect on the run.
	<-inWrite
	stopped := make(chan struct{})
	go func() {
		mgr.Interrupt("agent-race")
		close(stopped)
	}()
	// The cancel is lock-free and lands immediately; the interrupt
	// itself then waits on the boundary the parked write holds.
	time.Sleep(20 * time.Millisecond)
	close(releaseWrite)
	<-stopped

	p := eventPayload[wstypes.ErrorEvent](t, readUntilError(t, c))
	require.Contains(t, p.Message, "persist run message",
		"the write failure must not be reclassified as a quiet stop")

	var errorsRows int
	require.NoError(t, sqlDB.QueryRow(
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-race' AND error IS NOT NULL`).
		Scan(&errorsRows))
	require.Equal(t, 1, errorsRows, "the failure persists an error row")
}
