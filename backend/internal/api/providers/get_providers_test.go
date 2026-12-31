package providers

// The HTTP contract over the real store; DB rules are pinned in
// internal/schema. Providers are rows users create — nothing is
// embedded.

import (
	"bytes"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// providerAPI builds the providers route table over the real store: the
// routes the UI's provider pages call, mount-relative and without auth.
func providerAPI(t *testing.T, sqlDB *sql.DB) http.Handler {
	t.Helper()
	return providerAPIWithCatalog(t, sqlDB, nil)
}

// providerAPIWithCatalog is providerAPI with the given per-provider
// document store wired into the routes that read or refresh the catalog.
func providerAPIWithCatalog(t *testing.T, sqlDB *sql.DB, catalog *modelcatalog.Store) http.Handler {
	t.Helper()
	queries, vaultStore := db.New(sqlDB), newTestStore(t, sqlDB)
	mux := http.NewServeMux()
	mux.Handle("GET /providers", api.Log(zerolog.Nop(), GetProviders(queries, vaultStore)))
	mux.Handle("GET /providers/{id}/models", api.Log(zerolog.Nop(), GetProviderModels(queries, vaultStore, catalog)))
	mux.Handle("GET /models", api.Log(zerolog.Nop(), GetModels(queries, vaultStore, catalog)))
	mux.Handle("POST /providers", api.Log(zerolog.Nop(), CreateProvider(queries, sqlDB, vaultStore, catalog)))
	mux.Handle("PATCH /providers/{id}", api.Log(zerolog.Nop(), UpdateProvider(queries, sqlDB, vaultStore, catalog)))
	mux.Handle("DELETE /providers/{id}", api.Log(zerolog.Nop(), DeleteProvider(queries, vaultStore, catalog)))
	return mux
}

// do runs one route through a real ServeMux (PathValue needs it).
func do(t *testing.T, sqlDB *sql.DB, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	providerAPI(t, sqlDB).ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
	return rec
}

// doWithCatalog runs one route with a per-provider document store wired in.
func doWithCatalog(t *testing.T, sqlDB *sql.DB, catalog *modelcatalog.Store, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	providerAPIWithCatalog(t, sqlDB, catalog).ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
	return rec
}

// nextMillisecond waits for the wall clock's millisecond to advance by
// one more than the next: providers.created_at is a millisecond clock
// computed in SQL, and ListProviders orders by created_at, id, so two
// saves one millisecond apart can still tie on created_at and order by
// their random ids.
func nextMillisecond(t *testing.T) {
	t.Helper()
	start := time.Now().UnixMilli()
	for time.Now().UnixMilli() <= start+1 {
	}
}

// testMasterKey seals every test vault.
var testMasterKey = bytes.Repeat([]byte{0x42}, 32)

// newTestStore opens the vault over a test database.
func newTestStore(t *testing.T, sqlDB *sql.DB) *vault.Store {
	t.Helper()
	master, err := vault.NewMasterAEAD(testMasterKey)
	if err != nil {
		t.Fatalf("master AEAD: %v", err)
	}
	vaultStore, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatalf("vault store: %v", err)
	}
	return vaultStore
}

// body is the trimmed response body, for exact pins.
func body(rec *httptest.ResponseRecorder) string {
	return strings.TrimSpace(rec.Body.String())
}

// The empty store lists nothing: providers are rows users create.
func TestGetProvidersEmptyStore(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodGet, "/providers", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != `{"providers":[]}`+"\n" {
		t.Errorf("body = %s, want empty list", got)
	}
}

// Rows list in creation order with their custom models; the stored
// key never leaves.
func TestGetProvidersListsRows(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	sess := keylessProbe(t)
	api := providerAPI(t, sqlDB)
	first := saveProvider(t, api, sess.URL(), "openai-responses", "OpenRouter", "k")
	nextMillisecond(t)
	second := saveProvider(t, api, sess.URL(), "openai-responses", "Mistral", "")
	for _, patch := range []struct{ id, models string }{
		{first, `{"models":[{"id":"or/m1"}]}`},
		{second, `{"models":[{"id":"mistral/m1","contextWindow":32000}]}`},
	} {
		if rec := do(t, sqlDB, http.MethodPatch, "/providers/"+patch.id, patch.models); rec.Code != http.StatusOK {
			t.Fatalf("patch models: %d %s", rec.Code, body(rec))
		}
	}
	rec := do(t, sqlDB, http.MethodGet, "/providers", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	want := `{"providers":[` +
		`{"id":"` + first + `","name":"OpenRouter","baseUrl":"` + sess.URL() + `","protocol":"openai-responses","hasKey":true,"models":[{"id":"or/m1"}]},` +
		`{"id":"` + second + `","name":"Mistral","baseUrl":"` + sess.URL() + `","protocol":"openai-responses","hasKey":false,"models":[{"id":"mistral/m1","contextWindow":32000}]}]}` + "\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %s\nwant %s", got, want)
	}
	if strings.Contains(body(rec), "apiKey") || strings.Contains(body(rec), `"k"`) {
		t.Error("body leaks the stored key")
	}
}
