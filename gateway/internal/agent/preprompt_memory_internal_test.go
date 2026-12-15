package agent

// The pre-prompt projection measures the durable and known request
// only. The recalled block does not exist yet at that point, and the
// projector sizes it per outgoing request instead.

import (
	"testing"

	"github.com/radch-ai/ava/utils"
)

func TestPrePromptTokensCountsPromptOnly(t *testing.T) {
	whole, _ := prePromptTokens("", nil, nil, "hello")
	if whole != utils.EstimateTokens("hello") {
		t.Fatalf("whole = %d, want the prompt alone (%d)", whole, utils.EstimateTokens("hello"))
	}
}
