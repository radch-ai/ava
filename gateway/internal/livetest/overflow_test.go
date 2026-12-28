package livetest

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway"
	"github.com/radch-ai/ava/gateway/internal/agent"
)

// A request past the model's context window fails the run with the
// provider's own rejection, and the gateway's overflow matcher must
// recognize that wording — every seeded provider's phrase belongs in
// overflowPhrases.
func TestLiveContextOverflowWording(t *testing.T) {
	if os.Getenv("AVA_LIVE_OVERFLOW_TEST") != "1" {
		t.Skip("set AVA_LIVE_OVERFLOW_TEST=1: sends a multi-megabyte request")
	}
	for _, proto := range liveProtocols {
		t.Run(string(proto), func(t *testing.T) {
			p := live.providers[proto]
			resolved, err := live.runs.ResolveModel(context.Background(), &apitypes.ModelEntry{ID: p.Model, ProviderID: p.ID})
			if err != nil {
				t.Fatalf("resolving %s failed: %v", p.Model, err)
			}
			// About six tokens per repetition: ~1.5 × the window, and at
			// least 600k tokens when the window is unknown.
			huge := strings.Repeat("lorem ipsum dolor sit amet ", max(resolved.ContextWindowTokens, 400_000)/4)
			g := openLive(t, &gateway.Config{
				ResolveModel:   agent.ModelResolver(zeroWindow),
				GetAgentThread: giantThread(proto, huge),
				Journal:        live.runs,
				ActiveThreadID: live.runs.ActiveThreadID,
				GetAgentConfig: live.runs.GetAgentConfig,
			}, createLiveAgent(t, "overflow-"+string(proto)))

			itemID := sendPrompt(t, g, p, "summarize")
			o := readRun(t, g, itemID, nil)
			if done := terminal(t, o); done.Outcome != apitypes.ItemFailed {
				t.Fatalf("over-window run outcome = %q (reason %q), want failed", done.Outcome, done.Reason)
			}
			var text string
			for _, row := range runRows(t, g.agentID, itemID) {
				if row.Error.Valid {
					text = row.Error.String
				}
			}
			if text == "" {
				t.Fatal("the failed run committed no error row")
			}
			if !agent.IsContextOverflow(errors.New(text)) {
				t.Fatalf("provider overflow wording is not recognized — add its phrase to overflowPhrases. Full provider error:\n%s", text)
			}
		})
	}
}
