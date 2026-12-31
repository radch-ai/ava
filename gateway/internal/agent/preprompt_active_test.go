package agent

// A prompt's prep can call the model for compaction; the run must
// already be active so a subagent report landing during that prep stays
// in the inbox for the first before-model hook instead of opening the
// idle wake into a separate host item.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/wstypes"
)

func TestProcessRunMarksActiveBeforePrep(t *testing.T) {
	s, _ := newTestState()
	model := &apitypes.ModelEntry{ID: "test-model", ProviderID: "provider-1"}
	_, err := testAdmitID(s, "prompt-1", "hello", model, wstypes.QueueItemKindPrompt)
	require.NoError(t, err)
	claim := s.claim()
	require.NotNil(t, claim)

	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	defer reg.BeginDrain()
	entered := make(chan struct{})
	release := make(chan struct{})
	a := &UserAgent{
		state:    s,
		journal:  newFakeJournal(),
		logger:   zerolog.Nop(),
		registry: reg,
		activeThreadID: func(context.Context, string) (string, error) {
			return "thread-1", nil
		},
		getAgentThread: func(context.Context, string, string) (backend.AgentThread, error) {
			close(entered)
			<-release
			return backend.AgentThread{}, errors.New("load failed")
		},
		resolveModel: func(context.Context, *apitypes.ModelEntry) (backend.ResolvedModel, error) {
			return backend.ResolvedModel{
				ProviderProtocol:    apitypes.ProviderProtocolOpenAIResponses,
				BaseURL:             "http://127.0.0.1:1",
				APIKey:              "sk-test",
				Model:               "test-model",
				ContextWindowTokens: 2000,
			}, nil
		},
	}

	child := newChild("agent-queue", "exec-1")
	require.NoError(t, reg.Add(child))
	done := make(chan runOutcome)
	go func() { done <- a.processRun(claim) }()
	<-entered

	require.True(t, reg.ReportReady(child, doneResult("exec-1", "report")))
	reg.mu.Lock()
	active := reg.active["agent-queue"]
	timer := reg.timers["agent-queue"]
	inbox := len(reg.inbox["agent-queue"])
	reg.mu.Unlock()
	require.Equal(t, "prompt-1", active, "the run is active before prep runs")
	require.Nil(t, timer, "a report during active prep must not open the idle wake")
	require.Equal(t, 1, inbox, "the report waits for the active run's before-model hook")

	close(release)
	require.Equal(t, outcomeMessageFailed, <-done, "the prep failure settles the run")

	reg.mu.Lock()
	active = reg.active["agent-queue"]
	timer = reg.timers["agent-queue"]
	reg.mu.Unlock()
	require.Empty(t, active, "the run is no longer active after prep failure")
	require.NotNil(t, timer, "the unread report opens the idle wake once the run ends")
}
