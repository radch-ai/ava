package installed

// GET /plugins/installed handler tests: the lean sidebar listing —
// identity and global switch only, servers then built-ins, MCP tool
// rows excluded, empty state as real empty arrays.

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

func serve(t *testing.T, queries *db.Queries) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/plugins/installed", nil)
	if err := Get(queries)(rec, req); err != nil {
		t.Fatalf("get installed: %v", err)
	}
	return rec
}

func TestGetInstalledEmptyIsNonNull(t *testing.T) {
	rec := serve(t, db.New(testdb.Open(t, true)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	want := `{"servers":[],"builtinTools":[]}`
	if got := rec.Body.String(); got != want+"\n" && got != want {
		t.Fatalf("body = %s, want %s", got, want)
	}
}

func TestGetInstalledListsServersThenBuiltins(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	testdb.SeedMcpServer(t, sqlDB, "srv", "http://127.0.0.1:9/mcp", func(p *db.CreateMcpServerParams) {
		p.ID = "srv"
	})
	if _, err := sqlDB.Exec(`UPDATE mcp_servers SET enabled = 0 WHERE id = 'srv'`); err != nil {
		t.Fatalf("disable server: %v", err)
	}
	if err := queries.UpsertTool(t.Context(), db.UpsertToolParams{
		ID: "ddg", Name: "ddg", Description: "web search",
	}); err != nil {
		t.Fatalf("seed builtin: %v", err)
	}
	// An MCP tool row must never appear in the sidebar listing.
	if err := queries.UpsertTool(t.Context(), db.UpsertToolParams{
		ID: "srv__search", Name: "search", Description: "looks things up",
	}); err != nil {
		t.Fatalf("seed mcp tool: %v", err)
	}
	if _, err := sqlDB.Exec(
		`UPDATE tools SET kind = 'mcp', server_id = ? WHERE id = 'srv__search'`,
		sql.NullString{String: "srv", Valid: true}); err != nil {
		t.Fatalf("link mcp tool: %v", err)
	}

	rec := serve(t, queries)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var out apitypes.GetInstalledResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Servers) != 1 || out.Servers[0].ID != "srv" || out.Servers[0].Enabled {
		t.Fatalf("servers = %+v, want the disabled server only", out.Servers)
	}
	if len(out.BuiltinTools) != 1 || out.BuiltinTools[0].ID != "ddg" || !out.BuiltinTools[0].Enabled {
		t.Fatalf("builtinTools = %+v, want the enabled builtin only", out.BuiltinTools)
	}
}
