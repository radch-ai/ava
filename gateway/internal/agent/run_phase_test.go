package agent_test

// The assistant text phase survives storage and replay: it is persisted
// with the model context and resent on the next request, so the provider
// sees the same commentary/final_answer split it produced. The phase is
// an OpenAI wire field the bridge records in the message's extra map, so
// this pin runs the production bridge against an inline endpoint.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
)

func TestAssistantTextPhaseSurvivesStorageAndReplay(t *testing.T) {
	first := strings.Join(append(append([]string{agent.OpenAICreatedFrame("resp-1")},
		agent.OpenAIMessageFrames(0, "msg-plan", "commentary", "working on it")...),
		agent.OpenAIMessageFrames(1, "msg-answer", "final_answer", "the answer")...), "") +
		agent.OpenAICompletedFrame("resp-1", 30, 6)
	p := agent.SSEServer(t, first, agent.OpenAITextStream("resp-2", "final_answer", "continued"))

	b := newStackBackend(t)
	entry := registerAt(t, b, p.URL(), apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: b.runs.AgentTools})

	c, sc := wsPair(t)
	firstID, err := admitItem(t, mgr, "agent-phase", "conn-1", sc, "hello", &entry, "")
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, firstID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)

	rows := modelRows(storedRows(t, b.sqlDB, "agent-phase"))
	require.Len(t, rows, 1, "one model-written assistant row")
	require.Contains(t, rows[0].Payload, `"openai-item-phase":"commentary"`,
		"the commentary phase is stored with its item")
	require.Contains(t, rows[0].Payload, `"openai-item-phase":"final_answer"`,
		"the final answer phase is stored with its item")

	c2, sc2 := wsPair(t)
	second, err := admitItem(t, mgr, "agent-phase", "conn-2", sc2, "again", &entry, "")
	require.NoError(t, err)
	terminal, _ = drainToTerminal(t, c2, second)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)

	posts := p.Requests()
	require.Len(t, posts, 2)
	require.Contains(t, posts[1].Body, `"phase":"commentary"`,
		"the replayed input carries the stored phase")
	require.Contains(t, posts[1].Body, `"phase":"final_answer"`)
}
