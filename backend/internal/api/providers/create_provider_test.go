package providers

// CreateProvider endpoint tests: uuid ids, validation answers, and
// the save-time connection check.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/modelcatalog/modelcatalogtest"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// A keyless create probes with the first listed model: a no-auth endpoint
// (local OpenAI-compatible server) saves; a dead URL saves nothing.
func TestCreateProviderKeylessProbesWithListModel(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"local-m1"}]}`})
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Ollama","baseUrl":"`+base+`/v1"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("no-auth status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	var created struct{ ID string }
	if err := json.Unmarshal([]byte(body(rec)), &created); err != nil {
		t.Fatalf("decode 201 body: %v", err)
	}
	// The id is a minted uuid - nothing derives from the name.
	if created.ID == "" || created.ID == "ollama" {
		t.Errorf("id = %q, want a non-empty uuid distinct from the name", created.ID)
	}
	if sent := posts(*requests); len(sent) != 1 ||
		!strings.Contains(sent[0], "POST /v1/responses model=local-m1 auth=no ") {
		t.Errorf("probe POSTs = %v, want one keyless probe with local-m1", sent)
	}

	rec = do(t, sqlDB, http.MethodGet, "/providers", "")
	wantEntry := `"hasKey":false`
	if !strings.Contains(body(rec), wantEntry) {
		t.Errorf("list missing entry %s (got %s)", wantEntry, body(rec))
	}

	sqlDB = testdb.Open(t, true)
	rec = do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Dead","baseUrl":"http://127.0.0.1:1/v1"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("keyless-dead status = %d, want 400", rec.Code)
	}
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM providers`).Scan(&n); err != nil {
		t.Fatalf("count providers: %v", err)
	}
	if n != 0 {
		t.Errorf("providers after dead keyless create = %d, want 0", n)
	}
}

// The protocol rides the row: anthropic saves and echoes back, an
// absent protocol means openai-responses, and any other spelling is a
// 400 that saves nothing.
func TestCreateProviderProtocol(t *testing.T) {
	anthropicURL, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"claude-m"}]}`})
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Claude","baseUrl":"`+anthropicURL+`","protocol":"anthropic"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("anthropic status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	rec = do(t, sqlDB, http.MethodGet, "/providers", "")
	if want := `"name":"Claude","baseUrl":"` + anthropicURL + `","protocol":"anthropic"`; !strings.Contains(body(rec), want) {
		t.Errorf("list missing %s (got %s)", want, body(rec))
	}

	url := listOnlyBase(t)
	sqlDB = testdb.Open(t, true)
	rec = do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Default","baseUrl":"`+url+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("default status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	rec = do(t, sqlDB, http.MethodGet, "/providers", "")
	if want := `"name":"Default","baseUrl":"` + url + `","protocol":"openai-responses"`; !strings.Contains(body(rec), want) {
		t.Errorf("list missing %s (got %s)", want, body(rec))
	}

	for _, rejected := range []string{"bogus", "openai"} {
		rec = do(t, sqlDB, http.MethodPost, "/providers",
			`{"name":"Bogus","baseUrl":"`+url+`","protocol":"`+rejected+`"}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", rejected, rec.Code)
		}
		if got, want := body(rec), `{"message":"protocol must be openai-responses or anthropic"}`; got != want {
			t.Errorf("%s body = %s, want %s", rejected, got, want)
		}
	}
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM providers`).Scan(&n); err != nil {
		t.Fatalf("count providers: %v", err)
	}
	if n != 1 {
		t.Errorf("providers after rejected protocol = %d, want 1 (nothing saved)", n)
	}
}

// An Anthropic create accepts a full Messages URL, stores the
// normalized base, and verifies keyless: one listing read, then one prompt probe.
func TestCreateProviderAnthropicProbe(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"claude-m"}]}`})
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Claude","baseUrl":"`+base+`/v1/messages","protocol":"anthropic"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	var stored string
	if err := sqlDB.QueryRow(`SELECT base_url FROM providers`).Scan(&stored); err != nil {
		t.Fatalf("read base_url: %v", err)
	}
	if stored != base {
		t.Errorf("stored base_url = %q, want normalized %q", stored, base)
	}
	if sent := posts(*requests); len(sent) != 1 ||
		!strings.Contains(sent[0], "POST /v1/messages model=claude-m auth=no ") {
		t.Errorf("probe POSTs = %v, want one keyless anthropic probe with claude-m", sent)
	}
}

// An auth-required Anthropic listing rejects a keyless save with the
// standard connection error and writes nothing; the keyed retry saves.
func TestCreateProviderAnthropicKeyRequired(t *testing.T) {
	base, _ := probeServer(t, probeServerOpts{key: "k-1", listing: `{"data":[{"id":"claude-m"}]}`})
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Claude","baseUrl":"`+base+`","protocol":"anthropic"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("keyless status = %d, want 400 (body %s)", rec.Code, body(rec))
	}
	if got := body(rec); !strings.Contains(got, "rejected the request (401) — key missing or invalid") {
		t.Errorf("keyless body = %s, want the auth rejection", got)
	}
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM providers`).Scan(&n); err != nil {
		t.Fatalf("count providers: %v", err)
	}
	if n != 0 {
		t.Errorf("providers after rejected keyless create = %d, want 0", n)
	}

	rec = do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Claude","baseUrl":"`+base+`","apiKey":"k-1","protocol":"anthropic"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("keyed status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
}

// A keyed create probes first: success saves, a rejected key saves
// nothing.
func TestCreateProviderProbe(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{key: "k-1", listing: `{"data":[{"id":"m1"}]}`})
	url := base + "/v1"

	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`","apiKey":"k-1"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("ok-key status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	if sent := posts(*requests); len(sent) != 1 ||
		!strings.Contains(sent[0], "POST /v1/responses model=m1 auth=yes ") {
		t.Errorf("probe POSTs = %v, want one keyed probe with m1", sent)
	}

	sqlDB = testdb.Open(t, true)
	rec = do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`","apiKey":"wrong"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad-key status = %d, want 400", rec.Code)
	}
	want := `{"message":"Connection check failed: endpoint rejected the request (401) — key missing or invalid"}`
	if got := body(rec); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM providers`).Scan(&n); err != nil {
		t.Fatalf("count providers: %v", err)
	}
	if n != 0 {
		t.Errorf("providers after rejected create = %d, want 0 (nothing saved)", n)
	}
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM vault_entries`).Scan(&n); err != nil {
		t.Fatalf("count vault entries: %v", err)
	}
	if n != 0 {
		t.Errorf("vault entries after rejected create = %d, want 0 (nothing sealed)", n)
	}
}

// A rejected key corrected in the next attempt saves: the cached listing
// failure is keyed by the key digest, so it cannot mask a retry.
func TestCreateProviderWrongKeyThenRightKey(t *testing.T) {
	base, _ := probeServer(t, probeServerOpts{key: "k-1", listing: `{"data":[{"id":"m1"}]}`})
	url := base + "/v1"
	sqlDB := testdb.Open(t, true)

	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`","apiKey":"wrong"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong-key status = %d, want 400 (body %s)", rec.Code, body(rec))
	}
	rec = do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`","apiKey":"k-1"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("right-key retry status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
}

// No model is known from the listing or the catalog, and a create has no
// custom models yet: the provider saves as is, without any prompt.
func TestCreateProviderNoModelSavesWithoutProbe(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{
		key:           "k-1",
		listingStatus: http.StatusNotFound,
		probe:         func(string) int { return http.StatusInternalServerError },
	})
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Listless","baseUrl":"`+base+`/v1","apiKey":"k-1"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("listless status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	if sent := posts(*requests); len(sent) != 0 {
		t.Errorf("probe POSTs = %v, want none when no model is known", sent)
	}
}

// An unreachable base URL fails the check the same way.
func TestCreateProviderProbeUnreachable(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Dead","baseUrl":"http://127.0.0.1:1/v1","apiKey":"k-1"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if got := body(rec); !strings.Contains(got, "Connection check failed: could not reach") {
		t.Errorf("body = %s, want could-not-reach failure", got)
	}
}

func TestCreateProviderValidation(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	cases := []struct {
		body string
		want string
	}{
		{`{"name":"  ","baseUrl":"https://x.dev"}`,
			`{"message":"Provider name is required"}`},
		{`{"name":"No URL"}`,
			`{"message":"Invalid baseUrl: must be an http(s) URL"}`},
		{`{"name":"No URL","baseUrl":"ftp://x.dev"}`,
			`{"message":"Invalid baseUrl: must be an http(s) URL"}`},
		{`{"name":"No URL","baseUrl":"x.dev"}`,
			`{"message":"Invalid baseUrl: must be an http(s) URL"}`},
		{`{"name":"Creds","baseUrl":"https://user:pass@x.dev/v1"}`,
			`{"message":"Invalid baseUrl: must be an http(s) URL"}`},
		{`{"name":"Query","baseUrl":"https://x.dev/v1?key=v"}`,
			`{"message":"Invalid baseUrl: must be an http(s) URL"}`},
		{`{"name":"Fragment","baseUrl":"https://x.dev/v1#frag"}`,
			`{"message":"Invalid baseUrl: must be an http(s) URL"}`},
		{`{"name":"No host","baseUrl":"http://:8080/v1"}`,
			`{"message":"Invalid baseUrl: must be an http(s) URL"}`},
		{`{"name":"Dot segments","baseUrl":"https://x.dev/a/../v1"}`,
			`{"message":"Invalid baseUrl: must be an http(s) URL"}`},
		{`not json`, `{"message":"Invalid request body"}`},
	}
	for _, tc := range cases {
		rec := do(t, sqlDB, http.MethodPost, "/providers", tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s status = %d, want 400", tc.body, rec.Code)
		}
		if got := body(rec); got != tc.want {
			t.Errorf("POST %s body = %s, want %s", tc.body, got, tc.want)
		}
	}
}

// A URL that looks like an Anthropic operation but is not one — /models
// without /v1 — is not repaired: the listing composed under it is absent
// and nothing else knows a model, so the provider saves with the base
// kept as typed.
func TestCreateProviderAnthropicNonOperationURLNotRepaired(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"claude-m"}]}`})
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Claude","baseUrl":"`+base+`/models","protocol":"anthropic"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	var stored string
	if err := sqlDB.QueryRow(`SELECT base_url FROM providers`).Scan(&stored); err != nil {
		t.Fatalf("read base_url: %v", err)
	}
	if stored != base+"/models" {
		t.Errorf("stored base_url = %q, want the unrepaired %q", stored, base+"/models")
	}
	if sent := posts(*requests); len(sent) != 0 {
		t.Errorf("probe POSTs = %v, want none when no model is known", sent)
	}
}

// A vault entry that exists but does not open is a real failure: the
// save probe and the listing paths fail closed with 500 instead of
// probing keyless.
func TestProviderVaultReadFailureFailsClosed(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+listOnlyBase(t)+`"}`)
	id := createdID(t, created)
	if _, err := sqlDB.Exec(
		`INSERT INTO vault_entries (vault, name, kind, envelope, meta, updated_at)
		 VALUES ('runtime', ?, 'provider', 'bm90LWEtY2lwaGVydGV4dA==', '', 0)
		 ON CONFLICT(vault, name) DO UPDATE SET envelope = excluded.envelope`,
		ProviderEntryName(id)); err != nil {
		t.Fatalf("seed tampered entry: %v", err)
	}

	for _, tc := range []struct {
		method, target, body string
	}{
		{http.MethodPatch, "/providers/" + id, `{"protocol":"anthropic"}`},
		{http.MethodGet, "/models", ""},
		{http.MethodGet, "/providers/" + id + "/models", ""},
	} {
		rec := do(t, sqlDB, tc.method, tc.target, tc.body)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s %s = %d, want 500 (body %s)", tc.method, tc.target, rec.Code, body(rec))
		}
	}
}

// A tampered key entry must not lock the operator out of repairing it:
// replacing or removing the key, and name-only edits, never read the
// stored credential.
func TestUpdateProviderRepairsTamperedKey(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+listOnlyBase(t)+`"}`)
	id := createdID(t, created)
	tamper := func() {
		t.Helper()
		if _, err := sqlDB.Exec(
			`INSERT INTO vault_entries (vault, name, kind, envelope, meta, updated_at)
			 VALUES ('runtime', ?, 'provider', 'bm90LWEtY2lwaGVydGV4dA==', '', 0)
			 ON CONFLICT(vault, name) DO UPDATE SET envelope = excluded.envelope`,
			ProviderEntryName(id)); err != nil {
			t.Fatalf("seed tampered entry: %v", err)
		}
	}
	tamper()

	if rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"name":"Renamed"}`); rec.Code != http.StatusOK {
		t.Fatalf("name-only patch over a tampered key = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	if rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"apiKey":"replacement-key"}`); rec.Code != http.StatusOK {
		t.Fatalf("key replacement over a tampered entry = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	// The replacement resealed the entry; removal must survive a
	// tampered one too.
	tamper()
	if rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"apiKey":""}`); rec.Code != http.StatusOK {
		t.Fatalf("key removal over a tampered entry = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	if rec := do(t, sqlDB, http.MethodGet, "/providers", ""); !strings.Contains(body(rec), `"hasKey":false`) {
		t.Fatalf("provider after key removal = %s, want hasKey false", body(rec))
	}
}

// The provider row and its sealed key commit together: a failed key
// write leaves no provider behind.
func TestCreateProviderKeyWriteFailureLeavesNoRow(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	if _, err := sqlDB.Exec(
		`CREATE TRIGGER fail_vault_insert BEFORE INSERT ON vault_entries
		 BEGIN SELECT RAISE(ABORT, 'vault write failed'); END;`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+listOnlyBase(t)+`","apiKey":"k-1"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("create with a failing key write = %d, want 500 (body %s)", rec.Code, body(rec))
	}
	var providers, keys int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM providers`).Scan(&providers); err != nil {
		t.Fatalf("count providers: %v", err)
	}
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM vault_entries`).Scan(&keys); err != nil {
		t.Fatalf("count keys: %v", err)
	}
	if providers != 0 || keys != 0 {
		t.Fatalf("after a failed key write providers=%d keys=%d, want 0/0", providers, keys)
	}
}

// Saving a provider fetches its missing models.dev document before the
// connection check, so the probe model can come from the document even
// when the endpoint has no listing route. The map is read from disk.
func TestCreateProviderFetchesCatalogBeforeSaving(t *testing.T) {
	root, _ := probeServer(t, probeServerOpts{listingStatus: http.StatusNotFound})
	base := root + "/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		Docs: map[string]string{"a": `{"id":"a","models":{"m":{"type":"chat","limit":{"context":1000,"output":100}}}}`},
	})
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{base: {"a"}})
	store := modelcatalog.NewStore(dir, server.Client(), zerolog.Nop())
	sqlDB := testdb.Open(t, true)

	rec := doWithCatalog(t, sqlDB, store, http.MethodPost, "/providers",
		`{"name":"Catalog","baseUrl":"`+base+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	if server.DocHits("a") != 1 {
		t.Errorf("DocHits(a) = %d, want 1 (the add path fetches the missing document)", server.DocHits("a"))
	}
	if server.APIHits() != 0 || server.IndexHits() != 0 {
		t.Errorf("hits = (api %d, index %d), want (0, 0): the save never fetches the map or index",
			server.APIHits(), server.IndexHits())
	}
	if docs := store.For(base, apitypes.ProviderProtocolOpenAIResponses); docs.Context("m") != 1000 || docs.Output("m") != 100 {
		t.Errorf("limits(m) = (context %d, output %d), want (1000, 100)", docs.Context("m"), docs.Output("m"))
	}
}

// A base URL the stored map does not know: nothing is fetched, the
// provider saves, and the next refresh pass picks it up.
func TestCreateProviderUnknownBaseURLFetchesNothing(t *testing.T) {
	root, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	base := root + "/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		Docs: map[string]string{"a": `{"id":"a","models":{"m":{"type":"chat","limit":{"context":1000,"output":100}}}}`},
	})
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{"https://known.example/v1": {"a"}})
	store := modelcatalog.NewStore(dir, server.Client(), zerolog.Nop())
	sqlDB := testdb.Open(t, true)

	rec := doWithCatalog(t, sqlDB, store, http.MethodPost, "/providers",
		`{"name":"Unknown","baseUrl":"`+base+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	if server.APIHits() != 0 || server.IndexHits() != 0 || server.DocHits("a") != 0 {
		t.Errorf("hits = (api %d, index %d, doc a %d), want all 0", server.APIHits(), server.IndexHits(), server.DocHits("a"))
	}
	if store.For(base, apitypes.ProviderProtocolOpenAIResponses).Found() {
		t.Error("For after an unknown base URL = found, want no document")
	}
}

// A failed catalog fetch never blocks the save: the provider is stored
// with no document, and its live listing keeps working.
func TestCreateProviderSavesWhenCatalogFetchFails(t *testing.T) {
	root, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	base := root + "/v1"
	server := modelcatalogtest.NewServer(t, modelcatalogtest.Fixture{
		Docs:      map[string]string{"a": `{"id":"a","models":{"m":{"type":"chat"}}}`},
		DocStatus: map[string]int{"a": http.StatusInternalServerError},
	})
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{base: {"a"}})
	store := modelcatalog.NewStore(dir, server.Client(), zerolog.Nop())
	sqlDB := testdb.Open(t, true)

	rec := doWithCatalog(t, sqlDB, store, http.MethodPost, "/providers",
		`{"name":"Catalog","baseUrl":"`+base+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	if server.DocHits("a") != 1 {
		t.Errorf("DocHits(a) = %d, want 1 (the save tried)", server.DocHits("a"))
	}
	if store.For(base, apitypes.ProviderProtocolOpenAIResponses).Found() {
		t.Error("For after a failed catalog fetch = found, want no document")
	}
}

// shortCatalogBudget shrinks the save path's catalog wait so a hanging
// models.dev costs the test milliseconds, not seconds.
func shortCatalogBudget(t *testing.T) {
	t.Helper()
	previous := catalogFetchTimeout
	catalogFetchTimeout = 50 * time.Millisecond
	t.Cleanup(func() { catalogFetchTimeout = previous })
}

// A hanging models.dev must not stall the save: the wait is bounded, the
// connection check runs, and the provider is stored with no document.
func TestCreateProviderBoundsCatalogFetch(t *testing.T) {
	shortCatalogBudget(t)
	root, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	base := root + "/v1"
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{base: {"a"}})
	store := modelcatalog.NewStore(dir, modelcatalogtest.HangingClient(), zerolog.Nop())
	sqlDB := testdb.Open(t, true)

	start := time.Now()
	rec := doWithCatalog(t, sqlDB, store, http.MethodPost, "/providers",
		`{"name":"Slow catalog","baseUrl":"`+base+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("save took %s with a hanging catalog, want within the budget", elapsed)
	}
	if store.For(base, apitypes.ProviderProtocolOpenAIResponses).Found() {
		t.Error("For after a hung catalog fetch = found, want no document")
	}
}

// The document fetch is detached from the request: the save waits its
// budget, the request context ends with the handler, and the fetch still
// runs to completion on its own context.
func TestCreateProviderFetchOutlivesTheRequest(t *testing.T) {
	shortCatalogBudget(t)
	root, _ := probeServer(t, probeServerOpts{listingStatus: http.StatusNotFound})
	base := root + "/v1"
	release := make(chan struct{})
	client := &http.Client{Transport: modelcatalogtest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-release
		if err := r.Context().Err(); err != nil {
			t.Errorf("document request context ended before the fetch: %v", err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"a","models":{"m":{"type":"chat","limit":{"context":1000,"output":100}}}}`)),
			Request:    r,
		}, nil
	})}
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{base: {"a"}})
	store := modelcatalog.NewStore(dir, client, zerolog.Nop())
	sqlDB := testdb.Open(t, true)

	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequest(http.MethodPost, "/providers",
		strings.NewReader(`{"name":"Slow","baseUrl":"`+base+`"}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	providerAPIWithCatalog(t, sqlDB, store).ServeHTTP(rec, req)
	cancel()
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	close(release)
	waitForStored(t, store, base)
}

// waitForStored polls until the store holds a document for base.
func waitForStored(t *testing.T, store *modelcatalog.Store, base string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if store.For(base, apitypes.ProviderProtocolOpenAIResponses).Found() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("document not stored within 5s")
}
