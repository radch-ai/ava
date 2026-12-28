package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	agenticclaude "github.com/cloudwego/eino-ext/components/model/agenticclaude"
	agenticopenai "github.com/cloudwego/eino-ext/components/model/agenticopenai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

// anthropicFallbackMaxTokens is the output cap a Messages request
// carries when neither the catalog nor the provider listing named one.
// It is a request limit, not model metadata: context resolution never
// uses it.
const anthropicFallbackMaxTokens = 32_000

// bridgeHTTPClient sends run requests without following redirects: a
// redirected request would carry the provider key to whatever host the
// answer names, the same rule the listing client enforces. A 3xx answer
// is an error, not a response: both SDKs treat a non-error reply with no
// stream events as an empty successful answer. It carries no client
// timeout — a user stop cancels the call — but bounds the wait for
// response headers like the SDK default it replaces.
var bridgeHTTPClient = &http.Client{
	Transport: refuseRedirects{base: bridgeTransport()},
}

// bridgeTransport clones the default transport with the ten-minute
// response-header bound the Anthropic SDK's default client applies: a
// server that accepts the connection and never answers fails the call
// instead of hanging the lane.
func bridgeTransport() http.RoundTripper {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}
	clone := t.Clone()
	clone.ResponseHeaderTimeout = 10 * time.Minute
	return clone
}

// refuseRedirects turns a 3xx answer into an error naming only the
// status, so a redirect can neither be followed nor reach a bridge.
type refuseRedirects struct{ base http.RoundTripper }

func (t refuseRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("provider answered %s; redirects are refused", resp.Status)
	}
	return resp, nil
}

// ModelFactory connects a resolved endpoint to its model bridge. Nil
// selects createModel.
type ModelFactory func(ctx context.Context, cfg backend.ResolvedModel) (model.BaseModel[*schema.AgenticMessage], error)

// buildModel builds the bridge for a resolved endpoint through factory;
// a nil factory is createModel.
func buildModel(ctx context.Context, factory ModelFactory, cfg backend.ResolvedModel) (model.BaseModel[*schema.AgenticMessage], error) {
	if factory != nil {
		return factory(ctx, cfg)
	}
	return createModel(ctx, cfg)
}

// createModel connects a resolved endpoint to the native Eino bridge
// for its protocol. Ava sets the fields it resolved plus the shared
// redirect-refusing client; the SDK defaults carry the retry count and
// every other request option. Both bridges speak *schema.AgenticMessage,
// so the run loop never branches on protocol.
func createModel(ctx context.Context, cfg backend.ResolvedModel) (model.BaseModel[*schema.AgenticMessage], error) {
	if cfg.BaseURL == "" {
		return nil, errors.New("base URL cannot be empty")
	}
	if cfg.Model == "" {
		return nil, errors.New("model cannot be empty")
	}
	switch cfg.ProviderProtocol {
	case apitypes.ProviderProtocolAnthropic:
		// Thinking stays unset: the bridge drops redacted thinking blocks.
		maxTokens := cfg.MaxOutputTokens
		if maxTokens <= 0 {
			maxTokens = anthropicFallbackMaxTokens
		}
		return agenticclaude.New(ctx, &agenticclaude.Config{
			BaseURL:    cfg.BaseURL,
			APIKey:     cfg.APIKey,
			Model:      cfg.Model,
			MaxTokens:  maxTokens,
			HTTPClient: bridgeHTTPClient,
		})
	default:
		// OpenAI Responses keeps store:false and leaves include,
		// instructions, and max_output_tokens unset.
		store := false
		return agenticopenai.NewResponsesModel(ctx, &agenticopenai.ResponsesConfig{
			BaseURL:    cfg.BaseURL,
			APIKey:     cfg.APIKey,
			Model:      cfg.Model,
			Store:      &store,
			HTTPClient: bridgeHTTPClient,
		})
	}
}
