package agent

// The mid-loop checkpoint's budget includes the reports the before-model
// inbox hook will append after it: the checkpoint runs first and the
// inbox drains last, so pending inbox tokens must count in the
// measurement or a landing report can push the next request past the
// window unseen.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
)

// recordingCompactionHost records a checkpoint's summarize and rotation
// calls without storage.
type recordingCompactionHost struct {
	summaries int
	rotations int
	selected  [][]*schema.AgenticMessage
}

func (h *recordingCompactionHost) setCompacting(bool) {}

func (h *recordingCompactionHost) summarize(_ context.Context, _ backend.ResolvedModel,
	msgs []*schema.AgenticMessage, _ *backend.Scrubber) (string, error) {
	h.summaries++
	h.selected = append(h.selected, append([]*schema.AgenticMessage(nil), msgs...))
	return "summary", nil
}

// The parent first call with pending inbox work and no assistant row
// measures the instruction once: state already carries the system
// frame, so passing m.instruction as well must not double-count it.
func TestParentPendingNoAssistantCountsInstructionOnce(t *testing.T) {
	host := &recordingCompactionHost{}
	instruction := strings.Repeat("a ", 1000)
	other := schema.UserAgenticMessage("history")
	current := schema.UserAgenticMessage("prompt")
	state := &adk.TypedChatModelAgentState[*schema.AgenticMessage]{
		Messages: []*schema.AgenticMessage{
			schema.SystemAgenticMessage(instruction),
			other,
			current,
		},
	}
	compactor := &midLoopCompactor{
		host:               host,
		logger:             zerolog.Nop(),
		cfg:                backend.ResolvedModel{ContextWindowTokens: 2000},
		instruction:        instruction,
		olderMessages:      []*schema.AgenticMessage{other},
		olderPrefixCount:   1,
		olderIsSummaryOnly: false,
		pendingTokens:      func() int { return 1 },
	}
	_, _, err := compactor.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.Zero(t, host.summaries, "the system instruction is counted once, not once per frame and parameter")
}

func TestChildInboxAttachAdjustsCompactionBoundary(t *testing.T) {
	h := &recordingHooks{wake: time.Hour}
	reg := newTaskRegistry(4, h.hooks())
	child := newChild("a", "exec-1")
	require.NoError(t, reg.Add(child))
	require.True(t, reg.Join("exec-1", joinedRequest{
		request: "saved join", invocationID: "inv-saved",
	}))
	old := schema.UserAgenticMessage("old")
	assistant := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ResponseMeta: &schema.AgenticResponseMeta{
			TokenUsage: &schema.TokenUsage{TotalTokens: 1700},
		},
	}
	saved := schema.UserAgenticMessage("saved join")
	saved.Extra = map[string]any{backend.ExtraParentInvocation: "inv-saved"}
	current := schema.UserAgenticMessage("current prompt")
	host := &recordingCompactionHost{}
	compactor := &midLoopCompactor{
		host:               host,
		logger:             zerolog.Nop(),
		cfg:                backend.ResolvedModel{ContextWindowTokens: 2000},
		instruction:        "instruction",
		olderMessages:      []*schema.AgenticMessage{old, assistant, saved},
		olderPrefixCount:   3,
		olderIsSummaryOnly: false,
		checkAtBoundary:    true,
	}
	inbox := &childInbox{reg: reg, child: child, compactor: compactor}
	state := &adk.TypedChatModelAgentState[*schema.AgenticMessage]{
		Messages: []*schema.AgenticMessage{
			schema.SystemAgenticMessage("instruction"), old, assistant, saved, current,
		},
	}
	_, state, err := inbox.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	_, state, err = compactor.BeforeModelRewriteState(context.Background(), state, nil)
	require.NoError(t, err)
	require.NotZero(t, host.summaries)
	require.Len(t, host.selected, 1)
	require.Len(t, host.selected[0], 2, "the moved saved join is not summarized with older history")
	require.Same(t, old, host.selected[0][0])
	require.Same(t, assistant, host.selected[0][1])

	var currentKept bool
	savedCount := 0
	for _, msg := range state.Messages {
		if msg == current {
			currentKept = true
		}
		if msg != nil && msg.Role == schema.AgenticRoleTypeUser {
			if id, ok := msg.Extra[backend.ExtraParentInvocation].(string); ok && id == "inv-saved" {
				savedCount++
			}
		}
	}
	require.True(t, currentKept, "the current prompt stays in the retained tail")
	require.Equal(t, 1, savedCount, "the saved join is retained once after the current prompt")
}

func (h *recordingCompactionHost) commit(fn func() (*backend.JournalBatch, error)) error {
	_, err := fn()
	return err
}

func (h *recordingCompactionHost) rotateMidRun(context.Context, string, string,
	backend.MidRunRetainMode) (*backend.JournalBatch, error) {
	h.rotations++
	return nil, nil
}

func (h *recordingCompactionHost) noteRotation() {}

func (h *recordingCompactionHost) scrubCopy(s string) string { return s }

func TestMidLoopCompactorCountsPendingInboxReports(t *testing.T) {
	host := &recordingCompactionHost{}
	older := []*schema.AgenticMessage{schema.UserAgenticMessage("older row")}
	// Baseline usage sits at 75% of the window and the tool result delta
	// adds a little: below the 80% threshold until the pending inbox counts.
	state := func() *adk.TypedChatModelAgentState[*schema.AgenticMessage] {
		return &adk.TypedChatModelAgentState[*schema.AgenticMessage]{
			Messages: []*schema.AgenticMessage{
				schema.SystemAgenticMessage("instruction"),
				older[0],
				schema.UserAgenticMessage("prompt"),
				{
					Role: schema.AgenticRoleTypeAssistant,
					ResponseMeta: &schema.AgenticResponseMeta{
						TokenUsage: &schema.TokenUsage{TotalTokens: 1500},
					},
				},
				schema.UserAgenticMessage("small tool result"),
			},
		}
	}
	c := &midLoopCompactor{
		host:               host,
		cfg:                backend.ResolvedModel{ContextWindowTokens: 2000},
		olderMessages:      older,
		olderPrefixCount:   1,
		olderIsSummaryOnly: false,
	}
	_, _, err := c.BeforeModelRewriteState(context.Background(), state(), nil)
	require.NoError(t, err)
	require.Zero(t, host.rotations, "below the threshold without pending reports")
	require.Zero(t, host.summaries)

	c.pendingTokens = func() int { return 200 }
	_, _, err = c.BeforeModelRewriteState(context.Background(), state(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, host.summaries)
	require.Equal(t, 1, host.rotations, "pending inbox reports count toward the checkpoint")
}

// TestMidLoopCompactorMeasuresFirstCallAtBoundary: the parent lane's
// prep already measured the first request, so its checkpoint skips the
// boundary; a lane with no prep (the child) measures and compacts it.
func TestMidLoopCompactorMeasuresFirstCallAtBoundary(t *testing.T) {
	older := []*schema.AgenticMessage{
		schema.UserAgenticMessage("older question"),
		{
			Role: schema.AgenticRoleTypeAssistant,
			ResponseMeta: &schema.AgenticResponseMeta{
				TokenUsage: &schema.TokenUsage{TotalTokens: 1700},
			},
		},
	}
	state := func() *adk.TypedChatModelAgentState[*schema.AgenticMessage] {
		msgs := []*schema.AgenticMessage{schema.SystemAgenticMessage("instruction")}
		msgs = append(msgs, older...)
		msgs = append(msgs, schema.UserAgenticMessage("prompt"))
		return &adk.TypedChatModelAgentState[*schema.AgenticMessage]{Messages: msgs}
	}

	// Parent lane: preparePrompt owns the first request; the checkpoint
	// leaves the boundary alone while no inbox reports are pending.
	parentHost := &recordingCompactionHost{}
	parent := &midLoopCompactor{
		host:             parentHost,
		cfg:              backend.ResolvedModel{ContextWindowTokens: 2000},
		olderMessages:    older,
		olderPrefixCount: len(older),
	}
	_, _, err := parent.BeforeModelRewriteState(context.Background(), state(), nil)
	require.NoError(t, err)
	require.Zero(t, parentHost.summaries)
	require.Zero(t, parentHost.rotations)

	// A report landing after preparePrompt but before the first model
	// call is counted at this boundary, so the request still compacts.
	pendingHost := &recordingCompactionHost{}
	pending := &midLoopCompactor{
		host:             pendingHost,
		cfg:              backend.ResolvedModel{ContextWindowTokens: 2000},
		olderMessages:    older,
		olderPrefixCount: len(older),
		pendingTokens:    func() int { return 500 },
	}
	_, _, err = pending.BeforeModelRewriteState(context.Background(), state(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, pendingHost.summaries)
	require.Equal(t, 1, pendingHost.rotations)

	// Child lane: no pre-prompt step, so its first model call is
	// measured and the older replayed history is summarized away while
	// the prompt stays.
	childHost := &recordingCompactionHost{}
	child := &midLoopCompactor{
		host:             childHost,
		cfg:              backend.ResolvedModel{ContextWindowTokens: 2000},
		olderMessages:    older,
		olderPrefixCount: len(older),
		checkAtBoundary:  true,
	}
	before := state()
	prompt := before.Messages[len(before.Messages)-1]
	_, after, err := child.BeforeModelRewriteState(context.Background(), before, nil)
	require.NoError(t, err)
	require.Equal(t, 1, childHost.summaries)
	require.Equal(t, 1, childHost.rotations)
	require.Len(t, after.Messages, 3, "persona, summary, prompt")
	require.Equal(t, schema.AgenticRoleTypeSystem, after.Messages[0].Role)
	require.Equal(t, schema.AgenticRoleTypeUser, after.Messages[1].Role)
	require.Same(t, prompt, after.Messages[2], "the prompt stays after the boundary")

	// The boundary check happens once: the next checkpoint at the
	// seeded boundary does not compact again.
	_, _, err = child.BeforeModelRewriteState(context.Background(), after, nil)
	require.NoError(t, err)
	require.Equal(t, 1, childHost.rotations)
}
