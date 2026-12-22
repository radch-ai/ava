package subagent

// CreateSubagent handler tests: the handler over the real store.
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
	err := CreateSubagent(db.New(sqlDB))(rec,
		httptest.NewRequest(http.MethodPost, "/subagent", strings.NewReader(body)))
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

func TestCreateSubagent(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec, err := create(t, sqlDB, `{"name":"Research Bot","icon":"globe","callingAgentDescription":"Researches topics","soul":{"personality":"curious"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
	createdID(t, rec)
}

func TestCreateSubagentConfigStoredAsColumns(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec, err := create(t, sqlDB,
		`{"name":"Research Bot","icon":"globe","callingAgentDescription":"Researches topics","soul":{"personality":"curious","identity":"the lab researcher"},"operatingInstructions":"cite sources","toolsContext":"library card"}`,
	)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%v), want 201", rec.Code, err)
	}
	// The prompt texts land in their columns verbatim, and the required
	// calling-agent description persists beside them; no thread or
	// heartbeat row is created alongside.
	var description, personality, identity, operating, toolsContext string
	if err := sqlDB.QueryRow(
		`SELECT calling_agent_description, soul_personality, soul_identity, operating_instructions, tools_context
		 FROM subagents WHERE id = ?`, createdID(t, rec),
	).Scan(&description, &personality, &identity, &operating, &toolsContext); err != nil {
		t.Fatalf("read config columns: %v", err)
	}
	if description != "Researches topics" || personality != "curious" || identity != "the lab researcher" ||
		operating != "cite sources" || toolsContext != "library card" {
		t.Errorf("config columns = %q/%q/%q/%q/%q, want Researches topics/curious/the lab researcher/cite sources/library card",
			description, personality, identity, operating, toolsContext)
	}
}

func TestCreateSubagentBlankName(t *testing.T) {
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
		want := `{"message":"Subagent name is required"}`
		if got := strings.TrimSpace(rec.Body.String()); got != want {
			t.Errorf("create %q body = %s, want %s", name, got, want)
		}
	}
}

func TestCreateSubagentDuplicateName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	if rec, err := create(t, sqlDB, `{"name":"Research","callingAgentDescription":"Researches topics"}`); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("first create: status = %d (%v), want 201", rec.Code, err)
	}

	rec, err := create(t, sqlDB, `{"name":"Research","callingAgentDescription":"Researches topics"}`)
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

	// The column folds case, so differently-cased names collide — and
	// the 409 carries the name as sent.
	rec, err = create(t, sqlDB, `{"name":"RESEARCH","callingAgentDescription":"Researches topics"}`)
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

// CallingAgentDescription is the caller-facing routing text: required,
// and whitespace alone does not satisfy it.
func TestCreateSubagentCallingAgentDescriptionRequired(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	for _, body := range []string{
		`{"name":"Research Bot","icon":"globe"}`,
		`{"name":"Research Bot","icon":"globe","callingAgentDescription":"   "}`,
	} {
		rec, err := create(t, sqlDB, body)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s status = %d, want 400", body, rec.Code)
		}
		if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Calling agent description is required"}` {
			t.Errorf("POST %s body = %s, want the description error", body, got)
		}
	}
}

// CallingAgentDescription is one line: newlines, controls and invisible
// separators must not break the task tool's team list.
func TestCreateSubagentCallingAgentDescriptionSingleLine(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	for _, body := range []string{
		`{"name":"Research Bot","callingAgentDescription":"one\ntwo"}`,
		`{"name":"Research Bot","callingAgentDescription":"one\ttwo"}`,
		`{"name":"Research Bot","callingAgentDescription":"one\u2028two"}`,
		`{"name":"Research Bot","callingAgentDescription":"one\u200btwo"}`,
	} {
		rec, err := create(t, sqlDB, body)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s status = %d, want 400", body, rec.Code)
		}
		if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Calling agent description cannot contain control or invisible characters"}` {
			t.Errorf("POST %s body = %s, want the single-line error", body, got)
		}
	}
}

// The explicit override is stored as its own pair; the system model
// list is not consulted, so a discovered id is a valid choice.
func TestCreateSubagentModelSelection(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedConfigProvider(t, db.New(sqlDB), "p-openai")
	rec, err := create(t, sqlDB,
		`{"name":"Research Bot","callingAgentDescription":"Researches topics","model":{"id":"gpt-5","providerId":"p-openai"}}`,
	)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%v), want 201", rec.Code, err)
	}

	var model, providerID sql.NullString
	if err := sqlDB.QueryRow(
		`SELECT model, provider_id FROM subagents WHERE id = ?`, createdID(t, rec),
	).Scan(&model, &providerID); err != nil {
		t.Fatalf("read model columns: %v", err)
	}
	if model.String != "gpt-5" || providerID.String != "p-openai" {
		t.Errorf("model pair = %q/%q, want gpt-5/p-openai", model.String, providerID.String)
	}

	// Omitting model leaves inheritance on.
	rec, err = create(t, sqlDB,
		`{"name":"Archive Bot","callingAgentDescription":"Keeps archives"}`,
	)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("inherit create: status = %d (%v), want 201", rec.Code, err)
	}
	var inheritedModel, inheritedProvider sql.NullString
	if err := sqlDB.QueryRow(
		`SELECT model, provider_id FROM subagents WHERE id = ?`, createdID(t, rec),
	).Scan(&inheritedModel, &inheritedProvider); err != nil {
		t.Fatalf("read inherited model columns: %v", err)
	}
	if inheritedModel.Valid || inheritedProvider.Valid {
		t.Errorf("inherited pair = %+v/%+v, want NULLs", inheritedModel, inheritedProvider)
	}
}

func TestCreateSubagentInvalidModelSelection(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedConfigProvider(t, db.New(sqlDB), "p-openai")
	for _, body := range []string{
		`{"name":"Research Bot","callingAgentDescription":"Researches","model":{"id":"","providerId":"p-openai"}}`,
		`{"name":"Research Bot","callingAgentDescription":"Researches","model":{"id":"gpt-5"}}`,
		`{"name":"Research Bot","callingAgentDescription":"Researches","model":{"id":"gpt-5","providerId":"gone"}}`,
	} {
		rec, err := create(t, sqlDB, body)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s status = %d, want 400", body, rec.Code)
		}
	}
}
