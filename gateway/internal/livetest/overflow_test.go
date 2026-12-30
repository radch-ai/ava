//go:build liveoverflow

package livetest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway"
	"github.com/radch-ai/ava/gateway/internal/agent"
)

// overflowFloorTokens is the smallest window the payload is sized
// against: above every window a model ships today, so a resolution
// that is missing or too small cannot under-size the request. A
// provider that accepts the payload fails the test naming it.
const overflowFloorTokens = 2_000_000

// loremTokensPerRep is what one filler repetition measures on z.ai:
// 500,014 tokens for 100,000 repetitions. A denser tokenizer only
// grows the margin.
const loremTokensPerRep = 5

// overflowPayload is one over-window user message with its sizing, so
// an accepted payload is reported in full.
type overflowPayload struct {
	text   string
	reps   int
	tokens int
}

func (p overflowPayload) String() string {
	return fmt.Sprintf("%d repetitions ≈ %d tokens (overflowFloorTokens = %d)", p.reps, p.tokens, overflowFloorTokens)
}

// overWindow sizes the payload at 1.5 × the larger of the resolved
// window and the floor. The resolver's number is not trusted on its
// own: for z.ai's glm-5.3-flash the models.dev document says 1,000,000,
// z.ai's own listing 1,048,576, and the Anthropic row resolves 0.
func overWindow(resolved backend.ResolvedModel) overflowPayload {
	over := overflowPayload{reps: max(resolved.ContextWindowTokens, overflowFloorTokens) * 3 / 2 / loremTokensPerRep}
	over.tokens = over.reps * loremTokensPerRep
	over.text = strings.Repeat("lorem ipsum dolor sit amet ", over.reps)
	return over
}

// resolveLive resolves p's model the way a run does.
func resolveLive(t *testing.T, p liveProvider) backend.ResolvedModel {
	t.Helper()
	resolved, err := live.runs.ResolveModel(context.Background(), &apitypes.ModelEntry{ID: p.Model, ProviderID: p.ID})
	if err != nil {
		t.Fatalf("resolving %s failed: %v", p.Model, err)
	}
	return resolved
}

// zeroWindow resolves like the run service but reports no context
// window, which skips the pre-prompt and mid-loop compaction policy.
func zeroWindow(ctx context.Context, entry *apitypes.ModelEntry) (backend.ResolvedModel, error) {
	resolved, err := live.runs.ResolveModel(ctx, entry)
	resolved.ContextWindowTokens = 0
	return resolved, err
}

// giantThread answers every thread read with one user message of huge
// text under the given protocol — an over-window history.
func giantThread(proto apitypes.ProviderProtocol, huge string) agent.AgentThreadSource {
	return func(context.Context, string, string) (backend.AgentThread, error) {
		return backend.AgentThread{
			ProviderProtocol: &proto,
			Messages:         []*schema.AgenticMessage{schema.UserAgenticMessage(huge)},
		}, nil
	}
}

// An over-window thread ends the run failed and the failure commits
// with its error text. The journal stores text, so the rejection's
// classification is the bridge test's and the unit table's.
func TestLiveContextOverflowRun(t *testing.T) {
	for _, proto := range liveProtocols {
		t.Run(string(proto), func(t *testing.T) {
			p := live.providers[proto]
			over := overWindow(resolveLive(t, p))
			g := openLive(t, &gateway.Config{
				ResolveModel:   agent.ModelResolver(zeroWindow),
				GetAgentThread: giantThread(proto, over.text),
				Journal:        live.runs,
				ActiveThreadID: live.runs.ActiveThreadID,
				GetAgentConfig: live.runs.GetAgentConfig,
			}, createLiveAgent(t, "overflow-"+string(proto)))

			itemID := sendPrompt(t, g, p, "summarize")
			done := terminal(t, readRun(t, g, itemID, nil))
			if done.Outcome != apitypes.ItemFailed {
				t.Fatalf("over-window run outcome = %q (reason %q), want failed: the provider accepted the payload — %s; raise overflowFloorTokens",
					done.Outcome, done.Reason, over)
			}
			for _, row := range runRows(t, g.agentID, itemID) {
				if row.Error.Valid && row.Error.String != "" {
					return
				}
			}
			t.Fatal("the failed run committed no error row")
		})
	}
}

// The floor holds when resolution knows nothing or too little; a window
// above it still sizes the payload.
func TestOverflowPayloadSizing(t *testing.T) {
	for _, tc := range []struct {
		window, wantReps int
	}{
		{0, 600_000}, {32_768, 600_000}, {1_048_576, 600_000}, {4_000_000, 1_200_000},
	} {
		over := overWindow(backend.ResolvedModel{ContextWindowTokens: tc.window})
		if over.reps != tc.wantReps || over.tokens != tc.wantReps*loremTokensPerRep ||
			len(over.text) != tc.wantReps*len("lorem ipsum dolor sit amet ") {
			t.Errorf("window %d: payload = %s, want %d repetitions", tc.window, over, tc.wantReps)
		}
	}
}
