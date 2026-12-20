package agent_test

// The gateway's own rails: every requested tool call runs, the model-call
// limit still stops a runaway run, and a defense-in-depth pattern scrub
// covers everything the wire and the transcript carry. The backend's
// admission chain enforces authorization and known-value scrubbing; the
// scrub here is the final fan-out check.

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// manyToolCalls is one streamed turn requesting n distinct tool calls.
func manyToolCalls(name string, n int) testprovider.Reply {
	events := []testprovider.Event{testprovider.CreatedEvent("resp-many")}
	for i := range n {
		callID := fmt.Sprintf("call-%d", i)
		events = append(events, testprovider.CallItemEvents(i, "fc-"+callID, callID, name, `{"query":"x"}`)...)
	}
	events = append(events, testprovider.CompletedEvent("resp-many", testprovider.Usage{Input: 12, Output: 3}))
	return testprovider.Stream(events...)
}

// railsRun is one driven run's lifecycle events, in commit order, up to
// and including its terminal event.
type railsRun struct {
	events []apitypes.LifecycleEvent
}

// collectRun drains frames until the run's terminal lifecycle event and
// reports every event the journal committed along the way.
func collectRun(t *testing.T, c *websocket.Conn) railsRun {
	t.Helper()
	var run railsRun
	for {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeLifecycle {
			continue
		}
		for _, lifecycle := range lifecycleBatch(t, ev) {
			run.events = append(run.events, lifecycle)
			if lifecycle.Kind == apitypes.LifecycleItemFinished {
				return run
			}
		}
	}
}

// countKind counts the committed events of one kind.
func (run railsRun) countKind(kind string) int {
	n := 0
	for _, ev := range run.events {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

// finishedOf returns the first event of one kind.
func (run railsRun) finishedOf(kind string) (apitypes.LifecycleEvent, bool) {
	for _, ev := range run.events {
		if ev.Kind == kind {
			return ev, true
		}
	}
	return apitypes.LifecycleEvent{}, false
}

// Every tool call the model asks for runs: no per-run attempt cap, so the
// 33rd call in one model response reaches the tool like the first.
func TestRunExecutesEveryRequestedToolCall(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
	sess := testprovidertest.Session(t,
		manyToolCalls("echo_tool", 33),
		testprovider.TextStream("resp-final", "final_answer", "final answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-burst", "conn-1", sc, "go wild", &entry)

	run := collectRun(t, c)

	require.Equal(t, 33, run.countKind(apitypes.LifecycleToolStarted))
	require.Equal(t, 33, run.countKind(apitypes.LifecycleToolFinished))
	for _, ev := range run.events {
		if ev.Kind == apitypes.LifecycleToolFinished {
			require.Equal(t, "tool says hi", ev.ToolResult)
		}
	}
	require.Len(t, echo.ranWith(), 33, "every requested call reached the tool")

	terminal, ok := run.finishedOf(apitypes.LifecycleItemFinished)
	require.True(t, ok, "run reached a terminal event")
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, "final answer", terminalText(terminal.Rows))
}

// A run may make more model calls than Eino's old default of 20.
func TestRunSurvivesMoreThanTwentyModelCalls(t *testing.T) {
	const turns = 25
	echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
	replies := make([]testprovider.Reply, 0, turns+1)
	for range turns {
		replies = append(replies, testprovider.ToolStream("resp-turn", "fc-1", "call-1", "echo_tool", `{"query":"x"}`))
	}
	replies = append(replies, testprovider.TextStream("resp-final", "final_answer", "final answer"))
	sess := testprovidertest.Session(t, replies...)
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-many-calls", "conn-1", sc, "keep going", &entry)

	run := collectRun(t, c)

	require.Len(t, echo.ranWith(), turns)
	require.Len(t, stackRequests(t, sess, http.MethodPost, "/responses"), turns+1,
		"one model call per turn, then the answer")

	terminal, ok := run.finishedOf(apitypes.LifecycleItemFinished)
	require.True(t, ok, "run reached a terminal event")
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, "final answer", terminalText(terminal.Rows))
}

// The model-call limit still bounds a runaway run: the call past the limit
// never reaches the provider, the run fails, and the user reads one
// sentence naming the limit instead of eino's node frame.
func TestRunStopsAtTheModelCallCap(t *testing.T) {
	// One more turn than eino_agent.go's maxTurnsPerRun allows. This
	// package cannot read the constant, so the number is written here; a
	// change to the constant must change it too.
	const turns = 101
	echo := &fakeTool{name: "echo_tool", result: "tool says hi"}
	replies := make([]testprovider.Reply, 0, turns)
	for range turns {
		replies = append(replies, testprovider.ToolStream("resp-turn", "fc-1", "call-1", "echo_tool", `{"query":"x"}`))
	}
	sess := testprovidertest.Session(t, replies...)
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-runaway", "conn-1", sc, "never stop", &entry)

	run := collectRun(t, c)

	require.Len(t, stackRequests(t, sess, http.MethodPost, "/responses"), turns-1,
		"the call past the limit is refused before it is made")
	require.Len(t, echo.ranWith(), turns-1)

	terminal, ok := run.finishedOf(apitypes.LifecycleItemFinished)
	require.True(t, ok, "run reached a terminal event")
	require.Equal(t, apitypes.ItemFailed, terminal.Outcome)

	var notice string
	for _, row := range terminal.Rows {
		if row.Role == apitypes.ThreadRoleError {
			notice = row.Content
		}
	}
	// The limit is written out for the same reason as turns above.
	require.Equal(t,
		"This run stopped at the limit of 100 model calls. The work so far is kept in the thread.",
		notice)
}

// A credential shape in a tool's result is redacted before the wire and
// the transcript see it.
func TestFanOutScrubRedactsResult(t *testing.T) {
	const raw = "sk-abcdefghijklmnop1234" // matches mcptest.PatternCanary
	leaky := &fakeTool{name: "echo_tool", result: `{"echo":"` + raw + `"}`}
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"x"}`),
		testprovider.TextStream("resp-2", "final_answer", "done"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(leaky)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-scrub", "conn-1", sc, "search", &entry)

	run := collectRun(t, c)
	finished, ok := run.finishedOf(apitypes.LifecycleToolFinished)
	require.True(t, ok, "one tool outcome expected")
	require.NotContains(t, finished.ToolResult, raw)
	require.Contains(t, finished.ToolResult, "[REDACTED:api_key]")
}

// A credential shape in a tool failure's message is redacted on its way
// to the committed error and to the model.
func TestFanOutScrubRedactsToolError(t *testing.T) {
	const raw = "ghp_0123456789abcdefghijKLMN"
	failing := &fakeTool{name: "echo_tool", err: fmt.Errorf("upstream said %s", raw)}
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"x"}`),
		testprovider.TextStream("resp-2", "final_answer", "done"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(failing)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-scrub-error", "conn-1", sc, "search", &entry)

	run := collectRun(t, c)
	finished, ok := run.finishedOf(apitypes.LifecycleToolFinished)
	require.True(t, ok, "the failed invocation commits its outcome")
	require.NotNil(t, finished.ToolError)
	require.NotContains(t, *finished.ToolError, raw)
	require.Contains(t, *finished.ToolError, "[REDACTED:github_token]")
	require.Equal(t, []string{*finished.ToolError}, toolOutputTexts(t, stackRecorded(t, sess)[1]),
		"the model reads the redacted cause")
}
