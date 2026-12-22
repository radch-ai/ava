package subagent

// Subagent team read tests: every agent is listed (the system
// superagent included), absent pairs read as disabled, and only an
// unknown subagent is a 404. Route mounting is pinned in backend's tests.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// seedTeamStore seeds the librarian configuration plus one user agent.
// The system superagent comes from the seed migration.
func seedTeamStore(t *testing.T) *db.Queries {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "Finds sources and returns cited findings",
	})
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	return db.New(sqlDB)
}

func TestGetSubagentAgentsListsEveryAgent(t *testing.T) {
	queries := seedTeamStore(t)

	rec, err := serve(t, "GET /subagent/{id}/agents", GetSubagentAgents(queries),
		http.MethodGet, "/subagent/librarian/agents", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	// Creation order: the seeded superagent predates the user agent.
	// Missing pairs are explicit false, never omitted.
	want := `{"agents":[` +
		`{"id":"_superagent","name":"Ava","icon":"message-square","enabled":false},` +
		`{"id":"research","name":"Research","icon":"globe","enabled":false}` +
		`]}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestGetSubagentAgentsShowsPersistedState(t *testing.T) {
	queries := seedTeamStore(t)
	// Seed the stored side directly: the read is what this test pins.
	if _, err := queries.SetAgentSubagentEnabled(t.Context(), db.SetAgentSubagentEnabledParams{
		AgentID: "research", SubagentID: "librarian", Enabled: 1,
	}); err != nil {
		t.Fatalf("seed membership: %v", err)
	}

	rec, err := serve(t, "GET /subagent/{id}/agents", GetSubagentAgents(queries),
		http.MethodGet, "/subagent/librarian/agents", "")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"agents":[` +
		`{"id":"_superagent","name":"Ava","icon":"message-square","enabled":false},` +
		`{"id":"research","name":"Research","icon":"globe","enabled":true}` +
		`]}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestGetSubagentAgentsUnknownSubagent(t *testing.T) {
	queries := db.New(testdb.Open(t, true))

	rec, err := serve(t, "GET /subagent/{id}/agents", GetSubagentAgents(queries),
		http.MethodGet, "/subagent/ghost/agents", "")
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

// The configuration save and the membership write touch different
// state: saving a subagent's text leaves its team untouched.
func TestUpdateSubagentConfigPreservesMemberships(t *testing.T) {
	queries := seedTeamStore(t)
	if _, err := queries.SetAgentSubagentEnabled(t.Context(), db.SetAgentSubagentEnabledParams{
		AgentID: "research", SubagentID: "librarian", Enabled: 1,
	}); err != nil {
		t.Fatalf("seed membership: %v", err)
	}

	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config",
		`{"operatingInstructions":"Updated rules"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d, want 200", rec.Code)
	}

	rec, err = serve(t, "GET /subagent/{id}/agents", GetSubagentAgents(queries),
		http.MethodGet, "/subagent/librarian/agents", "")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"agents":[` +
		`{"id":"_superagent","name":"Ava","icon":"message-square","enabled":false},` +
		`{"id":"research","name":"Research","icon":"globe","enabled":true}` +
		`]}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// A store failure in the pre-check must surface as the contract 500 —
// net/http's implicit empty 200 hides the failure from the UI's error
// path.
func TestGetSubagentAgentsStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	// Break the store under the pre-check. Memberships reference
	// subagents, so it drops first and the teardown stays valid under
	// foreign_keys=ON.
	for _, table := range []string{"agent_subagent_memberships", "subagents"} {
		if _, err := sqlDB.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}

	rec, err := serve(t, "GET /subagent/{id}/agents", GetSubagentAgents(queries),
		http.MethodGet, "/subagent/librarian/agents", "")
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
