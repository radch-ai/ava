// Base-URL normalization: a provider is saved with the SDK base URL,
// not whatever operation URL the user pasted.
package providers

import (
	"net/url"
	"strings"

	"github.com/radch-ai/ava/backend/apitypes"
)

// NormalizeBaseURL maps a user-entered base or operation URL to the
// SDK base URL for its protocol: trailing slashes trimmed, a
// recognized terminal operation suffix stripped, any proxy prefix
// kept. An unrecognized shape passes through for the probe to judge —
// /v1 is never guessed for custom hosts.
//
// The SDK appends the operation path: OpenAI-compatible clients append
// models or responses (the supplied /v1 survives); Anthropic-compatible
// clients append v1/models or v1/messages (so a supplied /v1 is part of
// the suffix, not the base).
func NormalizeBaseURL(protocol apitypes.ProviderProtocol, raw string) string {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return strings.TrimRight(trimmed, "/")
	}
	path := strings.TrimRight(parsed.Path, "/")
	switch protocol {
	case apitypes.ProviderProtocolAnthropic:
		for _, suffix := range []string{"/v1/models", "/v1/messages", "/v1"} {
			if strings.HasSuffix(path, suffix) {
				path = strings.TrimSuffix(path, suffix)
				break
			}
		}
	default:
		for _, suffix := range []string{"/models", "/responses"} {
			if strings.HasSuffix(path, suffix) {
				path = strings.TrimSuffix(path, suffix)
				break
			}
		}
		// The official endpoint is the one host whose bare form is a
		// known /v1 service; custom roots serve from wherever they say.
		if path == "" && strings.EqualFold(parsed.Host, "api.openai.com") {
			path = "/v1"
		}
	}
	parsed.Path = path
	parsed.RawPath = ""
	return parsed.String()
}
