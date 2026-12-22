package agent

// Agent team endpoint tests: the forward list and the one desired-state
// write over the real store. Route mounting is pinned in backend's
// tests.

import (
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/api/subagent"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// seedTeamPairs seeds one agent and two subagent configurations.
func seedTeamPairs(t *testing.T) *db.Queries {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	for _, seed := range []struct{ id, name, icon string }{
		{"librarian", "Librarian", "globe"},
		{"scribe", "Scribe", "pencil"},
	} {
		testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
			ID: seed.id, Name: seed.name, Icon: seed.icon,
			CallingAgentDescription: "Configuration seed",
		})
	}
	return db.New(sqlDB)
}

func TestGetAgentSubagentsListsEveryConfiguration(t *testing.T) {
	queries := seedTeamPairs(t)

	rec, err := serve(t, "GET /agent/{id}/subagents", GetAgentSubagents(queries),
		http.MethodGet, "/agent/research/subagents", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	want := `{"subagents":[` +
		`{"id":"librarian","name":"Librarian","icon":"globe","enabled":false},` +
		`{"id":"scribe","name":"Scribe","icon":"pencil","enabled":false}` +
		`]}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestGetAgentSubagentsUnknownAgent(t *testing.T) {
	queries := db.New(testdb.Open(t, true))

	rec, err := serve(t, "GET /agent/{id}/subagents", GetAgentSubagents(queries),
		http.MethodGet, "/agent/ghost/subagents", "")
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

// An existing agent with no configured subagents reads as an empty
// list — distinct from the unknown agent's 404.
func TestGetAgentSubagentsEmptyForExistingAgent(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	queries := db.New(sqlDB)

	rec, err := serve(t, "GET /agent/{id}/subagents", GetAgentSubagents(queries),
		http.MethodGet, "/agent/research/subagents", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"subagents":[]}` {
		t.Errorf("body = %s, want the empty-list contract, never null", got)
	}
}

// The write is a desired-state set: true then true again, false then
// false again, with both read directions agreeing each time.
func TestSetSubagentMembershipIsRepeatable(t *testing.T) {
	queries := seedTeamPairs(t)
	patch := func(enabled string) string {
		t.Helper()
		rec, err := serve(t, "PATCH /agent/{id}/subagents/{subagentId}",
			SetAgentSubagentEnabled(queries), http.MethodPatch,
			"/agent/research/subagents/librarian", `{"enabled":`+enabled+`}`)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH enabled=%s status = %d, want 200", enabled, rec.Code)
		}
		return strings.TrimSpace(rec.Body.String())
	}
	for _, step := range []struct{ enabled, want string }{
		{"true", `{"agentId":"research","subagentId":"librarian","enabled":true}`},
		{"true", `{"agentId":"research","subagentId":"librarian","enabled":true}`},
		{"false", `{"agentId":"research","subagentId":"librarian","enabled":false}`},
		{"false", `{"agentId":"research","subagentId":"librarian","enabled":false}`},
	} {
		if got := patch(step.enabled); got != step.want {
			t.Errorf("PATCH enabled=%s body = %s, want %s", step.enabled, got, step.want)
		}
	}

	rec, err := serve(t, "GET /agent/{id}/subagents", GetAgentSubagents(queries),
		http.MethodGet, "/agent/research/subagents", "")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"subagents":[` +
		`{"id":"librarian","name":"Librarian","icon":"globe","enabled":false},` +
		`{"id":"scribe","name":"Scribe","icon":"pencil","enabled":false}` +
		`]}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// One pair's write never leaks into another pair, whichever side it
// shares.
func TestSetSubagentMembershipIsPairScoped(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	for _, agent := range []struct{ id, name, icon string }{
		{"research", "Research", "globe"},
		{"scribe", "Scribe", "pencil"},
	} {
		testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
			ID: agent.id, Name: agent.name, Icon: agent.icon,
		})
	}
	for _, subagent := range []struct{ id, name, icon string }{
		{"librarian", "Librarian", "globe"},
		{"archivist", "Archivist", "archive"},
	} {
		testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
			ID: subagent.id, Name: subagent.name, Icon: subagent.icon,
			CallingAgentDescription: "Configuration seed",
		})
	}

	set := func(agentID, subagentID string, enabled bool) {
		t.Helper()
		body := `{"enabled":false}`
		if enabled {
			body = `{"enabled":true}`
		}
		rec, err := serve(t, "PATCH /agent/{id}/subagents/{subagentId}",
			SetAgentSubagentEnabled(queries), http.MethodPatch,
			"/agent/"+agentID+"/subagents/"+subagentID, body)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH %s/%s status = %d, want 200", agentID, subagentID, rec.Code)
		}
	}
	set("research", "librarian", true)
	set("scribe", "librarian", true)
	set("research", "archivist", true)
	set("research", "librarian", false)

	// Forward reads: this agent's pairs only. Rows created in one test
	// can share a timestamp, so compare by id rather than list order.
	for _, tc := range []struct {
		agentID string
		want    map[string]bool
	}{
		{"research", map[string]bool{"librarian": false, "archivist": true}},
		{"scribe", map[string]bool{"librarian": true, "archivist": false}},
	} {
		rec, err := serve(t, "GET /agent/{id}/subagents", GetAgentSubagents(queries),
			http.MethodGet, "/agent/"+tc.agentID+"/subagents", "")
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Subagents []struct {
				ID      string `json:"id"`
				Enabled bool   `json:"enabled"`
			} `json:"subagents"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s body: %v", tc.agentID, err)
		}
		got := make(map[string]bool, len(body.Subagents))
		for _, row := range body.Subagents {
			got[row.ID] = row.Enabled
		}
		if !maps.Equal(got, tc.want) {
			t.Errorf("%s pairs = %v, want %v", tc.agentID, got, tc.want)
		}
	}

	// Inverse read over the same rows: the handler mapping is pinned by
	// the subagent package's tests, so the query is enough here.
	rows, err := queries.ListSubagentAgents(t.Context(), "librarian")
	if err != nil {
		t.Fatalf("list agents for librarian: %v", err)
	}
	enabled := make(map[string]bool, len(rows))
	for _, row := range rows {
		enabled[row.ID] = row.Enabled != 0
	}
	if enabled["research"] {
		t.Error("research/librarian = true, want false")
	}
	if !enabled["scribe"] {
		t.Error("scribe/librarian = false, want true")
	}
}

func TestSetSubagentMembershipRejectsInvalidState(t *testing.T) {
	queries := seedTeamPairs(t)
	for _, tc := range []struct{ name, body, message string }{
		{"malformed", `{`, "Invalid request body"},
		{"missing", `{}`, "enabled is required"},
		{"null", `{"enabled":null}`, "enabled is required"},
		{"wrong type", `{"enabled":"yes"}`, "Invalid request body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := serve(t, "PATCH /agent/{id}/subagents/{subagentId}",
				SetAgentSubagentEnabled(queries), http.MethodPatch,
				"/agent/research/subagents/librarian", tc.body)
			if err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			want := `{"message":"` + tc.message + `"}`
			if got := strings.TrimSpace(rec.Body.String()); got != want {
				t.Errorf("body = %s, want %s", got, want)
			}
		})
	}

	// No rejected request may have stored a pair.
	rows, err := queries.ListAgentSubagents(t.Context(), "research")
	if err != nil {
		t.Fatalf("list subagents: %v", err)
	}
	for _, row := range rows {
		if row.Enabled != 0 {
			t.Errorf("subagent %q enabled after rejected writes", row.ID)
		}
	}
}

func TestSetSubagentMembershipUnknownParents(t *testing.T) {
	queries := seedTeamPairs(t)
	for _, tc := range []struct{ path, message string }{
		{"/agent/ghost/subagents/librarian", `Agent \"ghost\" not found`},
		{"/agent/research/subagents/ghost", `Subagent \"ghost\" not found`},
	} {
		rec, err := serve(t, "PATCH /agent/{id}/subagents/{subagentId}",
			SetAgentSubagentEnabled(queries), http.MethodPatch, tc.path, `{"enabled":true}`)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", tc.path, rec.Code)
		}
		want := `{"message":"` + tc.message + `"}`
		if got := strings.TrimSpace(rec.Body.String()); got != want {
			t.Errorf("%s body = %s, want %s", tc.path, got, want)
		}
	}
}

// The membership write leaves the subagent configuration untouched.
func TestSetSubagentMembershipPreservesConfiguration(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "Finds sources and returns cited findings",
		SoulPersonality:         "patient", SoulIdentity: "keeps the shelves",
		OperatingInstructions: "cite sources", ToolsContext: "library card",
	})

	rec, err := serve(t, "PATCH /agent/{id}/subagents/{subagentId}",
		SetAgentSubagentEnabled(queries), http.MethodPatch,
		"/agent/research/subagents/librarian", `{"enabled":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	row, err := queries.GetSubagentConfig(t.Context(), "librarian")
	if err != nil {
		t.Fatalf("get subagent config: %v", err)
	}
	if row.OperatingInstructions != "cite sources" ||
		row.SoulPersonality != "patient" ||
		row.SoulIdentity != "keeps the shelves" ||
		row.ToolsContext != "library card" {
		t.Errorf("configuration changed by membership write: %+v", row)
	}
}

// A store failure in the subagent-side pre-check must surface as the
// contract 500, matching the agent-side convention in agentLookupErr.
func TestSetSubagentMembershipStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	// agents stays intact so the agent-side pre-check passes; the
	// subagent side fails. Memberships reference subagents, so it drops
	// first and the teardown stays valid under foreign_keys=ON.
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	for _, table := range []string{"agent_subagent_memberships", "subagents"} {
		if _, err := sqlDB.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}

	rec, err := serve(t, "PATCH /agent/{id}/subagents/{subagentId}",
		SetAgentSubagentEnabled(queries), http.MethodPatch,
		"/agent/research/subagents/librarian", `{"enabled":true}`)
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

// Ava is a writable parent like any user agent: the write path covers
// the system superagent, not only its display in reads.
func TestSetSubagentMembershipAvaIsAWritableParent(t *testing.T) {
	queries := seedTeamPairs(t)

	rec, err := serve(t, "PATCH /agent/{id}/subagents/{subagentId}",
		SetAgentSubagentEnabled(queries), http.MethodPatch,
		"/agent/_superagent/subagents/librarian", `{"enabled":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	want := `{"agentId":"_superagent","subagentId":"librarian","enabled":true}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}

	// The forward list reads the stored pair back.
	rec, err = serve(t, "GET /agent/{id}/subagents", GetAgentSubagents(queries),
		http.MethodGet, "/agent/_superagent/subagents", "")
	if err != nil {
		t.Fatal(err)
	}
	want = `{"subagents":[` +
		`{"id":"librarian","name":"Librarian","icon":"globe","enabled":true},` +
		`{"id":"scribe","name":"Scribe","icon":"pencil","enabled":false}` +
		`]}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("forward list = %s, want %s", got, want)
	}
}

// Deleting a subagent drops it from forward lists while the surviving
// pair stays enabled.
func TestDeletingSubagentDropsItFromForwardLists(t *testing.T) {
	queries := seedTeamPairs(t)
	for _, sub := range []string{"librarian", "scribe"} {
		if _, err := queries.SetAgentSubagentEnabled(t.Context(), db.SetAgentSubagentEnabledParams{
			AgentID: "research", SubagentID: sub, Enabled: 1,
		}); err != nil {
			t.Fatalf("seed %s: %v", sub, err)
		}
	}

	if _, err := serve(t, "DELETE /subagent/{id}", subagent.DeleteSubagent(queries),
		http.MethodDelete, "/subagent/scribe", ""); err != nil {
		t.Fatal(err)
	}

	rec, err := serve(t, "GET /agent/{id}/subagents", GetAgentSubagents(queries),
		http.MethodGet, "/agent/research/subagents", "")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"subagents":[{"id":"librarian","name":"Librarian","icon":"globe","enabled":true}]}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("forward list after delete = %s, want %s", got, want)
	}
}
