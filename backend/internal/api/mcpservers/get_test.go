package mcpservers

// GET /mcp/servers/{id} handler tests: one persisted server plus its
// stored tool rows, 404 for unknown ids, no discovery pass.

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// byIDStore seeds one server and one stored MCP tool row whose digests
// differ, so the read must surface both the saved switch and the
// changed-definition flag.
func byIDStore(t *testing.T) *db.Queries {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	testdb.SeedMcpServer(t, sqlDB, "srv", "http://127.0.0.1:9/mcp")
	queries := db.New(sqlDB)
	if err := queries.UpsertTool(t.Context(), db.UpsertToolParams{
		ID: "srv__search", Name: "search", Description: "looks things up",
	}); err != nil {
		t.Fatalf("seed tool: %v", err)
	}
	if _, err := sqlDB.Exec(
		`UPDATE tools SET kind = 'mcp', server_id = ?, definition_digest = 'a', reviewed_digest = 'b' WHERE id = 'srv__search'`,
		sql.NullString{String: "srv", Valid: true}); err != nil {
		t.Fatalf("link tool: %v", err)
	}
	return queries
}

func TestGetAnswersServerWithPersistedTools(t *testing.T) {
	queries := byIDStore(t)

	req := httptest.NewRequest(http.MethodGet, "/mcp/servers/srv", nil)
	req.SetPathValue("id", "srv")
	rec := httptest.NewRecorder()
	if err := Get(queries)(rec, req); err != nil {
		t.Fatalf("get: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var out apitypes.GetMcpServerResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Server.ID != "srv" || out.Server.Name != "srv" {
		t.Fatalf("server = %+v", out.Server)
	}
	if len(out.Tools) != 1 {
		t.Fatalf("tools = %d, want 1", len(out.Tools))
	}
	tool := out.Tools[0]
	if tool.ID != "srv__search" || !tool.DefinitionChanged || tool.Kind != "mcp" ||
		tool.ServerID == nil || *tool.ServerID != "srv" {
		t.Fatalf("tool = %+v", tool)
	}
}

func TestGetUnknownServerIs404(t *testing.T) {
	queries := db.New(testdb.Open(t, true))

	req := httptest.NewRequest(http.MethodGet, "/mcp/servers/ghost", nil)
	req.SetPathValue("id", "ghost")
	rec := httptest.NewRecorder()
	if err := Get(queries)(rec, req); err != nil {
		t.Fatalf("get: %v", err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}
