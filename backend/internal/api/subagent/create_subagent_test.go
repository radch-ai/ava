package subagent

// CreateSubagent handler tests: the handler over the real store.
// Post-create state is read back through the store layer; route
// mounting is pinned in backend's tests.

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// create runs the handler with a JSON body and returns the recorder
// plus the handler's error — nil on handled client errors, non-nil on
// server faults, for api.Log.
func create(t *testing.T, sqlDB *sql.DB, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	rec := httptest.NewRecorder()
	err := CreateSubagent(db.New(sqlDB))(rec,
		httptest.NewRequest(http.MethodPost, "/subagent", strings.NewReader(body)))
	return rec, err
}

func TestCreateSubagent(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec, err := create(t, sqlDB, `{"name":"Research Bot","icon":"globe","soul":{"personality":"curious"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
	// The 201 body is {id}; the id is the derived one.
	want := `{"id":"research-bot"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestCreateSubagentConfigStoredAsColumns(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	if rec, err := create(t, sqlDB,
		`{"name":"Research Bot","icon":"globe","soul":{"personality":"curious","identity":"the lab researcher"},"operatingInstructions":"cite sources","toolsContext":"library card"}`,
	); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%v), want 201", rec.Code, err)
	}
	// The prompt texts land in their columns verbatim; no thread or
	// heartbeat row is created alongside.
	var personality, identity, operating, toolsContext string
	if err := sqlDB.QueryRow(
		`SELECT soul_personality, soul_identity, operating_instructions, tools_context
		 FROM subagents WHERE id = 'research-bot'`,
	).Scan(&personality, &identity, &operating, &toolsContext); err != nil {
		t.Fatalf("read config columns: %v", err)
	}
	if personality != "curious" || identity != "the lab researcher" ||
		operating != "cite sources" || toolsContext != "library card" {
		t.Errorf("config columns = %q/%q/%q/%q, want curious/the lab researcher/cite sources/library card",
			personality, identity, operating, toolsContext)
	}
}

func TestCreateSubagentInvalidName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	for _, name := range []string{
		"",      // empty
		"A  B",  // double space
		"Bob-1", // hyphen — letters, digits and single spaces only
		"_x",    // underscore (the system prefix)
		"Bob!",  // punctuation
	} {
		rec, err := create(t, sqlDB, `{"name":"`+name+`"}`)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("create %q status = %d, want 400", name, rec.Code)
		}
		// Message is contract — the UI surfaces it verbatim.
		want := `{"message":"Invalid subagent name: use letters, digits and single spaces only"}`
		if got := strings.TrimSpace(rec.Body.String()); got != want {
			t.Errorf("create %q body = %s, want %s", name, got, want)
		}
	}
}

func TestCreateSubagentDuplicateName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	if rec, err := create(t, sqlDB, `{"name":"Research"}`); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("first create: status = %d (%v), want 201", rec.Code, err)
	}

	rec, err := create(t, sqlDB, `{"name":"Research"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	want := `{"message":"A subagent named \"Research\" already exists"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}

	// Derivation lowercases, so differently-cased names collide on the
	// same id — and the 409 carries the name as sent.
	rec, err = create(t, sqlDB, `{"name":"RESEARCH"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("RESEARCH status = %d, want 409", rec.Code)
	}
	want = `{"message":"A subagent named \"RESEARCH\" already exists"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestCreateSubagentMalformedBody(t *testing.T) {
	sqlDB := testdb.Open(t, true)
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

// A body over the cap is a client error: the limited reader fails the
// decode before any store access.
func TestCreateSubagentBodyTooLarge(t *testing.T) {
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
