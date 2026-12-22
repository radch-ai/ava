package subagents

// GetSubagents handler tests: the handler over the real store, seeded
// via testdb. Route mounting is pinned in backend's tests.

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// seedSubagent inserts one row; insertion order is creation order.
func seedSubagent(t *testing.T, sqlDB *sql.DB, id, name, icon string) {
	t.Helper()
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: id, Name: name, Icon: icon, CallingAgentDescription: "Configuration seed",
	})
}

// getSubagents runs the handler and returns status, raw body, and the
// handler's error — byte-exact body comparisons are the contract pin.
func getSubagents(t *testing.T, queries *db.Queries) (int, string, error) {
	t.Helper()
	rec := httptest.NewRecorder()
	err := GetSubagents(queries)(rec,
		httptest.NewRequest(http.MethodGet, "/subagents", nil))
	return rec.Code, strings.TrimSpace(rec.Body.String()), err
}

func TestGetSubagentsEmpty(t *testing.T) {
	queries := db.New(testdb.Open(t, true))
	// The list is an array, never null.
	code, body, err := getSubagents(t, queries)
	if err != nil || code != http.StatusOK || body != `{"subagents":[]}` {
		t.Errorf("get = %d %s (%v), want 200 {\"subagents\":[]}", code, body, err)
	}
}

func TestGetSubagentsContract(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	// "librarian" sorts before "scribe", but scribe was created first:
	// listing scribe first pins created_at ordering, not id ordering.
	// Stamps are coarse, so the seeds sit 2ms apart.
	seedSubagent(t, sqlDB, "scribe", "Scribe", "pencil")
	time.Sleep(2 * time.Millisecond)
	seedSubagent(t, sqlDB, "librarian", "Librarian", "globe")

	want := `{"subagents":[{"id":"scribe","name":"Scribe","icon":"pencil"},{"id":"librarian","name":"Librarian","icon":"globe"}]}`
	if _, body, err := getSubagents(t, queries); err != nil || body != want {
		t.Errorf("body =\n%s (%v)\nwant\n%s", body, err, want)
	}
}
