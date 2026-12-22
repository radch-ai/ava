package agent

// The pre-prompt compaction budget counts reports already waiting in
// the registry inbox: the before-model inbox hook appends them after
// prep, so without them a small thread can cross the first-call threshold
// unseen.

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

type pendingPromptJournal struct {
	*fakeJournal
	rotated atomic.Bool
}

func (j *pendingPromptJournal) RotateThreadCompacted(ctx context.Context, agentID, tagItemID, summary string) (*backend.ActivatedThread, *backend.JournalBatch, error) {
	j.rotated.Store(true)
	return j.fakeJournal.RotateThreadCompacted(ctx, agentID, tagItemID, summary)
}

func TestPrePromptCountsPendingInboxReports(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withPending bool
		wantRotated bool
	}{
		{name: "without pending report", withPending: false, wantRotated: false},
		{name: "with pending report", withPending: true, wantRotated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			sess := testprovidertest.Session(t, testprovider.CompletedResponse("resp-sum", "summary"))
			journal := &pendingPromptJournal{fakeJournal: newFakeJournal()}
			_, err := journal.AcceptItem(ctx, "a", "item-1", "prompt", "prompt", nil)
			require.NoError(t, err)

			thread := func() backend.AgentThread {
				if journal.rotated.Load() {
					summary := schema.UserAgenticMessage("summary")
					summary.Extra = map[string]any{backend.ExtraIsSummary: true}
					return backend.AgentThread{Messages: []*schema.AgenticMessage{summary}}
				}
				answer := &schema.AgenticMessage{
					Role: schema.AgenticRoleTypeAssistant,
					ContentBlocks: []*schema.ContentBlock{
						schema.NewContentBlock(&schema.AssistantGenText{Text: "previous answer"}),
					},
				}
				return backend.AgentThread{Messages: []*schema.AgenticMessage{
					schema.UserAgenticMessage("older question"),
					answer,
				}}
			}
			reg := newTaskRegistry(4, RegistryHooks{Wake: time.Hour})
			if tc.withPending {
				child := newChild("a", "exec-1")
				require.NoError(t, reg.Add(child))
				require.True(t, reg.ReportReady(child, backend.SubagentTaskResult{
					ExecutionID: "exec-1", RunNo: 1, Subagent: "Researcher",
					Status: "completed", Body: strings.Repeat("report detail ", 1200),
				}))
			}

			state := newAgentState("a", ctx, &sync.WaitGroup{}, zerolog.Nop())
			a := &UserAgent{
				state:          state,
				journal:        journal,
				registry:       reg,
				logger:         zerolog.Nop(),
				activeThreadID: func(context.Context, string) (string, error) { return "thread-a", nil },
				getAgentThread: func(context.Context, string, string) (backend.AgentThread, error) {
					return thread(), nil
				},
				resolveModel: func(context.Context, *apitypes.ModelEntry) (backend.ResolvedModel, error) {
					return backend.ResolvedModel{
						ProviderProtocol:    apitypes.ProviderProtocolOpenAI,
						BaseURL:             sess.URL(),
						APIKey:              "sk-test",
						Model:               "test-model",
						ContextWindowTokens: 2000,
					}, nil
				},
			}
			_, err = a.preparePrompt(ctx, &queuedItem{id: "item-1", content: "next", kind: "prompt"}, nil)
			require.NoError(t, err)
			require.Equal(t, tc.wantRotated, journal.rotated.Load(),
				"only the request with a pending inbox report crosses the compaction threshold")
			if tc.wantRotated {
				require.Equal(t, 1, sess.ModelCallCount(), "the pre-prompt summary call ran")
			}
		})
	}
}
