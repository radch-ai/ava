package agent

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// The summarization call obeys the run's completion rule: only a
// completed response is a summary.
func TestSummarizationRefusesIncompleteResponse(t *testing.T) {
	s := testprovidertest.Session(t, testprovider.IncompleteResponse("resp_1", "max_output_tokens"))
	lane := &UserAgent{
		state:  newAgentState("agent-1", context.Background(), &sync.WaitGroup{}, zerolog.Nop()),
		logger: zerolog.Nop(),
	}
	_, err := lane.summarizeForCompaction(context.Background(),
		backend.ResolvedModel{BaseURL: s.URL(), APIKey: "sk-test", Model: "test-model", ContextWindowTokens: 1 << 20},
		[]*schema.AgenticMessage{schema.UserAgenticMessage("hello")}, nil)
	if err == nil || !strings.Contains(err.Error(), "incomplete") || !strings.Contains(err.Error(), "max_output_tokens") {
		t.Fatalf("summarize error = %v, want the status and its reason", err)
	}
}
