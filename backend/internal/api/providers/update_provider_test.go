package providers

// UpdateProvider endpoint tests: patch semantics, the models
// replace, system-provider attach, and the save-time connection
// check.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// Absent fields are no-ops; a withheld apiKey keeps the stored key.
func TestUpdateProviderPatchKeepsAbsentFields(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	url := keylessOpenAI(t).URL()
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Mistral","baseUrl":"`+url+`"}`)
	id := createdID(t, created)
	patch := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"name":"Mistral Pro"}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", patch.Code)
	}
	want := `{"id":"` + id + `","name":"Mistral Pro","baseUrl":"` + url + `","protocol":"openai","hasKey":false,"models":[]}`
	if got := body(patch); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// A protocol patch is validated and saved; an absent field keeps the
// stored protocol.
func TestUpdateProviderProtocol(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	url := anthropicFixture(t, "").URL()
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Claude","baseUrl":"`+url+`","protocol":"anthropic"}`)
	id := createdID(t, created)

	patch := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"name":"Claude 2"}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("rename status = %d, want 200", patch.Code)
	}
	if want := `"protocol":"anthropic"`; !containsStr(body(patch), want) {
		t.Errorf("rename body = %s, want it to keep %s", body(patch), want)
	}

	// A protocol switch re-probes, and one fixture session speaks one
	// protocol: the patch moves the base URL to the OpenAI session too.
	openaiURL := keylessOpenAI(t).URL()
	patch = do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"protocol":"openai","baseUrl":"`+openaiURL+`"}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("protocol patch status = %d, want 200", patch.Code)
	}
	if want := `"protocol":"openai"`; !containsStr(body(patch), want) {
		t.Errorf("protocol body = %s, want %s", body(patch), want)
	}
	var protocol string
	if err := sqlDB.QueryRow(`SELECT protocol FROM providers WHERE id = ?`, id).Scan(&protocol); err != nil {
		t.Fatalf("read protocol: %v", err)
	}
	if protocol != "openai" {
		t.Errorf("stored protocol = %q, want openai", protocol)
	}

	// An explicit empty protocol is not "absent": it must not fall
	// through the create default and rewrite the row.
	for _, raw := range []string{`""`, `"   "`} {
		patch = do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"protocol":`+raw+`}`)
		if patch.Code != http.StatusBadRequest {
			t.Fatalf("empty protocol %s status = %d, want 400", raw, patch.Code)
		}
		if got, want := body(patch), `{"message":"protocol must be openai or anthropic"}`; got != want {
			t.Errorf("empty protocol body = %s, want %s", got, want)
		}
		if err := sqlDB.QueryRow(`SELECT protocol FROM providers WHERE id = ?`, id).Scan(&protocol); err != nil {
			t.Fatalf("read protocol: %v", err)
		}
		if protocol != "openai" {
			t.Errorf("stored protocol after empty patch = %q, want openai (unchanged)", protocol)
		}
	}

	patch = do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"protocol":"bogus"}`)
	if patch.Code != http.StatusBadRequest {
		t.Fatalf("bogus status = %d, want 400", patch.Code)
	}
	if got, want := body(patch), `{"message":"protocol must be openai or anthropic"}`; got != want {
		t.Errorf("bogus body = %s, want %s", got, want)
	}
	if err := sqlDB.QueryRow(`SELECT protocol FROM providers WHERE id = ?`, id).Scan(&protocol); err != nil {
		t.Fatalf("read protocol: %v", err)
	}
	if protocol != "openai" {
		t.Errorf("stored protocol after rejection = %q, want openai (nothing saved)", protocol)
	}
}

// The models list is replaced wholesale as entries; an empty list
// clears the custom models.
func TestUpdateProviderModelsReplace(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	url := keylessOpenAI(t).URL()
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`"}`)
	id := createdID(t, created)

	patch := do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"models":[{"id":"f/m2"},{"id":"f/m1"}]}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", patch.Code)
	}
	want := `{"id":"` + id + `","name":"Fake","baseUrl":"` + url + `","protocol":"openai","hasKey":false,"models":[{"id":"f/m1"},{"id":"f/m2"}]}`
	if got := body(patch); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}

	patch = do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"models":[]}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("clear status = %d, want 200", patch.Code)
	}
	var cleared struct {
		Models []apitypes.ProviderModel `json:"models"`
	}
	if err := json.Unmarshal([]byte(body(patch)), &cleared); err != nil {
		t.Fatalf("decode cleared body: %v", err)
	}
	if len(cleared.Models) != 0 {
		t.Errorf("body = %s, want cleared models", body(patch))
	}
}

// Context windows ride each declared model entry: a supplied list
// replaces the stored one wholesale, a window-free entry clears it,
// and the GET catalog carries the values back.
func TestUpdateProviderModelWindowsReplace(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	url := keylessOpenAI(t).URL()
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`"}`)
	id := createdID(t, created)

	patch := do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"models":[{"id":"f/m2","contextWindow":8192},{"id":"f/m1","contextWindow":200000}]}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", patch.Code)
	}
	// Entries marshal in id order with the declared window beside it.
	if want := `"models":[{"id":"f/m1","contextWindow":200000},{"id":"f/m2","contextWindow":8192}]`; !containsStr(body(patch), want) {
		t.Errorf("body = %s, want it to carry %s", body(patch), want)
	}

	rec := do(t, sqlDB, http.MethodGet, "/providers", "")
	if want := `"models":[{"id":"f/m1","contextWindow":200000},{"id":"f/m2","contextWindow":8192}]`; !containsStr(body(rec), want) {
		t.Errorf("GET body = %s, want it to carry %s", body(rec), want)
	}

	patch = do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"models":[{"id":"f/m1"},{"id":"f/m2"}]}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("clear status = %d, want 200", patch.Code)
	}
	if want := `"models":[{"id":"f/m1"},{"id":"f/m2"}]`; !containsStr(body(patch), want) {
		t.Errorf("cleared body = %s, want it to carry %s", body(patch), want)
	}
	rec = do(t, sqlDB, http.MethodGet, "/providers", "")
	if got := body(rec); containsStr(got, "contextWindow") {
		t.Errorf("cleared windows leaked: %s", got)
	}
}

// Model entries are non-empty unique ids and a declared window is a
// real token count; violations are 400s that name the rule.
func TestUpdateProviderModelEntriesValidation(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+keylessOpenAI(t).URL()+`"}`)
	id := createdID(t, created)

	cases := []struct {
		body string
		want string
	}{
		{`{"models":[{"id":"f/m1","contextWindow":-5}]}`, `{"message":"Context window must be a positive token count"}`},
		{`{"models":[{"id":"f/m1","contextWindow":10000001}]}`, `{"message":"Context window must be at most 10000000 tokens"}`},
		{`{"models":[{"id":"","contextWindow":100}]}`, `{"message":"Model id cannot be empty"}`},
		{`{"models":[{"id":"f/m1"},{"id":"f/m1"}]}`, `{"message":"Duplicate model id \"f/m1\""}`},
	}
	for _, tc := range cases {
		rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s status = %d, want 400", tc.body, rec.Code)
		}
		if got := body(rec); got != tc.want {
			t.Errorf("PATCH %s body = %s, want %s", tc.body, got, tc.want)
		}
	}

	// A window of zero is "not declared", not an error.
	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"models":[{"id":"f/m1","contextWindow":0}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("zero window status = %d, want 200", rec.Code)
	}

	// The entries cap keeps one wholesale replace cheap to validate.
	var bigBody strings.Builder
	bigBody.WriteString(`{"models":[`)
	for i := range 513 {
		if i > 0 {
			bigBody.WriteByte(',')
		}
		fmt.Fprintf(&bigBody, `{"id":"f/m%d","contextWindow":100}`, i)
	}
	bigBody.WriteString("]}")
	rec = do(t, sqlDB, http.MethodPatch, "/providers/"+id, bigBody.String())
	if rec.Code != http.StatusBadRequest {
		t.Errorf("entries cap status = %d, want 400", rec.Code)
	}
	if got, want := body(rec), `{"message":"Too many model entries (max 512)"}`; got != want {
		t.Errorf("entries cap body = %s, want %s", got, want)
	}

	// The PATCH body itself is size-capped: a fast oversized upload
	// fails the decode instead of costing memory.
	rec = do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"apiKey":"`+strings.Repeat("a", 2<<20)+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("oversized body status = %d, want 400", rec.Code)
	}
}

// Custom ids are globally unique across providers: a claim on an id
// another provider owns is a 409, and the rejected replace changes
// nothing (the write is one atomic statement).
func TestUpdateProviderModelOwnedByAnother(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	url := keylessOpenAI(t).URL()
	first := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"One","baseUrl":"`+url+`"}`)
	id1 := createdID(t, first)
	if rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id1, `{"models":[{"id":"one/m1"}]}`); rec.Code != http.StatusOK {
		t.Fatalf("seed models: %d", rec.Code)
	}
	second := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Two","baseUrl":"`+url+`"}`)
	id2 := createdID(t, second)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id2,
		`{"models":[{"id":"two/m1"},{"id":"one/m1"}]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	want := `{"message":"Model \"one/m1\" already belongs to another provider"}`
	if got := body(rec); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	// Atomic: the rejected list saved nothing — provider Two keeps
	// an empty custom list.
	rec = do(t, sqlDB, http.MethodGet, "/providers", "")
	if containsStr(rec.Body.String(), "two/m1") {
		t.Errorf("rejected replace leaked partial state: %s", body(rec))
	}
}

// A patch touching the key (or URL) probes the effective connection
// first: a rejected or detached key changes nothing, a good one
// saves.
func TestUpdateProviderProbe(t *testing.T) {
	url := keyedOpenAI(t).URL()

	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`","apiKey":"k-1"}`)
	id := createdID(t, created)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"apiKey":"wrong"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad-key status = %d, want 400", rec.Code)
	}
	want := `{"message":"Connection check failed: endpoint rejected the request (401) — key missing or invalid"}`
	if got := body(rec); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	// Nothing saved: the stored key survives.
	rec = do(t, sqlDB, http.MethodGet, "/providers", "")
	if want := `"id":"` + id + `","name":"Fake","baseUrl":"` + url + `","protocol":"openai","hasKey":true`; !containsStr(body(rec), want) {
		t.Errorf("rejected key was saved: %s", body(rec))
	}

	// Detaching the key from an auth-required endpoint is a broken
	// configuration: rejected, nothing saved.
	rec = do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"apiKey":""}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("detach status = %d, want 400", rec.Code)
	}
	if got := body(rec); !containsStr(got, "key missing or invalid") {
		t.Errorf("body = %s, want key-missing failure", got)
	}

	// A patch not touching the connection doesn't probe.
	rec = do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"name":"Fake 2"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("name-only status = %d, want 200", rec.Code)
	}
	if want := `"hasKey":true`; !containsStr(body(rec), want) {
		t.Errorf("body = %s, want hasKey true", body(rec))
	}
}

// A create body is size-capped like a patch: a fast oversized upload
// fails the decode instead of costing memory.
func TestCreateProviderRejectsOversizedBody(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Big","baseUrl":"`+keylessOpenAI(t).URL()+`","apiKey":"`+strings.Repeat("a", 2<<20)+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("oversized create status = %d, want 400", rec.Code)
	}
}

// Clearing the key with an explicit empty string removes the vault
// entry when the keyless connection still checks out.
func TestUpdateProviderClearKey(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Local","baseUrl":"`+keylessOpenAI(t).URL()+`","apiKey":"k-1"}`)
	id := createdID(t, created)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"apiKey":""}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear status = %d, want 200", rec.Code)
	}
	if want := `"hasKey":false`; !containsStr(body(rec), want) {
		t.Errorf("body = %s, want hasKey false", body(rec))
	}
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM vault_entries`).Scan(&n); err != nil {
		t.Fatalf("count vault entries: %v", err)
	}
	if n != 0 {
		t.Errorf("vault entries after clear = %d, want 0", n)
	}
}

// A baseUrl patch re-probes with the stored key: moving to a dead
// URL changes nothing.
func TestUpdateProviderBaseUrlReprobes(t *testing.T) {
	url := keyedOpenAI(t).URL()
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`","apiKey":"k-1"}`)
	id := createdID(t, created)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"baseUrl":"http://127.0.0.1:1/v1"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if got := body(rec); !containsStr(got, "Connection check failed: could not reach") {
		t.Errorf("body = %s, want could-not-reach failure", got)
	}
	// The stored URL survived the rejected patch.
	rec = do(t, sqlDB, http.MethodGet, "/providers", "")
	if want := `"baseUrl":"` + url + `"`; !containsStr(body(rec), want) {
		t.Errorf("rejected baseUrl was saved: %s", body(rec))
	}
}

func TestUpdateProviderNotFound(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPatch, "/providers/nope", `{"name":"X"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	want := `{"message":"Provider \"nope\" not found"}`
	if got := body(rec); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// createdID extracts {id} from a 201 body.
func createdID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var created struct{ ID string }
	if err := json.Unmarshal([]byte(body(rec)), &created); err != nil {
		t.Fatalf("decode 201 body: %v", err)
	}
	return created.ID
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// A protocol change re-probes the effective route: an OpenAI-only
// endpoint rejects the Anthropic listing, and the patch changes
// nothing.
func TestUpdateProviderProtocolReprobes(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	url := keylessOpenAI(t).URL()
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Dual","baseUrl":"`+url+`"}`)
	id := createdID(t, created)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"protocol":"anthropic"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", rec.Code, body(rec))
	}
	var protocol string
	if err := sqlDB.QueryRow(`SELECT protocol FROM providers WHERE id = ?`, id).Scan(&protocol); err != nil {
		t.Fatalf("read protocol: %v", err)
	}
	if protocol != "openai" {
		t.Errorf("stored protocol = %q, want openai (rejected patch changed nothing)", protocol)
	}
}

// The row and its key follow one transaction: a failed key write leaves
// the previous name, connection, and credential untouched.
func TestUpdateProviderKeyWriteFailureLeavesRowUnchanged(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	base := keylessOpenAI(t).URL()
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+base+`","apiKey":"old-key"}`)
	id := createdID(t, created)
	var oldEnvelope string
	if err := sqlDB.QueryRow(
		`SELECT envelope FROM vault_entries WHERE name = ?`, ProviderEntryName(id)).Scan(&oldEnvelope); err != nil {
		t.Fatalf("read old envelope: %v", err)
	}
	if _, err := sqlDB.Exec(
		`CREATE TRIGGER fail_vault_update BEFORE UPDATE ON vault_entries
		 BEGIN SELECT RAISE(ABORT, 'vault write failed'); END;`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"name":"Renamed","apiKey":"new-key"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("update with a failing key write = %d, want 500 (body %s)", rec.Code, body(rec))
	}
	var name, gotBase, envelope string
	if err := sqlDB.QueryRow(
		`SELECT p.name, p.base_url, v.envelope FROM providers p
		 JOIN vault_entries v ON v.name = ?
		 WHERE p.id = ?`, ProviderEntryName(id), id).Scan(&name, &gotBase, &envelope); err != nil {
		t.Fatalf("read provider: %v", err)
	}
	if name != "Fake" || gotBase != base || envelope != oldEnvelope {
		t.Fatalf("after a failed key write name=%q base=%q envelopeChanged=%v, want the old row",
			name, gotBase, envelope != oldEnvelope)
	}
}
