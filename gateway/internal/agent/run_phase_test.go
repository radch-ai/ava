package agent_test

// The assistant text phase survives storage and replay: it is persisted
// with the model context and resent on the next request, so the provider
// sees the same commentary/final_answer split it produced.

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

func TestAssistantTextPhaseSurvivesStorageAndReplay(t *testing.T) {
	events := append([]testprovider.Event{testprovider.CreatedEvent("resp-1")},
		testprovider.MessageItemEvents(0, "msg-plan", "commentary", "working on it")...)
	events = append(events, testprovider.MessageItemEvents(1, "msg-answer", "final_answer", "the answer")...)
	events = append(events, testprovider.CompletedEvent("resp-1", testprovider.Usage{Input: 30, Output: 6}))
	s := testprovidertest.Session(t, testprovider.Stream(events...),
		testprovider.TextStream("resp-2", "final_answer", "continued"))

	b := newStackBackend(t)
	entry := registerProvider(t, b, s, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: b.runs.AgentTools})

	c, sc := wsPair(t)
	first, err := admitItem(t, mgr, "agent-phase", "conn-1", sc, "hello", &entry, "")
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, first)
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

	posts := stackRequests(t, s, http.MethodPost, "/responses")
	require.Len(t, posts, 2)
	require.Contains(t, posts[1].Body, `"phase":"commentary"`,
		"the replayed input carries the stored phase")
	require.Contains(t, posts[1].Body, `"phase":"final_answer"`)
}
