package providers

// System-model resolution: the live model list over the provider's
// OpenAI-compatible /models endpoint (keyed and keyless alike), a short
// cache, the capacity each entry reports, and the save-time probe. The
// provider speaks the OpenAI /models shape.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openai/openai-go/v3/packages/respjson"

	"github.com/radch-ai/ava/backend/apitypes"
)

// keyedOpenAI is the fixture a keyed OpenAI-compatible provider uses
// here: key k-1 gets the live list; anything else gets a 401. Live ids
// are deliberately unsorted to pin the sort. It returns the base URL
// (ending in /v1) and the server's request recording.
func keyedOpenAI(t *testing.T) (baseURL string, requests *[]string) {
	t.Helper()
	base, requests := probeServer(t, probeServerOpts{key: "k-1", listing: `{"data":[{"id":"live-z"},{"id":"live-a"}]}`})
	return base + "/v1", requests
}

// keylessOpenAI is a no-auth OpenAI-compatible fixture — the shape of
// local servers (Ollama, LM Studio, vLLM). It returns the base URL
// (ending in /v1) and the server's request recording.
func keylessOpenAI(t *testing.T) (baseURL string, requests *[]string) {
	t.Helper()
	base, requests := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"local-m2"},{"id":"local-m1"}]}`})
	return base + "/v1", requests
}

// anthropicFixture is a Messages fixture answering listing, demanding
// key through x-api-key when non-empty. The base is the server root (the
// SDK appends /v1/models and /v1/messages); the caller writes the raw
// listing, so each entry carries its own max_input_tokens and max_tokens.
func anthropicFixture(t *testing.T, key, listing string) (baseURL string, requests *[]string) {
	t.Helper()
	return probeServer(t, probeServerOpts{key: key, listing: listing})
}

// modelIDs projects a listing to its ids, for id-level pins.
func modelIDs(models []modelInfo) []string { return systemModelIDs(models) }

// Keyed: live fetch wins, sorted, and the bearer key is sent.
func TestSystemModelsLiveFetch(t *testing.T) {
	base, requests := keyedOpenAI(t)

	models, _ := systemModelsWithSource(t.Context(), base, "k-1", apitypes.ProviderProtocolOpenAIResponses, nil)
	if got := modelIDs(models); len(got) != 2 || got[0] != "live-a" || got[1] != "live-z" {
		t.Errorf("systemModels = %v, want [live-a live-z]", got)
	}
	if n := len(*requests); n != 1 {
		t.Errorf("recorded requests = %d, want 1", n)
	}
}

// Keyless: a no-auth endpoint still serves its live list, and no
// credential rides the request — neither an empty bearer nor an
// ambient OPENAI_API_KEY from the server env.
func TestSystemModelsKeylessSendsNoCredential(t *testing.T) {
	base, requests := keylessOpenAI(t)
	t.Setenv("OPENAI_API_KEY", "leaked-env-key")

	models, _ := systemModelsWithSource(t.Context(), base, "", apitypes.ProviderProtocolOpenAIResponses, nil)
	if got := modelIDs(models); len(got) != 2 || got[0] != "local-m1" || got[1] != "local-m2" {
		t.Errorf("systemModels keyless = %v, want [local-m1 local-m2]", got)
	}

	// auth=no is recorded only when the request carried neither an
	// Authorization nor an x-api-key header.
	if got := (*requests)[0]; got != "GET /v1/models auth=no" {
		t.Errorf("listing request = %q, want GET /v1/models auth=no", got)
	}
}

// Keyless against an auth-required endpoint: nil — reads never
// surface the error.
func TestSystemModelsKeylessRejectedEmpty(t *testing.T) {
	base, _ := keyedOpenAI(t)
	if got, _ := systemModelsWithSource(t.Context(), base, "", apitypes.ProviderProtocolOpenAIResponses, nil); got != nil {
		t.Errorf("systemModels keyless-rejected = %v, want nil", got)
	}
}

// Keyed but the provider rejects the key: nil — reads never surface
// the error.
func TestSystemModelsFetchFailureEmpty(t *testing.T) {
	base, _ := keyedOpenAI(t)
	if got, _ := systemModelsWithSource(t.Context(), base, "wrong", apitypes.ProviderProtocolOpenAIResponses, nil); got != nil {
		t.Errorf("systemModels fetch failure = %v, want nil", got)
	}
}

// A successful fetch is cached: a second resolve doesn't hit the
// server.
func TestSystemModelsCached(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})

	_, _ = systemModelsWithSource(t.Context(), base+"/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, nil)
	_, _ = systemModelsWithSource(t.Context(), base+"/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, nil)
	if n := len(*requests); n != 1 {
		t.Errorf("recorded requests = %d, want 1 (second resolve cached)", n)
	}
}

// The listing's capacity aliases are read as numbers, and a listing
// that states several is taken at its smallest — the request must fit
// the tightest stated bound.
func TestSystemModelsReportedWindow(t *testing.T) {
	entry := func(fields map[string]any) map[string]respjson.Field {
		t.Helper()
		raw := make(map[string]respjson.Field, len(fields))
		for key, value := range fields {
			encoded, err := json.Marshal(value)
			if err != nil {
				t.Fatalf("encode %s: %v", key, err)
			}
			raw[key] = respjson.NewField(string(encoded))
		}
		return raw
	}
	cases := []struct {
		name   string
		fields map[string]any
		want   int
	}{
		{"context_length", map[string]any{"context_length": 128000}, 128000},
		{"max_context_length", map[string]any{"max_context_length": 200000}, 200000},
		{"max_model_len", map[string]any{"max_model_len": 8192}, 8192},
		{"context_window", map[string]any{"context_window": 262144}, 262144},
		{"smallest wins", map[string]any{"context_length": 128000, "max_model_len": 8192}, 8192},
		{"absent", map[string]any{}, 0},
		{"null", map[string]any{"context_length": nil}, 0},
		{"string is not a count", map[string]any{"context_length": "128000"}, 0},
		{"zero and negative", map[string]any{"context_length": 0, "max_model_len": -1}, 0},
		// max_input_tokens is prompt capacity on other endpoints, not
		// the model's window: it is never read.
		{"max_input_tokens ignored", map[string]any{"max_input_tokens": 4096}, 0},
	}
	for _, tc := range cases {
		if got := reportedWindow(entry(tc.fields)); got != tc.want {
			t.Errorf("%s: reportedWindow = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestTruncateMessageKeepsRunesWhole(t *testing.T) {
	if got := truncateMessage("short"); got != "short" {
		t.Errorf("short message = %q, want unchanged", got)
	}
	// 100 three-byte runes are 300 bytes: the cut lands inside a rune.
	if got := truncateMessage(strings.Repeat("错", 100)); got != strings.Repeat("错", 66) {
		t.Errorf("long message = %q (%d bytes), want 66 whole runes", got, len(got))
	}
}

// A listing that names no capacity yields zero windows — the ids still
// serve selectors.
func TestSystemModelsBareListingHasNoWindows(t *testing.T) {
	base, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"bare-1"},{"id":"bare-2"}]}`})

	models, _ := systemModelsWithSource(t.Context(), base+"/v1", "", apitypes.ProviderProtocolOpenAIResponses, nil)
	if got := modelIDs(models); len(got) != 2 {
		t.Fatalf("systemModels = %v, want two ids", got)
	}
	if windows := reportedWindows(models); len(windows) != 0 {
		t.Errorf("reported windows = %v, want none", windows)
	}
}

// The listing cache never keeps key material in its map keys: the
// provider secret rides a digest, so the cache index carries no
// spelling of the key in process memory.
func TestModelCacheKeysCarryNoSecret(t *testing.T) {
	base, _ := keylessOpenAI(t)
	if _, err := resolvedModels(t.Context(), base, "sk-livetest-secret-123", apitypes.ProviderProtocolOpenAIResponses); err != nil {
		t.Fatalf("resolvedModels: %v", err)
	}
	modelCacheMu.Lock()
	defer modelCacheMu.Unlock()
	for key := range modelCache {
		if strings.Contains(key, "sk-livetest-secret-123") {
			t.Fatalf("cache key %q carries the secret verbatim", key)
		}
	}
}

// An Anthropic listing supplies both limits from the same page, each
// missing independently of the other.
func TestSystemModelsAnthropicLimits(t *testing.T) {
	base, _ := anthropicFixture(t, "", `{"data":[`+
		`{"id":"claude-both","max_input_tokens":200000,"max_tokens":64000},`+
		`{"id":"claude-context-only","max_input_tokens":100000,"max_tokens":null},`+
		`{"id":"claude-output-only","max_input_tokens":null,"max_tokens":32000}`+
		`],"has_more":false}`)
	windows, outputs := ListingLimits(t.Context(), base, "",
		apitypes.ProviderProtocolAnthropic)
	if got := windows["claude-both"]; got != 200000 {
		t.Errorf("context for claude-both = %d, want 200000", got)
	}
	if got := outputs["claude-both"]; got != 64000 {
		t.Errorf("output for claude-both = %d, want 64000", got)
	}
	if got := windows["claude-context-only"]; got != 100000 {
		t.Errorf("context for claude-context-only = %d, want 100000", got)
	}
	if _, ok := outputs["claude-context-only"]; ok {
		t.Errorf("output for claude-context-only present, want missing (null)")
	}
	if got := outputs["claude-output-only"]; got != 32000 {
		t.Errorf("output for claude-output-only = %d, want 32000", got)
	}
	if _, ok := windows["claude-output-only"]; ok {
		t.Errorf("context for claude-output-only present, want missing (null)")
	}
}

// The Anthropic listing asks for the API's largest page: the default
// page of 20 would silently drop the rest of a provider's models.
func TestSystemModelsAnthropicListingAsksForOneFullPage(t *testing.T) {
	entries := make([]string, 0, 25)
	for i := range 25 {
		entries = append(entries, fmt.Sprintf(
			`{"id":"claude-%02d","max_input_tokens":200000,"max_tokens":null}`, i))
	}
	base, requests := anthropicFixture(t, "", `{"data":[`+strings.Join(entries, ",")+`],"has_more":false}`)
	got, _ := systemModelsWithSource(t.Context(), base, "", apitypes.ProviderProtocolAnthropic, nil)
	if len(got) != 25 {
		t.Fatalf("listing returned %d models, want 25", len(got))
	}
	reqs := *requests
	if len(reqs) != 1 {
		t.Fatalf("listing made %d requests, want 1", len(reqs))
	}
	if !strings.HasPrefix(reqs[0], "GET /v1/models?limit=1000 ") {
		t.Errorf("listing request = %q, want GET /v1/models?limit=1000", reqs[0])
	}
}

// Keyless Anthropic listing sends no credential and no ambient env
// key: the model service reads no environment variables.
func TestSystemModelsAnthropicKeylessSendsNoCredential(t *testing.T) {
	base, requests := anthropicFixture(t, "",
		`{"data":[{"id":"claude-x","max_input_tokens":200000,"max_tokens":32000}],"has_more":false}`)
	t.Setenv("ANTHROPIC_API_KEY", "leaked-env-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "leaked-auth-token")

	models, _ := systemModelsWithSource(t.Context(), base, "",
		apitypes.ProviderProtocolAnthropic, nil)
	if got := modelIDs(models); len(got) != 1 || got[0] != "claude-x" {
		t.Fatalf("systemModels = %v, want [claude-x]", got)
	}
	// auth=no is recorded only when the request carried neither an
	// x-api-key nor an Authorization header.
	if got := (*requests)[0]; got != "GET /v1/models?limit=1000 auth=no" {
		t.Errorf("keyless credentials sent: %s, want GET /v1/models?limit=1000 auth=no", got)
	}
}

// A failed listing fetch is cached briefly: read paths and the
// resolver's live tier do not re-hit a failing endpoint on every call.
// The failure expires fast, so recovery costs one retry.
func TestSystemModelsCachesFetchFailures(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	if _, err := resolvedModels(t.Context(), srv.URL, "", apitypes.ProviderProtocolOpenAIResponses); err == nil {
		t.Fatalf("first fetch against a failing endpoint = nil error, want failure")
	}
	// The single fetch bound admits exactly one attempt: the SDK's
	// native retries are off, or a 429/5xx would outlive the timeout.
	attempts := hits.Load()
	if attempts != 1 {
		t.Fatalf("fetch attempts = %d, want 1 (no SDK retries inside the fetch bound)", attempts)
	}
	if _, err := resolvedModels(t.Context(), srv.URL, "", apitypes.ProviderProtocolOpenAIResponses); err == nil {
		t.Fatalf("second fetch = nil error, want the cached failure")
	}
	if got := hits.Load(); got != attempts {
		t.Fatalf("endpoint hits = %d after a cached failure, want %d — no new traffic", got, attempts)
	}
}

// A listing its caller canceled — a browser that navigated away
// mid-refresh — must not blank the provider's models for other readers.
func TestSystemModelsCanceledFetchIsNotCached(t *testing.T) {
	var hits atomic.Int32
	arrived := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(arrived)
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"data":[{"id":"m-1"}]}`)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(t.Context())
	canceled := make(chan error, 1)
	go func() {
		_, err := resolvedModels(ctx, srv.URL, "", apitypes.ProviderProtocolOpenAIResponses)
		canceled <- err
	}()
	<-arrived
	cancel()
	if err := <-canceled; err == nil {
		t.Fatalf("canceled fetch = nil error, want failure")
	}
	models, err := resolvedModels(t.Context(), srv.URL, "", apitypes.ProviderProtocolOpenAIResponses)
	if err != nil {
		t.Fatalf("fetch after a canceled one = %v, want the live listing — a canceled caller is not the endpoint's failure", err)
	}
	if got := modelIDs(models); len(got) != 1 || got[0] != "m-1" {
		t.Fatalf("models after a canceled fetch = %v, want [m-1]", got)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("endpoint hits = %d, want 2 — the canceled failure must not be served from the cache", got)
	}
}

// The listing client never follows a redirect: the listing judges the
// connection the operator entered, and a redirected request would
// carry the provider key to whatever host the answer names.
func TestSystemModelsRedirectNotFollowed(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"elsewhere"}]}`))
	}))
	t.Cleanup(target.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	_, err := listOpenAIModels(t.Context(), srv.URL, "sk-test")
	if err == nil {
		t.Fatal("listing followed the redirect; want the 302 reported as a failure")
	}
	if got := redirected.Load(); got != 0 {
		t.Errorf("redirect target hit %d times, want 0", got)
	}
}

// Listing errors name the connection without repeating embedded
// credentials.
func TestRedactedURLStripsUserinfo(t *testing.T) {
	got := redactedURL("https://user:pass@proxy.example/v1/models")
	if strings.Contains(got, "user") || strings.Contains(got, "pass") {
		t.Fatalf("redacted URL still carries userinfo: %q", got)
	}
	if !strings.Contains(got, "proxy.example") {
		t.Fatalf("redacted URL lost the host: %q", got)
	}
}

// A transport failure names the connection without the username its
// URL carried.
func TestListingErrorOmitsURLUsername(t *testing.T) {
	urlErr := &url.Error{
		Op:  "Get",
		URL: "https://secretuser:secretpass@127.0.0.1:1/models",
		Err: errors.New("dial tcp 127.0.0.1:1: connect: connection refused"),
	}
	err := listingError(apitypes.ProviderProtocolOpenAIResponses, "https://secretuser:secretpass@127.0.0.1:1", urlErr)
	if err == nil {
		t.Fatal("listingError returned no error")
	}
	if strings.Contains(err.Error(), "secretuser") || strings.Contains(err.Error(), "secretpass") {
		t.Fatalf("listing error carries userinfo: %q", err)
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("listing error lost its cause: %q", err)
	}
}

// listingServer answers every GET under a per-test base URL with status
// and body, so the listing cache cannot answer across tests.
func listingServer(t *testing.T, status int, body string) (baseURL string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return fmt.Sprintf("%s/%s-%d", srv.URL, strings.ReplaceAll(t.Name(), "/", "-"), listingServerSeq.Add(1))
}

var listingServerSeq atomic.Int64

func TestListOpenAIModelsReadsAlternateEnvelope(t *testing.T) {
	base := listingServer(t, http.StatusOK,
		`{"models":[{"slug":"glm-5.4","context_window":1048576},{"slug":"glm-5.3","context_window":1048576}]}`)
	models, err := listOpenAIModels(t.Context(), base, "k-1")
	if err != nil {
		t.Fatalf("listOpenAIModels: %v", err)
	}
	if got := modelIDs(models); len(got) != 2 || got[0] != "glm-5.3" || got[1] != "glm-5.4" {
		t.Fatalf("ids = %v, want [glm-5.3 glm-5.4]", got)
	}
	for _, model := range models {
		if model.Window != 1048576 {
			t.Errorf("%s window = %d, want 1048576", model.ID, model.Window)
		}
	}
}

func TestListOpenAIModelsReadsStringArray(t *testing.T) {
	base := listingServer(t, http.StatusOK, `{"models":["b-model","a-model"]}`)
	models, err := listOpenAIModels(t.Context(), base, "")
	if err != nil {
		t.Fatalf("listOpenAIModels: %v", err)
	}
	if got := modelIDs(models); len(got) != 2 || got[0] != "a-model" || got[1] != "b-model" {
		t.Fatalf("ids = %v, want [a-model b-model]", got)
	}
	for _, model := range models {
		if model.Window != 0 {
			t.Errorf("%s window = %d, want 0", model.ID, model.Window)
		}
	}
}

func TestListOpenAIModelsReadsSlugNameModel(t *testing.T) {
	base := listingServer(t, http.StatusOK,
		`{"models":[{"name":"n"},{"model":"m"},{"slug":"s"},{"display_name":"x"}]}`)
	models, err := listOpenAIModels(t.Context(), base, "")
	if err != nil {
		t.Fatalf("listOpenAIModels: %v", err)
	}
	if got := modelIDs(models); len(got) != 3 || got[0] != "m" || got[1] != "n" || got[2] != "s" {
		t.Fatalf("ids = %v, want [m n s]", got)
	}
}

func TestListOpenAIModelsRejectsErrorBodyWithOKStatus(t *testing.T) {
	base := listingServer(t, http.StatusOK,
		`{"code":1001,"msg":"Authentication parameter not received in Header","success":false}`)
	_, err := listOpenAIModels(t.Context(), base, "")
	if err == nil {
		t.Fatal("an error body with a 200 status read as an empty listing")
	}
	for _, want := range []string{"error instead of a model list", "Authentication parameter not received in Header"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}
}

func TestListAnthropicModelsRejectsErrorBodyWithOKStatus(t *testing.T) {
	base := listingServer(t, http.StatusOK, `{"error":{"type":"authentication_error","message":"no key"}}`)
	_, err := listAnthropicModels(t.Context(), base, "")
	if err == nil {
		t.Fatal("an error body with a 200 status read as an empty listing")
	}
	if st := listingStatus(err); st != http.StatusOK || !strings.Contains(err.Error(), "error instead of a model list") ||
		!strings.Contains(err.Error(), "no key") {
		t.Fatalf("error = %v (status %d), want a 200 error-body rejection naming the message", err, st)
	}
}

func TestListOpenAIModelsIgnoresCodeMsgWithoutSuccessFalse(t *testing.T) {
	base := listingServer(t, http.StatusOK, `{"code":0,"msg":"ok","data":[]}`)
	models, err := listOpenAIModels(t.Context(), base, "")
	if err != nil || len(models) != 0 {
		t.Fatalf("listOpenAIModels = (%v, %v), want an empty listing and no error", modelIDs(models), err)
	}
}

func TestListOpenAIModelsEmptyObjectIsEmptyListing(t *testing.T) {
	base := listingServer(t, http.StatusOK, `{}`)
	models, err := listOpenAIModels(t.Context(), base, "")
	if err != nil {
		t.Fatalf("listOpenAIModels: %v", err)
	}
	if len(models) != 0 {
		t.Fatalf("models = %v, want none", models)
	}
}

func TestListOpenAIModelsPrefersDataEnvelope(t *testing.T) {
	base := listingServer(t, http.StatusOK, `{"data":[{"id":"d1"}],"models":[{"slug":"m1"}]}`)
	models, err := listOpenAIModels(t.Context(), base, "")
	if err != nil {
		t.Fatalf("listOpenAIModels: %v", err)
	}
	if got := modelIDs(models); len(got) != 1 || got[0] != "d1" {
		t.Fatalf("ids = %v, want [d1]", got)
	}
}

func TestListingStatus(t *testing.T) {
	base := listingServer(t, http.StatusNotFound, `{}`)
	_, err := listOpenAIModels(t.Context(), base, "")
	if st := listingStatus(err); st != http.StatusNotFound || err == nil || !strings.Contains(err.Error(), "provider returned HTTP 404") {
		t.Fatalf("404 -> (%v, %d), want provider returned HTTP 404", err, st)
	}
	base = listingServer(t, http.StatusUnauthorized, `{}`)
	_, err = listOpenAIModels(t.Context(), base, "")
	if st := listingStatus(err); st != http.StatusUnauthorized || err == nil || !strings.Contains(err.Error(), "key missing or invalid") {
		t.Fatalf("401 -> (%v, %d), want key missing or invalid", err, st)
	}
	_, err = listOpenAIModels(t.Context(), "http://127.0.0.1:1/v1", "")
	if st := listingStatus(err); st != 0 || err == nil || !strings.Contains(err.Error(), "could not reach") {
		t.Fatalf("unreachable -> (%v, %d), want could not reach with status 0", err, st)
	}
	// A 2xx body carrying an error is an answer, not a transport failure:
	// its status is the 200 that delivered it.
	base = listingServer(t, http.StatusOK, `{"success":false,"msg":"bad key"}`)
	_, err = listOpenAIModels(t.Context(), base, "")
	if st := listingStatus(err); st != http.StatusOK || err == nil || !strings.Contains(err.Error(), "provider answered with an error") {
		t.Fatalf("2xx error body -> (%v, %d), want an answered error with status 200", err, st)
	}
}
