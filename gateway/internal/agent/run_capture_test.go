package agent_test

// Tool capture pins three things about a tool turn: its events reach the
// wire in order — the invocation's start, its outcome, then the answer's
// chunks and the terminal event; each invocation lands as its own thread
// row between the user row and the answer; and the outcome's text is one
// rendering shared by the wire and the stored row.

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"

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

// The wire's failure text and the persisted row's text come from one
// rendering — a client watching live and one reloading history read the
// same cause, and the tool's own wrapping survives it. A tool failure's
// whole report is durable: no transient error frame repeats it.
func TestToolFailureTextMatchesPersistedRow(t *testing.T) {
	echo := &fakeTool{name: "echo_tool",
		err: fmt.Errorf("search backend down: %w", errors.New("timeout"))}
	mgr, sqlDB, entry := toolTurnOnMock(t, echo,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
		testprovider.TextStream("resp-2", "final_answer", "never reached"))

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-capfail", "conn-1", sc, "search for otters", &entry)

	var resultErr *string
	for {
		ev := readEvent(t, c)
		require.NotEqual(t, wstypes.EventTypeError, ev.Type,
			"a tool-attributed failure is durable, never a transient error frame")
		if ev.Type != wstypes.EventTypeLifecycle {
			continue
		}
		failed := false
		for _, lifecycle := range lifecycleBatch(t, ev) {
			switch lifecycle.Kind {
			case apitypes.LifecycleToolFinished:
				resultErr = lifecycle.ToolError
			case apitypes.LifecycleItemFinished:
				failed = lifecycle.Outcome == apitypes.ItemFailed
			}
		}
		if !failed {
			continue
		}
		require.NotNil(t, resultErr)
		require.Equal(t, "search backend down: timeout", *resultErr)

		rows := storedRows(t, sqlDB, "agent-capfail")
		require.Len(t, rows, 3)
		require.Equal(t, apitypes.ThreadRoleAssistant, rows[1].Role,
			"the failed run still carries its assistant call")
		require.Equal(t, apitypes.ThreadRoleUser, rows[2].Role, "the outcome is a user-role row")
		outcome := toolResultOf(rows[2])
		require.NotNil(t, outcome)
		require.Equal(t, "echo_tool", outcome.Name)
		require.Equal(t, "search backend down: timeout",
			rows[2].Message.Extra["ava_tool_error"],
			"the persisted outcome's marker carries the same rendered cause the wire reported")
		return
	}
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
