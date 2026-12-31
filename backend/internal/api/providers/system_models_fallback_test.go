package providers

// Catalog fallback: when a provider's own listing is empty or absent
// (404/405), the provider's stored models.dev document supplies the
// system models; a rejected key never falls back.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/modelcatalog/modelcatalogtest"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// catalogStore builds a per-provider document store: each URL gets its
// own provider document listing the given ids as chat models, served by
// the fake models.dev catalog, refreshed once and Ensured for every URL.
func catalogStore(t *testing.T, urls map[string][]string) *modelcatalog.Store {
	t.Helper()
	bases := make([]string, 0, len(urls))
	for base := range urls {
		bases = append(bases, base)
	}
	slices.Sort(bases)
	api := map[string]any{}
	docs := map[string]string{}
	for i, base := range bases {
		id := fmt.Sprintf("p%d", i)
		models := map[string]any{}
		for _, modelID := range urls[base] {
			models[modelID] = map[string]any{
				"type": "chat",
				"api":  map[string]any{"chat-completions": map[string]any{"base_url": base}},
			}
		}
		api[id] = map[string]any{"id": id, "models": models}
		body, err := json.Marshal(map[string]any{"id": id, "models": models})
		if err != nil {
			t.Fatalf("marshal document %s: %v", id, err)
		}
		docs[id] = string(body)
	}
	apiBody, err := json.Marshal(api)
	if err != nil {
		t.Fatalf("marshal api.json: %v", err)
	}
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{API: string(apiBody), Docs: docs})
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

// docStore builds a store holding one provider document for base: the
// document body states provider id "p" and its own models/limits,
// served by the fake models.dev catalog, refreshed once and Ensured for
// base.
func docStore(t *testing.T, base, doc string) *modelcatalog.Store {
	t.Helper()
	api := `{"p":{"id":"p","models":{"m":{"type":"chat","api":{"chat-completions":{"base_url":"` + base + `"}}}}}}`
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  api,
		Docs: map[string]string{"p": doc},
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

func TestSystemModelsFallsBackToCatalogOnAbsentRoute(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			base := listingServer(t, status, `{}`)
			models, source := systemModelsWithSource(t.Context(), base, "",
				apitypes.ProviderProtocolOpenAIResponses, catalogStore(t, map[string][]string{base: {"c2", "c1"}}))
			if source != apitypes.ModelSourceCatalog {
				t.Fatalf("source = %q, want catalog", source)
			}
			if got := modelIDs(models); len(got) != 2 || got[0] != "c1" || got[1] != "c2" {
				t.Fatalf("ids = %v, want [c1 c2]", got)
			}
		})
	}
}

func TestSystemModelsFallsBackToCatalogOnEmptyList(t *testing.T) {
	base := listingServer(t, http.StatusOK, `{"data":[]}`)
	models, source := systemModelsWithSource(t.Context(), base, "",
		apitypes.ProviderProtocolOpenAIResponses, catalogStore(t, map[string][]string{base: {"c2", "c1"}}))
	if source != apitypes.ModelSourceCatalog {
		t.Fatalf("source = %q, want catalog", source)
	}
	if got := modelIDs(models); len(got) != 2 || got[0] != "c1" || got[1] != "c2" {
		t.Fatalf("ids = %v, want [c1 c2]", got)
	}
}

func TestSystemModelsPrefersLiveListing(t *testing.T) {
	base := listingServer(t, http.StatusOK, `{"data":[{"id":"live"}]}`)
	models, source := systemModelsWithSource(t.Context(), base, "",
		apitypes.ProviderProtocolOpenAIResponses, catalogStore(t, map[string][]string{base: {"c1"}}))
	if source != apitypes.ModelSourceLive {
		t.Fatalf("source = %q, want live", source)
	}
	if got := modelIDs(models); len(got) != 1 || got[0] != "live" {
		t.Fatalf("ids = %v, want [live]", got)
	}
}

func TestSystemModelsNeverFallsBackOnRejection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"401", http.StatusUnauthorized, `{}`},
		{"403", http.StatusForbidden, `{}`},
		{"500", http.StatusInternalServerError, `{}`},
		{"unreadable", http.StatusOK, "not json"},
		{"200 error body", http.StatusOK, `{"code":1,"msg":"bad key","success":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := listingServer(t, tc.status, tc.body)
			models, source := systemModelsWithSource(t.Context(), base, "",
				apitypes.ProviderProtocolOpenAIResponses, catalogStore(t, map[string][]string{base: {"c1"}}))
			if len(models) != 0 || source != apitypes.ModelSourceNone {
				t.Fatalf("(models=%v, source=%q), want (none, none)", modelIDs(models), source)
			}
		})
	}
}

func TestSystemModelsNoneWhenCatalogDoesNotKnowBase(t *testing.T) {
	base := listingServer(t, http.StatusOK, `{"data":[]}`)
	catalog := catalogStore(t, map[string][]string{"https://elsewhere.example/v1": {"c1"}})
	models, source := systemModelsWithSource(t.Context(), base, "",
		apitypes.ProviderProtocolOpenAIResponses, catalog)
	if len(models) != 0 || source != apitypes.ModelSourceNone {
		t.Fatalf("(models=%v, source=%q), want (none, none)", modelIDs(models), source)
	}
}

// An Anthropic base is stored without /v1 (NormalizeBaseURL strips it)
// while the provider document's messages endpoint keeps it: the store
// looks the /v1 form up first and falls back to the base. A /v1-less
// endpoint still matches as a prefix. OpenAI bases already include /v1
// and are matched as configured.
func TestSystemModelsAnthropicBaseReachesV1CatalogAPI(t *testing.T) {
	base := listingServer(t, http.StatusNotFound, `{}`)
	for _, tc := range []struct {
		name     string
		protocol apitypes.ProviderProtocol
		api      string
		want     apitypes.ModelSource
	}{
		{"api with /v1", apitypes.ProviderProtocolAnthropic, base + "/v1", apitypes.ModelSourceCatalog},
		{"api without /v1", apitypes.ProviderProtocolAnthropic, base, apitypes.ModelSourceCatalog},
		{"openai does not append /v1", apitypes.ProviderProtocolOpenAIResponses, base + "/v1", apitypes.ModelSourceNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := catalogStore(t, map[string][]string{tc.api: {"c1"}})
			models, source := systemModelsWithSource(t.Context(), base, "", tc.protocol, catalog)
			wantIDs := []string(nil)
			if tc.want == apitypes.ModelSourceCatalog {
				wantIDs = []string{"c1"}
			}
			if source != tc.want || strings.Join(modelIDs(models), ",") != strings.Join(wantIDs, ",") {
				t.Fatalf("(models=%v, source=%q), want (%v, %q)", modelIDs(models), source, wantIDs, tc.want)
			}
		})
	}
}

func TestGetProviderModelsReportsSource(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries, vaultStore := db.New(sqlDB), newTestStore(t, sqlDB)
	base404, _ := probeServer(t, probeServerOpts{listingStatus: http.StatusNotFound})
	base404 += "/v1"
	baseLive, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"live"}]}`})
	baseLive += "/v1"
	catalog := catalogStore(t, map[string][]string{
		base404:  {"c2", "c1"},
		baseLive: {"c9"},
	})

	mux := http.NewServeMux()
	mux.Handle("GET /providers/{id}/models", api.Log(zerolog.Nop(), GetProviderModels(queries, vaultStore, catalog)))
	mux.Handle("POST /providers", api.Log(zerolog.Nop(), CreateProvider(queries, sqlDB, vaultStore, catalog)))

	save := func(t *testing.T, name, base string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/providers",
			strings.NewReader(`{"name":"`+name+`","baseUrl":"`+base+`","protocol":"openai-responses"}`)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST /providers = %d %s, want 201", rec.Code, rec.Body.String())
		}
		var created apitypes.CreateProviderResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatalf("parse create response: %v", err)
		}
		return created.ID
	}
	modelsOf := func(t *testing.T, id string) apitypes.ProviderModelsResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/providers/"+id+"/models", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /providers/%s/models = %d %s, want 200", id, rec.Code, rec.Body.String())
		}
		var got apitypes.ProviderModelsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("parse models response: %v", err)
		}
		return got
	}

	fallbackID := save(t, "Catalog", base404)
	if got := modelsOf(t, fallbackID); got.Source != apitypes.ModelSourceCatalog ||
		len(got.SystemModels) != 2 || got.SystemModels[0] != "c1" || got.SystemModels[1] != "c2" {
		t.Errorf("catalog provider response = %+v, want source catalog and [c1 c2]", got)
	}

	liveID := save(t, "Live", baseLive)
	if got := modelsOf(t, liveID); got.Source != apitypes.ModelSourceLive ||
		len(got.SystemModels) != 1 || got.SystemModels[0] != "live" {
		t.Errorf("live provider response = %+v, want source live and [live]", got)
	}
}

func TestResolveWindowReadsTheProviderDocument(t *testing.T) {
	const base = "https://provider.example/v1"
	docs := docStore(t, base, `{"id":"p","models":{
		"m":{"type":"chat","limit":{"context":1000,"output":100}},
		"doc-only":{"type":"chat","limit":{"context":1000,"output":100}}
	}}`)
	declared := []apitypes.ProviderModel{{ID: "m", ContextWindow: 200000}}

	if got, source := ResolveWindow(declared, docs.For(base, apitypes.ProviderProtocolOpenAIResponses), "m"); got != 200000 || source != WindowSourceDeclared {
		t.Errorf("ResolveWindow(m) = (%d, %q), want (200000, declared)", got, source)
	}
	if got, source := ResolveWindow(declared, docs.For(base, apitypes.ProviderProtocolOpenAIResponses), "doc-only"); got != 1000 || source != WindowSourceCatalog {
		t.Errorf("ResolveWindow(doc-only) = (%d, %q), want (1000, catalog)", got, source)
	}
	if got, source := ResolveWindow(declared, docs.For(base, apitypes.ProviderProtocolOpenAIResponses), "unknown"); got != 0 || source != "" {
		t.Errorf("ResolveWindow(unknown) = (%d, %q), want (0, \"\")", got, source)
	}
}

func TestResolveOutputWindowPrefersDocumentOverListing(t *testing.T) {
	const base = "https://provider.example/v1"
	docs := docStore(t, base, `{"id":"p","models":{"m":{"type":"chat","limit":{"context":1000,"output":100}}}}`)

	if got := ResolveOutputWindow(map[string]int{"m": 500}, docs.For(base, apitypes.ProviderProtocolAnthropic), "m"); got != 100 {
		t.Errorf("ResolveOutputWindow with document = %d, want 100 (the document outranks the listing)", got)
	}
	if got := ResolveOutputWindow(map[string]int{"m": 500}, nil, "m"); got != 500 {
		t.Errorf("ResolveOutputWindow without document = %d, want the listing's 500", got)
	}
}

func TestResolveModelsWithoutSharedClaimantModelsAnswersNone(t *testing.T) {
	root, _ := probeServer(t, probeServerOpts{listingStatus: http.StatusNotFound})
	base := root + "/v1"
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{base: {"a", "b"}})
	if err := os.WriteFile(filepath.Join(dir, "a.json"), []byte(`{"id":"a","models":{"a1":{"type":"chat"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.json"), []byte(`{"id":"b","models":{"b1":{"type":"chat"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: modelcatalogtest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected catalog request %s", r.URL)
		return nil, errors.New("unexpected catalog request")
	})}
	store := modelcatalog.NewStore(dir, client, zerolog.Nop())

	models, source, err := resolveModels(t.Context(), base, "", apitypes.ProviderProtocolOpenAIResponses, store)
	if len(models) != 0 || source != apitypes.ModelSourceNone || listingStatus(err) != http.StatusNotFound {
		t.Errorf("disjoint claimants: models=%v source=%q err=%v, want no models, source none, listing 404 kept", models, source, err)
	}
}
