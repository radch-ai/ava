package agent_test

// A stream that ends without a completed response never records an
// assistant turn: the recorder refuses anything but completed, the item
// fails through the one shared path, and the queue pauses behind it.

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
)

func TestStreamOutcomesOtherThanCompletedFailTheRun(t *testing.T) {
	cases := []struct {
		name  string
		reply modeldouble.Reply
		want  string // what the persisted error row must name
	}{
		{
			name:  "failed",
			reply: modeldouble.Turn(modeldouble.Text("partial answer"), modeldouble.StopFailed("server_error", "provider failed")),
			want:  `status "failed"`,
		},
		{
			name:  "incomplete",
			reply: modeldouble.Turn(modeldouble.Text("partial answer"), modeldouble.StopIncomplete("max_output_tokens")),
			want:  `status "incomplete"`,
		},
		{
			name:  "cut",
			reply: modeldouble.Turn(modeldouble.Text("partial answer"), modeldouble.Cut()),
			want:  `status "in_progress"`,
		},
		{
			name:  "error event",
			reply: modeldouble.Fail(errors.New("boom")),
			want:  "boom",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agentID := "agent-outcome-" + tc.name
			d := stackLLM(t, tc.reply)
			b := newStackBackend(t)
			entry := registerLLM(t, b, d, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
			mgr := llmManager(t, b, d, &agent.UserAgentManagerOptions{Tools: fixedTools()})

			c, sc := wsPair(t)
			itemID, err := admitItem(t, mgr, agentID, "conn-1", sc, "hello", &entry, "")
			require.NoError(t, err)
			behind, err := admitItem(t, mgr, agentID, "conn-1", sc, "queued behind", &entry, "")
			require.NoError(t, err)

			terminal, _ := drainToTerminal(t, c, itemID)
			require.Equal(t, apitypes.ItemFailed, terminal.Outcome)

			// The failure is durable: one error row, naming the cause.
			var errorRows []string
			for _, row := range storedRows(t, b.sqlDB, agentID) {
				if row.Role == apitypes.ThreadRoleError {
					errorRows = append(errorRows, row.Content)
				}
			}
			require.Len(t, errorRows, 1, "one error row per failed run")
			require.Contains(t, errorRows[0], tc.want, "the error row names the cause")

			require.Empty(t, modelRows(storedRows(t, b.sqlDB, agentID)),
				"a non-completed response records no assistant turn")
			states := itemStates(t, b.sqlDB, agentID)
			require.Equal(t, apitypes.ItemFailed, states[itemID])
			require.Equal(t, "accepted", states[behind], "the queued same-model prompt is paused in the runtime queue")
		})
	}
}

// An incomplete response that also declared calls runs no tool: the
// recorder refuses it before dispatch.
func TestIncompleteResponseWithDeclaredCallsRunsNoTool(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "must not run"}
	d := stackLLM(t, modeldouble.Turn(
		modeldouble.Tool("call-1", "echo_tool", `{"query":"x"}`),
		modeldouble.StopIncomplete("max_output_tokens")))
	b := newStackBackend(t)
	entry := registerLLM(t, b, d, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	mgr := llmManager(t, b, d, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

	c, sc := wsPair(t)
	itemID, err := admitItem(t, mgr, "agent-incomplete-calls", "conn-1", sc, "hello", &entry, "")
	require.NoError(t, err)

	terminal, _ := drainToTerminal(t, c, itemID)
	require.Equal(t, apitypes.ItemFailed, terminal.Outcome)
	require.Empty(t, echo.ranWith(), "no tool ran")
	require.Empty(t, modelRows(storedRows(t, b.sqlDB, "agent-incomplete-calls")),
		"a non-completed response records no assistant turn")
}
