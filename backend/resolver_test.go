package backend_test

// Resolver pins: an explicit pair — or a set default — resolves to
// the provider's endpoint; a missing default, unknown provider, or
// missing key fails closed. The tests call the RunService methods
// directly — the same method values the gateway binds.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api/providers"
	mem "github.com/radch-ai/ava/backend/internal/memory"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/modelcatalog/modelcatalogtest"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// resolverDB boots a fresh backend over its own seeded database and
// hands back its store, its API handler and its run service; catalog
// is the resolver's middle tier (the listing is the last).
func resolverDB(t *testing.T, catalog *modelcatalog.Store) (*sql.DB, http.Handler, *backend.RunService) {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	api, _, svc, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", catalog, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	t.Cleanup(svc.CloseTools)
	return sqlDB, api, svc
}

// catalogStore builds a per-provider document store: each base URL gets
// a provider document listing its models as chat models with the given
// context windows, served by the fake models.dev catalog, refreshed once
// and Ensured for every URL.
func catalogStore(t *testing.T, docs map[string]map[string]int) *modelcatalog.Store {
	t.Helper()
	bases := make([]string, 0, len(docs))
	for base := range docs {
		bases = append(bases, base)
	}
	slices.Sort(bases)
	api := map[string]any{}
	docBodies := map[string]string{}
	for i, base := range bases {
		id := fmt.Sprintf("p%d", i)
		models := map[string]any{}
		for modelID, context := range docs[base] {
			model := map[string]any{
				"type": "chat",
				"api":  map[string]any{"chat-completions": map[string]any{"base_url": base}},
			}
			if context > 0 {
				model["limit"] = map[string]any{"context": context}
			}
			models[modelID] = model
		}
		api[id] = map[string]any{"id": id, "models": models}
		body, err := json.Marshal(map[string]any{"id": id, "models": models})
		if err != nil {
			t.Fatalf("marshal document %s: %v", id, err)
		}
		docBodies[id] = string(body)
	}
	apiBody, err := json.Marshal(api)
	if err != nil {
		t.Fatalf("marshal api.json: %v", err)
	}
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{API: string(apiBody), Docs: docBodies})
	store := modelcatalog.NewStore(t.TempDir(), server.Client(), zerolog.Nop())
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	for _, base := range bases {
		if err := store.Ensure(t.Context(), base); err != nil {
			t.Fatalf("Ensure(%q): %v", base, err)
		}
	}
	return store
}

// limitsStore builds a store holding one provider document for base
// with the given per-model {context, output} limits.
func limitsStore(t *testing.T, base string, limits map[string][2]int) *modelcatalog.Store {
	t.Helper()
	models := map[string]any{}
	for modelID, l := range limits {
		models[modelID] = map[string]any{
			"type":  "chat",
			"limit": map[string]any{"context": l[0], "output": l[1]},
			"api":   map[string]any{"chat-completions": map[string]any{"base_url": base}},
		}
	}
	apiBody, err := json.Marshal(map[string]any{"p": map[string]any{"id": "p", "models": models}})
	if err != nil {
		t.Fatalf("marshal api.json: %v", err)
	}
	docBody, err := json.Marshal(map[string]any{"id": "p", "models": models})
	if err != nil {
		t.Fatalf("marshal document: %v", err)
	}
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  string(apiBody),
		Docs: map[string]string{"p": string(docBody)},
	})
	store := modelcatalog.NewStore(t.TempDir(), server.Client(), zerolog.Nop())
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if err := store.Ensure(t.Context(), base); err != nil {
		t.Fatalf("Ensure(%q): %v", base, err)
	}
	return store
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within 5s")
}

// listingModel is one entry listingFixture's listing reports: Context
// and Output are the limits the listing states; zero states the limit
// missing — omitted for OpenAI's context_length, null for Anthropic's
// max_input_tokens and max_tokens.
type listingModel struct {
	ID      string
	Context int
	Output  int
}

// listingFixture is a keyless provider endpoint behind its own base URL:
// both listing routes (GET /models, GET /v1/models) answer models in
// protocol's listing shape, and both probe routes (POST /responses, POST
// /v1/messages) answer the 200 body a save-time prompt probe reads.
func listingFixture(t *testing.T, protocol string, models ...listingModel) string {
	t.Helper()
	entries := make([]map[string]any, 0, len(models))
	for _, m := range models {
		entry := map[string]any{"id": m.ID}
		if protocol == string(apitypes.ProviderProtocolAnthropic) {
			entry["max_input_tokens"], entry["max_tokens"] = nil, nil
			if m.Context > 0 {
				entry["max_input_tokens"] = m.Context
			}
			if m.Output > 0 {
				entry["max_tokens"] = m.Output
			}
		} else if m.Context > 0 {
			entry["context_length"] = m.Context
		}
		entries = append(entries, entry)
	}
	listing := map[string]any{"data": entries, "object": "list"}
	if protocol == string(apitypes.ProviderProtocolAnthropic) {
		listing = map[string]any{"data": entries, "has_more": false}
	}
	body, _ := json.Marshal(listing)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/models" || r.URL.Path == "/v1/models"):
			_, _ = w.Write(body)
		case r.Method == http.MethodPost && (r.URL.Path == "/responses" || r.URL.Path == "/v1/messages"):
			var req struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if r.URL.Path == "/responses" {
				_, _ = fmt.Fprintf(w, `{"id":"resp_1","object":"response","created_at":0,"model":%q,"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`, req.Model)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant","model":%q,"content":[],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`, req.Model)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// saveProvider saves a provider pointing at baseURL through the real API
// and returns its minted id.
func saveProvider(t *testing.T, api http.Handler, baseURL, protocol, key string) string {
	t.Helper()
	// Four strings cannot fail to marshal.
	payload, _ := json.Marshal(struct {
		Name     string `json:"name"`
		BaseURL  string `json:"baseUrl"`
		Protocol string `json:"protocol"`
		APIKey   string `json:"apiKey"`
	}{"resolver-" + protocol, baseURL, protocol, key})
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/providers", bytes.NewReader(payload)))
	response := strings.TrimSpace(rec.Body.String())
	var id string
	if rec.Code == http.StatusCreated {
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(response), &created); err == nil {
			id = created.ID
		}
	}
	if rec.Code != http.StatusCreated || id == "" {
		t.Fatalf("save provider %q: %d %s", "resolver-"+protocol, rec.Code, response)
	}
	return id
}

// patchModels replaces the provider's declared models through PATCH.
func patchModels(t *testing.T, api http.Handler, id, models string) {
	t.Helper()
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/providers/"+id,
		strings.NewReader(`{"models":`+models+`}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("patch models for %s: %d %s", id, rec.Code, rec.Body.String())
	}
}

// seedProvider inserts a provider row directly: the states these tests
// need (an unreachable stored base URL, an unknown id) are ones the save
// endpoint cannot produce because it probes before inserting.
func seedProvider(t *testing.T, sqlDB *sql.DB, id, baseURL string) {
	t.Helper()
	if _, err := sqlDB.ExecContext(context.Background(),
		`INSERT INTO providers (id, name, base_url) VALUES (?, ?, ?)`,
		id, id+"-name", baseURL); err != nil {
		t.Fatalf("seed provider %s: %v", id, err)
	}
}

// seedProviderProtocol sets the stored wire protocol a row speaks.
func seedProviderProtocol(t *testing.T, sqlDB *sql.DB, id, protocol string) {
	t.Helper()
	if _, err := sqlDB.ExecContext(context.Background(),
		`UPDATE providers SET protocol = ? WHERE id = ?`, protocol, id); err != nil {
		t.Fatalf("seed protocol for %s: %v", id, err)
	}
}

// seedProviderModels writes the provider's declared model entries.
func seedProviderModels(t *testing.T, sqlDB *sql.DB, id, models string) {
	t.Helper()
	if _, err := sqlDB.ExecContext(context.Background(),
		`UPDATE providers SET models = ? WHERE id = ?`, models, id); err != nil {
		t.Fatalf("seed models for %s: %v", id, err)
	}
}

func seedProviderKey(t *testing.T, sqlDB *sql.DB, id, key string) {
	t.Helper()
	master, err := vault.NewMasterAEAD(testMasterKey)
	if err != nil {
		t.Fatalf("master AEAD: %v", err)
	}
	store, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatalf("vault store: %v", err)
	}
	// "provider" mirrors kindProvider in the providers package.
	if err := store.Put(context.Background(), vault.NameRuntime,
		providers.ProviderEntryName(id), "provider", []byte(key), nil); err != nil {
		t.Fatalf("seed key for %s: %v", id, err)
	}
}

func TestResolveModelEndpoint(t *testing.T) {
	_, api, svc := resolverDB(t, nil)
	base := listingFixture(t, "openai-responses")
	id := saveProvider(t, api, base, "openai-responses", "sk-test")
	patchModels(t, api, id, `[{"id":"glm-4.7","contextWindow":200000}]`)

	got, err := svc.ResolveModel(context.Background(),
		&apitypes.ModelEntry{ID: "glm-4.7", ProviderID: id})
	if err != nil {
		t.Fatalf("ResolveModel: %v", err)
	}
	want := backend.ResolvedModel{
		ProviderID:          id,
		BaseURL:             base,
		APIKey:              "sk-test",
		Model:               "glm-4.7",
		ProviderProtocol:    apitypes.ProviderProtocolOpenAIResponses,
		ContextWindowTokens: 200000,
	}
	if got != want {
		t.Errorf("ResolveModel = %+v, want %+v", got, want)
	}
}

// The declared entry supplies the model's capacity budget; the catalog
// answers a model the declaration misses. Listing-stated windows are
// covered by TestResolveModelLearnsWindowFromListing.
func TestResolveModelContextWindowChain(t *testing.T) {
	base := listingFixture(t, "openai-responses")
	catalog := catalogStore(t, map[string]map[string]int{
		base: {"glm-4.7": 500000, "catalog/only": 32000},
	})
	_, api, svc := resolverDB(t, catalog)
	id := saveProvider(t, api, base, "openai-responses", "sk-test")
	resolve := func(model string) int {
		t.Helper()
		got, err := svc.ResolveModel(context.Background(),
			&apitypes.ModelEntry{ID: model, ProviderID: id})
		if err != nil {
			t.Fatalf("ResolveModel %s: %v", model, err)
		}
		return got.ContextWindowTokens
	}

	patchModels(t, api, id, `[{"id":"glm-4.7","contextWindow":200000}]`)
	if got := resolve("glm-4.7"); got != 200000 {
		t.Errorf("declared window = %d, want 200000 (declared outranks the catalog)", got)
	}
	if got := resolve("catalog/only"); got != 32000 {
		t.Errorf("catalog window = %d, want 32000", got)
	}
	// The suffix index is gone: a bare id the listing does not state
	// and the document does not name is unknown.
	if got := resolve("bare/only"); got != 0 {
		t.Errorf("bare/only window = %d, want 0 (no suffix guess, the listing states nothing)", got)
	}

	// A zero declared window is not a declaration: the catalog answers.
	patchModels(t, api, id, `[{"id":"glm-4.7","contextWindow":0}]`)
	if got := resolve("glm-4.7"); got != 500000 {
		t.Errorf("zero-declared window = %d, want the catalog 500000", got)
	}
}

// The endpoint's own listing is the last tier: fetched live and cached
// briefly, only when every local source missed. Local answers outrank
// it — the catalog wins for an id both know — and a listing that
// cannot be reached, or states only an input cap, is simply one more
// tier that knows nothing.
func TestResolveModelLearnsWindowFromListing(t *testing.T) {
	base := listingFixture(t, "openai-responses",
		listingModel{ID: "live/model", Context: 96000},
		listingModel{ID: "shared/id", Context: 64000},
		listingModel{ID: "input-only"},
	)
	catalog := catalogStore(t, map[string]map[string]int{base: {"shared/id": 32000}})
	sqlDB, api, svc := resolverDB(t, catalog)
	id := saveProvider(t, api, base, "openai-responses", "sk-test")

	window := func(model string) int {
		t.Helper()
		got, err := svc.ResolveModel(context.Background(),
			&apitypes.ModelEntry{ID: model, ProviderID: id})
		if err != nil {
			t.Fatalf("ResolveModel %s: %v", model, err)
		}
		return got.ContextWindowTokens
	}
	if got := window("live/model"); got != 96000 {
		t.Errorf("listing window = %d, want 96000", got)
	}
	// Local before network: the catalog's answer outranks the listing's.
	if got := window("shared/id"); got != 32000 {
		t.Errorf("catalog-over-listing window = %d, want 32000", got)
	}
	// An input-only cap is not a window.
	if got := window("input-only"); got != 0 {
		t.Errorf("input-only window = %d, want 0", got)
	}

	// An unreachable endpoint is a miss, never a failed resolution.
	seedProvider(t, sqlDB, "prov-dead", "http://127.0.0.1:1")
	seedProviderKey(t, sqlDB, "prov-dead", "sk-test")
	if _, err := svc.ResolveModel(context.Background(),
		&apitypes.ModelEntry{ID: "any/model", ProviderID: "prov-dead"}); err != nil {
		t.Fatalf("ResolveModel against a dead endpoint must not fail: %v", err)
	}
}

// Nothing knows a model's window: resolution answers zero rather than
// guessing a capacity — and never fails the run, because prompt runs
// consume no window; only window-aware paths (the compact lane) name the
// failure. A nil catalog is simply one more tier that knows nothing.
func TestResolveModelUnknownWindowIsZero(t *testing.T) {
	// A local listing that states nothing: even the live tier is
	// exercised and misses without leaving the machine.
	sqlDB, api, svc := resolverDB(t, nil)
	base := listingFixture(t, "openai-responses", listingModel{ID: "other/model"})
	id := saveProvider(t, api, base, "openai-responses", "sk-test")

	resolved, err := svc.ResolveModel(context.Background(),
		&apitypes.ModelEntry{ID: "nobody/unknown", ProviderID: id})
	if err != nil {
		t.Fatalf("ResolveModel unknown window must not fail the run: %v", err)
	}
	if resolved.ContextWindowTokens != 0 {
		t.Fatalf("window = %d, want 0 — nothing stated a capacity", resolved.ContextWindowTokens)
	}

	// The default-model branch answers the same way: a set default
	// whose model nobody sized resolves to zero, not an error.
	if _, err := sqlDB.ExecContext(context.Background(),
		`INSERT INTO default_model (id, model, provider_id) VALUES (1, 'nobody/unknown', '`+id+`')`,
	); err != nil {
		t.Fatalf("seed default model: %v", err)
	}
	resolved, err = svc.ResolveModel(context.Background(), nil)
	if err != nil {
		t.Fatalf("ResolveModel default branch must not fail the run: %v", err)
	}
	if resolved.ContextWindowTokens != 0 {
		t.Fatalf("default branch window = %d, want 0", resolved.ContextWindowTokens)
	}
}

func TestResolveModelNilWithoutDefaultFails(t *testing.T) {
	_, _, svc := resolverDB(t, nil)
	got, err := svc.ResolveModel(context.Background(), nil)
	if err == nil || got != (backend.ResolvedModel{}) {
		t.Fatalf("ResolveModel nil entry, no default = (%+v, %v), want zero value and an error", got, err)
	}
	// The message tells the user what to do; the SQL plumbing stays
	// server-side.
	if !strings.Contains(err.Error(), "default model") || !strings.Contains(err.Error(), "pick") {
		t.Fatalf("ResolveModel nil entry, no default: error = %q, want an actionable no-default message", err)
	}
	for _, internal := range []string{"sql:", "no rows", "read default model"} {
		if strings.Contains(err.Error(), internal) {
			t.Fatalf("ResolveModel nil entry, no default: error = %q, leaks %q", err, internal)
		}
	}
}

func TestResolveModelNilFollowsDefault(t *testing.T) {
	sqlDB, api, svc := resolverDB(t, nil)
	base := listingFixture(t, "openai-responses")
	id := saveProvider(t, api, base, "openai-responses", "sk-test")
	patchModels(t, api, id, `[{"id":"glm-4.7","contextWindow":131072}]`)
	if _, err := sqlDB.ExecContext(context.Background(),
		`INSERT INTO default_model (id, model, provider_id) VALUES (1, 'glm-4.7', '`+id+`')`,
	); err != nil {
		t.Fatalf("seed default model: %v", err)
	}

	got, err := svc.ResolveModel(context.Background(), nil)
	if err != nil {
		t.Fatalf("ResolveModel nil entry with default: %v", err)
	}
	want := backend.ResolvedModel{
		ProviderID:          id,
		BaseURL:             base,
		APIKey:              "sk-test",
		Model:               "glm-4.7",
		ProviderProtocol:    apitypes.ProviderProtocolOpenAIResponses,
		ContextWindowTokens: 131072,
	}
	if got != want {
		t.Errorf("ResolveModel nil entry = %+v, want %+v (the default pair)", got, want)
	}
}

func TestResolveModelUnknownProviderFails(t *testing.T) {
	_, _, svc := resolverDB(t, nil)
	entry := &apitypes.ModelEntry{ID: "glm-4.7", ProviderID: "missing-prov"}
	if got, err := svc.ResolveModel(context.Background(), entry); err == nil || got != (backend.ResolvedModel{}) {
		t.Fatalf("ResolveModel unknown provider = (%+v, %v), want zero value and an error", got, err)
	}
}

// A vault entry that cannot open stays a failure.
func TestResolveModelBrokenVaultEntryFails(t *testing.T) {
	sqlDB, api, svc := resolverDB(t, nil)
	base := listingFixture(t, "openai-responses")
	id := saveProvider(t, api, base, "openai-responses", "sk-test")
	patchModels(t, api, id, `[{"id":"glm-4.7","contextWindow":8192}]`)
	// A corrupted envelope is not a state the API can produce: direct
	// SQL write.
	if _, err := sqlDB.ExecContext(context.Background(),
		`UPDATE vault_entries SET envelope = 'not-a-sealed-envelope' WHERE name = ?`,
		providers.ProviderEntryName(id)); err != nil {
		t.Fatalf("corrupt vault entry: %v", err)
	}
	if got, err := svc.ResolveModel(context.Background(),
		&apitypes.ModelEntry{ID: "glm-4.7", ProviderID: id}); err == nil || got != (backend.ResolvedModel{}) {
		t.Fatalf("ResolveModel broken vault = (%+v, %v), want zero value and an error", got, err)
	}
}

// A keyless provider resolves: no vault entry means the bridges pass
// the empty key and the SDK defaults apply.
func TestResolveModelKeylessProviderResolves(t *testing.T) {
	_, api, svc := resolverDB(t, nil)
	base := listingFixture(t, "openai-responses")
	id := saveProvider(t, api, base, "openai-responses", "")
	// A declared window keeps resolution local: no listing fetch.
	patchModels(t, api, id, `[{"id":"glm-4.7","contextWindow":8192}]`)
	got, err := svc.ResolveModel(context.Background(),
		&apitypes.ModelEntry{ID: "glm-4.7", ProviderID: id})
	if err != nil {
		t.Fatalf("ResolveModel keyless provider: %v", err)
	}
	if got.APIKey != "" {
		t.Errorf("APIKey = %q, want empty", got.APIKey)
	}
	if got.ContextWindowTokens != 8192 {
		t.Errorf("window = %d, want the declared 8192", got.ContextWindowTokens)
	}
}

// Anthropic limits: the catalog's context and output answer without a
// listing fetch, and the protocol rides the result.
func TestResolveModelAnthropicCatalogLimits(t *testing.T) {
	const base = "http://127.0.0.1:1/v1"
	catalog := limitsStore(t, base, map[string][2]int{"claude-x": {200000, 64000}})
	sqlDB, _, svc := resolverDB(t, catalog)
	// Unreachable on purpose: the document must answer before any fetch.
	// A dead base URL must be stored without a probe: direct insert.
	seedProvider(t, sqlDB, "prov-3", base)
	seedProviderProtocol(t, sqlDB, "prov-3", "anthropic")

	got, err := svc.ResolveModel(context.Background(),
		&apitypes.ModelEntry{ID: "claude-x", ProviderID: "prov-3"})
	if err != nil {
		t.Fatalf("ResolveModel: %v", err)
	}
	if got.ProviderProtocol != apitypes.ProviderProtocolAnthropic {
		t.Errorf("protocol = %q, want anthropic", got.ProviderProtocol)
	}
	if got.ContextWindowTokens != 200000 || got.MaxOutputTokens != 64000 {
		t.Errorf("limits = (%d context, %d output), want (200000, 64000) from the catalog",
			got.ContextWindowTokens, got.MaxOutputTokens)
	}
}

// One Anthropic listing page supplies both limits when the catalog
// knows neither.
func TestResolveModelAnthropicListingLimits(t *testing.T) {
	_, api, svc := resolverDB(t, nil)
	base := listingFixture(t, "anthropic", listingModel{ID: "claude-y", Context: 200000, Output: 64000})
	id := saveProvider(t, api, base, "anthropic", "")

	got, err := svc.ResolveModel(context.Background(),
		&apitypes.ModelEntry{ID: "claude-y", ProviderID: id})
	if err != nil {
		t.Fatalf("ResolveModel: %v", err)
	}
	if got.ContextWindowTokens != 200000 || got.MaxOutputTokens != 64000 {
		t.Errorf("limits = (%d context, %d output), want both from the listing",
			got.ContextWindowTokens, got.MaxOutputTokens)
	}
}

// A listing that names no output cap leaves MaxOutputTokens zero, so
// construction applies its fallback; the context still resolves.
func TestResolveModelAnthropicMissingOutput(t *testing.T) {
	_, api, svc := resolverDB(t, nil)
	base := listingFixture(t, "anthropic", listingModel{ID: "claude-z", Context: 200000})
	id := saveProvider(t, api, base, "anthropic", "")

	got, err := svc.ResolveModel(context.Background(),
		&apitypes.ModelEntry{ID: "claude-z", ProviderID: id})
	if err != nil {
		t.Fatalf("ResolveModel: %v", err)
	}
	if got.ContextWindowTokens != 200000 {
		t.Errorf("context = %d, want 200000", got.ContextWindowTokens)
	}
	if got.MaxOutputTokens != 0 {
		t.Errorf("output = %d, want 0 (construction applies the fallback)", got.MaxOutputTokens)
	}
}

// OpenAI never carries an output cap, even when the catalog states one.
func TestResolveModelOpenAIOmitsOutput(t *testing.T) {
	const base = "http://127.0.0.1:1/v1"
	catalog := limitsStore(t, base, map[string][2]int{"openai/gpt-4o": {128000, 16384}})
	sqlDB, _, svc := resolverDB(t, catalog)
	seedProvider(t, sqlDB, "prov-6", base)

	got, err := svc.ResolveModel(context.Background(),
		&apitypes.ModelEntry{ID: "openai/gpt-4o", ProviderID: "prov-6"})
	if err != nil {
		t.Fatalf("ResolveModel: %v", err)
	}
	if got.ContextWindowTokens != 128000 {
		t.Errorf("context = %d, want 128000 from the catalog", got.ContextWindowTokens)
	}
	if got.MaxOutputTokens != 0 {
		t.Errorf("output = %d, want 0 (OpenAI leaves max_output_tokens unset)", got.MaxOutputTokens)
	}
}

// A lookup that finds no stored document answers zero and fetches
// nothing: only the refresh loop touches the catalog.
func TestResolveModelMissFetchesNoCatalog(t *testing.T) {
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  `{"p":{"id":"p","models":{"m":{"type":"chat","api":{"chat-completions":{"base_url":"https://known.example/v1"}}}}}}`,
		Docs: map[string]string{"p": `{"id":"p","models":{"m":{"type":"chat","limit":{"context":1000}}}}`},
	})
	store := modelcatalog.NewStore(t.TempDir(), server.Client(), zerolog.Nop())
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	sqlDB, _, svc := resolverDB(t, store)
	// A dead local base the map does not know: the catalog and the
	// live listing both miss without leaving the machine.
	seedProvider(t, sqlDB, "prov-miss", "http://127.0.0.1:1")
	waitFor(t, func() bool { return server.APIHits() == 2 && server.IndexHits() == 2 }) // the boot pass
	svc.CloseTools()

	for range 3 {
		got, err := svc.ResolveModel(context.Background(), &apitypes.ModelEntry{ID: "m", ProviderID: "prov-miss"})
		if err != nil {
			t.Fatalf("ResolveModel: %v", err)
		}
		if got.ContextWindowTokens != 0 {
			t.Fatalf("window = %d, want 0", got.ContextWindowTokens)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if server.APIHits() != 2 || server.IndexHits() != 2 || server.DocHits("p") != 0 {
		t.Errorf("hits after the misses = (api %d, index %d, doc p %d), want (2, 2, 0): a miss fetches nothing",
			server.APIHits(), server.IndexHits(), server.DocHits("p"))
	}
}

// backend.New starts the refresh loop: the boot pass refreshes every
// provider row's document by hash, so an existing provider is current
// without a run having missed.
func TestBootPassRefreshesExistingProviderDocument(t *testing.T) {
	const base = "https://provider.example/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  `{"a":{"id":"a","models":{"m":{"type":"chat","api":{"chat-completions":{"base_url":"` + base + `"}}}}}}`,
		Docs: map[string]string{"a": `{"id":"a","models":{"m":{"type":"chat","limit":{"context":1000}}}}`},
	})
	store := modelcatalog.NewStore(t.TempDir(), server.Client(), zerolog.Nop())
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if err := store.Ensure(t.Context(), base); err != nil { // the document an earlier boot stored
		t.Fatalf("Ensure: %v", err)
	}
	server.SetDoc("a", `{"id":"a","models":{"m":{"type":"chat","limit":{"context":2000}}}}`)
	sqlDB := testdb.Open(t, true)
	seedProvider(t, sqlDB, "prov", base)

	_, _, svc, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", store, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	defer svc.CloseTools()
	waitFor(t, func() bool {
		got, _ := store.For(base, apitypes.ProviderProtocolOpenAIResponses).Limits("m")
		return got.Context == 2000
	})
}

// Anthropic limits: the declared context override never touches the
// output cap, a missing context stays zero (the 32,000 request fallback
// belongs to construction), one listing fetch supplies both limits, and
// the cache is scoped by protocol.
func TestResolveModelAnthropicLimits(t *testing.T) {
	// One base URL must answer both /v1/models and /models here with
	// different content per route: the cache is pinned as scoped by
	// protocol on a shared URL, and listingFixture answers in one
	// protocol's shape.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"claude-both","max_input_tokens":200000,"max_tokens":64000},` +
				`{"id":"claude-out","max_input_tokens":null,"max_tokens":32000}` +
				`],"has_more":false}`))
		case "/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-both","context_length":1000}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	sqlDB, _, svc := resolverDB(t, nil)
	seedProvider(t, sqlDB, "prov-ant", srv.URL)
	seedProviderProtocol(t, sqlDB, "prov-ant", "anthropic")
	seedProviderModels(t, sqlDB, "prov-ant", `[{"id":"claude-both","contextWindow":128000}]`)
	seedProvider(t, sqlDB, "prov-oai", srv.URL)

	resolve := func(providerID, model string) backend.ResolvedModel {
		t.Helper()
		got, err := svc.ResolveModel(context.Background(),
			&apitypes.ModelEntry{ID: model, ProviderID: providerID})
		if err != nil {
			t.Fatalf("ResolveModel %s/%s: %v", providerID, model, err)
		}
		return got
	}

	both := resolve("prov-ant", "claude-both")
	if both.ContextWindowTokens != 128000 {
		t.Errorf("context = %d, want the declared 128000", both.ContextWindowTokens)
	}
	if both.MaxOutputTokens != 64000 {
		t.Errorf("output = %d, want the listing's 64000 (the override never touches it)", both.MaxOutputTokens)
	}

	out := resolve("prov-ant", "claude-out")
	if out.ContextWindowTokens != 0 {
		t.Errorf("context for an output-only model = %d, want 0 (no guessed window)", out.ContextWindowTokens)
	}
	if out.MaxOutputTokens != 32000 {
		t.Errorf("output = %d, want the listing's 32000", out.MaxOutputTokens)
	}

	// One fetch served both limits; the cached listing answers again.
	before := hits.Load()
	if before != 1 {
		t.Fatalf("listing hits = %d after the first resolutions, want 1", before)
	}
	resolve("prov-ant", "claude-both")
	if got := hits.Load(); got != before {
		t.Errorf("listing hits = %d after a cached resolution, want %d", got, before)
	}

	// The cache key carries the protocol: the OpenAI row fetches its own
	// route for the same URL and keeps OpenAI's zero output cap.
	oai := resolve("prov-oai", "claude-both")
	if oai.ContextWindowTokens != 1000 {
		t.Errorf("openai context = %d, want the /models listing's 1000", oai.ContextWindowTokens)
	}
	if oai.MaxOutputTokens != 0 {
		t.Errorf("openai output = %d, want 0 (Responses sets no cap)", oai.MaxOutputTokens)
	}
	if got := hits.Load(); got != 2 {
		t.Errorf("listing hits = %d, want 2 (one fetch per protocol)", got)
	}
}

// TestResolveModelWithoutDefaultIsARefusal: a fresh install has no
// default model; the memory save path must answer it as an actionable
// refusal rather than an internal failure.
func TestResolveModelWithoutDefaultIsARefusal(t *testing.T) {
	_, _, svc := resolverDB(t, nil)

	_, err := svc.ResolveModel(context.Background(), nil)
	if err == nil {
		t.Fatal("missing default resolved")
	}
	if !mem.IsStateError(err) {
		t.Errorf("missing default classified as internal: %v", err)
	}
}
