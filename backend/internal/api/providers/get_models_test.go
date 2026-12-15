package providers

// GET /api/models: the selector-facing grouped catalog.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// Keyless empty store: no groups — system models exist only once a
// key fetches them.
func TestGetModelsEmptyStore(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodGet, "/models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := body(rec); got != `{"groups":[]}` {
		t.Errorf("body = %s, want empty groups", got)
	}
}

// A keyed user provider serves its live list merged with custom ids
// (custom wins the dedupe); providers with no models at all are
// dropped from the groups.
func TestGetModelsMergesLiveAndCustom(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	sess := keyedOpenAI(t)
	id := testprovidertest.SaveProvider(t, providerAPI(t, sqlDB), sess.URL(), "openai", "Fake", "k-1")
	if rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"models":[{"id":"live-a"},{"id":"custom-1"}]}`); rec.Code != http.StatusOK {
		t.Fatalf("patch models: %d %s", rec.Code, body(rec))
	}
	// A keyless row against an auth-required listing cannot be saved
	// through the API (the probe rejects it); reads must still drop it.
	if _, err := sqlDB.Exec(
		`INSERT INTO providers (id, name, base_url, models)
		 VALUES ('u-2', 'Empty', '` + sess.URL() + `', '[]')`,
	); err != nil {
		t.Fatalf("seed rejected provider: %v", err)
	}

	rec := do(t, sqlDB, http.MethodGet, "/models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	// Custom "live-a" wins the dedupe; the rejected row contributes
	// nothing.
	want := `{"groups":[{"providerName":"Fake","models":[` +
		`{"id":"custom-1","providerId":"` + id + `"},` +
		`{"id":"live-a","providerId":"` + id + `"},` +
		`{"id":"live-z","providerId":"` + id + `"}]}]}` + "\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %s\nwant %s", got, want)
	}
}

// Providers sharing a display name merge into one group.
func TestGetModelsMergesGroupsByName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	sess := keyedOpenAI(t)
	api := providerAPI(t, sqlDB)
	first := testprovidertest.SaveProvider(t, api, sess.URL(), "openai", "OpenAI", "k-1")
	nextMillisecond(t)
	second := testprovidertest.SaveProvider(t, api, sess.URL(), "openai", "OpenAI", "k-1")
	if rec := do(t, sqlDB, http.MethodPatch, "/providers/"+second,
		`{"models":[{"id":"custom-1"},{"id":"live-z"}]}`); rec.Code != http.StatusOK {
		t.Fatalf("patch models: %d %s", rec.Code, body(rec))
	}

	rec := do(t, sqlDB, http.MethodGet, "/models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	// "live-a"/"live-z" on both rows: two entries each.
	want := `{"groups":[{"providerName":"OpenAI","models":[` +
		`{"id":"custom-1","providerId":"` + second + `"},` +
		`{"id":"live-a","providerId":"` + first + `"},` +
		`{"id":"live-a","providerId":"` + second + `"},` +
		`{"id":"live-z","providerId":"` + first + `"},` +
		`{"id":"live-z","providerId":"` + second + `"}]}]}` + "\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %s\nwant %s", got, want)
	}
}

// The grouped catalog never leaks keys or base URLs.
func TestGetModelsCarriesNoConfig(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	sess := keyedOpenAI(t)
	testprovidertest.SaveProvider(t, providerAPI(t, sqlDB), sess.URL(), "openai", "Fake", "k-1")
	rec := do(t, sqlDB, http.MethodGet, "/models", "")
	if b := body(rec); strings.Contains(b, `"k-1"`) || strings.Contains(b, sess.URL()) || strings.Contains(b, "baseUrl") {
		t.Errorf("body leaks connection config: %s", b)
	}
}
