package agent_test

// Tool pins: the fetched set is what the run attaches — empty
// attaches nothing — a tool turn rides the ReAct loop (call, result
// fed back, streamed answer), and a failing tool's cause is fed back
// the same way: the run goes on.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"

	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// fakeTool is an invokable test tool: it answers a fixed result and
// error and records the arguments it ran with. started, when set,
// receives one signal as a call begins; hold, when set, keeps a call
// in flight until closed even if its context is cancelled.
type fakeTool struct {
	name    string
	result  string
	err     error
	infoErr error

	started chan struct{}
	hold    chan struct{}

	mu    sync.Mutex
	calls []string
}

func (t *fakeTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	if t.infoErr != nil {
		return nil, t.infoErr
	}
	return &schema.ToolInfo{
		Name: t.name,
		Desc: "test tool",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"query": {Type: schema.String, Desc: "the query", Required: true},
		}),
	}, nil
}

func (t *fakeTool) InvokableRun(_ context.Context, args string, _ ...tool.Option) (string, error) {
	t.mu.Lock()
	t.calls = append(t.calls, args)
	t.mu.Unlock()
	if t.started != nil {
		select {
		case t.started <- struct{}{}:
		default:
		}
	}
	if t.hold != nil {
		<-t.hold
	}
	return t.result, t.err
}

func (t *fakeTool) ranWith() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, len(t.calls))
	copy(out, t.calls)
	return out
}

// fixedTools answers every run with the same tools, their metadata
// resolved beside them the way the backend does.
func fixedTools(ts ...tool.InvokableTool) agent.AgentToolsFunc {
	return func(ctx context.Context, _, _ string, _ bool) (backend.RunTools, error) {
		infos := make([]*schema.ToolInfo, 0, len(ts))
		for _, t := range ts {
			info, err := t.Info(ctx)
			if err != nil {
				return backend.RunTools{}, err
			}
			infos = append(infos, info)
		}
		return backend.RunTools{Impls: ts, Infos: infos}, nil
	}
}

// stackRecorded parses the generation requests the session served, in
// order — the listing probe a registration causes is control-plane
// traffic, not a model call.
func stackRecorded(t *testing.T, sess *testprovidertest.Provider) []responsesRequest {
	t.Helper()
	raw := stackRequests(t, sess, http.MethodPost, "/responses")
	out := make([]responsesRequest, 0, len(raw))
	for _, r := range raw {
		var req responsesRequest
		require.NoError(t, json.Unmarshal([]byte(r.Body), &req))
		out = append(out, req)
	}
	return out
}

// A selected tool that cannot describe itself fails the run before
// the model is called — never silently dropped from the offered set.
func TestToolMetadataFailureFailsRun(t *testing.T) {
	broken := &fakeTool{name: "echo_tool", infoErr: errors.New("schema unavailable")}
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "never reached"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(broken)})

	c, sc := wsPair(t)

	submitStackEntry(t, mgr, "agent-toolinfo", "conn-1", sc, "hi", &entry)

	ev := readUntilError(t, c)
	require.Equal(t, wstypes.EventTypeError, ev.Type)
	require.Contains(t,
		eventPayload[wstypes.ErrorEvent](t, ev).Message, "schema unavailable")
	require.Empty(t, stackRecorded(t, sess), "the model must not be called")
}

// backend.RunTools crosses the module boundary as parallel slices; a
// mismatched pair must fail the run, never panic mid-wrap.
func TestMismatchedToolResolutionFailsRun(t *testing.T) {
	echo := &fakeTool{name: "echo_tool"}
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "never reached"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		Tools: func(context.Context, string, string, bool) (backend.RunTools, error) {
			return backend.RunTools{Impls: []tool.InvokableTool{echo}}, nil
		},
	})

	c, sc := wsPair(t)

	submitStackEntry(t, mgr, "agent-toolmismatch", "conn-1", sc, "hi", &entry)

	ev := readUntilError(t, c)
	require.Equal(t, wstypes.EventTypeError, ev.Type)
	require.Contains(t, eventPayload[wstypes.ErrorEvent](t, ev).Message,
		"impl/info length mismatch")
	require.Empty(t, stackRecorded(t, sess), "the model must not be called")
}

func TestToolTurnFeedsResultAndStreamsAnswer(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
		testprovider.TextStream("resp-2", "final_answer", "final answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-tools", "conn-1", sc, "search for otters", &entry)

	_, p := readUntilMessage(t, c)
	require.Equal(t, "final answer", p.Content)

	// The tool ran once with the model's arguments.
	require.Equal(t, []string{`{"query":"plush otters"}`}, echo.ranWith())

	reqs := stackRecorded(t, sess)
	require.Len(t, reqs, 2, "model called twice: tool turn then answer turn")
	// Turn one offered exactly the enabled tool.
	require.Len(t, reqs[0].Tools, 1)
	require.Equal(t, "echo_tool", reqs[0].Tools[0].Name)
	// Turn two carried the tool's result back to the model.
	var toolMsg *responsesInput
	for i := range reqs[1].Input {
		if reqs[1].Input[i].Type == "function_call_output" {
			toolMsg = &reqs[1].Input[i]
		}
	}
	require.NotNil(t, toolMsg, "second turn carries a tool output item")
	require.Len(t, toolMsg.Output, 1)
	require.Equal(t, "tool says hi", toolMsg.Output[0].Text)
}

// countingInfoTool counts metadata reads: the run must resolve the
// toolset once and read each tool's Info once — the start, result and
// outcome copies all ride that snapshot.
type countingInfoTool struct {
	*fakeTool
	infos atomic.Int64
}

func (c *countingInfoTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	c.infos.Add(1)
	return c.fakeTool.Info(ctx)
}

func TestToolResolutionCountedPerRun(t *testing.T) {
	echo := &countingInfoTool{fakeTool: &fakeTool{name: "echo_tool", result: "tool says hi"}}
	snapshot := fixedTools(echo)
	var resolves atomic.Int64
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
		testprovider.TextStream("resp-2", "final_answer", "final answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		Tools: func(ctx context.Context, agentID, trigger string, memoryEnabled bool) (backend.RunTools, error) {
			resolves.Add(1)
			return snapshot(ctx, agentID, trigger, memoryEnabled)
		},
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-toolcount", "conn-1", sc, "search for otters", &entry)

	_, p := readUntilMessage(t, c)
	require.Equal(t, "final answer", p.Content)

	require.Equal(t, []string{`{"query":"plush otters"}`}, echo.ranWith())
	require.Equal(t, int64(1), resolves.Load(), "toolset resolved per run, not per observable copy")
	require.Equal(t, int64(1), echo.infos.Load(), "tool metadata read once per tool per run")
}

func TestFetchedToolsAreAllOffered(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "unused"}
	weather := &fakeTool{name: "weather_tool", result: "sunny"}
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "no tools needed"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo, weather)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-filter", "conn-1", sc, "hi", &entry)

	_, p := readUntilMessage(t, c)
	require.Equal(t, "no tools needed", p.Content)

	reqs := stackRecorded(t, sess)
	require.Len(t, reqs, 1)
	require.Len(t, reqs[0].Tools, 2, "everything the fetch returned is offered")
	require.Equal(t, "echo_tool", reqs[0].Tools[0].Name)
	require.Equal(t, "weather_tool", reqs[0].Tools[1].Name)
}

func TestEmptyFetchAttachesNoTools(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "unused"}
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "plain answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools()})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-notools", "conn-1", sc, "hi", &entry)

	_, p := readUntilMessage(t, c)
	require.Equal(t, "plain answer", p.Content)

	reqs := stackRecorded(t, sess)
	require.Len(t, reqs, 1)
	require.Empty(t, reqs[0].Tools, "empty fetch attaches nothing")
	require.Empty(t, echo.ranWith())
}

// A failing tool is a result: its row is marked failed, the model
// reads the cause in the same turn on either provider, and the run
// completes with the model's answer — no error row.
func TestToolFailureIsAResultAndRunCompletes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol apitypes.ProviderProtocol
		session  func(*testing.T) *testprovidertest.Provider
		check    func(*testing.T, *testprovidertest.Provider)
	}{
		{
			name:     "openai",
			protocol: apitypes.ProviderProtocolOpenAI,
			session: func(t *testing.T) *testprovidertest.Provider {
				return testprovidertest.Session(t,
					testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
					testprovider.TextStream("resp-2", "final_answer", "recovered"))
			},
			check: func(t *testing.T, sess *testprovidertest.Provider) {
				reqs := stackRecorded(t, sess)
				require.Len(t, reqs, 2, "model called twice: tool turn then answer turn")
				require.Equal(t, []string{"search backend down"}, toolOutputTexts(t, reqs[1]))
			},
		},
		{
			name:     "anthropic",
			protocol: apitypes.ProviderProtocolAnthropic,
			session: func(t *testing.T) *testprovidertest.Provider {
				return anthropicSession(t,
					testprovider.ClaudeToolUseStream("resp-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
					testprovider.ClaudeTextStream("resp-2", "recovered"))
			},
			check: func(t *testing.T, sess *testprovidertest.Provider) {
				posts := stackRequests(t, sess, http.MethodPost, "/v1/messages")
				require.Len(t, posts, 2)
				require.Contains(t, posts[1].Body, "search backend down")
				require.NotContains(t, posts[1].Body, `"is_error":true`, "no error flag on the wire")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			echo := &fakeTool{name: "echo_tool", err: errors.New("search backend down")}
			sess := tc.session(t)
			b := newStackBackend(t)
			entry := registerProvider(t, b, sess, tc.protocol, "sk-test")
			mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

			c, sc := wsPair(t)
			itemID := submitStackEntry(t, mgr, "agent-toolfail", "conn-1", sc, "search for otters", &entry)
			finished := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
				return ev.Kind == apitypes.LifecycleToolFinished
			})
			require.Equal(t, "echo_tool", finished.ToolName)
			require.NotNil(t, finished.ToolError)
			require.Equal(t, "search backend down", *finished.ToolError)
			_, p := readUntilMessage(t, c)
			require.Equal(t, "recovered", p.Content)

			rows := storedRows(t, b.sqlDB, "agent-toolfail")
			require.Len(t, rows, 4, describe(rows)) // user, call group, outcome, answer
			require.Equal(t, itemID, rows[2].RunID)
			require.Equal(t, "search backend down", rows[2].Message.Extra["ava_tool_error"])
			require.Equal(t, apitypes.ThreadRoleAssistant, rows[3].Role)
			require.Equal(t, "recovered", rows[3].Content)

			tc.check(t, sess)
		})
	}
}

// A failed fetch fails the run outright — never a silent tool-less
// default — and the model is never called.
func TestToolFetchFailureFailsRun(t *testing.T) {
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "never reached"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		Tools: func(context.Context, string, string, bool) (backend.RunTools, error) {
			return backend.RunTools{}, errors.New("tools store unreachable")
		},
	})

	c, sc := wsPair(t)

	submitStackEntry(t, mgr, "agent-toolsread", "conn-1", sc, "hi", &entry)

	ev := readUntilError(t, c)
	require.Equal(t, wstypes.EventTypeError, ev.Type)
	require.Contains(t,
		eventPayload[wstypes.ErrorEvent](t, ev).Message, "tools store unreachable")
	require.Empty(t, stackRecorded(t, sess), "the model must not be called")
}

// A stop during tool setup is a quiet stop: no error event, no
// error row — the user message stands alone.
func TestInterruptDuringToolFetchEmitsNothing(t *testing.T) {
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "never reached"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	entered := make(chan struct{})
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		// Prep resolves the registered model, then parks in the tools
		// fetch before the durable start.
		ResolveModel: b.runs.ResolveModel,
		Tools: func(ctx context.Context, _, _ string, _ bool) (backend.RunTools, error) {
			close(entered)
			<-ctx.Done()
			return backend.RunTools{}, ctx.Err()
		},
	})

	c, sc := wsPair(t)

	itemID := submitStackEntry(t, mgr, "agent-toolstop", "conn-1", sc, "hi", &entry)

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("tools never fetched")
	}

	require.NotNil(t, agent.Worker(mgr, "agent-toolstop"))
	mgr.Interrupt("agent-toolstop")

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

	// The stop preceded the durable start: no user row, no error row,
	// and the entry stays accepted and queued in the list.
	rows := storedRows(t, b.sqlDB, "agent-toolstop")
	require.Empty(t, rows, "a stop during prep writes nothing")
	require.Equal(t, "accepted", itemStates(t, b.sqlDB, "agent-toolstop")[itemID])
	require.Empty(t, stackRecorded(t, sess), "the model must not be called")
}

// After a tool turn commits, a mid-run join's prefix carries only
// what is not yet durable: the committed turn's text and invocation
// ride the journal — delivered exactly once — and the prefix excludes
// them instead of repeating them.
func TestPrefixExcludesCommittedTurns(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
	turn1 := append([]testprovider.Event{testprovider.CreatedEvent("resp-1")},
		testprovider.MessageItemEvents(0, "msg-1", "final_answer", "turn one text ")...)
	turn1 = append(turn1, testprovider.CallItemEvents(1, "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`)...)
	turn1 = append(turn1, testprovider.CompletedEvent("resp-1", testprovider.Usage{Input: 12, Output: 3}))
	sess := testprovidertest.Session(t, testprovider.Stream(turn1...), heldText("release", "final answer"))
	unpark := func() { sess.OpenGate("release") }
	t.Cleanup(unpark)

	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})
	c1, sc1 := wsPair(t)
	itemID := submitStackEntry(t, mgr, "agent-prefix", "conn-1", sc1, "search", &entry)

	// Wait for the turn-one commit: its tool_finished event is the
	// durable proof the invocation's outcome row landed.
	for toolDone := false; !toolDone; {
		ev := readEvent(t, c1)
		if ev.Type != wstypes.EventTypeLifecycle {
			continue
		}
		batch := eventPayload[wstypes.LifecycleBatchEvent](t, ev)
		for _, raw := range batch.Events {
			var leaf struct {
				Kind string `json:"kind"`
			}
			require.NoError(t, json.Unmarshal(raw, &leaf))
			if leaf.Kind == apitypes.LifecycleToolFinished {
				toolDone = true
			}
		}
	}

	c2, sc2 := wsPair(t)
	journal := mgr.Journal()
	history, head, _, err := journal.JournalStatus(context.Background(), "agent-prefix")
	require.NoError(t, err)
	registered, _, err := mgr.HandOff(context.Background(), "agent-prefix", "conn-2", sc2, head)
	require.NoError(t, err)
	require.True(t, registered)
	var ready wstypes.SyncReadyEvent
	for {
		ev := readEvent(t, c2)
		if ev.Type == wstypes.EventTypeSyncReady {
			ready = eventPayload[wstypes.SyncReadyEvent](t, ev)
			break
		}
	}
	require.NotNil(t, ready.Prefix, "the run is mid-turn-two, so a prefix exists")
	require.Equal(t, itemID, ready.Prefix.ItemID)
	require.Empty(t, ready.Prefix.Text,
		"turn-one text is committed and rides the journal; the prefix must not repeat it")
	require.Empty(t, ready.Prefix.Invocations,
		"the finished invocation is a durable tool row; the prefix must not repeat it")

	// Replay delivers each committed turn exactly once.
	page, err := journal.ReplayAfter(context.Background(), "agent-prefix", history, 0, 100)
	require.NoError(t, err)
	committed, toolRows := 0, 0
	for _, raw := range page.Events {
		var ev apitypes.LifecycleEvent
		require.NoError(t, json.Unmarshal(raw, &ev))
		switch ev.Kind {
		case apitypes.LifecycleMessageCommitted:
			committed++
		case apitypes.LifecycleToolFinished:
			toolRows += len(ev.Rows)
		}
	}
	require.Equal(t, 1, committed, "exactly one message_committed turn")
	require.Equal(t, 1, toolRows, "exactly one tool outcome row")
	var toolCount int
	require.NoError(t, b.sqlDB.QueryRow(
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-prefix'
		 AND function_tool_result_call_id IS NOT NULL`).
		Scan(&toolCount))
	require.Equal(t, 1, toolCount)

	// The joiner still sees the live remainder and settlement.
	unpark()
	_, msg := readUntilMessage(t, c2)
	require.Equal(t, "final answer", msg.Content)
}
