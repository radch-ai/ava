// Save-time prompt probe: one minimal request to the provider's model
// endpoint with a chosen model, through the same bounded HTTP client the
// listing uses. Nothing is stored.
package providers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	anthropicoption "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/openai/openai-go/v3"
	openaioption "github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"

	"github.com/radch-ai/ava/backend/apitypes"
)

// probePrompt sends one minimal prompt to the provider's model endpoint
// with model and reports whether key, URL and model are usable: nil on
// a 2xx answer, or on 429 (the quota is spent, which is no reason to
// refuse a save); a 2xx whose body is an error instead of a response,
// or carries nothing a response has, fails like any other rejection.
// Otherwise an error names the model, the status and the provider's
// message, or the unreachable host. It is ephemeral: no thread, journal
// or history record, and the response is discarded.
func probePrompt(ctx context.Context, baseURL, apiKey string, protocol apitypes.ProviderProtocol, model string) error {
	var (
		status   int
		msg      string
		err      error
		httpResp *http.Response
		extra    map[string]string
		answer   bool
		declared string
	)
	if protocol == apitypes.ProviderProtocolAnthropic {
		opts := []anthropicoption.RequestOption{
			anthropicoption.WithBaseURL(strings.TrimSuffix(baseURL, "/")),
			anthropicoption.WithHTTPClient(listingClient),
			anthropicoption.WithMaxRetries(0),
			anthropicoption.WithResponseInto(&httpResp),
		}
		// A blank key adds no option: the service reads no environment
		// credential, so no header rides a keyless probe.
		if apiKey != "" {
			opts = append(opts, anthropicoption.WithAPIKey(apiKey))
		}
		service := anthropic.NewMessageService(opts...)
		resp, callErr := service.New(ctx, anthropic.MessageNewParams{
			Model:     model,
			MaxTokens: 1,
			Messages: []anthropic.MessageParam{{
				Role:    anthropic.MessageParamRoleUser,
				Content: []anthropic.ContentBlockParamUnion{anthropic.NewTextBlock("ping")},
			}},
		})
		err = callErr
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			status = apiErr.StatusCode
			msg = apiErr.Error()
		}
		if err == nil {
			extra = rawFields(resp.JSON.ExtraFields)
			answer = resp.ID != "" || resp.StopReason != "" || len(resp.Content) > 0
		}
	} else {
		opts := []openaioption.RequestOption{
			openaioption.WithBaseURL(strings.TrimSuffix(baseURL, "/")),
			openaioption.WithHTTPClient(listingClient),
			openaioption.WithMaxRetries(0),
			openaioption.WithResponseInto(&httpResp),
		}
		if apiKey != "" {
			opts = append(opts, openaioption.WithAPIKey(apiKey))
		}
		service := responses.NewResponseService(opts...)
		resp, callErr := service.New(ctx, responses.ResponseNewParams{
			Model:           model,
			Input:           responses.ResponseNewParamsInputUnion{OfString: param.NewOpt("ping")},
			MaxOutputTokens: param.NewOpt(int64(16)),
		})
		err = callErr
		var apiErr *openai.Error
		if errors.As(err, &apiErr) {
			status = apiErr.StatusCode
			msg = apiErr.Message
		}
		if err == nil {
			extra = rawFields(resp.JSON.ExtraFields)
			answer = resp.ID != "" || resp.Status != "" || len(resp.Output) > 0
			if resp.Status == responses.ResponseStatusFailed || resp.Error.Message != "" || resp.Error.Code != "" {
				declared = resp.Error.Message
				if declared == "" {
					declared = string(resp.Error.Code)
				}
				if declared == "" {
					declared = "status failed"
				}
			}
		}
	}
	if err == nil {
		if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
			// Both SDKs read anything under 400 as an answer; a redirect
			// the client did not follow is not a response.
			return &probeStatusError{status: httpResp.StatusCode, model: model, msg: "redirect not followed"}
		}
		// Scrub the raw fields before errorBody cuts them: a key must not
		// be left as a fragment at the 200-byte boundary.
		for name, value := range extra {
			extra[name] = withoutKey(value, apiKey)
		}
		text, ok := errorBody(extra)
		if !ok && declared != "" {
			text, ok = truncateMessage(withoutKey(declared, apiKey)), true
		}
		if ok {
			return fmt.Errorf("model %q: provider answered with an error instead of a response: %s", model, text)
		}
		if !answer {
			return fmt.Errorf("model %q: provider answered HTTP %d without a response", model, httpResp.StatusCode)
		}
		return nil
	}
	if status == http.StatusTooManyRequests {
		return nil
	}
	if status != 0 {
		return &probeStatusError{status: status, model: model, msg: truncateMessage(withoutKey(msg, apiKey))}
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("model %q: could not reach %s: %w", model, redactedURL(baseURL), urlErr.Err)
	}
	// No HTTP status the SDK could read (for example a redirect it did
	// not follow).
	return fmt.Errorf("model %q: unreadable response from %s: %s", model, redactedURL(baseURL),
		truncateMessage(withoutKey(err.Error(), apiKey)))
}

// probeStatusError is a probe failure the provider answered with an HTTP
// status other than 2xx/429.
type probeStatusError struct {
	status int
	model  string
	msg    string
}

func (e *probeStatusError) Error() string {
	return fmt.Sprintf("model %q: provider returned HTTP %d: %s", e.model, e.status, e.msg)
}

// withoutKey drops the probe's key from upstream text before it reaches
// a response: an echoing provider must not return the sealed key.
func withoutKey(msg, apiKey string) string {
	if apiKey == "" {
		return msg
	}
	return strings.ReplaceAll(msg, apiKey, "***")
}
