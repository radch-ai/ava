package agent_test

// One transport retry: a retryable provider failure is retried once and
// the answer settles normally.

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

func TestRetryableProviderFailureIsRetriedOnce(t *testing.T) {
	s := testprovidertest.Session(t,
		testprovider.JSONReply(http.StatusInternalServerError, `{"error":{"message":"overloaded"}}`),
		testprovider.TextStream("resp-2", "final_answer", "the answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, s, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools()})

	c, sc := wsPair(t)
	itemID, err := admitItem(t, mgr, "agent-retry", "conn-1", sc, "hello", &entry, "")
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, itemID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, "the answer", terminalText(terminal.Rows))

	requests := stackRequests(t, s, http.MethodPost, "/responses")
	require.Len(t, requests, 2, "the failed request and its one retry")
	for _, r := range requests {
		require.Contains(t, r.Body, `"model":"test-model"`)
	}
}
