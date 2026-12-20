package agent_test

// Tool capture pins three things about a tool turn: its events reach the
// wire in order — the invocation's start, its outcome, then the answer's
// chunks and the terminal event; each invocation lands as its own thread
// row between the user row and the answer; and the outcome's text is one
// rendering shared by the wire and the stored row.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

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

// toolTurnOnMock wires a lane whose one resolved tool reports through the
// real journal, and returns the store its rows land in with the
// selection a prompt submits.
func toolTurnOnMock(t *testing.T, echo *fakeTool, replies ...testprovider.Reply) (*agent.UserAgentManager, *sql.DB, apitypes.ModelEntry) {
	t.Helper()
	sess := testprovidertest.Session(t, replies...)
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})
	return mgr, b.sqlDB, entry
}

// payloadCalls reads one stored message's function call blocks, in
// declared order.
func payloadCalls(t *testing.T, msg *schema.AgenticMessage) []*schema.FunctionToolCall {
	t.Helper()
	if msg == nil {
		t.Fatal("no message to read calls from")
	}
	var out []*schema.FunctionToolCall
	for _, b := range msg.ContentBlocks {
		if b.FunctionToolCall != nil {
			out = append(out, b.FunctionToolCall)
		}
	}
	return out
}

// toolOrder classifies one wire frame for the ordering assertions:
// "chunk" for an answer chunk; "call", "result" or "message" for the
// lifecycle event it carries, which it also returns. Other frames
// contribute nothing.
func toolOrder(t *testing.T, ev wstypes.Event) (stage string, lifecycle apitypes.LifecycleEvent) {
	t.Helper()
	switch ev.Type {
	case wstypes.EventTypeMessageChunk:
		return "chunk", apitypes.LifecycleEvent{}
	case wstypes.EventTypeLifecycle:
		for _, event := range lifecycleBatch(t, ev) {
			switch event.Kind {
			case apitypes.LifecycleToolStarted:
				return "call", event
			case apitypes.LifecycleToolFinished:
				return "result", event
			case apitypes.LifecycleItemFinished:
				return "message", event
			}
		}
		return "", apitypes.LifecycleEvent{}
	}
	return "", apitypes.LifecycleEvent{}
}

// toolOutputTexts reads the function_call_output texts one recorded
// Responses request carries, in order: what the model read as tool
// results.
func toolOutputTexts(t *testing.T, req responsesRequest) []string {
	t.Helper()
	var out []string
	for _, in := range req.Input {
		if in.Type == "function_call_output" {
			require.Len(t, in.Output, 1)
			out = append(out, in.Output[0].Text)
		}
	}
	return out
}

// panickingValueTool panics with the given value.
type panickingValueTool struct {
	*fakeTool
	value any
}

func (t *panickingValueTool) InvokableRun(context.Context, string, ...tool.Option) (string, error) {
	panic(t.value)
}

// cancelBoundTool returns its error only once the run's context is
// canceled — a call that is in flight when Stop lands.
type cancelBoundTool struct{ *fakeTool }

func (t *cancelBoundTool) InvokableRun(ctx context.Context, _ string, _ ...tool.Option) (string, error) {
	<-ctx.Done()
	return "", t.err
}

func TestToolTurnEmitsWireEventsInOrder(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
	mgr, _, entry := toolTurnOnMock(t, echo,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
		testprovider.TextStream("resp-2", "final_answer", "final answer"))

	c, sc := wsPair(t)
	itemID := submitStackEntry(t, mgr, "agent-capwire", "conn-1", sc, "search for otters", &entry)

	var call, result apitypes.LifecycleEvent
	var order []string
	for {
		ev := readEvent(t, c)
		stage, lifecycle := toolOrder(t, ev)
		if stage == "" {
			continue
		}
		if stage != "chunk" {
			order = append(order, stage)
		}
		switch stage {
		case "call":
			call = lifecycle
		case "result":
			result = lifecycle
		case "message":
			// Two chunks coalesce at most into one frame; the ordering
			// claim is call → result → chunk → terminal, and the
			// terminal event must be the item's.
			require.Equal(t, itemID, lifecycle.ItemID)
			require.Equal(t, apitypes.ItemCompleted, lifecycle.Outcome)
			require.Equal(t, []string{"call", "result", "message"}, order)
			require.NotEmpty(t, call.InvocationID, "the invocation carries a server identity")
			require.Equal(t, itemID, call.ItemID, "tool events carry their run's item id")
			require.Equal(t, "echo_tool", call.ToolName)
			require.Equal(t, `{"query":"plush otters"}`, call.ToolArgs)
			require.Equal(t, call.InvocationID, result.InvocationID)
			require.Equal(t, "call-1", result.CallID)
			require.Equal(t, "tool says hi", result.ToolResult)
			require.Nil(t, result.ToolError)
			return
		}
	}
}

func TestToolRowPersistsBetweenUserAndAssistant(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
	mgr, sqlDB, entry := toolTurnOnMock(t, echo,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
		testprovider.TextStream("resp-2", "final_answer", "final answer"))
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, mgr, "agent-cappersist", "conn-1", sc, "search for otters", &entry)
	// User row, the native assistant group, its outcome, then the
	// settled answer. The outcome is a user-role row whose message
	// carries the result block; the derived tool display row rides the
	// tool_finished event, so both halves are pinned here.
	var callRow, outcomeRow apitypes.ThreadMessage
	for {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeLifecycle {
			continue
		}
		done := false
		for _, lc := range lifecycleBatch(t, ev) {
			switch {
			case lc.Kind == apitypes.LifecycleMessageCommitted:
				for _, row := range lc.Rows {
					if row.Role == apitypes.ThreadRoleTool {
						callRow = row
					}
				}
			case lc.Kind == apitypes.LifecycleToolFinished:
				outcomeRow = lc.Rows[0]
			case lc.Kind == apitypes.LifecycleItemFinished && lc.Outcome == apitypes.ItemCompleted:
				require.Equal(t, itemID, lc.ItemID)
				require.Equal(t, "final answer", terminalText(lc.Rows))
				done = true
			}
		}
		if done {
			break
		}
	}
	require.Equal(t, apitypes.ThreadRoleTool, outcomeRow.Role)
	require.Equal(t, callRow.ID, outcomeRow.ID, "tool_finished updates the committed call item")
	require.NotNil(t, callRow.Tool)
	require.Equal(t, "", callRow.Tool.Result, "the call item starts with an empty result")
	require.NotNil(t, outcomeRow.Tool)

	rows := storedRows(t, sqlDB, "agent-cappersist")
	require.Len(t, rows, 4)
	require.Equal(t, apitypes.ThreadRoleUser, rows[0].Role)
	require.Equal(t, "search for otters", rows[0].Content)

	require.Equal(t, apitypes.ThreadRoleAssistant, rows[1].Role)
	require.Equal(t, itemID, rows[1].RunID)
	group := payloadCalls(t, rows[1].Message)
	require.Len(t, group, 1)
	require.Equal(t, "echo_tool", group[0].Name)
	require.Equal(t, `{"query":"plush otters"}`, group[0].Arguments,
		"arguments ride verbatim as the model-authored string")
	require.Equal(t, rows[1].ID+":"+group[0].CallID, outcomeRow.ID,
		"the tool item id is the assistant row id plus the call id")

	require.Equal(t, apitypes.ThreadRoleUser, rows[2].Role, "the outcome is a user-role row")
	require.Equal(t, itemID, rows[2].RunID)
	outcome := toolResultOf(rows[2])
	require.NotNil(t, outcome)
	require.Equal(t, "echo_tool", outcome.Name)
	require.Equal(t, group[0].CallID, outcome.CallID, "the outcome pairs with its assistant call")
	require.Equal(t, "tool says hi", messageText(rows[2].Message),
		"the result rides as the exact model-facing string")
	require.Empty(t, rows[2].Message.Extra["ava_tool_error"], "a succeeded invocation records no error")

	require.Equal(t, "echo_tool", outcomeRow.Tool.Name)
	require.Equal(t, group[0].CallID, outcomeRow.Tool.CallID)
	require.JSONEq(t, `{"query":"plush otters"}`, string(outcomeRow.Tool.Args),
		"the display item's args come from the paired assistant call")
	require.Equal(t, "tool says hi", outcomeRow.Tool.Result)
	require.Nil(t, outcomeRow.Tool.Error)

	require.Equal(t, apitypes.ThreadRoleAssistant, rows[3].Role)
	require.Equal(t, "final answer", rows[3].Content,
		"the terminal row carries only the terminal turn's text")
}

// One string everywhere: what the model read in the run, the live
// event's error, the stored marker and the replayed tool result are
// the tool's own message, its wrapping intact, and the row keeps an
// empty result.
func TestToolFailureIsOneStringEverywhere(t *testing.T) {
	const cause = "search backend down: timeout"
	echo := &fakeTool{name: "echo_tool",
		err: fmt.Errorf("search backend down: %w", errors.New("timeout"))}
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
		testprovider.TextStream("resp-2", "final_answer", "recovered"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-capone", "conn-1", sc, "search for otters", &entry)
	// Read every frame through the item's completion: a tool failure is
	// durable, never a transient error frame.
	var finished apitypes.LifecycleEvent
	var answer string
	for done := false; !done; {
		ev := readEvent(t, c)
		require.NotEqual(t, wstypes.EventTypeError, ev.Type,
			"a tool failure is durable, never a transient error frame")
		if ev.Type != wstypes.EventTypeLifecycle {
			continue
		}
		for _, lifecycle := range lifecycleBatch(t, ev) {
			switch lifecycle.Kind {
			case apitypes.LifecycleToolFinished:
				finished = lifecycle
			case apitypes.LifecycleItemFinished:
				if lifecycle.Outcome == apitypes.ItemCompleted {
					answer = terminalText(lifecycle.Rows)
					done = true
				}
			}
		}
	}
	require.Equal(t, "echo_tool", finished.ToolName)
	require.NotNil(t, finished.ToolError)
	require.Equal(t, cause, *finished.ToolError, "the live event carries the cause")
	require.Equal(t, "recovered", answer)

	rows := storedRows(t, b.sqlDB, "agent-capone")
	require.Len(t, rows, 4, describe(rows))
	require.Equal(t, cause, rows[2].Message.Extra["ava_tool_error"], "the stored marker")
	require.Empty(t, messageText(rows[2].Message), "the row keeps an empty result")
	require.Equal(t, []string{cause}, toolOutputTexts(t, stackRecorded(t, sess)[1]), "in the run")

	// Replay reads the same thread the next prompt would read.
	thread, err := b.runs.GetAgentThread(context.Background(), "agent-capone",
		activeThreadID(t, b.sqlDB, "agent-capone"))
	require.NoError(t, err)
	var replayed []string
	for _, msg := range thread.Messages {
		for _, block := range msg.ContentBlocks {
			if block.FunctionToolResult != nil {
				replayed = append(replayed, messageText(msg))
			}
		}
	}
	require.Equal(t, []string{cause}, replayed, "on replay")
}

// A tool that returns both a result and an error: the model reads the
// error, and the row keeps both.
func TestToolFailureWithPartialResultReadsTheError(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "partial page", err: errors.New("truncated")}
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
		testprovider.TextStream("resp-2", "final_answer", "recovered"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-cappartial", "conn-1", sc, "search for otters", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "recovered", p.Content)

	require.Equal(t, []string{"truncated"}, toolOutputTexts(t, stackRecorded(t, sess)[1]))
	rows := storedRows(t, b.sqlDB, "agent-cappartial")
	require.Len(t, rows, 4, describe(rows))
	require.Equal(t, "partial page", messageText(rows[2].Message))
	require.Equal(t, "truncated", rows[2].Message.Extra["ava_tool_error"])
}

// A panic inside a tool is that call's failure, not the run's: the
// model reads one line, and the run goes on.
func TestToolPanicIsAResult(t *testing.T) {
	echo := &panickingValueTool{fakeTool: &fakeTool{name: "echo_tool"}, value: "index out of range"}
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
		testprovider.TextStream("resp-2", "final_answer", "recovered"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-cappanic", "conn-1", sc, "search for otters", &entry)
	finished := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleToolFinished
	})
	require.NotNil(t, finished.ToolError)
	require.Equal(t, "tool panicked: index out of range", *finished.ToolError)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "recovered", p.Content)

	require.Equal(t, []string{"tool panicked: index out of range"},
		toolOutputTexts(t, stackRecorded(t, sess)[1]))
	rows := storedRows(t, b.sqlDB, "agent-cappanic")
	require.Len(t, rows, 4, describe(rows))
	require.Equal(t, "tool panicked: index out of range", rows[2].Message.Extra["ava_tool_error"])
}

// The panic cause the model reads is one line and bounded like every
// other delivered outcome: later lines drop, and a huge first line
// stops at the delivered ceiling on the wire, in the row and in the
// next turn's request.
func TestToolPanicCauseIsOneLineAndBounded(t *testing.T) {
	const (
		prefix = "tool panicked: "
		marker = "…[truncated by output limit]"
	)
	for _, tc := range []struct {
		name  string
		value string
		want  string
	}{
		{name: "multi-line", value: "first line\nsecond line", want: prefix + "first line"},
		{name: "crlf", value: "first line\r\nsecond line", want: prefix + "first line"},
		{
			name:  "oversized",
			value: strings.Repeat("x", backend.MaxDeliveredBytes*2) + "\nsecond line",
			want:  prefix + strings.Repeat("x", backend.MaxDeliveredBytes-len(prefix)-len(marker)) + marker,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			echo := &panickingValueTool{fakeTool: &fakeTool{name: "echo_tool"}, value: tc.value}
			// Unknown capacity: the model listing reports no context window,
			// so mid-loop compaction never tokenizes the ceiling-sized cause.
			sess := testprovidertest.StartSession(t, testprovider.SessionConfig{
				Protocol: testprovider.ProtocolOpenAI,
				Models:   []testprovider.ModelSpec{{ID: "test-model"}},
				Replies: []testprovider.Reply{
					testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
					testprovider.TextStream("resp-2", "final_answer", "recovered"),
				},
			})
			b := newStackBackend(t)
			entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
			mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

			c, sc := wsPair(t)
			// The oversized cause rides the event and its stored row in one frame.
			c.SetReadLimit(4 * backend.MaxDeliveredBytes)
			submitStackEntry(t, mgr, "agent-cappaniccause", "conn-1", sc, "search for otters", &entry)
			finished := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
				return ev.Kind == apitypes.LifecycleToolFinished
			})
			require.NotNil(t, finished.ToolError)
			require.Equal(t, tc.want, *finished.ToolError)
			_, p := readUntilMessage(t, c)
			require.Equal(t, "recovered", p.Content)

			require.Equal(t, []string{tc.want}, toolOutputTexts(t, stackRecorded(t, sess)[1]))
			rows := storedRows(t, b.sqlDB, "agent-cappaniccause")
			require.Len(t, rows, 4, describe(rows))
			require.Equal(t, tc.want, rows[2].Message.Extra["ava_tool_error"])
		})
	}
}

// A call to a tool the run does not offer is a failed call recorded
// under the name the model used: nothing is dispatched, the model
// reads the cause, and the run goes on. The cause is a delivered
// outcome like any other, so an oversized name stops at the ceiling.
func TestUnknownToolCallIsAResult(t *testing.T) {
	const (
		prefix = `unknown tool "`
		marker = "…[truncated by output limit]"
	)
	for _, tc := range []struct {
		name string
		tool string
		want string
	}{
		{name: "named", tool: "librarian", want: prefix + "librarian\""},
		{
			name: "oversized",
			tool: strings.Repeat("n", backend.MaxDeliveredBytes*2),
			want: prefix + strings.Repeat("n", backend.MaxDeliveredBytes-len(prefix)-len(marker)) + marker,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
			// Unknown capacity: the model listing reports no context window,
			// so mid-loop compaction never tokenizes the ceiling-sized name.
			sess := testprovidertest.StartSession(t, testprovider.SessionConfig{
				Protocol: testprovider.ProtocolOpenAI,
				Models:   []testprovider.ModelSpec{{ID: "test-model"}},
				Replies: []testprovider.Reply{
					testprovider.ToolStream("resp-1", "fc-1", "call-1", tc.tool, `{"query":"otters"}`),
					testprovider.TextStream("resp-2", "final_answer", "recovered"),
				},
			})
			b := newStackBackend(t)
			entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
			mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

			c, sc := wsPair(t)
			// The oversized cause and its stored row, name included, ride
			// frames wider than the client's default 32 KiB read limit.
			c.SetReadLimit(8 * backend.MaxDeliveredBytes)
			submitStackEntry(t, mgr, "agent-capunknown", "conn-1", sc, "search", &entry)
			started := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
				return ev.Kind == apitypes.LifecycleToolStarted
			})
			require.Equal(t, tc.tool, started.ToolName)
			finished := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
				return ev.Kind == apitypes.LifecycleToolFinished
			})
			require.Equal(t, started.InvocationID, finished.InvocationID)
			require.NotNil(t, finished.ToolError)
			require.Equal(t, tc.want, *finished.ToolError)
			_, p := readUntilMessage(t, c)
			require.Equal(t, "recovered", p.Content)
			require.Empty(t, echo.ranWith(), "nothing is dispatched")

			require.Equal(t, []string{tc.want}, toolOutputTexts(t, stackRecorded(t, sess)[1]))
			rows := storedRows(t, b.sqlDB, "agent-capunknown")
			require.Len(t, rows, 4, describe(rows))
			require.Equal(t, tc.tool, toolResultOf(rows[2]).Name)
			require.Equal(t, tc.want, rows[2].Message.Extra["ava_tool_error"])
		})
	}
}

// One failing call in a parallel batch fails nothing else: every call
// runs, and the model reads each result, the failure included.
func TestParallelBatchDeliversEveryResult(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", err: errors.New("search backend down")}
	weather := &fakeTool{name: "weather_tool", result: "sunny"}
	events := []testprovider.Event{testprovider.CreatedEvent("resp-1")}
	events = append(events, testprovider.CallItemEvents(0, "fc-1", "call-1", "echo_tool", `{"query":"one"}`)...)
	events = append(events, testprovider.CallItemEvents(1, "fc-2", "call-2", "weather_tool", `{"query":"two"}`)...)
	events = append(events, testprovider.CompletedEvent("resp-1", testprovider.Usage{Input: 12, Output: 3}))
	sess := testprovidertest.Session(t, testprovider.Stream(events...),
		testprovider.TextStream("resp-2", "final_answer", "done"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo, weather)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-cappar", "conn-1", sc, "search twice", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "done", p.Content)

	require.Equal(t, []string{`{"query":"one"}`}, echo.ranWith())
	require.Equal(t, []string{`{"query":"two"}`}, weather.ranWith())
	require.ElementsMatch(t, []string{"search backend down", "sunny"},
		toolOutputTexts(t, stackRecorded(t, sess)[1]))
	rows := storedRows(t, b.sqlDB, "agent-cappar")
	require.Len(t, rows, 5, describe(rows)) // user, group, two outcomes, answer
	outcomes := map[string]string{}
	for _, row := range rows[2:4] {
		text, _ := row.Message.Extra["ava_tool_error"].(string)
		outcomes[toolResultOf(row).CallID] = text
	}
	require.Equal(t, map[string]string{"call-1": "search backend down", "call-2": ""}, outcomes)
}

// Stop during a failing call: the tool's error is not converted. The
// outcome row still lands, and the run settles as stopped — no error
// row, no second model call.
func TestStopDuringFailingCallSettlesStopped(t *testing.T) {
	echo := &cancelBoundTool{&fakeTool{name: "echo_tool", err: errors.New("search backend down")}}
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

	c, sc := wsPair(t)
	itemID := submitStackEntry(t, mgr, "agent-capstop", "conn-1", sc, "search for otters", &entry)
	readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleToolStarted
	})
	mgr.Interrupt("agent-capstop")

	_, settled := readUntilSettled(t, c)
	require.Equal(t, apitypes.ItemStopped, settled.Event.Outcome)
	require.Len(t, stackRecorded(t, sess), 1, "the model is not called again")

	rows := storedRows(t, b.sqlDB, "agent-capstop")
	require.Len(t, rows, 3, describe(rows)) // user, call group, outcome
	require.Equal(t, itemID, rows[2].RunID)
	require.Equal(t, "search backend down", rows[2].Message.Extra["ava_tool_error"],
		"the in-flight call's outcome is still recorded")
}

// One native assistant message with two calls is one recorded group: the
// model's declared order and arguments survive, and each outcome pairs with
// its own call — keyed by the server's invocation identity, so repeated
// provider call ids cannot collide.
func TestToolGroupPreservesDeclaredOrder(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
	events := []testprovider.Event{testprovider.CreatedEvent("resp-1")}
	events = append(events, testprovider.CallItemEvents(0, "fc-1", "call-1", "echo_tool", `{"query":"one"}`)...)
	events = append(events, testprovider.CallItemEvents(1, "fc-2", "call-2", "echo_tool", `{"query":"two"}`)...)
	events = append(events, testprovider.CompletedEvent("resp-1", testprovider.Usage{Input: 12, Output: 3}))
	mgr, sqlDB, entry := toolTurnOnMock(t, echo, testprovider.Stream(events...),
		testprovider.TextStream("resp-2", "final_answer", "done"))

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-two", "conn-1", sc, "search twice", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "done", p.Content)

	rows := storedRows(t, sqlDB, "agent-two")
	require.Len(t, rows, 5, "user, group, two outcomes, terminal")
	group := payloadCalls(t, rows[1].Message)
	require.Len(t, group, 2)
	require.Equal(t, "call-1", group[0].CallID)
	require.Equal(t, "call-2", group[1].CallID)
	require.Equal(t, `{"query":"one"}`, group[0].Arguments)
	require.Equal(t, `{"query":"two"}`, group[1].Arguments)

	pairs := map[string]string{}
	for _, row := range rows[2:4] {
		outcome := toolResultOf(row)
		require.NotNil(t, outcome)
		pairs[outcome.CallID] = messageText(row.Message)
	}
	require.Equal(t, map[string]string{
		"call-1": "tool says hi",
		"call-2": "tool says hi",
	}, pairs)
}
