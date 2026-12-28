package providers

// GET /api/providers/{id}/models: one provider's live-fetched system
// model ids.

import (
	"net/http"
	"testing"

	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// A keyed provider serves its live list; a keyless provider serves
// the same live list against a no-auth endpoint and an empty list —
// not null — when the endpoint rejects it.
func TestGetProviderModelsUserProvider(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	keyed := keyedProbe(t)
	local := keylessProbe(t)
	api := providerAPI(t, sqlDB)
	u1 := testprovidertest.SaveProvider(t, api, keyed.URL(), "openai", "Fake", "k-1")
	if rec := do(t, sqlDB, http.MethodPatch, "/providers/"+u1,
		`{"models":[{"id":"custom-1"}]}`); rec.Code != http.StatusOK {
		t.Fatalf("patch models: %d %s", rec.Code, body(rec))
	}
	u2 := testprovidertest.SaveProvider(t, api, local.URL(), "openai", "Local", "")
	// A keyless row against an auth-required listing cannot be saved
	// through the API (the probe rejects it); reads must still answer
	// an empty list for it.
	if _, err := sqlDB.Exec(
		`INSERT INTO providers (id, name, base_url, models)
		 VALUES ('u-3', 'Rejected', '` + keyed.URL() + `', '[]')`,
	); err != nil {
		t.Fatalf("seed rejected provider: %v", err)
	}

	rec := do(t, sqlDB, http.MethodGet, "/providers/"+u1+"/models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	// System ids only — custom ids are not repeated here — and the
	// source the read came from.
	want := `{"systemModels":["live-a","live-z"],"source":"live"}`
	if got := body(rec); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}

	rec = do(t, sqlDB, http.MethodGet, "/providers/"+u2+"/models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := body(rec); got != `{"systemModels":["local-m1","local-m2"],"source":"live"}` {
		t.Errorf("body = %s, want the no-auth live list", got)
	}

	rec = do(t, sqlDB, http.MethodGet, "/providers/u-3/models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := body(rec); got != `{"systemModels":[],"source":"none"}` {
		t.Errorf("body = %s, want empty list", got)
	}
}

func TestGetProviderModelsNotFound(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodGet, "/providers/nope/models", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	want := `{"message":"Provider \"nope\" not found"}`
	if got := body(rec); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}
