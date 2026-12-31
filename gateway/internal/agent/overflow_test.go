package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/openai/openai-go/v3"
)

// Recorded provider bodies, 2026-12-30: the two real z.ai rejections
// (request id elided) and the canonical shape of each protocol.
const (
	zaiResponsesBody        = `{"error":{"code":"context_length_exceeded","message":"Prompt exceeds max length","type":"context_length_exceeded"}}`
	openAICanonicalBody     = `{"error":{"code":"context_length_exceeded","message":"This model's maximum context length is 128000 tokens. However, your messages resulted in 130000 tokens.","param":"messages","type":"invalid_request_error"}}`
	openAIBadKeyBody        = `{"error":{"code":"invalid_api_key","message":"Incorrect API key provided.","type":"invalid_request_error"}}`
	zaiMessagesBody         = `{"type":"error","error":{"type":"invalid_request_error","code":"1261","message":"[1261][prompt is too long][1]"}}`
	anthropicTooLongBody    = `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 213097 tokens > 200000 maximum"}}`
	anthropicBadKeyBody     = `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`
	anthropicOverloadedBody = `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
)

// openAISDKError decodes a recorded Responses error body the way the
// SDK's client does (openai-go requestconfig.go:543-549): the `error`
// member into the typed error, then the status beside it.
func openAISDKError(t *testing.T, status int, body string) error {
	t.Helper()
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		t.Fatalf("decoding the recorded body failed: %v", err)
	}
	var e openai.Error
	if err := json.Unmarshal(envelope.Error, &e); err != nil {
		t.Fatalf("decoding the error member failed: %v", err)
	}
	e.StatusCode = status
	return &e
}

// anthropicSDKError decodes a recorded Messages error body — the whole
// body — the way the SDK's client does (anthropic-sdk-go
// requestconfig.go:681-685), then the status beside it. UnmarshalJSON
// fills the unexported type from the envelope and the raw body.
func anthropicSDKError(t *testing.T, status int, body string) error {
	t.Helper()
	var e anthropic.Error
	if err := json.Unmarshal([]byte(body), &e); err != nil {
		t.Fatalf("decoding the recorded body failed: %v", err)
	}
	e.StatusCode = status
	return &e
}

func TestIsContextOverflow(t *testing.T) {
	zai := openAISDKError(t, 400, zaiResponsesBody)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		// The recorded rejections.
		{"openai: z.ai responses", zai, true},
		{"openai: canonical", openAISDKError(t, 400, openAICanonicalBody), true},
		{"openai: wrapped by the bridge", fmt.Errorf("failed to create response: %w", zai), true},
		{"anthropic: z.ai messages, by code", anthropicSDKError(t, 400, zaiMessagesBody), true},
		{"anthropic: canonical, by message prefix", anthropicSDKError(t, 400, anthropicTooLongBody), true},
		// Typed errors that are not an overflow.
		{"openai: flat body, no error envelope", &openai.Error{StatusCode: 400}, false},
		{"openai: bad key", openAISDKError(t, 401, openAIBadKeyBody), false},
		{"anthropic: 401", anthropicSDKError(t, 401, anthropicBadKeyBody), false},
		{"anthropic: 529", anthropicSDKError(t, 529, anthropicOverloadedBody), false},
		{"anthropic: numeric code", anthropicSDKError(t, 400, `{"type":"error","error":{"type":"invalid_request_error","code":1261,"message":"[1261][prompt is too long][1]"}}`), false},
		{"anthropic: prefix inside the message, not at its start", anthropicSDKError(t, 400, `{"type":"error","error":{"type":"invalid_request_error","message":"request: prompt is too long"}}`), false},
		{"anthropic: overflow wording on a 500", anthropicSDKError(t, 500, anthropicTooLongBody), false},
		{"anthropic: overflow wording with another type", anthropicSDKError(t, 400, `{"type":"error","error":{"type":"api_error","message":"prompt is too long"}}`), false},
		// Nothing typed in the chain: no text matching.
		{"nil", nil, false},
		{"plain text, a former phrase", errors.New("maximum context length exceeded"), false},
		{"unreachable", errors.New("connection refused"), false},
	} {
		// Names only: a typed error built without a request panics in
		// its Error() (nil Request/Response), so it is never formatted.
		if got := IsContextOverflow(tc.err); got != tc.want {
			t.Errorf("%s: IsContextOverflow = %t, want %t", tc.name, got, tc.want)
		}
	}
}
