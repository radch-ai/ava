package livetest

import (
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway"
)

// A run stopped mid-answer commits Ava-written text — no response
// metadata, one text block — and the next prompt on the same agent
// replays that row and completes.
func TestLiveAvaWrittenTextAccepted(t *testing.T) {
	p := live.providers[apitypes.ProviderProtocolOpenAIResponses]
	g := openLive(t, liveConfig(&gateway.Config{}), createLiveAgent(t, "stopped-text"))

	itemID := sendPrompt(t, g, p, "Count from 1 to 60, one number per line, with a short sentence after each.")
	readRun(t, g, itemID, func(o *runObserved) bool { return o.Text.Len() > 0 })
	interrupt(t, g)
	o := readRun(t, g, itemID, nil)
	if done := terminal(t, o); done.Outcome != apitypes.ItemStopped {
		t.Fatalf("interrupted run outcome = %q (reason %q), want stopped", done.Outcome, done.Reason)
	}

	var stopped []*schema.AgenticMessage
	for _, msg := range storedMessages(t, runRows(t, g.agentID, itemID)) {
		if msg.Role == schema.AgenticRoleTypeAssistant {
			stopped = append(stopped, msg)
		}
	}
	if len(stopped) != 1 {
		t.Fatalf("stopped run committed %d assistant rows, want exactly one", len(stopped))
	}
	msg := stopped[0]
	if msg.ResponseMeta != nil {
		t.Fatalf("Ava-written row carries response metadata: %+v", msg.ResponseMeta)
	}
	if len(msg.ContentBlocks) != 1 || msg.ContentBlocks[0].AssistantGenText == nil ||
		msg.ContentBlocks[0].AssistantGenText.Text == "" {
		t.Fatalf("Ava-written row blocks = %+v, want one non-empty text block", msg.ContentBlocks)
	}

	next := sendPrompt(t, g, p, "Which number came after 3?")
	if done := terminal(t, readRun(t, g, next, nil)); done.Outcome != apitypes.ItemCompleted {
		t.Fatalf("follow-up run after the stopped row: outcome = %q (reason %q), want completed", done.Outcome, done.Reason)
	}
}

// An optional parameter is a schema the OpenAI strict mode cannot
// express; the run completes because Ava leaves strict unset.
func TestLiveStrictFallback(t *testing.T) {
	p := live.providers[apitypes.ProviderProtocolOpenAIResponses]
	cfg := liveConfig(&gateway.Config{Tools: liveTools(&lookupCodeOptional{})})
	g := openLive(t, cfg, createLiveAgent(t, "strict-fallback"))

	itemID := sendPrompt(t, g, p,
		"Call lookup_code for project aurora with unit metric, then report the result.")
	o := readRun(t, g, itemID, nil)

	var started, finished bool
	for _, lc := range o.Events {
		switch {
		case lc.Kind == apitypes.LifecycleToolStarted && lc.ToolName == "lookup_code":
			started = true
		case lc.Kind == apitypes.LifecycleToolFinished && lc.ToolName == "lookup_code":
			if lc.ToolError != nil {
				t.Fatalf("lookup_code failed: %s", *lc.ToolError)
			}
			finished = true
		}
	}
	if !started || !finished {
		var kinds []string
		for _, lc := range o.Events {
			kinds = append(kinds, lc.Kind)
		}
		t.Fatalf("lookup_code events = started %t finished %t, want both; lifecycle kinds %v", started, finished, kinds)
	}
	if done := terminal(t, o); done.Outcome != apitypes.ItemCompleted {
		t.Fatalf("outcome = %q (reason %q), want completed", done.Outcome, done.Reason)
	}
}
