package providers

// System-model resolution: the live model list over the provider's
// OpenAI-compatible /models endpoint (keyed and keyless alike), a short
// cache, the capacity each entry reports, and the save-time probe. The
// provider speaks the OpenAI /models shape.

import (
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
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// keyedOpenAI is the fixture a keyed OpenAI-compatible provider uses
// here: key k-1 gets the live list; anything else gets a 401. Live ids
// are deliberately unsorted to pin the sort.
func keyedOpenAI(t *testing.T) *testprovidertest.Provider {
	t.Helper()
	return testprovidertest.StartSession(t, testprovider.SessionConfig{
		Protocol:    testprovider.ProtocolOpenAI,
		RequiredKey: "k-1",
		Models:      []testprovider.ModelSpec{{ID: "live-z"}, {ID: "live-a"}},
	})
}

// keylessOpenAI is a no-auth OpenAI-compatible fixture — the shape of
// local servers (Ollama, LM Studio, vLLM).
func keylessOpenAI(t *testing.T) *testprovidertest.Provider {
	t.Helper()
	return testprovidertest.StartSession(t, testprovider.SessionConfig{
		Protocol: testprovider.ProtocolOpenAI,
		Models:   []testprovider.ModelSpec{{ID: "local-m2"}, {ID: "local-m1"}},
	})
}

// anthropicFixture is a Messages fixture listing the given models,
// demanding key through x-api-key when non-empty.
func anthropicFixture(t *testing.T, key string, models ...testprovider.ModelSpec) *testprovidertest.Provider {
	t.Helper()
	return testprovidertest.StartSession(t, testprovider.SessionConfig{
		Protocol:    testprovider.ProtocolAnthropic,
		RequiredKey: key,
		Models:      models,
	})
}

// modelIDs projects a listing to its ids, for id-level pins.
func modelIDs(models []modelInfo) []string { return systemModelIDs(models) }

// Keyed: live fetch wins, sorted, and the bearer key is sent.
func TestSystemModelsLiveFetch(t *testing.T) {
	sess := keyedOpenAI(t)

	got := modelIDs(systemModels(t.Context(), sess.URL(), "k-1", apitypes.ProviderProtocolOpenAI))
	if len(got) != 2 || got[0] != "live-a" || got[1] != "live-z" {
		t.Errorf("systemModels = %v, want [live-a live-z]", got)
	}
	if n := len(sess.Requests()); n != 1 {
		t.Errorf("recorded requests = %d, want 1", n)
	}
}

// Keyless: a no-auth endpoint still serves its live list, and no
// credential rides the request — neither an empty bearer nor an
// ambient OPENAI_API_KEY from the server env.
func TestSystemModelsKeylessSendsNoCredential(t *testing.T) {
	sess := keylessOpenAI(t)
	t.Setenv("OPENAI_API_KEY", "leaked-env-key")

	got := modelIDs(systemModels(t.Context(), sess.URL(), "", apitypes.ProviderProtocolOpenAI))
	if len(got) != 2 || got[0] != "local-m1" || got[1] != "local-m2" {
		t.Errorf("systemModels keyless = %v, want [local-m1 local-m2]", got)
	}

	if sent := sess.Requests()[0].Header.Get("Authorization"); sent != "" {
		t.Errorf("Authorization for an empty key = %q, want none", sent)
	}
}

// Keyless against an auth-required endpoint: nil — reads never
// surface the error.
func TestSystemModelsKeylessRejectedEmpty(t *testing.T) {
	if got := systemModels(t.Context(), keyedOpenAI(t).URL(), "", apitypes.ProviderProtocolOpenAI); got != nil {
		t.Errorf("systemModels keyless-rejected = %v, want nil", got)
	}
}

// Keyed but the provider rejects the key: nil — reads never surface
// the error.
func TestSystemModelsFetchFailureEmpty(t *testing.T) {
	if got := systemModels(t.Context(), keyedOpenAI(t).URL(), "wrong", apitypes.ProviderProtocolOpenAI); got != nil {
		t.Errorf("systemModels fetch failure = %v, want nil", got)
	}
}

// A successful fetch is cached: a second resolve doesn't hit the
// server.
func TestSystemModelsCached(t *testing.T) {
	sess := testprovidertest.StartSession(t, testprovider.SessionConfig{
		Protocol: testprovider.ProtocolOpenAI,
		Models:   []testprovider.ModelSpec{{ID: "m1"}},
	})

	systemModels(t.Context(), sess.URL(), "k-1", apitypes.ProviderProtocolOpenAI)
	systemModels(t.Context(), sess.URL(), "k-1", apitypes.ProviderProtocolOpenAI)
	if n := len(sess.Requests()); n != 1 {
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

// A listing that names no capacity yields zero windows — the ids still
// serve selectors.
func TestSystemModelsBareListingHasNoWindows(t *testing.T) {
	sess := testprovidertest.StartSession(t, testprovider.SessionConfig{
		Protocol: testprovider.ProtocolOpenAI,
		Models:   []testprovider.ModelSpec{{ID: "bare-1"}, {ID: "bare-2"}},
	})

	models := systemModels(t.Context(), sess.URL(), "", apitypes.ProviderProtocolOpenAI)
	if got := modelIDs(models); len(got) != 2 {
		t.Fatalf("systemModels = %v, want two ids", got)
	}
	if windows := reportedWindows(models); len(windows) != 0 {
		t.Errorf("reported windows = %v, want none", windows)
	}
}

// Probe: nil on success; the failure names the cause.
func TestProbe(t *testing.T) {
	sess := keyedOpenAI(t)

	if err := probeConnection(t.Context(), sess.URL(), "k-1", apitypes.ProviderProtocolOpenAI); err != nil {
		t.Errorf("probe ok-case err = %v, want nil", err)
	}
	err := probeConnection(t.Context(), sess.URL(), "wrong", apitypes.ProviderProtocolOpenAI)
	if err == nil {
		t.Fatal("probe bad-key err = nil, want failure")
	}
	if want := "401"; !strings.Contains(err.Error(), want) {
		t.Errorf("probe bad-key err = %v, want it to mention %q", err, want)
	}
	err = probeConnection(t.Context(), sess.URL(), "", apitypes.ProviderProtocolOpenAI)
	if err == nil {
		t.Fatal("probe keyless-against-auth err = nil, want failure")
	}
	if want := "key missing or invalid"; !strings.Contains(err.Error(), want) {
		t.Errorf("probe keyless-against-auth err = %v, want it to mention %q", err, want)
	}
	// An unreachable host is a state the fixture cannot serve: the
	// closed port is the probe's transport failure.
	err = probeConnection(t.Context(), "http://127.0.0.1:1/v1", "k-1", apitypes.ProviderProtocolOpenAI)
	if err == nil {
		t.Fatal("probe unreachable err = nil, want failure")
	}
	if want := "could not reach"; !strings.Contains(err.Error(), want) {
		t.Errorf("probe unreachable err = %v, want it to mention %q", err, want)
	}
}

// The listing cache never keeps key material in its map keys: the
// provider secret rides a digest, so the cache index carries no
// spelling of the key in process memory.
func TestModelCacheKeysCarryNoSecret(t *testing.T) {
	sess := keylessOpenAI(t)
	if _, err := resolvedModels(t.Context(), sess.URL(), "sk-livetest-secret-123", apitypes.ProviderProtocolOpenAI); err != nil {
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
	sess := anthropicFixture(t, "",
		testprovider.ModelSpec{ID: "claude-both", Context: 200000, Output: 64000},
		testprovider.ModelSpec{ID: "claude-context-only", Context: 100000},
		testprovider.ModelSpec{ID: "claude-output-only", Output: 32000},
	)
	windows, outputs := ListingLimits(t.Context(), sess.URL(), "",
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
	models := make([]testprovider.ModelSpec, 0, 25)
	for i := range 25 {
		models = append(models, testprovider.ModelSpec{
			ID: fmt.Sprintf("claude-%02d", i), Context: 200000,
		})
	}
	sess := anthropicFixture(t, "", models...)
	got := systemModels(t.Context(), sess.URL(), "", apitypes.ProviderProtocolAnthropic)
	if len(got) != 25 {
		t.Fatalf("listing returned %d models, want 25", len(got))
	}
	reqs := sess.Requests()
	if len(reqs) != 1 {
		t.Fatalf("listing made %d requests, want 1", len(reqs))
	}
	if reqs[0].RawQuery != "limit=1000" {
		t.Errorf("listing query = %q, want limit=1000", reqs[0].RawQuery)
	}
}

// The Anthropic probe rides x-api-key when a key exists, and a
// keyless probe against an auth-required listing is the standard
// rejection.
func TestProbeAnthropic(t *testing.T) {
	sess := anthropicFixture(t, "k-1",
		testprovider.ModelSpec{ID: "claude-both", Context: 200000, Output: 64000})
	if err := probeConnection(t.Context(), sess.URL(), "k-1",
		apitypes.ProviderProtocolAnthropic); err != nil {
		t.Errorf("probe ok-case err = %v, want nil", err)
	}
	err := probeConnection(t.Context(), sess.URL(), "",
		apitypes.ProviderProtocolAnthropic)
	if err == nil {
		t.Fatal("probe keyless-against-auth err = nil, want failure")
	}
	if want := "key missing or invalid"; !strings.Contains(err.Error(), want) {
		t.Errorf("probe keyless-against-auth err = %v, want it to mention %q", err, want)
	}
}

// Keyless Anthropic listing sends no credential and no ambient env
// key: the model service reads no environment variables.
func TestSystemModelsAnthropicKeylessSendsNoCredential(t *testing.T) {
	sess := anthropicFixture(t, "",
		testprovider.ModelSpec{ID: "claude-x", Context: 200000, Output: 32000})
	t.Setenv("ANTHROPIC_API_KEY", "leaked-env-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "leaked-auth-token")

	models := systemModels(t.Context(), sess.URL(), "",
		apitypes.ProviderProtocolAnthropic)
	if got := modelIDs(models); len(got) != 1 || got[0] != "claude-x" {
		t.Fatalf("systemModels = %v, want [claude-x]", got)
	}
	hdr := sess.Requests()[0].Header
	if sent := hdr.Get("X-Api-Key") + "|" + hdr.Get("Authorization"); sent != "|" {
		t.Errorf("keyless credentials sent = %q, want none", sent)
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

	if _, err := resolvedModels(t.Context(), srv.URL, "", apitypes.ProviderProtocolOpenAI); err == nil {
		t.Fatalf("first fetch against a failing endpoint = nil error, want failure")
	}
	// The single fetch bound admits exactly one attempt: the SDK's
	// native retries are off, or a 429/5xx would outlive the timeout.
	attempts := hits.Load()
	if attempts != 1 {
		t.Fatalf("fetch attempts = %d, want 1 (no SDK retries inside the fetch bound)", attempts)
	}
	if _, err := resolvedModels(t.Context(), srv.URL, "", apitypes.ProviderProtocolOpenAI); err == nil {
		t.Fatalf("second fetch = nil error, want the cached failure")
	}
	if got := hits.Load(); got != attempts {
		t.Fatalf("endpoint hits = %d after a cached failure, want %d — no new traffic", got, attempts)
	}
}

// The listing client never follows a redirect: the probe judges the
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

	err := probeConnection(t.Context(), srv.URL, "sk-test", apitypes.ProviderProtocolOpenAI)
	if err == nil {
		t.Fatal("probe followed the redirect; want the 302 reported as a failure")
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
	err := listingError(apitypes.ProviderProtocolOpenAI, "https://secretuser:secretpass@127.0.0.1:1", urlErr)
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
