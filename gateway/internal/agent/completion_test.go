package agent

// Completion gate and bridge construction: only a successful provider
// outcome settles a reply, and the bridge follows the resolved
// protocol with the native defaults.

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/cloudwego/eino/schema/claude"
	"github.com/cloudwego/eino/schema/openai"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

func claudeReply(stopReason string) *schema.AgenticMessage {
	return &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ResponseMeta: &schema.AgenticResponseMeta{
			ClaudeExtension: &claude.ResponseMetaExtension{StopReason: stopReason},
		},
	}
}

func openaiReply(status openai.ResponseStatus) *schema.AgenticMessage {
	return &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ResponseMeta: &schema.AgenticResponseMeta{
			OpenAIExtension: &openai.ResponseMetaExtension{Status: status},
		},
	}
}

// Anthropic stop reasons: end_turn settles an answer, tool_use hands a
// request to the tool loop only when it actually carries the call, and
// every truncation or unknown outcome is incomplete. OpenAI's completed
// status is unchanged. The tool-less answer gate refuses every tool
// request.
func TestRequireCompleted(t *testing.T) {
	callReply := claudeReply("tool_use")
	callReply.ContentBlocks = []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolCall{
		CallID: "call-1", Name: "fetch",
	})}

	for _, tc := range []struct {
		msg     *schema.AgenticMessage
		reason  string
		wantErr bool
	}{
		{claudeReply("end_turn"), "end_turn", false},
		{callReply, "tool_use", false},
		{claudeReply("tool_use"), "tool_use", true}, // nothing for the loop to answer
		{claudeReply("max_tokens"), "max_tokens", true},
		{claudeReply("model_context_window_exceeded"), "model_context_window_exceeded", true},
		{claudeReply("stop_sequence"), "stop_sequence", true},
		{claudeReply(""), "", true},
	} {
		err := requireCompleted(tc.msg)
		if (err != nil) != tc.wantErr {
			t.Errorf("claude %q: err = %v, wantErr %t", tc.reason, err, tc.wantErr)
		}
		if tc.wantErr && tc.reason != "" && !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("claude %q: error = %v, want it to name the stop reason", tc.reason, err)
		}
	}

	// Neither extension: the shared no-status message.
	if err := requireCompleted(&schema.AgenticMessage{}); err == nil ||
		!strings.Contains(err.Error(), "no status") {
		t.Fatalf("no-extension err = %v, want the shared no-status message", err)
	}

	// OpenAI keeps its status check.
	if err := requireCompleted(openaiReply(openai.ResponseStatusCompleted)); err != nil {
		t.Errorf("openai completed err = %v, want nil", err)
	}
	if err := requireCompleted(openaiReply(openai.ResponseStatusIncomplete)); err == nil {
		t.Error("openai incomplete err = nil, want failure")
	}

	// The tool-less answer gate: end_turn settles; a tool request
	// cannot, whoever carries it.
	if err := requireCompletedAnswer(claudeReply("end_turn")); err != nil {
		t.Errorf("answer gate end_turn err = %v, want nil", err)
	}
	if err := requireCompletedAnswer(callReply); err == nil {
		t.Error("answer gate tool_use err = nil, want failure")
	}
	if err := requireCompletedAnswer(openaiReply(openai.ResponseStatusCompleted)); err != nil {
		t.Errorf("answer gate openai completed err = %v, want nil", err)
	}
}

// The bridge follows the resolved protocol; a blank key is a supported
// keyless state for both, and the Anthropic output cap falls back to
// the request limit (pinned on the wire by the bridge test).
func TestCreateModelProtocolAndKeyless(t *testing.T) {
	ctx := context.Background()
	for _, protocol := range []apitypes.ProviderProtocol{
		apitypes.ProviderProtocolOpenAIResponses,
		apitypes.ProviderProtocolAnthropic,
	} {
		if _, err := createModel(ctx, backend.ResolvedModel{
			BaseURL: "https://api.example.com/v1", Model: "m",
			ProviderProtocol: protocol, APIKey: "",
		}); err != nil {
			t.Errorf("%s keyless construction: %v", protocol, err)
		}
		if _, err := createModel(ctx, backend.ResolvedModel{
			BaseURL: "https://api.example.com/v1", Model: "m",
			ProviderProtocol: protocol, MaxOutputTokens: 0,
		}); err != nil {
			t.Errorf("%s zero output cap construction: %v", protocol, err)
		}
	}
	if _, err := createModel(ctx, backend.ResolvedModel{
		BaseURL: "https://api.example.com", Model: "claude",
		ProviderProtocol: apitypes.ProviderProtocolAnthropic,
		MaxOutputTokens:  64000,
	}); err != nil {
		t.Errorf("anthropic set output cap construction: %v", err)
	}
}
