package providers

// CreateProvider endpoint tests: uuid ids, validation answers, and
// the save-time connection check.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/utils/testprovider"
)

// A keyless create still probes: a no-auth endpoint (local
// OpenAI-compatible server) saves; a dead URL saves nothing.
func TestCreateProviderKeylessProbes(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Ollama","baseUrl":"`+keylessOpenAI(t).URL()+`"}`)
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
// absent protocol means openai, and any other spelling is a 400 that
// saves nothing.
func TestCreateProviderProtocol(t *testing.T) {
	anthropicURL := anthropicFixture(t, "").URL()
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

	url := keylessOpenAI(t).URL()
	sqlDB = testdb.Open(t, true)
	rec = do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Default","baseUrl":"`+url+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("default status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	rec = do(t, sqlDB, http.MethodGet, "/providers", "")
	if want := `"name":"Default","baseUrl":"` + url + `","protocol":"openai"`; !strings.Contains(body(rec), want) {
		t.Errorf("list missing %s (got %s)", want, body(rec))
	}

	rec = do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Bogus","baseUrl":"`+url+`","protocol":"bogus"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bogus status = %d, want 400", rec.Code)
	}
	if got, want := body(rec), `{"message":"protocol must be openai or anthropic"}`; got != want {
		t.Errorf("bogus body = %s, want %s", got, want)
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
// normalized base, and probes the /v1/models route keyless.
func TestCreateProviderAnthropicProbe(t *testing.T) {
	sess := anthropicFixture(t, "")
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Claude","baseUrl":"`+sess.URL()+`/v1/messages","protocol":"anthropic"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
	var stored string
	if err := sqlDB.QueryRow(`SELECT base_url FROM providers`).Scan(&stored); err != nil {
		t.Fatalf("read base_url: %v", err)
	}
	if stored != sess.URL() {
		t.Errorf("stored base_url = %q, want normalized %q", stored, sess.URL())
	}
}

// An auth-required Anthropic listing rejects a keyless save with the
// standard connection error and writes nothing; the keyed retry saves.
func TestCreateProviderAnthropicKeyRequired(t *testing.T) {
	sess := anthropicFixture(t, "k-1", testprovider.ModelSpec{ID: "claude-both", Context: 200000, Output: 64000})
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Claude","baseUrl":"`+sess.URL()+`","protocol":"anthropic"}`)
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
		`{"name":"Claude","baseUrl":"`+sess.URL()+`","apiKey":"k-1","protocol":"anthropic"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("keyed status = %d, want 201 (body %s)", rec.Code, body(rec))
	}
}

// A keyed create probes first: success saves, a rejected key saves
// nothing.
func TestCreateProviderProbe(t *testing.T) {
	url := keyedOpenAI(t).URL()

	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`","apiKey":"k-1"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("ok-key status = %d, want 201 (body %s)", rec.Code, body(rec))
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
// without /v1 — is not repaired: the probe composes /models/v1/models,
// fails, and writes nothing.
func TestCreateProviderAnthropicNonOperationURLNotRepaired(t *testing.T) {
	sess := anthropicFixture(t, "")
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Claude","baseUrl":"`+sess.URL()+`/models","protocol":"anthropic"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", rec.Code, body(rec))
	}
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM providers`).Scan(&n); err != nil {
		t.Fatalf("count providers: %v", err)
	}
	if n != 0 {
		t.Errorf("providers after rejected probe = %d, want 0", n)
	}
}

// A vault entry that exists but does not open is a real failure: the
// save probe and the listing paths fail closed with 500 instead of
// probing keyless.
func TestProviderVaultReadFailureFailsClosed(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+keylessOpenAI(t).URL()+`"}`)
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
		{http.MethodPatch, "/providers/" + id, `{"protocol":"openai"}`},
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
		`{"name":"Fake","baseUrl":"`+keylessOpenAI(t).URL()+`"}`)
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
		`{"name":"Fake","baseUrl":"`+keylessOpenAI(t).URL()+`","apiKey":"k-1"}`)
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
