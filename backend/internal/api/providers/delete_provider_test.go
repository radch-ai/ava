package providers

// DeleteProvider endpoint tests: user rows go away, system-provider
// attachments revert to keyless, stored model strings survive.

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/modelcatalog/modelcatalogtest"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// documentCatalog serves one provider document per base URL: each base
// maps to its provider id, and that document states model m with the
// given context window.
func documentCatalog(t *testing.T, baseID map[string]string, contextByID map[string]int) (*modelcatalog.Store, string) {
	t.Helper()
	apiEntries := make([]string, 0, len(baseID))
	docs := map[string]string{}
	for base, id := range baseID {
		apiEntries = append(apiEntries, fmt.Sprintf(
			`%q:{"id":%q,"models":{"m":{"type":"chat","api":{"chat-completions":{"base_url":%q}}}}}`, id, id, base))
		docs[id] = fmt.Sprintf(`{"id":%q,"models":{"m":{"type":"chat","limit":{"context":%d}}}}`, id, contextByID[id])
	}
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		API:  "{" + strings.Join(apiEntries, ",") + "}",
		Docs: docs,
	})
	dir := t.TempDir()
	store := modelcatalog.NewStore(dir, server.Client(), zerolog.Nop())
	if err := store.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	return store, dir
}

// Deleting a provider removes its documents unless another stored row
// still claims the same base URL.
func TestDeleteProviderDropsUnclaimedDocuments(t *testing.T) {
	root1, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	root2, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	base1, base2 := root1+"/v1", root2+"/v1"
	store, dir := documentCatalog(t,
		map[string]string{base1: "a", base2: "b"},
		map[string]int{"a": 1000, "b": 2000})
	sqlDB := testdb.Open(t, true)
	api := providerAPIWithCatalog(t, sqlDB, store)
	p1 := saveProvider(t, api, base1, "openai-responses", "P1", "")
	p2 := saveProvider(t, api, base2, "openai-responses", "P2", "")
	_ = saveProvider(t, api, base2, "openai-responses", "P3", "")

	if rec := doWithCatalog(t, sqlDB, store, http.MethodDelete, "/providers/"+p1, ""); rec.Code != http.StatusOK {
		t.Fatalf("delete p1: %d %s", rec.Code, body(rec))
	}
	if _, err := os.Stat(filepath.Join(dir, "a.json")); !os.IsNotExist(err) {
		t.Errorf("a.json after deleting p1: %v, want not-exist", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.json")); err != nil {
		t.Errorf("b.json after deleting p1: %v, want present", err)
	}

	// p3 still claims base2: deleting p2 keeps b's document.
	if rec := doWithCatalog(t, sqlDB, store, http.MethodDelete, "/providers/"+p2, ""); rec.Code != http.StatusOK {
		t.Fatalf("delete p2: %d %s", rec.Code, body(rec))
	}
	if _, err := os.Stat(filepath.Join(dir, "b.json")); err != nil {
		t.Errorf("b.json after deleting p2: %v, want present (p3 still claims base2)", err)
	}
}

// A row is gone after delete, its sealed key entry with it.
func TestDeleteProviderUserRow(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Mistral","baseUrl":"`+listOnlyBase(t)+`","apiKey":"k-1"}`)
	id := createdID(t, created)

	rec := do(t, sqlDB, http.MethodDelete, "/providers/"+id, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := body(rec); got != `{"message":"Provider deleted"}` {
		t.Errorf("body = %s, want delete message", got)
	}

	rec = do(t, sqlDB, http.MethodGet, "/providers", "")
	if strings.Contains(body(rec), `"Mistral"`) {
		t.Error("deleted provider still listed")
	}
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM vault_entries`).Scan(&n); err != nil {
		t.Fatalf("count vault entries: %v", err)
	}
	if n != 0 {
		t.Errorf("vault entries after provider delete = %d, want 0", n)
	}
}

func TestDeleteProviderNotFound(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodDelete, "/providers/nope", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	want := `{"message":"Provider \"nope\" not found"}`
	if got := body(rec); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// Deleting a provider is a SET NULL sweep on ownership: rows pinned
// to it lose their owner (default routing) while the id strings
// stay verbatim.
func TestDeleteProviderNullsModelOwner(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "d1", Name: "Del", Icon: "globe",
	})
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Mistral","baseUrl":"`+listOnlyBase(t)+`"}`)
	id := createdID(t, created)
	if _, err := sqlDB.Exec(
		`INSERT INTO cron_jobs (id, agent_id, time, frequency, model, provider_id, prompt)
		 VALUES ('j1', 'd1', '09:00', 'daily', 'mistral/m1', '` + id + `', 'digest')`,
	); err != nil {
		t.Fatalf("insert cron job: %v", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO heartbeat (agent_id, model, provider_id, enabled, duration, content)
		 VALUES ('d1', 'mistral/m1', '` + id + `', 0, '1hr', 'beat')`,
	); err != nil {
		t.Fatalf("insert heartbeat: %v", err)
	}

	if rec := do(t, sqlDB, http.MethodDelete, "/providers/"+id, ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	for _, row := range []struct{ query, what string }{
		{`SELECT model, provider_id FROM cron_jobs WHERE id = 'j1'`, "cron job"},
		{`SELECT model, provider_id FROM heartbeat WHERE agent_id = 'd1'`, "heartbeat"},
	} {
		var model any
		var owner any
		if err := sqlDB.QueryRow(row.query).Scan(&model, &owner); err != nil {
			t.Fatalf("read %s: %v", row.what, err)
		}
		if model != "mistral/m1" {
			t.Errorf("%s model after provider delete = %v, want mistral/m1 (stored verbatim)", row.what, model)
		}
		if owner != nil {
			t.Errorf("%s owner after provider delete = %v, want NULL (default routing)", row.what, owner)
		}
	}
}
