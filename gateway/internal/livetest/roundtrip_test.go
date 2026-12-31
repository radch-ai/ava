package livetest

import (
	"slices"
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway"
)

// liveProtocols lists the seeded providers in a fixed order for the
// per-provider subtests.
var liveProtocols = []apitypes.ProviderProtocol{
	apitypes.ProviderProtocolOpenAIResponses, apitypes.ProviderProtocolAnthropic,
}

// A plain prompt streams text and completes on each provider, leaving
// exactly one assistant row under the item id.
func TestLiveTextRoundTrip(t *testing.T) {
	for _, proto := range liveProtocols {
		t.Run(string(proto), func(t *testing.T) {
			p := live.providers[proto]
			g := openLive(t, liveConfig(&gateway.Config{}), createLiveAgent(t, "roundtrip-"+string(proto)))

			itemID := sendPrompt(t, g, p, "Reply with one short sentence about the sea.")
			o := readRun(t, g, itemID, nil)

			if o.Text.Len() == 0 {
				t.Fatal("no text streamed before item_finished")
			}
			var kinds []string
			for _, lc := range o.Events {
				kinds = append(kinds, lc.Kind)
			}
			for _, kind := range []string{apitypes.LifecycleItemAccepted, apitypes.LifecycleItemStarted} {
				if !slices.Contains(kinds, kind) {
					t.Fatalf("lifecycle kinds %v lack %s", kinds, kind)
				}
			}
			if done := terminal(t, o); done.Outcome != apitypes.ItemCompleted {
				t.Fatalf("outcome = %q (reason %q), want completed", done.Outcome, done.Reason)
			}
			var answers []string
			for _, msg := range storedMessages(t, runRows(t, g.agentID, itemID)) {
				if msg.Role == schema.AgenticRoleTypeAssistant {
					answers = append(answers, messageText(msg))
				}
			}
			if len(answers) != 1 || answers[0] == "" {
				t.Fatalf("assistant rows = %q, want exactly one with text", answers)
			}
		})
	}
}

// A prompt that needs a tool drives the loop on each provider: the
// model calls lookup_code, its result feeds back, and the run completes.
func TestLiveToolLoop(t *testing.T) {
	for _, proto := range liveProtocols {
		t.Run(string(proto), func(t *testing.T) {
			p := live.providers[proto]
			cfg := liveConfig(&gateway.Config{Tools: liveTools(&lookupCode{})})
			g := openLive(t, cfg, createLiveAgent(t, "toolloop-"+string(proto)))

			itemID := sendPrompt(t, g, p, "Call lookup_code for project aurora, then tell me the code it returned.")
			o := readRun(t, g, itemID, nil)

			var started, finished bool
			for _, lc := range o.Events {
				switch {
				case lc.Kind == apitypes.LifecycleToolStarted && lc.ToolName == "lookup_code":
					started = true
				case lc.Kind == apitypes.LifecycleToolFinished && lc.ToolName == "lookup_code":
					if !started {
						t.Fatal("lookup_code finished before it started")
					}
					if lc.ToolError != nil {
						t.Fatalf("lookup_code failed: %s", *lc.ToolError)
					}
					finished = true
				}
			}
			if !finished {
				var kinds []string
				for _, lc := range o.Events {
					kinds = append(kinds, lc.Kind)
				}
				t.Fatalf("no successful lookup_code invocation among lifecycle kinds %v", kinds)
			}
			if done := terminal(t, o); done.Outcome != apitypes.ItemCompleted {
				t.Fatalf("outcome = %q (reason %q), want completed", done.Outcome, done.Reason)
			}
		})
	}
}
