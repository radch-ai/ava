package agent_test

// One transport retry: a retryable provider failure is retried once and
// the answer settles normally.

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
)

func TestRetryableProviderFailureIsRetriedOnce(t *testing.T) {
	p := agent.SSEServer(t, agent.OpenAITextStream("resp-2", "final_answer", "the answer"))
	p.FailNext(1, http.StatusInternalServerError, `{"error":{"message":"overloaded"}}`)
	b := newStackBackend(t)
	entry := registerAt(t, b, p.URL(), apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools()})

	c, sc := wsPair(t)
	itemID, err := admitItem(t, mgr, "agent-retry", "conn-1", sc, "hello", &entry, "")
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, itemID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, "the answer", terminalText(terminal.Rows))

	requests := p.Requests()
	require.Len(t, requests, 2, "the failed request and its one retry")
	for _, r := range requests {
		require.Contains(t, r.Body, `"model":"test-model"`)
	}
}
