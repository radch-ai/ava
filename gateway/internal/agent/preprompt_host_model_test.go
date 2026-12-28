package agent

import (
	"context"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

// TestPreparePromptResolvesHostModelAtClaim: a host item carries no
// model snapshot; preparePrompt resolves the newest started prompt's
// resolved selection when the host run is claimed.
func TestPreparePromptResolvesHostModelAtClaim(t *testing.T) {
	ctx := context.Background()
	journal := newFakeJournal()
	mA := &apitypes.ModelEntry{ID: "model-a", ProviderID: "prov-a"}
	mB := &apitypes.ModelEntry{ID: "model-b", ProviderID: "prov-b"}
	if _, err := journal.AcceptItem(ctx, "a", "prompt-a", "first", "prompt", mA); err != nil {
		t.Fatalf("accept prompt-a: %v", err)
	}
	if _, _, err := journal.StartItem(ctx, "a", "prompt-a", nil, mA); err != nil {
		t.Fatalf("start prompt-a: %v", err)
	}
	if _, err := journal.AcceptItem(ctx, "a", "prompt-b", "second", "prompt", mB); err != nil {
		t.Fatalf("accept prompt-b: %v", err)
	}
	if _, _, err := journal.StartItem(ctx, "a", "prompt-b", nil, mB); err != nil {
		t.Fatalf("start prompt-b: %v", err)
	}

	var resolved *apitypes.ModelEntry
	state := newAgentState("a", ctx, &sync.WaitGroup{}, zerolog.Nop())
	a := &UserAgent{
		state:          state,
		journal:        journal,
		logger:         zerolog.Nop(),
		activeThreadID: func(context.Context, string) (string, error) { return "thread-a", nil },
		getAgentThread: func(context.Context, string, string) (backend.AgentThread, error) {
			return backend.AgentThread{}, nil
		},
		resolveModel: func(_ context.Context, entry *apitypes.ModelEntry) (backend.ResolvedModel, error) {
			resolved = entry
			return backend.ResolvedModel{
				ProviderProtocol:    apitypes.ProviderProtocolOpenAIResponses,
				BaseURL:             "http://127.0.0.1:1",
				APIKey:              "sk-test",
				Model:               entry.ID,
				ContextWindowTokens: 2000,
			}, nil
		},
	}
	_, err := a.preparePrompt(ctx, &queuedItem{id: "host-1", kind: "host"}, nil)
	require.NoError(t, err)
	require.NotNil(t, resolved)
	require.Equal(t, mB.ID, resolved.ID)
	require.Equal(t, mB.ProviderID, resolved.ProviderID)
}
