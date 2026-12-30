package providers

// UpdateProvider endpoint tests: patch semantics, the models
// replace, system-provider attach, and the save-time connection
// check.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/modelcatalog/modelcatalogtest"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// Absent fields are no-ops; a withheld apiKey keeps the stored key.
func TestUpdateProviderPatchKeepsAbsentFields(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	url := listOnlyBase(t)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Mistral","baseUrl":"`+url+`"}`)
	id := createdID(t, created)
	patch := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"name":"Mistral Pro"}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", patch.Code)
	}
	want := `{"id":"` + id + `","name":"Mistral Pro","baseUrl":"` + url + `","protocol":"openai-responses","hasKey":false,"models":[]}`
	if got := body(patch); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// A protocol patch is validated and saved; an absent field keeps the
// stored protocol.
func TestUpdateProviderProtocol(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	url := anthropicProbe(t).URL()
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
	openaiURL := listOnlyBase(t)
	patch = do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"protocol":"openai-responses","baseUrl":"`+openaiURL+`"}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("protocol patch status = %d, want 200", patch.Code)
	}
	if want := `"protocol":"openai-responses"`; !containsStr(body(patch), want) {
		t.Errorf("protocol body = %s, want %s", body(patch), want)
	}
	var protocol string
	if err := sqlDB.QueryRow(`SELECT protocol FROM providers WHERE id = ?`, id).Scan(&protocol); err != nil {
		t.Fatalf("read protocol: %v", err)
	}
	if protocol != "openai-responses" {
		t.Errorf("stored protocol = %q, want openai-responses", protocol)
	}

	// An explicit empty protocol is not "absent": it must not fall
	// through the create default and rewrite the row.
	for _, raw := range []string{`""`, `"   "`} {
		patch = do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"protocol":`+raw+`}`)
		if patch.Code != http.StatusBadRequest {
			t.Fatalf("empty protocol %s status = %d, want 400", raw, patch.Code)
		}
		if got, want := body(patch), `{"message":"protocol must be openai-responses or anthropic"}`; got != want {
			t.Errorf("empty protocol body = %s, want %s", got, want)
		}
		if err := sqlDB.QueryRow(`SELECT protocol FROM providers WHERE id = ?`, id).Scan(&protocol); err != nil {
			t.Fatalf("read protocol: %v", err)
		}
		if protocol != "openai-responses" {
			t.Errorf("stored protocol after empty patch = %q, want openai-responses (unchanged)", protocol)
		}
	}

	for _, rejected := range []string{"bogus", "openai"} {
		patch = do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"protocol":"`+rejected+`"}`)
		if patch.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", rejected, patch.Code)
		}
		if got, want := body(patch), `{"message":"protocol must be openai-responses or anthropic"}`; got != want {
			t.Errorf("%s body = %s, want %s", rejected, got, want)
		}
		if err := sqlDB.QueryRow(`SELECT protocol FROM providers WHERE id = ?`, id).Scan(&protocol); err != nil {
			t.Fatalf("read protocol: %v", err)
		}
		if protocol != "openai-responses" {
			t.Errorf("stored protocol after %s rejection = %q, want openai-responses (nothing saved)", rejected, protocol)
		}
	}
}

// The models list is replaced wholesale as entries; an empty list
// clears the custom models.
func TestUpdateProviderModelsReplace(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	url := listOnlyBase(t)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`"}`)
	id := createdID(t, created)

	patch := do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"models":[{"id":"f/m2"},{"id":"f/m1"}]}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", patch.Code)
	}
	want := `{"id":"` + id + `","name":"Fake","baseUrl":"` + url + `","protocol":"openai-responses","hasKey":false,"models":[{"id":"f/m1"},{"id":"f/m2"}]}`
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

// An empty replacement list sends no prompt: nothing is new.
func TestUpdateProviderEmptyModelsSendsNoProbe(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	sqlDB := testdb.Open(t, true)
	id := createdID(t, do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+base+`/v1"}`))
	before := len(posts(*requests))
	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"models":[]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	if after := len(posts(*requests)); after != before {
		t.Fatalf("probe POSTs went from %d to %d, want none for an empty list", before, after)
	}
}

func recordCounts(t *testing.T, sqlDB *sql.DB) [4]int {
	t.Helper()
	var out [4]int
	for i, table := range []string{"threads", "thread_messages", "agent_activity", "lifecycle_journal"} {
		if err := sqlDB.QueryRow("SELECT count(*) FROM " + table).Scan(&out[i]); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
	}
	return out
}

// A probe is not a run: neither the connection check nor a new-entry
// probe leaves a thread, message, journal or activity row.
func TestProviderProbesLeaveNoRecord(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	sqlDB := testdb.Open(t, true)
	before := recordCounts(t, sqlDB)
	id := createdID(t, do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+base+`/v1"}`))
	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"models":[{"id":"m2","isNew":true}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	if got := len(posts(*requests)); got != 2 {
		t.Fatalf("probe POSTs = %d, want 2 (the create's connection check and the new entry)", got)
	}
	if after := recordCounts(t, sqlDB); after != before {
		t.Fatalf("records before %v, after %v, want unchanged", before, after)
	}
}

// Context windows ride each declared model entry: a supplied list
// replaces the stored one wholesale, a window-free entry clears it,
// and the GET catalog carries the values back.
func TestUpdateProviderModelWindowsReplace(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	url := listOnlyBase(t)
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
		`{"name":"Fake","baseUrl":"`+listOnlyBase(t)+`"}`)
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
	url := listOnlyBase(t)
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
	url := keyedProbe(t).URL()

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
	if want := `"id":"` + id + `","name":"Fake","baseUrl":"` + url + `","protocol":"openai-responses","hasKey":true`; !containsStr(body(rec), want) {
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

// A patch that leaves the connection unchanged does not re-run the
// provider check: only the custom models it submits are probed.
func TestUpdateProviderUnchangedConnectionSkipsProviderCheck(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	url := base + "/v1"
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`"}`)
	id := createdID(t, created)
	before := len(*requests)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"name":"Renamed","baseUrl":"`+url+`","models":[{"id":"u1","isNew":true}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	sent := posts((*requests)[before:])
	if len(sent) != 1 || !strings.Contains(sent[0], "POST /v1/responses model=u1 ") {
		t.Fatalf("probe POSTs after the patch = %v, want only model=u1", sent)
	}
}

// A typed key is a connection change: the provider check runs again.
func TestUpdateProviderTypedKeyStillVerifies(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	url := base + "/v1"
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`","apiKey":"k1"}`)
	id := createdID(t, created)
	before := len(*requests)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"apiKey":"k2"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	sent := posts((*requests)[before:])
	if len(sent) != 1 || !strings.Contains(sent[0], "POST /v1/responses model=m1 auth=yes ") {
		t.Fatalf("probe POSTs after the key patch = %v, want one with model=m1 auth=yes", sent)
	}
}

// An explicit empty key removes the credential: the provider check runs
// keyless.
func TestUpdateProviderClearedKeyVerifiesKeyless(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	url := base + "/v1"
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+url+`","apiKey":"k1"}`)
	id := createdID(t, created)
	before := len(*requests)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"apiKey":""}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	sent := posts((*requests)[before:])
	if len(sent) != 1 || !strings.Contains(sent[0], "POST /v1/responses model=m1 auth=no ") {
		t.Fatalf("probe POSTs after clearing the key = %v, want one with model=m1 auth=no", sent)
	}
}

// A create body is size-capped like a patch: a fast oversized upload
// fails the decode instead of costing memory.
func TestCreateProviderRejectsOversizedBody(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Big","baseUrl":"`+listOnlyBase(t)+`","apiKey":"`+strings.Repeat("a", 2<<20)+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("oversized create status = %d, want 400", rec.Code)
	}
}

// Clearing the key with an explicit empty string removes the vault
// entry when the keyless connection still checks out.
func TestUpdateProviderClearKey(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Local","baseUrl":"`+listOnlyBase(t)+`","apiKey":"k-1"}`)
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
	url := keyedProbe(t).URL()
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

// openaiOnlyServer speaks only the OpenAI protocol at /oai: the listing
// and responses routes answer, the Anthropic routes are 404. messages
// counts probe POSTs to the Anthropic route.
func openaiOnlyServer(t *testing.T) (base string, messages *atomic.Int32) {
	t.Helper()
	messages = &atomic.Int32{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oai/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
	})
	mux.HandleFunc("POST /oai/responses", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":0,"model":"m1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	})
	mux.HandleFunc("POST /oai/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		messages.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"not_found_error","message":"not found"}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + "/oai", messages
}

// A protocol edit follows the same sequence as any connection edit, on
// the new protocol. To an endpoint with no listing for it and no other
// model known, the provider saves with no system models.
func TestUpdateProviderProtocolToListlessEndpointSaves(t *testing.T) {
	base, messages := openaiOnlyServer(t)
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Dual","baseUrl":"`+base+`"}`)
	id := createdID(t, created)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"protocol":"anthropic"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	var protocol string
	if err := sqlDB.QueryRow(`SELECT protocol FROM providers WHERE id = ?`, id).Scan(&protocol); err != nil {
		t.Fatalf("read protocol: %v", err)
	}
	if protocol != "anthropic" {
		t.Errorf("stored protocol = %q, want anthropic", protocol)
	}
	if messages.Load() != 0 {
		t.Errorf("anthropic probes = %d, want 0 (no model known, nothing to probe)", messages.Load())
	}
}

// With an existing custom model, the same flip probes that model on the
// new protocol and blocks when the endpoint cannot serve it.
func TestUpdateProviderProtocolFlipProbesExistingCustom(t *testing.T) {
	base, messages := openaiOnlyServer(t)
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Dual","baseUrl":"`+base+`"}`)
	id := createdID(t, created)
	if rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"models":[{"id":"u1"}]}`); rec.Code != http.StatusOK {
		t.Fatalf("seed models: %d %s", rec.Code, body(rec))
	}

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"protocol":"anthropic"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", rec.Code, body(rec))
	}
	for _, want := range []string{`model \"u1\"`, "HTTP 404"} {
		if !strings.Contains(body(rec), want) {
			t.Errorf("body = %s, want it to name %q", body(rec), want)
		}
	}
	if messages.Load() != 1 {
		t.Errorf("anthropic probes = %d, want 1", messages.Load())
	}
	var protocol string
	if err := sqlDB.QueryRow(`SELECT protocol FROM providers WHERE id = ?`, id).Scan(&protocol); err != nil {
		t.Fatalf("read protocol: %v", err)
	}
	if protocol != "openai-responses" {
		t.Errorf("stored protocol = %q, want openai-responses (rejected patch changed nothing)", protocol)
	}
}

// Every entry marked isNew is probed: the first passes, the
// second fails the save and nothing is written.
func TestUpdateProviderModelsProbeEach(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{
		key:           "k-1",
		listingStatus: http.StatusNotFound,
		probe: func(model string) int {
			if model == "bad" {
				return http.StatusNotFound
			}
			return http.StatusOK
		},
	})
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+base+`/v1","apiKey":"k-1"}`)
	id := createdID(t, created)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"models":[{"id":"ok","isNew":true},{"id":"bad","isNew":true}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", rec.Code, body(rec))
	}
	for _, want := range []string{`model \"bad\"`, "HTTP 404"} {
		if !strings.Contains(body(rec), want) {
			t.Errorf("body = %s, want it to name %q", body(rec), want)
		}
	}
	sent := posts(*requests)
	if len(sent) != 2 || !strings.Contains(sent[0], "model=ok ") || !strings.Contains(sent[1], "model=bad ") {
		t.Errorf("probe POSTs = %v, want ok then bad", sent)
	}
	var stored string
	if err := sqlDB.QueryRow(`SELECT models FROM providers WHERE id = ?`, id).Scan(&stored); err != nil {
		t.Fatalf("read models: %v", err)
	}
	if stored != `[]` {
		t.Errorf("stored models = %s, want [] after a rejected save", stored)
	}
}

// A models-only patch probes with the stored key.
func TestUpdateProviderModelsOnlyPatchProbesWithStoredKey(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{key: "k-1", listingStatus: http.StatusNotFound})
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+base+`/v1","apiKey":"k-1"}`)
	id := createdID(t, created)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"models":[{"id":"u1","isNew":true}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	sent := posts(*requests)
	if len(sent) != 1 || !strings.Contains(sent[0], "POST /v1/responses model=u1 auth=yes ") {
		t.Errorf("probe POSTs = %v, want one keyed probe with u1", sent)
	}
}

// A name-only patch verifies nothing: no listing, no probe.
func TestUpdateProviderNoModelPatchSavesWithoutProbe(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{
		key:           "k-1",
		listingStatus: http.StatusNotFound,
		probe:         func(string) int { return http.StatusInternalServerError },
	})
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+base+`/v1","apiKey":"k-1"}`)
	id := createdID(t, created)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"name":"Renamed"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	if sent := posts(*requests); len(sent) != 0 {
		t.Errorf("probe POSTs = %v, want none for a name-only patch", sent)
	}
}

// Only entries marked isNew are probed on a list replace; an entry
// already stored stays as saved.
func TestUpdateProviderProbesOnlyNewEntries(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listingStatus: http.StatusNotFound})
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+base+`/v1"}`)
	id := createdID(t, created)
	if rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"models":[{"id":"old","isNew":true}]}`); rec.Code != http.StatusOK {
		t.Fatalf("seed models: %d %s", rec.Code, body(rec))
	}
	before := len(*requests)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"models":[{"id":"old"},{"id":"new","isNew":true}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	sent := posts((*requests)[before:])
	if len(sent) != 1 || !strings.Contains(sent[0], "model=new ") {
		t.Fatalf("probe POSTs after the second patch = %v, want one with model=new", sent)
	}
}

// isNew is a request-only hint: it never reaches the stored row or a
// response.
func TestUpdateProviderFlagIsNotStored(t *testing.T) {
	base, _ := probeServer(t, probeServerOpts{listingStatus: http.StatusNotFound})
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+base+`/v1"}`)
	id := createdID(t, created)
	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id,
		`{"models":[{"id":"u1","isNew":true}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	if containsStr(body(rec), "isNew") {
		t.Errorf("patch response carries isNew: %s", body(rec))
	}
	var stored string
	if err := sqlDB.QueryRow(`SELECT models FROM providers WHERE id = ?`, id).Scan(&stored); err != nil {
		t.Fatalf("read models: %v", err)
	}
	if containsStr(stored, "isNew") {
		t.Errorf("stored models carry isNew: %s", stored)
	}
	list := do(t, sqlDB, http.MethodGet, "/providers", "")
	if containsStr(body(list), "isNew") {
		t.Errorf("GET /providers carries isNew: %s", body(list))
	}
}

// An entry without isNew counts as already stored and is not probed.
func TestUpdateProviderEntryWithoutFlagIsNotProbed(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listingStatus: http.StatusNotFound})
	sqlDB := testdb.Open(t, true)
	created := do(t, sqlDB, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+base+`/v1"}`)
	id := createdID(t, created)
	before := len(*requests)

	rec := do(t, sqlDB, http.MethodPatch, "/providers/"+id, `{"models":[{"id":"x"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, body(rec))
	}
	if sent := posts((*requests)[before:]); len(sent) != 0 {
		t.Errorf("probe POSTs = %v, want none for an entry without isNew", sent)
	}
}

// The row and its key follow one transaction: a failed key write leaves
// the previous name, connection, and credential untouched.
func TestUpdateProviderKeyWriteFailureLeavesRowUnchanged(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	base := listOnlyBase(t)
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

// Moving a provider to another base URL fetches the new base's document
// and drops the old base's document once no row claims it.
func TestUpdateProviderDropsDocumentsOfOldBaseURL(t *testing.T) {
	root1, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	root2, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	base1, base2 := root1+"/v1", root2+"/v1"
	store, dir := documentCatalog(t,
		map[string]string{base1: "a", base2: "b"},
		map[string]int{"a": 1000, "b": 2000})
	sqlDB := testdb.Open(t, true)
	api := providerAPIWithCatalog(t, sqlDB, store)
	id := saveProvider(t, api, base1, "openai-responses", "Moved", "")

	rec := doWithCatalog(t, sqlDB, store, http.MethodPatch, "/providers/"+id, `{"baseUrl":"`+base2+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch baseUrl: %d %s", rec.Code, body(rec))
	}
	if _, err := os.Stat(filepath.Join(dir, "a.json")); !os.IsNotExist(err) {
		t.Errorf("a.json after moving off base1: %v, want not-exist", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.json")); err != nil {
		t.Errorf("b.json after moving to base2: %v, want present", err)
	}
	if got, ok := store.For(base2, apitypes.ProviderProtocolOpenAIResponses).Limits("m"); !ok || got.Context != 2000 {
		t.Errorf("Limits(m) on base2 = (%+v, %v), want context 2000", got, ok)
	}
}

// A key-only patch re-verifies the connection, so it meets the same
// catalog wait: a hanging models.dev changes nothing about the save.
func TestUpdateProviderBoundsCatalogFetch(t *testing.T) {
	shortCatalogBudget(t)
	base := keyedProbe(t).URL()
	dir := t.TempDir()
	modelcatalogtest.SeedURLMap(t, dir, map[string][]string{base: {"a"}})
	store := modelcatalog.NewStore(dir, modelcatalogtest.HangingClient(), zerolog.Nop())
	sqlDB := testdb.Open(t, true)
	created := doWithCatalog(t, sqlDB, store, http.MethodPost, "/providers",
		`{"name":"Fake","baseUrl":"`+base+`","apiKey":"k-1"}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, body(created))
	}
	id := createdID(t, created)

	start := time.Now()
	rec := doWithCatalog(t, sqlDB, store, http.MethodPatch, "/providers/"+id, `{"apiKey":"k-1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("key-only patch: %d %s", rec.Code, body(rec))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("patch took %s with a hanging catalog, want within the budget", elapsed)
	}
}
