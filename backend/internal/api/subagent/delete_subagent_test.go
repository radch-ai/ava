package subagent

// DeleteSubagent handler tests over the real store: the row is gone
// after the delete, and unknown ids answer 404. Route mounting is
// pinned in backend's tests.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func TestDeleteSubagent(t *testing.T) {
	queries := seedLibrarian(t)

	rec, err := serve(t, "DELETE /subagent/{id}", DeleteSubagent(queries),
		http.MethodDelete, "/subagent/librarian", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if body := rec.Body.String(); body != "" {
		t.Errorf("body = %q, want empty", body)
	}

	// The follow-up read proves the row is gone, not merely hidden.
	rec, err = serve(t, "GET /subagent/{id}/config", GetSubagentConfig(queries),
		http.MethodGet, "/subagent/librarian/config", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("follow-up GET status = %d, want 404", rec.Code)
	}
}

func TestDeleteSubagentUnknown(t *testing.T) {
	queries := db.New(testdb.Open(t, true))

	rec, err := serve(t, "DELETE /subagent/{id}", DeleteSubagent(queries),
		http.MethodDelete, "/subagent/ghost", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	want := `{"message":"Subagent \"ghost\" not found"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// A store failure in the pre-check must surface as the contract 500,
// not net/http's implicit empty 200.
func TestDeleteSubagentStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	for _, table := range []string{"agent_subagent_memberships", "subagents"} {
		if _, err := sqlDB.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}

	rec, err := serve(t, "DELETE /subagent/{id}", DeleteSubagent(queries),
		http.MethodDelete, "/subagent/librarian", "")
	if err == nil {
		t.Fatal("store failure: want error returned for logging")
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Internal server error"}` {
		t.Errorf("body = %s, want the contract error shape", got)
	}
}
