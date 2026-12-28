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
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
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
var windowFields = [...]string{"context_length", "max_context_length", "max_model_len", "context_window"}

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
		return nil, listingError(apitypes.ProviderProtocolOpenAIResponses, baseURL, err)
	}
	if len(page.Data) == 0 {
		// The provider answered — with an error, over HTTP 200. The
		// status is the answer's, not a transport failure's, so a
		// caller can tell the two apart.
		if err := errorListing(rawFields(page.JSON.ExtraFields)); err != nil {
			return nil, err
		}
		if field, ok := page.JSON.ExtraFields["models"]; ok && field.Raw() != "" && field.Raw() != "null" {
			models := alternateListing(field.Raw())
			sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
			return models, nil
		}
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
	if len(page.Data) == 0 {
		if err := errorListing(rawFields(page.JSON.ExtraFields)); err != nil {
			return nil, err
		}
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

// alternateListing reads the model lists OpenAI-compatible endpoints
// answer beside data[]: models[] of objects (the id is the first
// non-empty of id, slug, name and model) or of strings. An entry with no
// id is skipped; a stated context window rides the entry.
func alternateListing(raw string) []modelInfo {
	var objects []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &objects); err == nil {
		models := make([]modelInfo, 0, len(objects))
		for _, object := range objects {
			id := ""
			for _, key := range [...]string{"id", "slug", "name", "model"} {
				if value, ok := object[key]; ok {
					var s string
					if json.Unmarshal(value, &s) == nil && s != "" {
						id = s
						break
					}
				}
			}
			if id == "" {
				continue
			}
			raws := make(map[string]string, len(object))
			for name, value := range object {
				raws[name] = string(value)
			}
			models = append(models, modelInfo{ID: id, Window: smallestWindow(raws)})
		}
		return models
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err == nil {
		models := make([]modelInfo, 0, len(ids))
		for _, id := range ids {
			if id != "" {
				models = append(models, modelInfo{ID: id})
			}
		}
		return models
	}
	return nil
}

// errorBody reports a 2xx body that carries an error instead of a model
// list: an error object or string, a detail, or success:false with a
// msg or code. The message is capped at 200 bytes.
func errorBody(raws map[string]string) (string, bool) {
	raw := func(name string) string {
		value := raws[name]
		if value == "" || value == "null" {
			return ""
		}
		return value
	}
	if value := raw("error"); value != "" {
		var object struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(value), &object); err == nil && object.Message != "" {
			return truncateMessage(object.Message), true
		}
		return truncateMessage(unquote(value)), true
	}
	if value := raw("detail"); value != "" {
		return truncateMessage(unquote(value)), true
	}
	if raw("success") == "false" {
		if msg := raw("msg"); msg != "" {
			return truncateMessage(unquote(msg)), true
		}
		if code := raw("code"); code != "" {
			return truncateMessage("code " + unquote(code)), true
		}
	}
	return "", false
}

// errorListing reports a 2xx answer whose body is an error instead of a
// model list: an empty page is then a rejection, not "no models".
func errorListing(raws map[string]string) error {
	if msg, ok := errorBody(raws); ok {
		return &listingStatusError{status: http.StatusOK,
			msg: fmt.Sprintf("provider answered with an error instead of a model list: %s", msg)}
	}
	return nil
}

// unquote strips JSON string quotes from raw when it is a JSON string;
// any other JSON value is returned trimmed.
func unquote(raw string) string {
	var s string
	if err := json.Unmarshal([]byte(raw), &s); err == nil {
		return s
	}
	return strings.TrimSpace(raw)
}

// truncateMessage caps an error message at 200 bytes without splitting a
// UTF-8 rune.
func truncateMessage(msg string) string {
	if len(msg) > 200 {
		return strings.ToValidUTF8(msg[:200], "")
	}
	return msg
}

// listingStatusError is a listing failure the provider answered with an
// HTTP status.
type listingStatusError struct {
	status int
	msg    string
}

func (e *listingStatusError) Error() string { return e.msg }

// listingStatus is the HTTP status a listing failure carried; 0 when
// the failure carries none (transport or unreadable payload).
func listingStatus(err error) int {
	var statusErr *listingStatusError
	if errors.As(err, &statusErr) {
		return statusErr.status
	}
	return 0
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
		return &listingStatusError{status: status, msg: fmt.Sprintf(
			"endpoint rejected the request (%d) — key missing or invalid", status)}
	case status != 0:
		return &listingStatusError{status: status, msg: fmt.Sprintf("provider returned HTTP %d", status)}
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
	return smallestWindow(rawFields(fields))
}

// rawFields keeps each undeclared response field's raw JSON, so the
// checks that read them serve both SDKs' field types.
func rawFields[F interface{ Raw() string }](fields map[string]F) map[string]string {
	raws := make(map[string]string, len(fields))
	for name, field := range fields {
		raws[name] = field.Raw()
	}
	return raws
}

// smallestWindow is the smallest positive value among the window
// aliases in raws; 0 when none states one.
func smallestWindow(raws map[string]string) int {
	smallest := 0
	for _, name := range windowFields {
		raw, ok := raws[name]
		if !ok || raw == "" {
			continue
		}
		var tokens float64
		if err := json.Unmarshal([]byte(raw), &tokens); err != nil || tokens <= 0 ||
			tokens > apitypes.MaxModelContextWindow {
			continue
		}
		if window := int(tokens); smallest == 0 || window < smallest {
			smallest = window
		}
	}
	return smallest
}

// resolveModels returns a provider's system models, where they came
// from, and the live listing's error: the live listing (cached briefly,
// sorted by id) when it served any; otherwise the models.dev catalog
// matched by base URL when the listing was empty or its route absent
// (404/405) and the catalog knows the base. A rejected key — 401/403
// or an error body — or any other failure never falls back. A nil
// catalog matches nothing.
func resolveModels(ctx context.Context, baseURL, apiKey string, protocol apitypes.ProviderProtocol, catalog *modelcatalog.Catalog) ([]modelInfo, apitypes.ModelSource, error) {
	models, err := resolvedModels(ctx, baseURL, apiKey, protocol)
	if len(models) > 0 {
		return models, apitypes.ModelSourceLive, nil
	}
	if err != nil {
		if st := listingStatus(err); st != http.StatusNotFound && st != http.StatusMethodNotAllowed {
			return nil, apitypes.ModelSourceNone, err
		}
	}
	provider, ok := catalog.Provider(baseURL)
	if !ok && protocol == apitypes.ProviderProtocolAnthropic {
		// NormalizeBaseURL strips /v1 from an Anthropic base; the
		// catalog's anthropic-shaped apis keep it.
		provider, ok = catalog.Provider(strings.TrimSuffix(baseURL, "/") + "/v1")
	}
	if !ok {
		return nil, apitypes.ModelSourceNone, err
	}
	out := make([]modelInfo, len(provider.Models))
	for i, id := range provider.Models {
		out[i] = modelInfo{ID: id}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, apitypes.ModelSourceCatalog, err
}

// systemModelsWithSource is the read paths' view: the models and where
// they came from, never the live error.
func systemModelsWithSource(ctx context.Context, baseURL, apiKey string, protocol apitypes.ProviderProtocol, catalog *modelcatalog.Catalog) ([]modelInfo, apitypes.ModelSource) {
	models, source, _ := resolveModels(ctx, baseURL, apiKey, protocol, catalog)
	return models, source
}

// ListingLimits answers the limits a provider's live listing stated:
// context windows and output caps, one entry per model that named a
// capacity — the resolver's last tier. Rides the same brief cache as
// the read paths; a fetch failure answers empty maps. The catalog
// fallback is not consulted: the catalog is already an earlier tier.
func ListingLimits(ctx context.Context, baseURL, apiKey string, protocol apitypes.ProviderProtocol) (windows, outputs map[string]int) {
	models, _ := resolvedModels(ctx, baseURL, apiKey, protocol)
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
