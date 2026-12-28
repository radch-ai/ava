package providers

// Catalog fallback: when a provider's own listing is empty or absent
// (404/405), the models.dev catalog matched by base URL supplies the
// system models; a rejected key never falls back.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func providerIndex(base string, ids ...string) *modelcatalog.Catalog {
	return modelcatalog.NewFromProviderIndex(map[string]modelcatalog.Provider{
		"a": {API: base, Models: ids},
	})
}

func TestSystemModelsFallsBackToCatalogOnAbsentRoute(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			base := listingServer(t, status, `{}`)
			models, source := systemModelsWithSource(t.Context(), base, "",
				apitypes.ProviderProtocolOpenAIResponses, providerIndex(base, "c2", "c1"))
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
		apitypes.ProviderProtocolOpenAIResponses, providerIndex(base, "c2", "c1"))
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
		apitypes.ProviderProtocolOpenAIResponses, providerIndex(base, "c1"))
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
				apitypes.ProviderProtocolOpenAIResponses, providerIndex(base, "c1"))
			if len(models) != 0 || source != apitypes.ModelSourceNone {
				t.Fatalf("(models=%v, source=%q), want (none, none)", modelIDs(models), source)
			}
		})
	}
}

func TestSystemModelsNoneWhenCatalogDoesNotKnowBase(t *testing.T) {
	base := listingServer(t, http.StatusOK, `{"data":[]}`)
	catalog := modelcatalog.NewFromProviderIndex(map[string]modelcatalog.Provider{
		"x": {API: "https://elsewhere.example/v1", Models: []string{"c1"}},
	})
	models, source := systemModelsWithSource(t.Context(), base, "",
		apitypes.ProviderProtocolOpenAIResponses, catalog)
	if len(models) != 0 || source != apitypes.ModelSourceNone {
		t.Fatalf("(models=%v, source=%q), want (none, none)", modelIDs(models), source)
	}
}

// An Anthropic base is stored without /v1 (NormalizeBaseURL strips it)
// while the catalog's anthropic-shaped apis keep it: a miss retries with
// /v1. A /v1-less api still matches as a prefix, and the OpenAI protocol
// never gains the retry.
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
		{"openai never gains /v1", apitypes.ProviderProtocolOpenAIResponses, base + "/v1", apitypes.ModelSourceNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models, source := systemModelsWithSource(t.Context(), base, "", tc.protocol, providerIndex(tc.api, "c1"))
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
	catalog := modelcatalog.NewFromProviderIndex(map[string]modelcatalog.Provider{
		"a": {API: base404, Models: []string{"c2", "c1"}},
		"b": {API: baseLive, Models: []string{"c9"}},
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
