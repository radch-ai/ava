package agent

// CreateAgent handler tests: the handler over the real store.
// Post-create state is read back through the store layer; route
// mounting is pinned in backend's tests.

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// create runs the handler with a JSON body and returns the recorder
// plus the handler's error — nil on handled client errors, non-nil on
// server faults, for api.Log.
func create(t *testing.T, sqlDB *sql.DB, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	rec := httptest.NewRecorder()
	err := CreateAgent(sqlDB, db.New(sqlDB))(rec,
		httptest.NewRequest(http.MethodPost, "/agent", strings.NewReader(body)))
	return rec, err
}

// createdID decodes the 201 body's id and pins it to the UUID shape.
func createdID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if _, err := uuid.Parse(out.ID); err != nil {
		t.Fatalf("id %q is not a UUID: %v", out.ID, err)
	}
	return out.ID
}

func TestCreateAgent(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec, err := create(t, sqlDB, `{"name":"Research Bot","icon":"globe","soul":{"personality":"curious"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
	createdID(t, rec)
}

func TestCreateAgentConfigStoredAsColumns(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec, err := create(t, sqlDB,
		`{"name":"Research Bot","icon":"globe","soul":{"personality":"curious","identity":"the lab researcher"},"userContext":"morning person","operatingInstructions":"cite sources","toolsContext":""}`,
	)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
	id := createdID(t, rec)

	// The five prompt texts land in their columns verbatim.
	var personality, identity, userContext, operating, toolsContext string
	if err := sqlDB.QueryRow(
		`SELECT soul_personality, soul_identity, user_context,
		        operating_instructions, tools_context
		 FROM agents WHERE id = ?`, id,
	).Scan(&personality, &identity, &userContext, &operating, &toolsContext); err != nil {
		t.Fatalf("read config columns: %v", err)
	}
	if personality != "curious" || identity != "the lab researcher" ||
		userContext != "morning person" || operating != "cite sources" || toolsContext != "" {
		t.Errorf("config columns = %q/%q/%q/%q/%q, want curious/the lab researcher/morning person/cite sources/\"\"",
			personality, identity, userContext, operating, toolsContext)
	}
}

func TestCreateAgentBlankName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	for _, name := range []string{"", "   "} {
		rec, err := create(t, sqlDB, `{"name":"`+name+`"}`)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("create %q status = %d, want 400", name, rec.Code)
		}
		// Message is contract — the UI surfaces it verbatim.
		want := `{"message":"Agent name is required"}`
		if got := strings.TrimSpace(rec.Body.String()); got != want {
			t.Errorf("create %q body = %s, want %s", name, got, want)
		}
	}
}

// Any non-blank name is legal: punctuation, double spaces and
// underscores all store as typed (trimmed).
func TestCreateAgentFreeFormName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec, err := create(t, sqlDB, `{"name":"  Bob_1!  ","icon":"globe"}`)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%v), want 201", rec.Code, err)
	}
	var name string
	if err := sqlDB.QueryRow(`SELECT name FROM agents WHERE id = ?`, createdID(t, rec)).Scan(&name); err != nil {
		t.Fatalf("read name: %v", err)
	}
	if name != "Bob_1!" {
		t.Errorf("stored name = %q, want the trimmed spelling", name)
	}
}

func TestCreateAgentDuplicateName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	if rec, err := create(t, sqlDB, `{"name":"Research"}`); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("first create: status = %d, want 201", rec.Code)
	}

	rec, err := create(t, sqlDB, `{"name":"Research"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	want := `{"message":"An agent named \"Research\" already exists"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}

	// The column folds case, so differently-cased names collide — and
	// the 409 carries the name as sent.
	rec, err = create(t, sqlDB, `{"name":"RESEARCH"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("RESEARCH status = %d, want 409", rec.Code)
	}
	want = `{"message":"An agent named \"RESEARCH\" already exists"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestCreateAgentMalformedBody(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	// Malformed JSON never reaches the mock's handler (its
	// request.json() throws).
	for _, body := range []string{"", "not json"} {
		rec, err := create(t, sqlDB, body)
		if err != nil {
			t.Errorf("POST %q err = %v, want handled client error", body, err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %q status = %d, want 400", body, rec.Code)
		}
		want := `{"message":"Invalid request body"}`
		if got := strings.TrimSpace(rec.Body.String()); got != want {
			t.Errorf("POST %q body = %s, want %s", body, got, want)
		}
	}
}

func TestCreateAgentConfigOptional(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	// Config fields are optional; omitted texts insert as '' and
	// user_context as NULL.
	rec, err := create(t, sqlDB, `{"name":"Minimal","icon":"bot"}`)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%v), want 201", rec.Code, err)
	}
	var personality string
	var userContext sql.NullString
	if err := sqlDB.QueryRow(
		`SELECT soul_personality, user_context FROM agents WHERE id = ?`, createdID(t, rec),
	).Scan(&personality, &userContext); err != nil {
		t.Fatalf("read column: %v", err)
	}
	if personality != "" {
		t.Errorf("soul_personality = %q, want empty", personality)
	}
	if userContext.Valid {
		t.Errorf("user_context = %q, want NULL", userContext.String)
	}
}

func TestCreateAgentStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	// Break the store under the handler. Referencing tables drop first
	// so the teardown stays valid under foreign_keys=ON.
	for _, table := range []string{"thread_context_refs", "thread_messages", "agent_activity", "heartbeat", "cron_jobs", "agents", "threads"} {
		if _, err := sqlDB.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}

	rec, err := create(t, sqlDB, `{"name":"Scribe","icon":"pencil"}`)
	// The cause returns for api.Log; the response stays contract-shaped.
	if err == nil {
		t.Fatal("store failure: want error returned for logging")
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	want := `{"message":"Internal server error"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// Creation is eager: the agent and its initial thread land together,
// and the pointer names that thread.
func TestCreateAgentSeedsInitialThread(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec, err := create(t, sqlDB, `{"name":"Research Bot","icon":"globe"}`)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%v), want 201", rec.Code, err)
	}
	id := createdID(t, rec)

	active, err := db.New(sqlDB).GetActiveThreadID(t.Context(), id)
	if err != nil {
		t.Fatalf("read active thread: %v", err)
	}
	if _, err := uuid.Parse(active); err != nil {
		t.Errorf("active thread %q is not a UUID: %v", active, err)
	}
	if active == id {
		t.Errorf("thread id = agent id %q, want a distinct UUID", id)
	}
	var n int
	if err := sqlDB.QueryRow(
		`SELECT COUNT(*) FROM threads WHERE id = ? AND agent_id = ?`, active, id,
	).Scan(&n); err != nil {
		t.Fatalf("count threads: %v", err)
	}
	if n != 1 {
		t.Errorf("thread rows = %d, want 1", n)
	}
}

// The thread write failing rolls the agent back: no half-created
// identity is visible.
func TestCreateAgentThreadFailureLeavesNoAgent(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	// Rename the table under the handler so the thread insert fails
	// while the agent insert itself would have succeeded.
	if _, err := sqlDB.Exec(`ALTER TABLE threads RENAME TO threads_off`); err != nil {
		t.Fatalf("rename threads: %v", err)
	}

	_, err := create(t, sqlDB, `{"name":"Scribe","icon":"pencil"}`)
	if err == nil {
		t.Fatal("thread failure: want error returned for logging")
	}
	var n int
	if err := sqlDB.QueryRow(
		`SELECT COUNT(*) FROM agents WHERE name = 'Scribe'`).Scan(&n); err != nil {
		t.Fatalf("count agents: %v", err)
	}
	if n != 0 {
		t.Fatalf("agent rows after failed creation = %d, want 0", n)
	}
}

// Every creation failure is answered: a thread-write fault cannot
// leave the client with an empty 200.
func TestCreateAgentInsertThreadFailureAnswers500(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	// Drop the parent table so the initial thread insert fails after
	// the agent insert itself succeeded.
	if _, err := sqlDB.Exec(`ALTER TABLE threads RENAME TO threads_off`); err != nil {
		t.Fatalf("rename threads: %v", err)
	}

	rec, err := create(t, sqlDB, `{"name":"Scribe","icon":"pencil"}`)
	if err == nil {
		t.Fatal("thread failure: want error returned for logging")
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if body := strings.TrimSpace(rec.Body.String()); body != `{"message":"Internal server error"}` {
		t.Errorf("body = %s, want the internal-error body", body)
	}
}

func TestCreateAgentUnsafeName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	for _, tc := range []struct{ name, body, want string }{
		{"newline", `{"name":"A\nB"}`, "Name cannot contain control or invisible characters"},
		{"zero width", `{"name":"Ava\u200B"}`, "Name cannot contain control or invisible characters"},
		{"too long", `{"name":"` + strings.Repeat("a", 101) + `"}`, "Name is limited to 100 characters"},
	} {
		rec, err := create(t, sqlDB, tc.body)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", tc.name, rec.Code)
		}
		want := `{"message":"` + tc.want + `"}`
		if got := strings.TrimSpace(rec.Body.String()); got != want {
			t.Errorf("%s: body = %s, want %s", tc.name, got, want)
		}
	}
}

// A write body over the cap is a client error, like the subagent endpoints.
func TestCreateAgentBodyTooLarge(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	big := `{"name":"` + strings.Repeat("x", 1<<20) + `"}`
	rec, err := create(t, sqlDB, big)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Invalid request body"}` {
		t.Errorf("body = %s, want the contract error shape", got)
	}
}

// The stored spelling is canonical: two spellings of one name collide.
func TestCreateAgentStoresNormalizedName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec, err := create(t, sqlDB, `{"name":"Cafe\u0301"}`)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%v), want 201", rec.Code, err)
	}
	var stored string
	if err := sqlDB.QueryRow(
		`SELECT name FROM agents WHERE id = ?`, createdID(t, rec),
	).Scan(&stored); err != nil {
		t.Fatalf("read name: %v", err)
	}
	if stored != "Caf\u00E9" {
		t.Errorf("stored name = %q, want the NFC spelling", stored)
	}

	rec, err = create(t, sqlDB, `{"name":"Caf\u00E9"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("composed duplicate: status = %d, want 409", rec.Code)
	}
}
