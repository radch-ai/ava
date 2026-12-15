package agent_test

import (
	"context"

	"github.com/radch-ai/ava/backend"
)

// emptyThread is the thread seam for manager tests that drive runs without
// asserting model input, so the scripted reply drives the assertions. Tests
// that assert what the model received wire the real store
// (run_context_test.go, run_prompt_test.go).
func emptyThread(_ context.Context, _ string, _ string) (backend.AgentThread, error) {
	return backend.AgentThread{}, nil
}

// fixedThreadID answers the pointer seam for lanes whose thread source is
// the empty stub: the stub ignores the id, and the real journal resolves
// its own pointer from the store anyway, so any stable answer serves.
func fixedThreadID(context.Context, string) (string, error) {
	return "thread-stub", nil
}
