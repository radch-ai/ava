package agent

// GetAgentConfig / UpdateAgentConfig handler tests over the real
// store: the seeded bundle, shallow patch semantics, and the system
// identity guard. Route mounting is pinned in backend's tests.

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// serve runs one handler behind its route pattern so PathValue
// resolves, and returns the recorder plus the handler's error - nil
// on handled client errors, non-nil on server faults, for api.Log.
func serve(t *testing.T, pattern string, h api.Handler, method, path, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	// Lift the pattern's wildcards into the request without going
	// through a real mux.
	pattern = strings.TrimPrefix(pattern, method+" ")
	for i, seg := range strings.Split(pattern, "/") {
		if name, ok := strings.CutPrefix(seg, "{"); ok {
			if name, ok = strings.CutSuffix(name, "}"); ok {
				req.SetPathValue(name, strings.Split(path, "/")[i])
			}
		}
	}
	rec := httptest.NewRecorder()
	return rec, h(rec, req)
}

// breakAgentStore drops the agents table and every table referencing
// it, referencing tables first so the drop stays valid under
// foreign_keys=ON: the next agent-row read fails like a store fault.
func breakAgentStore(t *testing.T, sqlDB *sql.DB) {
	t.Helper()
	for _, table := range []string{"thread_context_refs", "thread_messages", "agent_activity", "heartbeat", "cron_jobs", "agents", "threads"} {
		if _, err := sqlDB.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}
}

// expectInternalError pins the contract 500: the status, the body and
// the error the handler returns for api.Log.
func expectInternalError(t *testing.T, rec *httptest.ResponseRecorder, err error) {
	t.Helper()
	if err == nil {
		t.Error("store failure: want error returned for logging")
	}
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Internal server error"}` {
		t.Errorf("body = %s, want the contract error shape", got)
	}
}

// expectInvalidBody pins the over-cap answer: a handled 400 with the
// contract body.
func expectInvalidBody(t *testing.T, rec *httptest.ResponseRecorder, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Invalid request body"}` {
		t.Errorf("body = %s, want the contract error shape", got)
	}
}

// overCapBody spreads head and tail apart with fill so the body comes
// to exactly one byte over the 1 MiB body cap. The padding sits where
// the decoder must read through it before the value ends: inside a
// string ("x"), or between an object's key and its value (" ").
func overCapBody(head, fill, tail string) string {
	return head + strings.Repeat(fill, 1<<20+1-len(head)-len(tail)) + tail
}

// configStore opens a fresh store holding one regular agent.
func configStore(t *testing.T) *db.Queries {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
		SoulPersonality: "curious", SoulIdentity: "verifies claims",
		OperatingInstructions: "cite everything", ToolsContext: "",
	})
	return db.New(sqlDB)
}

func TestGetAgentConfigSeededSuperagent(t *testing.T) {
	queries := db.New(testdb.Open(t, true))

	rec, err := serve(t, "GET /agent/{id}/config", GetAgentConfig(queries),
		http.MethodGet, "/agent/_superagent/config", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`"id":"_superagent"`, `"name":"Ava"`, `"icon":"message-square"`,
		`"heartbeat":{"model":null,"enabled":true,"duration":"30m","content":"Check agent heartbeats and flag anything stalled. If nothing needs attention, reply NO_REPLY."}`,
		`"userContext":`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s:\n%s", want, body)
		}
	}
}

// Built-ins inherit ON: an agent with no preference rows sees them in

func TestGetAgentConfigUnknownAgent(t *testing.T) {
	queries := db.New(testdb.Open(t, true))

	rec, err := serve(t, "GET /agent/{id}/config", GetAgentConfig(queries),
		http.MethodGet, "/agent/ghost/config", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	want := `{"message":"Agent \"ghost\" not found"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestUpdateAgentConfigAppliesPatch(t *testing.T) {
	queries := configStore(t)

	rec, err := serve(t, "PATCH /agent/{id}/config", UpdateAgentConfig(queries),
		http.MethodPatch, "/agent/research/config", `{
			"name": "Research Two", "icon": "bot",
			"soul": {"personality": "skeptical", "identity": "checks sources"},
			"userContext": "prefers terse answers",
			"operatingInstructions": "verify twice"
		}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"name":"Research Two"`) {
		t.Errorf("body missing renamed name: %s", rec.Body.String())
	}
	// User-created ids take user context through the same patch path.
	if !strings.Contains(rec.Body.String(), `"userContext":"prefers terse answers"`) {
		t.Errorf("body missing userContext: %s", rec.Body.String())
	}

	row, err := queries.GetAgentConfig(t.Context(), "research")
	if err != nil {
		t.Fatal(err)
	}
	if row.Name != "Research Two" || row.Icon != "bot" {
		t.Errorf("identity = %s/%s, want Research Two/bot", row.Name, row.Icon)
	}
	if row.SoulPersonality != "skeptical" || row.SoulIdentity != "checks sources" {
		t.Errorf("soul = %s/%s, want skeptical/checks sources", row.SoulPersonality, row.SoulIdentity)
	}
	if row.OperatingInstructions != "verify twice" {
		t.Errorf("operatingInstructions = %q, want verify twice", row.OperatingInstructions)
	}
}

func TestUpdateAgentConfigSoulReplacesWhole(t *testing.T) {
	queries := configStore(t)

	rec, err := serve(t, "PATCH /agent/{id}/config", UpdateAgentConfig(queries),
		http.MethodPatch, "/agent/research/config", `{"soul":{"personality":"only this"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	row, err := queries.GetAgentConfig(t.Context(), "research")
	if err != nil {
		t.Fatal(err)
	}
	// Shallow contract: a present soul replaces both texts; the
	// client always sends both.
	if row.SoulPersonality != "only this" || row.SoulIdentity != "" {
		t.Errorf("soul = %s/%s, want only this/\"\"", row.SoulPersonality, row.SoulIdentity)
	}
}

func TestUpdateAgentConfigRenameToTakenName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	for _, p := range []db.CreateAgentParams{
		{ID: "research", Name: "Research", Icon: "globe"},
		{ID: "scribe", Name: "Scribe", Icon: "pencil"},
	} {
		testdb.SeedAgent(t, sqlDB, p)
	}
	queries := db.New(sqlDB)

	rec, err := serve(t, "PATCH /agent/{id}/config", UpdateAgentConfig(queries),
		http.MethodPatch, "/agent/scribe/config", `{"name":"research"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	want := `{"message":"An agent named \"research\" already exists"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	row, err := queries.GetAgentConfig(t.Context(), "scribe")
	if err != nil {
		t.Fatal(err)
	}
	if row.Name != "Scribe" {
		t.Errorf("stored name = %q, want the rename rejected", row.Name)
	}
}

func TestUpdateAgentConfigBlankName(t *testing.T) {
	queries := configStore(t)

	rec, err := serve(t, "PATCH /agent/{id}/config", UpdateAgentConfig(queries),
		http.MethodPatch, "/agent/research/config", `{"name":"   "}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	want := `{"message":"Agent name is required"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	row, err := queries.GetAgentConfig(t.Context(), "research")
	if err != nil {
		t.Fatal(err)
	}
	if row.Name != "Research" {
		t.Errorf("stored name = %q, want the patch rejected", row.Name)
	}
}

func TestUpdateAgentConfigEmptyPatchIsNoop(t *testing.T) {
	queries := configStore(t)

	rec, err := serve(t, "PATCH /agent/{id}/config", UpdateAgentConfig(queries),
		http.MethodPatch, "/agent/research/config", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"name":"Research"`) {
		t.Errorf("body changed on empty patch: %s", rec.Body.String())
	}
}

func TestUpdateAgentConfigUnknownAgent(t *testing.T) {
	queries := db.New(testdb.Open(t, true))

	rec, err := serve(t, "PATCH /agent/{id}/config", UpdateAgentConfig(queries),
		http.MethodPatch, "/agent/ghost/config", `{"name":"X"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestUpdateAgentConfigMalformedBody(t *testing.T) {
	queries := configStore(t)

	rec, err := serve(t, "PATCH /agent/{id}/config", UpdateAgentConfig(queries),
		http.MethodPatch, "/agent/research/config", `not-json`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	want := `{"message":"Invalid request body"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestUpdateAgentConfigTooLongName(t *testing.T) {
	queries := configStore(t)
	long := strings.Repeat("a", 101)

	rec, err := serve(t, "PATCH /agent/{id}/config", UpdateAgentConfig(queries),
		http.MethodPatch, "/agent/research/config", `{"name":"`+long+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	want := `{"message":"Name is limited to 100 characters"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	row, err := queries.GetAgentConfig(t.Context(), "research")
	if err != nil {
		t.Fatal(err)
	}
	if row.Name != "Research" {
		t.Errorf("stored name = %q, want the patch rejected", row.Name)
	}
}

// A store failure in the agent-row read is the contract 500, never
// net/http's implicit empty 200.
func TestUpdateAgentConfigStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	breakAgentStore(t, sqlDB)

	rec, err := serve(t, "PATCH /agent/{id}/config", UpdateAgentConfig(db.New(sqlDB)),
		http.MethodPatch, "/agent/research/config", `{"name":"Renamed"}`)
	expectInternalError(t, rec, err)
}

// The GET's bundle read is a store read like any other: its failure
// is the contract 500, never net/http's implicit empty 200.
func TestGetAgentConfigStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	breakAgentStore(t, sqlDB)

	rec, err := serve(t, "GET /agent/{id}/config", GetAgentConfig(db.New(sqlDB)),
		http.MethodGet, "/agent/research/config", "")
	expectInternalError(t, rec, err)
}

// The PATCH's read-back fails after the write lands: the answer is the
// contract 500, and the row keeps the name the write sent.
func TestUpdateAgentConfigReadBackStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	// The pre-read passes; the read-back after the write fails.
	fault := &readBackFaultDB{DB: sqlDB, failAt: 2}

	rec, err := serve(t, "PATCH /agent/{id}/config", UpdateAgentConfig(db.New(fault)),
		http.MethodPatch, "/agent/research/config", `{"name":"Researcher"}`)
	expectInternalError(t, rec, err)
	if fault.reads != 2 {
		t.Fatalf("single-row reads = %d, want 2: the pre-read, then the read-back", fault.reads)
	}
	var name string
	if err := sqlDB.QueryRow(`SELECT name FROM agents WHERE id = 'research'`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "Researcher" {
		t.Errorf("stored name = %q, want Researcher: the write must land before the read-back fails", name)
	}
}
