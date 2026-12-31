package agent

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/shared"
	"github.com/openai/openai-go/v3"
)

// The stored shapes of a provider's rejection of an over-window
// request, matched exactly. A provider answering in another shape is
// not classified; the live over-window check reports it.
var (
	// openAIOverflowCodes are Responses error codes: OpenAI's
	// documented code, which z.ai reuses.
	openAIOverflowCodes = [...]string{"context_length_exceeded"}
	// anthropicOverflowMessagePrefixes start the canonical Messages
	// message.
	anthropicOverflowMessagePrefixes = [...]string{"prompt is too long"}
	// anthropicOverflowCodes are Messages error codes read as strings:
	// z.ai's Anthropic-compatible endpoint.
	anthropicOverflowCodes = [...]string{"1261"}
)

// IsContextOverflow reports whether a model call failed because the
// request exceeded the model's context window (rather than for any
// other reason — a bad key, an outage). It reads the SDK-typed error
// through the chain, never the flattened text: an OpenAI error by its
// code; an Anthropic error by its status, its type and the raw body
// behind it, where the message starts with a stored prefix or the code
// is a stored string.
func IsContextOverflow(err error) bool {
	var openAIErr *openai.Error
	if errors.As(err, &openAIErr) && slices.Contains(openAIOverflowCodes[:], openAIErr.Code) {
		return true
	}
	var anthropicErr *anthropic.Error
	return errors.As(err, &anthropicErr) &&
		anthropicErr.StatusCode == http.StatusBadRequest &&
		anthropicErr.Type() == shared.ErrorTypeInvalidRequestError &&
		anthropicBodyOverflows(anthropicErr.RawJSON())
}

// anthropicBodyOverflows reads the stored markers out of a Messages
// error body. A body that does not decode is not a stored shape; a
// numeric or absent code is not a string and never matches.
func anthropicBodyOverflows(raw string) bool {
	var body struct {
		Error struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(raw), &body) != nil {
		return false
	}
	for _, prefix := range anthropicOverflowMessagePrefixes {
		if strings.HasPrefix(body.Error.Message, prefix) {
			return true
		}
	}
	code, isString := body.Error.Code.(string)
	return isString && slices.Contains(anthropicOverflowCodes[:], code)
}
