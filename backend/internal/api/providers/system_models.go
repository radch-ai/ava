// System-model resolution: a provider connection's live model list
// over the protocol's models endpoint (keyed and keyless alike), a
// short cache, the limits each entry reports, and the save-time probe.
// OpenAI-compatible providers speak GET /models; Anthropic-compatible
// providers speak GET /v1/models. Both go through the same SDKs the
// run bridges use. System models are never stored as rows, and a
// listing's stated limits are never persisted — the resolver reads
// them live.
package providers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	anthropicoption "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/openai/openai-go/v3"
	openaioption "github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/respjson"

	"github.com/radch-ai/ava/backend/apitypes"
)

// modelInfo is one model the endpoint listed: its id and the limits it
// stated (0 = the listing said nothing about that limit).
type modelInfo struct {
	ID     string
	Window int
	Output int
}

// modelCacheEntry is one cached fetch: the listing on success, the
// failure itself on error — an entry with err set is a miss that
// expires fast.
type modelCacheEntry struct {
	models  []modelInfo
	err     error
	fetched time.Time
}

var (
	modelCacheMu sync.Mutex
	modelCache   = map[string]modelCacheEntry{}
)

// Bounds one listing fetch: a provider answers its models route with a
// few hundred small objects, so the cap is generous against a hostile
// body while staying far below a memory risk.
const (
	modelsFetchTimeout = 10 * time.Second
	maxModelsBodyBytes = 8 << 20
)

// listingClient gives both SDKs the same bound: one
// timeout for the fetch, a hard cap on the response body, and no
// redirect following — a redirected request would carry the provider
// key to whatever host the answer names, and the probe validates the
// connection the operator entered, not a second one.
var listingClient = &http.Client{
	Timeout:   modelsFetchTimeout,
	Transport: limitTransport{base: http.DefaultTransport},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type limitTransport struct{ base http.RoundTripper }

func (t limitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = cappedBody{Reader: io.LimitReader(resp.Body, maxModelsBodyBytes), Closer: resp.Body}
	return resp, nil
}

type cappedBody struct {
	io.Reader
	io.Closer
}

// resolvedModels returns the live model list, cached for a short
// window so selector, expand, and save-time probes don't re-hit the
// provider; a failed fetch is cached briefly too, so an unreachable
// endpoint cannot stall every resolution with a full-length timeout.
// The cache key carries the protocol (the same URL means different
// routes), the base URL, and a digest of the provider key — never the
// key itself, and a rotated key hashes differently so its stale entry
// just expires.
func resolvedModels(ctx context.Context, baseURL, apiKey string, protocol apitypes.ProviderProtocol) ([]modelInfo, error) {
	const (
		cacheTTL     = 5 * time.Minute
		cacheFailTTL = 30 * time.Second
	)
	key := string(protocol) + "\x00" + baseURL + "\x00" + keyDigest(apiKey)

	modelCacheMu.Lock()
	entry, fresh := modelCache[key]
	modelCacheMu.Unlock()
	if fresh {
		if entry.err != nil && time.Since(entry.fetched) < cacheFailTTL {
			return nil, entry.err
		}
		if entry.err == nil && time.Since(entry.fetched) < cacheTTL {
			return entry.models, nil
		}
	}

	models, err := listModels(ctx, baseURL, apiKey, protocol)
	if err != nil {
		modelCacheMu.Lock()
		modelCache[key] = modelCacheEntry{err: err, fetched: time.Now()}
		modelCacheMu.Unlock()
		return nil, err
	}
	modelCacheMu.Lock()
	modelCache[key] = modelCacheEntry{models: models, fetched: time.Now()}
	modelCacheMu.Unlock()
	return models, nil
}

// keyDigest folds the provider key into eight hex bytes.
func keyDigest(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:8])
}

// evictModelCache drops the cached listings for one protocol and base
// URL: a deleted provider leaves no cached copy behind.
func evictModelCache(protocol apitypes.ProviderProtocol, baseURL string) {
	prefix := string(protocol) + "\x00" + baseURL + "\x00"
	modelCacheMu.Lock()
	for key := range modelCache {
		if strings.HasPrefix(key, prefix) {
			delete(modelCache, key)
		}
	}
	modelCacheMu.Unlock()
}

// windowFields are the aliases OpenAI-compatible endpoints use for a
// model's context window. A listing that states several is taken at
// its smallest: the request must fit the tightest stated bound.
var windowFields = [...]string{"context_length", "max_context_length", "max_model_len"}

// listModels lists the provider's models over its protocol's endpoint;
// failures map to the connection-check reasons (rejection vs anything
// else the provider said vs unreachable). Each entry carries the limits
// the listing stated, when it stated them.
func listModels(ctx context.Context, baseURL, apiKey string, protocol apitypes.ProviderProtocol) ([]modelInfo, error) {
	if protocol == apitypes.ProviderProtocolAnthropic {
		return listAnthropicModels(ctx, baseURL, apiKey)
	}
	return listOpenAIModels(ctx, baseURL, apiKey)
}

// listOpenAIModels uses the OpenAI SDK's model service — the same
// module and resolved version the Responses bridge builds on. The
// client's single timeout is the whole fetch bound, so the SDK's own
// retries are off: a retried 429 or 5xx would outlive it.
func listOpenAIModels(ctx context.Context, baseURL, apiKey string) ([]modelInfo, error) {
	opts := []openaioption.RequestOption{
		openaioption.WithBaseURL(strings.TrimSuffix(baseURL, "/")),
		openaioption.WithHTTPClient(listingClient),
		openaioption.WithMaxRetries(0),
	}
	// A blank key adds no option: the service reads no environment
	// credential, so no bearer header rides the request.
	if apiKey != "" {
		opts = append(opts, openaioption.WithAPIKey(apiKey))
	}
	service := openai.NewModelService(opts...)
	page, err := service.List(ctx)
	if err != nil {
		return nil, listingError(apitypes.ProviderProtocolOpenAI, baseURL, err)
	}
	models := make([]modelInfo, 0, len(page.Data))
	for _, entry := range page.Data {
		if entry.ID == "" {
			continue
		}
		models = append(models, modelInfo{
			ID:     entry.ID,
			Window: reportedWindow(entry.JSON.ExtraFields),
		})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models, nil
}

// listAnthropicModels uses the Anthropic SDK's model service — the
// same module and resolved version the Messages bridge builds on. The
// endpoint reports the input context window and the output cap on the
// same entry; each is missing independently. Retries are off for the
// same fetch-bound reason as the OpenAI path.
func listAnthropicModels(ctx context.Context, baseURL, apiKey string) ([]modelInfo, error) {
	opts := []anthropicoption.RequestOption{
		anthropicoption.WithBaseURL(strings.TrimSuffix(baseURL, "/")),
		anthropicoption.WithHTTPClient(listingClient),
		anthropicoption.WithMaxRetries(0),
	}
	if apiKey != "" {
		opts = append(opts, anthropicoption.WithAPIKey(apiKey))
	}
	service := anthropic.NewModelService(opts...)
	// The API's default page is 20 entries; ask for the largest page it
	// serves so a provider's whole list arrives in one attempt.
	page, err := service.List(ctx, anthropic.ModelListParams{Limit: param.NewOpt(int64(1000))})
	if err != nil {
		return nil, listingError(apitypes.ProviderProtocolAnthropic, baseURL, err)
	}
	models := make([]modelInfo, 0, len(page.Data))
	for _, entry := range page.Data {
		if entry.ID == "" {
			continue
		}
		models = append(models, modelInfo{
			ID:     entry.ID,
			Window: positiveLimit(entry.MaxInputTokens),
			Output: positiveLimit(entry.MaxTokens),
		})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models, nil
}

// positiveLimit maps a listing's numeric limit to a usable token count;
// absent, zero, or absurd values mean "not reported".
func positiveLimit(value int64) int {
	if value <= 0 || value > apitypes.MaxModelContextWindow {
		return 0
	}
	return int(value)
}

// listingError maps an SDK listing failure to the connection-check
// reasons: rejection, anything else the provider said, unreachable, or
// an unreadable payload.
func listingError(protocol apitypes.ProviderProtocol, baseURL string, err error) error {
	status := 0
	switch protocol {
	case apitypes.ProviderProtocolAnthropic:
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			status = apiErr.StatusCode
		}
	default:
		var apiErr *openai.Error
		if errors.As(err, &apiErr) {
			status = apiErr.StatusCode
		}
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf(
			"endpoint rejected the request (%d) — key missing or invalid", status)
	case status != 0:
		return fmt.Errorf("provider returned HTTP %d", status)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		// url.Error prints its URL, userinfo included; its cause does not.
		return fmt.Errorf("could not reach %s: %w", redactedURL(baseURL), urlErr.Err)
	}
	return fmt.Errorf("could not read the model list from %s: %w", redactedURL(baseURL), err)
}

// redactedURL strips userinfo from a URL before it reaches an error
// line or an HTTP response body.
func redactedURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = nil
	return u.String()
}

// reportedWindow is the entry's stated context window: the smallest
// positive value among the aliases, 0 when the listing stated none.
// The SDK keeps undeclared response fields in ExtraFields with their
// raw JSON but marks them invalid (they carry no typed destination), so
// the raw value is what is read; null or a string is not a number and
// therefore not a capacity.
func reportedWindow(fields map[string]respjson.Field) int {
	smallest := 0
	for _, name := range windowFields {
		field, ok := fields[name]
		if !ok || field.Raw() == "" {
			continue
		}
		var tokens float64
		if err := json.Unmarshal([]byte(field.Raw()), &tokens); err != nil || tokens <= 0 ||
			tokens > apitypes.MaxModelContextWindow {
			continue
		}
		if window := int(tokens); smallest == 0 || window < smallest {
			smallest = window
		}
	}
	return smallest
}

// systemModels returns a provider's system models: the live list,
// cached briefly. Fetch failures serve nil; read paths never surface
// the error.
func systemModels(ctx context.Context, baseURL, apiKey string, protocol apitypes.ProviderProtocol) []modelInfo {
	models, _ := resolvedModels(ctx, baseURL, apiKey, protocol)
	return models
}

// probeConnection verifies a connection: the live model list must be
// reachable and parseable. Save paths run it before writing; a
// non-nil error means the save must not happen.
func probeConnection(ctx context.Context, baseURL, apiKey string, protocol apitypes.ProviderProtocol) error {
	_, err := resolvedModels(ctx, baseURL, apiKey, protocol)
	return err
}

// ListingLimits answers the limits a provider's live listing stated:
// context windows and output caps, one entry per model that named a
// capacity — the resolver's last tier. Rides the same brief cache as
// the read paths; a fetch failure answers empty maps.
func ListingLimits(ctx context.Context, baseURL, apiKey string, protocol apitypes.ProviderProtocol) (windows, outputs map[string]int) {
	models := systemModels(ctx, baseURL, apiKey, protocol)
	return reportedWindows(models), reportedOutputs(models)
}

// reportedWindows is the window map a listing stated: one entry per
// model that named a capacity.
func reportedWindows(models []modelInfo) map[string]int {
	reported := make(map[string]int, len(models))
	for _, model := range models {
		if model.Window > 0 {
			reported[model.ID] = model.Window
		}
	}
	return reported
}

// reportedOutputs is the output-cap map a listing stated: one entry
// per model that named a capacity.
func reportedOutputs(models []modelInfo) map[string]int {
	reported := make(map[string]int, len(models))
	for _, model := range models {
		if model.Output > 0 {
			reported[model.ID] = model.Output
		}
	}
	return reported
}

// systemModelIDs is the listing's ids in sorted order — the selector
// and the settings expand speak in ids.
func systemModelIDs(models []modelInfo) []string {
	ids := make([]string, len(models))
	for i, model := range models {
		ids[i] = model.ID
	}
	return ids
}
