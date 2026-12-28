package providers

// Base-URL normalization: the stored value is the SDK base, so the
// operation suffix strips, proxy prefixes survive, and /v1 is never
// guessed for custom hosts.

import (
	"testing"

	"github.com/radch-ai/ava/backend/apitypes"
)

func TestNormalizeBaseURL(t *testing.T) {
	openai := apitypes.ProviderProtocolOpenAIResponses
	anthropic := apitypes.ProviderProtocolAnthropic
	cases := []struct {
		protocol apitypes.ProviderProtocol
		raw      string
		want     string
	}{
		// OpenAI-compatible: the SDK appends models or responses.
		{openai, "https://api.openai.com", "https://api.openai.com/v1"},
		{openai, "https://api.openai.com/", "https://api.openai.com/v1"},
		{openai, "https://api.openai.com/v1", "https://api.openai.com/v1"},
		{openai, "https://api.openai.com/v1/", "https://api.openai.com/v1"},
		{openai, "https://api.openai.com/v1/models", "https://api.openai.com/v1"},
		{openai, "https://api.openai.com/v1/responses", "https://api.openai.com/v1"},
		{openai, "https://proxy.example/openai/v1/models", "https://proxy.example/openai/v1"},
		{openai, "https://custom.example", "https://custom.example"},
		{openai, "https://custom.example/llm", "https://custom.example/llm"},
		{openai, "http://127.0.0.1:8080/v1/", "http://127.0.0.1:8080/v1"},

		// Anthropic-compatible: the SDK appends v1/models or
		// v1/messages, so the supplied /v1 is suffix, not base.
		{anthropic, "https://api.anthropic.com", "https://api.anthropic.com"},
		{anthropic, "https://api.anthropic.com/v1", "https://api.anthropic.com"},
		{anthropic, "https://api.anthropic.com/v1/models", "https://api.anthropic.com"},
		{anthropic, "https://api.anthropic.com/v1/messages", "https://api.anthropic.com"},
		{anthropic, "https://proxy.example/claude/v1/messages", "https://proxy.example/claude"},
		{anthropic, "https://proxy.example/claude/v1/models", "https://proxy.example/claude"},
		{anthropic, "https://proxy.example/claude/v1", "https://proxy.example/claude"},
		// A terminal /models without /v1 is not an Anthropic
		// operation suffix: the probe must judge it as typed.
		{anthropic, "https://x.example/models", "https://x.example/models"},
	}
	for _, tc := range cases {
		if got := NormalizeBaseURL(tc.protocol, tc.raw); got != tc.want {
			t.Errorf("%s %q = %q, want %q", tc.protocol, tc.raw, got, tc.want)
		}
	}
}
