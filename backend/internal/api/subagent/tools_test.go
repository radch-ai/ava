package subagent

// Per-subagent tool endpoint tests: the subagent-owned counterpart of
// the agent surface — same payloads and grant/revoke behavior, with the
// subagent's own preferences, audit subject and revocation target.

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/internal/api"
	agentapi "github.com/radch-ai/ava/backend/internal/api/agent"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// seedSubagentRow inserts the librarian configuration over an
// already-open store (seedLibrarian opens its own).
func seedSubagentRow(t *testing.T, sqlDB *sql.DB) {
	t.Helper()
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "Finds sources and returns cited findings",
		SoulPersonality:         "patient", SoulIdentity: "keeps the shelves in order",
		OperatingInstructions: "cite sources", ToolsContext: "library card",
	})
}

// seedSubagentTools opens a fresh store with the librarian subagent and
// two built-ins: ddg (globally on) and notes (globally off).
func seedSubagentTools(t *testing.T) *db.Queries {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	seedSubagentRow(t, sqlDB)
	queries := db.New(sqlDB)
	for _, seed := range []struct {
		id      string
		enabled int64
	}{{"ddg", 1}, {"notes", 0}} {
		if err := queries.UpsertTool(t.Context(), db.UpsertToolParams{
			ID: seed.id, Name: seed.id + " name", Description: "",
		}); err != nil {
			t.Fatalf("seed tool %q: %v", seed.id, err)
		}
		if _, err := queries.ToggleToolEnabled(t.Context(), db.ToggleToolEnabledParams{
			Enabled: seed.enabled, ID: seed.id,
		}); err != nil {
			t.Fatalf("seed switch %q: %v", seed.id, err)
		}
	}
	return db.New(sqlDB)
}

// recordingSubagentCanceler records the revocations the toggles ask
// for: owner, server and tool for a tool withdrawal; owner and server
// for a gate close.
type recordingSubagentCanceler struct {
	toolCalls   [][3]string
	serverCalls [][2]string
}

func (c *recordingSubagentCanceler) CancelSubagentServerTools(subagentID, serverID string) int {
	c.serverCalls = append(c.serverCalls, [2]string{subagentID, serverID})
	return 0
}

func (c *recordingSubagentCanceler) CancelSubagentToolCalls(subagentID, serverID, toolID string) int {
	c.toolCalls = append(c.toolCalls, [3]string{subagentID, serverID, toolID})
	return 0
}

func TestGetSubagentToolsUnknownSubagent(t *testing.T) {
	queries := seedSubagentTools(t)

	rec, err := serve(t, "GET /subagent/{id}/tools", GetSubagentTools(queries),
		http.MethodGet, "/subagent/ghost/tools", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// The subagent write records the subagent subject, never the agent
// column: equal textual ids stay distinguishable in the trail.
func TestSetSubagentToolWritesSubagentAudit(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedSubagentRow(t, sqlDB)
	queries := db.New(sqlDB)
	if err := queries.UpsertTool(t.Context(), db.UpsertToolParams{
		ID: "ddg", Name: "ddg name", Description: "",
	}); err != nil {
		t.Fatalf("seed tool: %v", err)
	}

	rec, err := serve(t, "PATCH /subagent/{id}/tools/{toolId}",
		ToggleSubagentTool(api.NewThrottle(0), sqlDB, queries, nil),
		http.MethodPatch, "/subagent/librarian/tools/ddg", `{"enabled":false}`)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("toggle: err=%v status=%d", err, rec.Code)
	}

	var agentID, subagentID sql.NullString
	if err := sqlDB.QueryRowContext(t.Context(), `
SELECT agent_id, subagent_id FROM tool_audit_events
WHERE event = 'approval_change' ORDER BY id DESC LIMIT 1`).Scan(&agentID, &subagentID); err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if agentID.Valid || !subagentID.Valid || subagentID.String != "librarian" {
		t.Fatalf("audit subjects = agent %v subagent %v, want NULL/librarian", agentID, subagentID)
	}
}

// An agent and a subagent may derive the same textual id; their
// preferences, audit subjects and burst windows stay separate.
func TestSubagentAndAgentPreferencesStayIsolated(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedSubagentRow(t, sqlDB)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
	})
	queries := db.New(sqlDB)
	if err := queries.UpsertTool(t.Context(), db.UpsertToolParams{
		ID: "ddg", Name: "ddg name", Description: "",
	}); err != nil {
		t.Fatalf("seed tool: %v", err)
	}
	throttle := api.NewThrottle(10 * time.Second)

	// Same throttle, same textual id, same tool: both writes pass and
	// only the subagent's row changes.
	if rec, err := serve(t, "PATCH /subagent/{id}/tools/{toolId}",
		ToggleSubagentTool(throttle, sqlDB, queries, nil),
		http.MethodPatch, "/subagent/librarian/tools/ddg", `{"enabled":false}`); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("subagent toggle: err=%v status=%d body %s", err, rec.Code, rec.Body.String())
	}
	if rec, err := serve(t, "PATCH /agent/{id}/tools/{toolId}",
		agentapi.ToggleAgentTool(throttle, sqlDB, queries, nil),
		http.MethodPatch, "/agent/librarian/tools/ddg", `{"enabled":false}`); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("agent toggle: err=%v status=%d", err, rec.Code)
	}

	var agentRows, subagentRows int
	if err := sqlDB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM agent_disabled_tools WHERE agent_id = 'librarian'`).Scan(&agentRows); err != nil {
		t.Fatalf("agent opt-outs: %v", err)
	}
	if err := sqlDB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM subagent_disabled_tools WHERE subagent_id = 'librarian'`).Scan(&subagentRows); err != nil {
		t.Fatalf("subagent opt-outs: %v", err)
	}
	if agentRows != 1 || subagentRows != 1 {
		t.Fatalf("opt-outs = agent %d subagent %d, want one each", agentRows, subagentRows)
	}

	// Each write recorded its own subject: the agent event keeps the raw
	// agent id with no subagent, the subagent event the inverse.
	var agentSub, subagentAg sql.NullString
	if err := sqlDB.QueryRowContext(t.Context(),
		`SELECT subagent_id FROM tool_audit_events WHERE agent_id = 'librarian' AND event = 'approval_change'`).Scan(&agentSub); err != nil {
		t.Fatalf("agent audit row: %v", err)
	}
	if agentSub.Valid {
		t.Fatalf("agent event names subagent %q, want NULL", agentSub.String)
	}
	if err := sqlDB.QueryRowContext(t.Context(),
		`SELECT agent_id FROM tool_audit_events WHERE subagent_id = 'librarian' AND event = 'approval_change'`).Scan(&subagentAg); err != nil {
		t.Fatalf("subagent audit row: %v", err)
	}
	if subagentAg.Valid {
		t.Fatalf("subagent event names agent %q, want NULL", subagentAg.String)
	}

	// The subagent listing reports only its own state after clearing it.
	if err := queries.RemoveSubagentDisabledTool(t.Context(), db.RemoveSubagentDisabledToolParams{
		SubagentID: "librarian", ToolID: "ddg",
	}); err != nil {
		t.Fatalf("clear subagent opt-out: %v", err)
	}
	rec, err := serve(t, "GET /subagent/{id}/tools", GetSubagentTools(queries),
		http.MethodGet, "/subagent/librarian/tools", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.Body.String(), `"locallyDisabled":false`) {
		t.Fatalf("subagent listing kept the agent's opt-out: %s", rec.Body.String())
	}
}

// Revocation targets the subagent's own namespace: the disable path
// calls the subagent canceler with the subagent id, the tool's server
// and the tool id. The handler takes only a SubagentCanceler, so no
// agent-namespaced method is reachable from this route.
func TestSubagentToolRevocationUsesSubagentOwner(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedSubagentRow(t, sqlDB)
	queries := db.New(sqlDB)
	if err := queries.UpsertTool(t.Context(), db.UpsertToolParams{
		ID: "ddg", Name: "ddg name", Description: "",
	}); err != nil {
		t.Fatalf("seed tool: %v", err)
	}
	canceler := &recordingSubagentCanceler{}

	rec, err := serve(t, "PATCH /subagent/{id}/tools/{toolId}",
		ToggleSubagentTool(api.NewThrottle(0), sqlDB, queries, canceler),
		http.MethodPatch, "/subagent/librarian/tools/ddg", `{"enabled":false}`)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("toggle: err=%v status=%d", err, rec.Code)
	}
	// A built-in has no server: the withdrawal names the bare tool.
	want := [][3]string{{"librarian", "", "ddg"}}
	if len(canceler.toolCalls) != 1 || canceler.toolCalls[0] != want[0] {
		t.Fatalf("subagent cancellations = %v, want %v", canceler.toolCalls, want)
	}
	if len(canceler.serverCalls) != 0 {
		t.Fatalf("a tool opt-out withdrew whole servers: %v", canceler.serverCalls)
	}
}

// Closing the gate revokes through the server-scoped subagent
// withdrawal, again with the subagent id and never a per-tool cancel.
func TestSubagentMcpGateRevocationUsesSubagentOwner(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedSubagentRow(t, sqlDB)
	queries := db.New(sqlDB)
	testdb.SeedMcpServer(t, sqlDB, "github", "https://github.example/mcp", func(p *db.CreateMcpServerParams) {
		p.ID = "github"
	})
	canceler := &recordingSubagentCanceler{}

	rec, err := serve(t, "PATCH /subagent/{id}/mcp/{serverId}",
		ToggleSubagentMcp(api.NewThrottle(0), sqlDB, queries, canceler),
		http.MethodPatch, "/subagent/librarian/mcp/github", `{"enabled":false}`)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("gate toggle: err=%v status=%d", err, rec.Code)
	}
	want := [][2]string{{"librarian", "github"}}
	if len(canceler.serverCalls) != 1 || canceler.serverCalls[0] != want[0] {
		t.Fatalf("subagent server cancellations = %v, want %v", canceler.serverCalls, want)
	}
	if len(canceler.toolCalls) != 0 {
		t.Fatalf("a gate close cancelled individual tools: %v", canceler.toolCalls)
	}
}

// The gate toggle is the same pure flip for a subagent owner, and its
// response carries the refreshed server gate state.
func TestSubagentMcpGateTogglesAndAudits(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedSubagentRow(t, sqlDB)
	queries := db.New(sqlDB)
	testdb.SeedMcpServer(t, sqlDB, "github", "https://github.example/mcp", func(p *db.CreateMcpServerParams) {
		p.ID = "github"
	})

	rec, err := serve(t, "PATCH /subagent/{id}/mcp/{serverId}",
		ToggleSubagentMcp(api.NewThrottle(0), sqlDB, queries, nil),
		http.MethodPatch, "/subagent/librarian/mcp/github", `{"enabled":true}`)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("gate toggle: err=%v status=%d body %s", err, rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"serverId":"github","name":"github","agentEnabled":true`) {
		t.Fatalf("body = %s, want github gate on", rec.Body.String())
	}

	var agentID, subagentID sql.NullString
	var reason string
	if err := sqlDB.QueryRowContext(t.Context(), `
SELECT agent_id, subagent_id, reason_code FROM tool_audit_events
WHERE event = 'approval_change' ORDER BY id DESC LIMIT 1`).Scan(&agentID, &subagentID, &reason); err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if agentID.Valid || !subagentID.Valid || subagentID.String != "librarian" || reason != "mcp_enabled" {
		t.Fatalf("audit = agent %v subagent %v reason %q, want NULL/librarian/mcp_enabled", agentID, subagentID, reason)
	}

	// The gate row lives in the subagent table only.
	var subagentRows, agentRows int
	if err := sqlDB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM subagent_mcp_preferences WHERE subagent_id = 'librarian'`).Scan(&subagentRows); err != nil {
		t.Fatalf("subagent gate rows: %v", err)
	}
	if err := sqlDB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM agent_mcp_preferences`).Scan(&agentRows); err != nil {
		t.Fatalf("agent gate rows: %v", err)
	}
	if subagentRows != 1 || agentRows != 0 {
		t.Fatalf("gate rows = subagent %d agent %d, want 1/0", subagentRows, agentRows)
	}
}

// A disable whose record cannot be written still takes effect: the
// restriction is durable and the caller gets the listing; the failed
// record rides the returned error to the log.
func TestSubagentDisableSurvivesAuditFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedSubagentRow(t, sqlDB)
	queries := db.New(sqlDB)
	if err := queries.UpsertTool(t.Context(), db.UpsertToolParams{
		ID: "ddg", Name: "ddg name", Description: "",
	}); err != nil {
		t.Fatalf("seed tool: %v", err)
	}
	if _, err := sqlDB.Exec(`CREATE TRIGGER fail_audit BEFORE INSERT ON tool_audit_events
		BEGIN SELECT RAISE(ABORT, 'audit down'); END;`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}

	rec, err := serve(t, "PATCH /subagent/{id}/tools/{toolId}",
		ToggleSubagentTool(api.NewThrottle(0), sqlDB, queries, nil),
		http.MethodPatch, "/subagent/librarian/tools/ddg", `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want the restriction to answer 200: %s", rec.Code, rec.Body.String())
	}
	if err == nil {
		t.Fatal("degraded disable returned no error: the failed record must reach the log")
	}
	if !strings.Contains(rec.Body.String(), `"locallyDisabled":true`) {
		t.Fatalf("listing missed the restriction: %s", rec.Body.String())
	}
	var rows int
	if err := sqlDB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM subagent_disabled_tools`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("restriction rows = %d, want 1 (err %v)", rows, err)
	}
}
