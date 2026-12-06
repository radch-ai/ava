package agent_test

import (
	"context"

	"github.com/radch-ai/ava/backend"
)

// emptyThread is the thread seam for manager tests that drive runs without
// asserting model input, so the scripted reply drives the assertions. Tests
// that assert what the model received wire the real store
// (run_context_test.go, run_prompt_test.go).
func emptyThread(context.Context, string) ([]backend.AgentThreadMessage, error) {
	return nil, nil
}
