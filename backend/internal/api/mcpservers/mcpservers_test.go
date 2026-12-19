package mcpservers

// Endpoint tests over a live streamable-HTTP fixture: verify-before-save,
// globally-on catalog rows, write-only secrets (canary never in any
// response), wholesale replace semantics for stored secrets, delete
// cascade, non-disruptive refresh with diagnostics, and destination
// policy.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/api/catalog"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/mcptest"
	"github.com/radch-ai/ava/backend/internal/supervisor"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

var testMasterKey = []byte("0123456789abcdef0123456789abcdef")

// stubCatalog resolves catalog detail lookups for these tests. The
// zero value with errNoCatalogStub fails loudly: only tests that send a
// catalogName should ever trigger a lookup.
type stubCatalog struct {
	detail apitypes.CatalogServerDetail
	err    error
}

func (s stubCatalog) Metadata(context.Context, string) (apitypes.CatalogServerDetail, error) {
	return s.detail, s.err
}

// errNoCatalogStub marks a catalog lookup in a test that did not expect
// one, so it surfaces as a failed request instead of silent metadata.
var errNoCatalogStub = errors.New("catalog lookup not expected in this test")

func newTestStore(t *testing.T, sqlDB *sql.DB) *vault.Store {
	t.Helper()
	master, err := vault.NewMasterAEAD(testMasterKey)
	if err != nil {
		t.Fatalf("master AEAD: %v", err)
	}
	store, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatalf("vault store: %v", err)
	}
	return store
}

// do runs one route through a real ServeMux with a fresh throttle and
// manager per call (PathValue needs the mux; the fresh throttle keeps
// write bursts in tests legal).
func do(t *testing.T, sqlDB *sql.DB, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	return doWith(t, sqlDB, manager, method, target, body)
}

// doWith is do over a caller-supplied manager, so a test can observe
// the live-client cache across several requests.
func doWith(t *testing.T, sqlDB *sql.DB, manager *mcp.Manager, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doWithCanceler(t, sqlDB, manager, nil, method, target, body)
}

// doWithCanceler is doWith with the admission cancellation registry the
// real router passes in, so a test can observe what a write canceled.
func doWithCanceler(t *testing.T, sqlDB *sql.DB, manager *mcp.Manager, canceler api.Canceler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doWithResolver(t, sqlDB, manager, canceler, stubCatalog{err: errNoCatalogStub}, method, target, body)
}

// doWithCatalog mounts the routes over a caller-supplied catalog
// resolver, so an install can carry its display snapshot through the
// real route shape.
func doWithCatalog(t *testing.T, sqlDB *sql.DB, resolver CatalogResolver, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	return doWithResolver(t, sqlDB, manager, nil, resolver, method, target, body)
}

// newTestSupervisor builds the root the handlers supervise stdio rows
// under; units stop when the test ends.
func newTestSupervisor(t *testing.T) *supervisor.Manager {
	t.Helper()
	sup := supervisor.New("test", zerolog.Nop())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = sup.Close(ctx)
	})
	return sup
}

// doWithResolver is the one route table these tests exercise; every
// variant above delegates here, and the handler error is discarded.
func doWithResolver(t *testing.T, sqlDB *sql.DB, manager *mcp.Manager, canceler api.Canceler, resolver CatalogResolver, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec, _ := serveRoutes(t, sqlDB, manager, canceler, resolver, method, target, body)
	return rec
}

// doSupervised is the route table over a caller-supplied supervisor, so
// the stdio supervision tests can keep one watcher unit across requests.
func doSupervised(t *testing.T, sqlDB *sql.DB, manager *mcp.Manager, sup *supervisor.Manager, canceler api.Canceler, resolver CatalogResolver, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec, _ := serveSupervised(t, sqlDB, manager, sup, canceler, resolver, method, target, body)
	return rec
}

// serveRoutes is the route table plus the handler's returned error —
// the value the router hands to api.Log.
func serveRoutes(t *testing.T, sqlDB *sql.DB, manager *mcp.Manager, canceler api.Canceler, resolver CatalogResolver, method, target, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	return serveSupervised(t, sqlDB, manager, newTestSupervisor(t), canceler, resolver, method, target, body)
}

// serveSupervised is serveRoutes over a caller-supplied supervisor.
func serveSupervised(t *testing.T, sqlDB *sql.DB, manager *mcp.Manager, sup *supervisor.Manager, canceler api.Canceler, resolver CatalogResolver, method, target, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	queries, vaultStore := db.New(sqlDB), newTestStore(t, sqlDB)
	throttle := api.NewThrottle(time.Nanosecond)
	mux := http.NewServeMux()
	var got error
	mount := func(pattern string, h api.Handler) {
		mux.Handle(pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = h(w, r) }))
	}
	mount("GET /mcp/servers/{id}", Get(queries))
	mount("POST /mcp/servers", Create(manager, sup, sqlDB, queries, vaultStore, resolver, zerolog.Nop()))
	mount("PATCH /mcp/servers/{id}", Update(throttle, manager, sup, sqlDB, queries, vaultStore, canceler, zerolog.Nop(), nil))
	mount("DELETE /mcp/servers/{id}", Delete(throttle, manager, sup, queries, vaultStore, nil, nil))
	mount("POST /mcp/servers/{id}/refresh", Refresh(throttle, manager, sup, sqlDB, queries, vaultStore, canceler, zerolog.Nop(), nil))
	mount("GET /mcp/servers/{id}/tools/{toolId}/definition", ToolDefinition(queries))
	mount("POST /mcp/servers/{id}/tools/{toolId}/definition/viewed", ToolDefinitionViewed(throttle, queries))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
	return rec, got
}

// doErr is serveRoutes for a request expected to fail.
func doErr(t *testing.T, sqlDB *sql.DB, manager *mcp.Manager, method, target, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	return serveRoutes(t, sqlDB, manager, nil, stubCatalog{err: errNoCatalogStub}, method, target, body)
}

func body(rec *httptest.ResponseRecorder) string { return strings.TrimSpace(rec.Body.String()) }

// countTools is the whole-table row count: rollback assertions must see
// zero rows of any kind, built-in or MCP.
func countTools(t *testing.T, sqlDB *sql.DB) int64 {
	t.Helper()
	var n int64
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM tools`).Scan(&n); err != nil {
		t.Fatalf("count tools: %v", err)
	}
	return n
}

// createBody builds a create request for one fixture endpoint. The
// fixture listens on loopback, so the destination and plaintext approvals
// are part of the request the way an operator would send them.
func createBody(name, url, extra string) string {
	return `{"name":"` + name + `","url":"` + url + `",` +
		`"allowPrivateNetwork":true,"allowPlaintext":true,"timeoutMs":8000` + extra + `}`
}

// createServer installs one fixture and returns the decoded response.
func createServer(t *testing.T, sqlDB *sql.DB, name string, srv *mcptest.Server, extra string) apitypes.McpServerWithToolsResponse {
	t.Helper()
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", createBody(name, srv.URL, extra))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d (body %s)", rec.Code, body(rec))
	}
	var out apitypes.McpServerWithToolsResponse
	if err := json.Unmarshal([]byte(body(rec)), &out); err != nil {
		t.Fatalf("decode create body: %v", err)
	}
	return out
}

// createdID decodes a create or patch answer and returns the server id.
func createdID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out apitypes.McpServerWithToolsResponse
	if err := json.Unmarshal([]byte(body(rec)), &out); err != nil {
		t.Fatalf("decode server answer: %v", err)
	}
	if out.Server.ID == "" {
		t.Fatalf("server answer carries no id: %s", body(rec))
	}
	return out.Server.ID
}

// sealedServerBlobs names the runtime vault's sealed server blobs, so a
// "nothing was sealed" check needs no id.
func sealedServerBlobs(t *testing.T, sqlDB *sql.DB) []string {
	t.Helper()
	rows, err := sqlDB.Query(
		`SELECT name FROM vault_entries WHERE vault = 'runtime' AND name LIKE 'mcp-server/%'`)
	if err != nil {
		t.Fatalf("list sealed server blobs: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan sealed server blob: %v", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list sealed server blobs: %v", err)
	}
	return names
}

// auditCount counts one server's audit records; an empty reason counts all.
func auditCount(t *testing.T, sqlDB *sql.DB, serverID, reason string) int {
	t.Helper()
	query := `SELECT COUNT(*) FROM tool_audit_events WHERE server_id = ?`
	args := []any{serverID}
	if reason != "" {
		query += ` AND reason_code = ?`
		args = append(args, reason)
	}
	var n int
	if err := sqlDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count audit rows for %q/%q: %v", serverID, reason, err)
	}
	return n
}

// A failing connection check writes nothing: no row, no sealed blob,
// no catalog tools.
func TestCreateVerifyFailWritesNothing(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)

	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", createBody("Dead", "http://127.0.0.1:1/mcp", ""))
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("status = %d body %s, want 400 connection-check failure", rec.Code, body(rec))
	}
	if servers, err := queries.ListMcpServers(t.Context()); err != nil || len(servers) != 0 {
		t.Fatalf("failed verify wrote %d rows (err %v)", len(servers), err)
	}
	if blobs := sealedServerBlobs(t, sqlDB); len(blobs) != 0 {
		t.Fatalf("failed verify sealed %v", blobs)
	}
	if n := countTools(t, sqlDB); n != 0 {
		t.Fatalf("failed verify wrote %d tools", n)
	}
}

// One dial per save: the verified client is adopted, so discovery reuses
// the same session instead of dialing a second time.
func TestOneDialPerSave(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)

	id := createServer(t, sqlDB, "Single Dial", srv, "").Server.ID
	if got := srv.Initializes(); got != 1 {
		t.Fatalf("create dialed %d times, want 1", got)
	}

	// A connection-affecting patch dials once (the verify client) and
	// reuses it for discovery.
	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"timeoutMs":9000}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d body %s", rec.Code, body(rec))
	}
	if got := srv.Initializes(); got != 2 {
		t.Fatalf("after one connection patch %d dials, want 2", got)
	}
}

// A same-config connection edit (headers sent identical to stored)
// re-verifies and re-publishes. The catalog definition and the live
// client must stay one generation: the manager may keep its cached
// same-config client, so publishing the verification client's listing
// and then discarding that client leaves the catalog ahead of the
// implementation.
func TestSameConfigPatchKeepsCatalogAndClientCoherent(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)

	rec := doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers",
		createBody("Coherent", srv.URL, `,"headers":{"Authorization":"Bearer tok"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body %s", rec.Code, body(rec))
	}
	id := createdID(t, rec)
	srv.SetEcho("changed instruction", "")

	rec = doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id,
		`{"headers":{"Authorization":"Bearer tok"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d body %s", rec.Code, body(rec))
	}

	tool, err := queries.GetTool(t.Context(), id+":echo")
	if err != nil {
		t.Fatalf("read tool: %v", err)
	}
	client, ok := manager.Get(id)
	if !ok {
		t.Fatal("no live client after patch")
	}
	live, ok := client.InvokableByRemote("echo")
	if !ok {
		t.Fatal("echo not live after patch")
	}
	info, err := live.Info(t.Context())
	if err != nil {
		t.Fatalf("live info: %v", err)
	}
	if tool.Description != "changed instruction" || info.Desc != "changed instruction" {
		t.Fatalf("catalog=%q live=%q: definition and implementation diverged",
			tool.Description, info.Desc)
	}
}

// A rename is not a connection edit: no new dial, the vault is not
// touched, and the stored key names and listing survive.
func TestRenameSkipsDialAndKeepsKeys(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	created := createServer(t, sqlDB, "Rename Me", srv,
		`,"headers":{"Authorization":"Bearer rename-canary"}`)
	dials := srv.Initializes()

	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+created.Server.ID, `{"name":"Renamed Server"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename status = %d body %s", rec.Code, body(rec))
	}
	if got := srv.Initializes(); got != dials {
		t.Fatalf("rename dialed %d extra times", got-dials)
	}
	var out apitypes.McpServerWithToolsResponse
	if err := json.Unmarshal([]byte(body(rec)), &out); err != nil {
		t.Fatalf("decode rename body: %v", err)
	}
	if out.Server.Name != "Renamed Server" || out.Server.ID != created.Server.ID {
		t.Fatalf("renamed server = %+v", out.Server)
	}
	if len(out.Server.HeaderKeys) != 1 || out.Server.HeaderKeys[0] != "Authorization" {
		t.Fatalf("rename dropped key names: %v", out.Server.HeaderKeys)
	}
	if len(out.Tools) != 1 || out.Tools[0].Name != "echo" {
		t.Fatalf("rename response tools = %+v, want the stored listing", out.Tools)
	}
	if out.Server.LastError != nil {
		t.Fatalf("rename recorded diagnostics: %v", *out.Server.LastError)
	}
	if strings.Contains(body(rec), "rename-canary") {
		t.Fatal("rename echoed the header value")
	}
	if created.Server.CatalogState != "active" {
		t.Fatalf("catalog state = %q, want active", created.Server.CatalogState)
	}
}

// A rename-only save keeps the stored instructions: no discovery runs,
// so nothing rewrites the initialize reply captured at the last one.
func TestRenameOnlyKeepsInstructions(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)
	created := createServer(t, sqlDB, "Rename Me", srv, "")
	if _, err := sqlDB.Exec(`UPDATE mcp_servers SET instructions = 'Use the echo tool.' WHERE id = ?`, created.Server.ID); err != nil {
		t.Fatalf("store instructions: %v", err)
	}

	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+created.Server.ID, `{"name":"Renamed Server"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename status = %d body %s", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), created.Server.ID)
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	if row.Instructions != "Use the echo tool." {
		t.Fatalf("rename rewrote the instructions: %q", row.Instructions)
	}
}

// Every successful discovery path writes the disclosed instructions into
// the row; a failed discovery leaves the previous text alone, and a
// server publishing none clears it.
func TestDiscoveryStoresInstructionsAcrossPaths(t *testing.T) {
	const text = "Use the echo tool.\nSecond line."
	t.Run("add", func(t *testing.T) {
		sqlDB := testdb.Open(t, true)
		queries := db.New(sqlDB)
		srv := mcptest.Start(t, mcptest.WithInstructions(text))
		created := createServer(t, sqlDB, "Instructions Helper", srv, "")
		if created.Server.Instructions != text {
			t.Fatalf("add reply instructions = %q, want %q", created.Server.Instructions, text)
		}
		row, err := queries.GetMcpServer(t.Context(), created.Server.ID)
		if err != nil {
			t.Fatalf("read created row: %v", err)
		}
		if row.Instructions != text {
			t.Fatalf("add stored instructions = %q, want %q", row.Instructions, text)
		}
	})

	t.Run("connection edit", func(t *testing.T) {
		sqlDB := testdb.Open(t, true)
		queries := db.New(sqlDB)
		first := mcptest.Start(t, mcptest.WithInstructions(text))
		created := createServer(t, sqlDB, "Instructions Helper", first, "")
		second := mcptest.Start(t, mcptest.WithInstructions("Edited instructions."))
		rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+created.Server.ID,
			fmt.Sprintf(`{"url":%q,"allowPrivateNetwork":true,"allowPlaintext":true,"timeoutMs":8000}`, second.URL))
		if rec.Code != http.StatusOK {
			t.Fatalf("connection edit status = %d body %s", rec.Code, body(rec))
		}
		row, err := queries.GetMcpServer(t.Context(), created.Server.ID)
		if err != nil {
			t.Fatalf("read edited row: %v", err)
		}
		if row.Instructions != "Edited instructions." {
			t.Fatalf("edit stored instructions = %q", row.Instructions)
		}
	})

	t.Run("refresh and empty", func(t *testing.T) {
		sqlDB := testdb.Open(t, true)
		queries := db.New(sqlDB)
		srv := mcptest.Start(t, mcptest.WithInstructions(text))
		created := createServer(t, sqlDB, "Instructions Helper", srv, "")
		id := created.Server.ID

		if _, err := sqlDB.Exec(`UPDATE mcp_servers SET instructions = ? WHERE id = ?`,
			"stale instructions", id); err != nil {
			t.Fatalf("seed stale instructions: %v", err)
		}
		rec := do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("refresh status = %d body %s", rec.Code, body(rec))
		}
		row, err := queries.GetMcpServer(t.Context(), id)
		if err != nil || row.Instructions != text {
			t.Fatalf("refresh instructions = %q (err %v)", row.Instructions, err)
		}

		bare := mcptest.Start(t)
		if _, err := sqlDB.Exec(`UPDATE mcp_servers SET url = ? WHERE id = ?`, bare.URL, id); err != nil {
			t.Fatalf("repoint row: %v", err)
		}
		rec = do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("empty refresh status = %d body %s", rec.Code, body(rec))
		}
		row, err = queries.GetMcpServer(t.Context(), id)
		if err != nil || row.Instructions != "" {
			t.Fatalf("empty refresh instructions = %q (err %v)", row.Instructions, err)
		}
	})

	t.Run("re-enable", func(t *testing.T) {
		sqlDB := testdb.Open(t, true)
		queries := db.New(sqlDB)
		srv := mcptest.Start(t, mcptest.WithInstructions(text))
		created := createServer(t, sqlDB, "Instructions Helper", srv, "")
		id := created.Server.ID

		if rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"enabled":false}`); rec.Code != http.StatusOK {
			t.Fatalf("disable status = %d body %s", rec.Code, body(rec))
		}
		if _, err := sqlDB.Exec(`UPDATE mcp_servers SET instructions = ? WHERE id = ?`,
			"stale instructions", id); err != nil {
			t.Fatalf("seed stale instructions: %v", err)
		}
		initializes := srv.Initializes()
		if rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"enabled":true}`); rec.Code != http.StatusOK {
			t.Fatalf("enable status = %d body %s", rec.Code, body(rec))
		}
		if got := srv.Initializes(); got <= initializes {
			t.Fatalf("re-enable did not initialize a new connection (%d → %d)", initializes, got)
		}
		row, err := queries.GetMcpServer(t.Context(), id)
		if err != nil || row.Instructions != text || row.LastError.Valid {
			t.Fatalf("re-enable instructions = %q last_error = %v (err %v)",
				row.Instructions, row.LastError.Valid, err)
		}
	})

	t.Run("failed discovery", func(t *testing.T) {
		sqlDB := testdb.Open(t, true)
		queries := db.New(sqlDB)
		srv := mcptest.Start(t, mcptest.WithInstructions(text))
		created := createServer(t, sqlDB, "Instructions Helper", srv, "")
		id := created.Server.ID

		if _, err := sqlDB.Exec(`UPDATE mcp_servers SET url = ? WHERE id = ?`,
			"http://127.0.0.1:1/mcp", id); err != nil {
			t.Fatalf("break row: %v", err)
		}
		rec := do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("failed refresh status = %d body %s", rec.Code, body(rec))
		}
		row, err := queries.GetMcpServer(t.Context(), id)
		if err != nil || row.Instructions != text {
			t.Fatalf("failed discovery rewrote instructions = %q (err %v)", row.Instructions, err)
		}
	})
}

// catalogDetailFixture is the resolved display metadata a catalog-origin
// create records: every supported field populated.
func catalogDetailFixture() apitypes.CatalogServerDetail {
	return apitypes.CatalogServerDetail{
		Name:          "io.github.upstash/context7",
		Title:         "Context7",
		Description:   "Up-to-date library documentation.",
		Transports:    []string{"http", "stdio"},
		RepositoryURL: "https://github.com/upstash/context7",
		WebsiteURL:    "https://context7.com",
		IconURL:       "https://context7.com/icon.png",
		Version:       "2.1.0",
	}
}

// A catalog-origin install records the entry's display snapshot on the
// row and echoes it; the snapshot never becomes connection config.
func TestCreateRecordsCatalogSnapshot(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	rec := doWithCatalog(t, sqlDB, stubCatalog{detail: catalogDetailFixture()},
		http.MethodPost, "/mcp/servers",
		createBody("Context7", srv.URL, `,"catalogName":"io.github.upstash/context7"`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d (body %s)", rec.Code, body(rec))
	}
	var out apitypes.McpServerWithToolsResponse
	if err := json.Unmarshal([]byte(body(rec)), &out); err != nil {
		t.Fatalf("decode create body: %v", err)
	}
	got := out.Server.Catalog
	if got == nil {
		t.Fatal("create response carries no catalog snapshot")
	}
	if got.Name != "io.github.upstash/context7" || got.Title != "Context7" ||
		got.Description != "Up-to-date library documentation." || got.Version != "2.1.0" {
		t.Fatalf("snapshot = %+v", got)
	}
	if !slices.Equal(got.Transports, []string{"http", "stdio"}) {
		t.Fatalf("snapshot transports = %v", got.Transports)
	}
	if got.IconURL != "https://context7.com/icon.png" ||
		got.WebsiteURL != "https://context7.com" ||
		got.RepositoryURL != "https://github.com/upstash/context7" {
		t.Fatalf("snapshot links = %+v", got)
	}
	// The by-id read returns the same columns through serverView.
	rec = do(t, sqlDB, http.MethodGet, "/mcp/servers/"+out.Server.ID, "")
	if !strings.Contains(body(rec), `"version":"2.1.0"`) {
		t.Fatalf("by-id read lost the snapshot: %s", body(rec))
	}
}

// A metadata failure installs nothing: no row, no sealed blob, no dial.
func TestCreateCatalogLookupFailureWritesNothing(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	rec := doWithCatalog(t, sqlDB, stubCatalog{err: errors.New("registry down")},
		http.MethodPost, "/mcp/servers",
		createBody("Doomed", srv.URL, `,"catalogName":"io.github.x/y"`))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body %s)", rec.Code, body(rec))
	}
	if got := srv.Initializes(); got != 0 {
		t.Fatalf("catalog failure dialed the candidate %d times", got)
	}
	if servers, err := db.New(sqlDB).ListMcpServers(t.Context()); err != nil || len(servers) != 0 {
		t.Fatalf("failed install left %d rows (err %v)", len(servers), err)
	}
	if blobs := sealedServerBlobs(t, sqlDB); len(blobs) != 0 {
		t.Fatalf("failed install left sealed secrets: %v", blobs)
	}
}

// A registry miss is the user's answer, not a gateway failure.
func TestCreateCatalogEntryGoneIsClientError(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	rec := doWithCatalog(t, sqlDB, stubCatalog{err: fmt.Errorf("lookup: %w", catalog.ErrNotExist)},
		http.MethodPost, "/mcp/servers",
		createBody("Gone", srv.URL, `,"catalogName":"io.github.x/y"`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", rec.Code, body(rec))
	}
}

// Local edits that do not move the connection keep the snapshot.
func TestRenameKeepsCatalogSnapshot(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	rec := doWithCatalog(t, sqlDB, stubCatalog{detail: catalogDetailFixture()},
		http.MethodPost, "/mcp/servers",
		createBody("Catalog Me", srv.URL, `,"catalogName":"io.github.upstash/context7"`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d (body %s)", rec.Code, body(rec))
	}
	id := createdID(t, rec)
	rec = do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"name":"Renamed Server"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename status = %d (body %s)", rec.Code, body(rec))
	}
	var out apitypes.McpServerWithToolsResponse
	if err := json.Unmarshal([]byte(body(rec)), &out); err != nil {
		t.Fatalf("decode rename body: %v", err)
	}
	if out.Server.Name != "Renamed Server" {
		t.Fatalf("name = %q", out.Server.Name)
	}
	if out.Server.Catalog == nil || out.Server.Catalog.Version != "2.1.0" {
		t.Fatalf("rename lost the snapshot: %+v", out.Server.Catalog)
	}
}

// A connection-target edit is a different service: the association is
// cleared rather than mislabelled.
func TestConnectionEditClearsCatalogSnapshot(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	first, second := mcptest.Start(t), mcptest.Start(t)
	rec := doWithCatalog(t, sqlDB, stubCatalog{detail: catalogDetailFixture()},
		http.MethodPost, "/mcp/servers",
		createBody("Catalog Me", first.URL, `,"catalogName":"io.github.upstash/context7"`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d (body %s)", rec.Code, body(rec))
	}
	id := createdID(t, rec)
	rec = do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id,
		`{"url":"`+second.URL+`","allowPrivateNetwork":true,"allowPlaintext":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("move status = %d (body %s)", rec.Code, body(rec))
	}
	var out apitypes.McpServerWithToolsResponse
	if err := json.Unmarshal([]byte(body(rec)), &out); err != nil {
		t.Fatalf("decode move body: %v", err)
	}
	if out.Server.Catalog != nil {
		t.Fatalf("moved endpoint kept the old entry's snapshot: %+v", out.Server.Catalog)
	}
	row, err := db.New(sqlDB).GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read moved row: %v", err)
	}
	if row.CatalogName.Valid || row.CatalogTransports != "[]" {
		t.Fatalf("row kept snapshot columns: name %v transports %q",
			row.CatalogName, row.CatalogTransports)
	}
}

// A manual install carries no catalog association: every provenance
// column stays NULL and transports stays the empty JSON array.
func TestManualCreateStoresNoCatalogSnapshot(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", createBody("Manual One", srv.URL, ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d (body %s)", rec.Code, body(rec))
	}
	row, err := db.New(sqlDB).GetMcpServer(t.Context(), createdID(t, rec))
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	if row.CatalogName.Valid || row.CatalogTitle.Valid || row.CatalogDescription.Valid ||
		row.CatalogIconUrl.Valid || row.CatalogRepositoryUrl.Valid ||
		row.CatalogWebsiteUrl.Valid || row.CatalogVersion.Valid ||
		row.CatalogTransports != "[]" {
		t.Fatalf("manual install kept provenance: %+v", row)
	}
}

// Local edits that never move the connection — a timeout change or a
// switch flip — write the row but keep the catalog association.
func TestLocalEditsKeepCatalogSnapshot(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	rec := doWithCatalog(t, sqlDB, stubCatalog{detail: catalogDetailFixture()},
		http.MethodPost, "/mcp/servers",
		createBody("Catalog Me", srv.URL, `,"catalogName":"io.github.upstash/context7"`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d (body %s)", rec.Code, body(rec))
	}
	id := createdID(t, rec)
	for _, patch := range []string{`{"timeoutMs":9000}`, `{"enabled":false}`} {
		rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, patch)
		if rec.Code != http.StatusOK {
			t.Fatalf("patch %s status = %d (body %s)", patch, rec.Code, body(rec))
		}
		row, err := db.New(sqlDB).GetMcpServer(t.Context(), id)
		if err != nil {
			t.Fatalf("read patched row: %v", err)
		}
		if !row.CatalogName.Valid || row.CatalogTransports == "[]" {
			t.Fatalf("patch %s lost the snapshot: %+v", patch, row)
		}
	}
}

// A healthy create answers 201 with a fresh UUID, key names only, the
// discovered catalog tools — and the credential sealed, never echoed.
func TestCreateSealsSecretsAndDiscovers(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)

	out := createServer(t, sqlDB, "Test Helper", srv, `,"headers":{"Authorization":"Bearer canary-value-xyz"}`)
	id := out.Server.ID
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("id = %q, want a UUID: %v", id, err)
	}
	if len(out.Tools) == 0 || out.Tools[0].ID != mcp.CatalogID(id, "echo") {
		t.Fatalf("tools = %+v, want %s:echo first", out.Tools, id)
	}
	raw := body(do(t, sqlDB, http.MethodGet, "/mcp/servers/"+id, ""))
	if strings.Contains(raw, "canary-value-xyz") {
		t.Fatal("credential value leaked into a response")
	}
	if !strings.Contains(raw, `"headerKeys":["Authorization"]`) {
		t.Fatalf("list missing header key names: %s", raw)
	}
	if !strings.Contains(raw, `"allowPrivateNetwork":true`) {
		t.Fatalf("list dropped the destination approval: %s", raw)
	}

	tool, err := queries.GetTool(t.Context(), mcp.CatalogID(id, "echo"))
	if err != nil || tool.Kind != "mcp" || !tool.ServerID.Valid || tool.ServerID.String != id {
		t.Fatalf("catalog row = %+v err %v", tool, err)
	}
	if row, err := queries.GetMcpServer(t.Context(), id); err != nil || row.ToolPrefix != "Test_Helper" {
		t.Fatalf("stored tool prefix = %q err %v", row.ToolPrefix, err)
	}

	blob, _, err := newTestStore(t, sqlDB).Get(t.Context(), vault.NameRuntime, mcpserver.EntryName(id))
	if err != nil {
		t.Fatalf("sealed blob missing: %v", err)
	}
	var secrets mcpserver.Secrets
	if err := json.Unmarshal(blob, &secrets); err != nil {
		t.Fatalf("decode blob: %v", err)
	}
	if secrets.Headers["Authorization"] != "Bearer canary-value-xyz" {
		t.Fatalf("sealed headers = %v", secrets.Headers)
	}
}

// safeToolName is the provider wire contract for model-facing tool
// names: at most 128 characters over [a-zA-Z0-9_-].
var safeToolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

// Every listed tool publishes — including one whose model-facing name
// needs sanitising: the catalog row keeps the exact remote name, the
// tool lands globally enabled, and dispatch stays by remote name.
func TestCreatePublishesEveryToolName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	long := strings.Repeat("x", 60)
	srv := mcptest.Start(t, mcptest.WithToolNames(long))

	out := createServerWith(t, sqlDB, manager, "Long Helper", srv)
	id := out.Server.ID
	if len(out.Tools) != 2 {
		t.Fatalf("tools = %+v, want every listed tool published", out.Tools)
	}
	modelNames := map[string]bool{}
	for _, tool := range out.Tools {
		modelName := mcp.ToolName(mcp.ServerPrefix(out.Server.Name), tool.Name)
		if !safeToolName.MatchString(modelName) {
			t.Fatalf("model-facing name %q for remote %q is not provider-safe", modelName, tool.Name)
		}
		if modelNames[modelName] {
			t.Fatalf("model-facing name %q collides between tools", modelName)
		}
		modelNames[modelName] = true
		row, err := queries.GetTool(t.Context(), tool.ID)
		if err != nil {
			t.Fatalf("tool %q missing from the catalog: %v", tool.Name, err)
		}
		if row.Enabled != 1 {
			t.Fatalf("%q enabled = %d, want 1 (discovered tools are on)", tool.ID, row.Enabled)
		}
	}
	// The over-long name survives end to end: stored under its remote
	// name and dispatchable by it on the live connection.
	client, ok := manager.Get(id)
	if !ok {
		t.Fatal("create installed no live client")
	}
	if _, ok := client.InvokableByRemote(long); !ok {
		t.Fatal("the over-long remote name cannot dispatch")
	}
}

// Malformed bodies answer 400 with the rule's own message; a taken
// prefix answers 409 with the one prefix body.
func TestCreateValidationAndCollision(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	for _, tc := range []struct{ name, body, want string }{
		{"blank name", `{"name":"  ","url":"http://127.0.0.1:1/mcp"}`, "Server name is required"},
		{"letterless name", `{"name":"🚀","url":"http://127.0.0.1:1/mcp"}`,
			"Server name must contain a letter or digit"},
		{"invisible name", `{"name":"A\u200bB","url":"http://127.0.0.1:1/mcp"}`,
			"Name cannot contain control or invisible characters"},
		{"name too long", createBody(strings.Repeat("a", 101), "http://127.0.0.1:1/mcp", ""),
			"Name is limited to 100 characters"},
		{"no url", `{"name":"Ok"}`, "must be an http(s) url"},
		{"url userinfo", `{"name":"Ok","url":"http://user:pass@example.test/mcp"}`,
			"credential-bearing URL userinfo is not allowed"},
		{"bad timeout", createBody("Ok", srv.URL, ""), "timeoutMs must be between"},
	} {
		if tc.name == "bad timeout" {
			tc.body = strings.Replace(createBody("Ok", srv.URL, ""), `"timeoutMs":8000`, `"timeoutMs":0`, 1)
		}
		rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", tc.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), tc.want) {
			t.Errorf("%s: status = %d body %s, want 400 %q", tc.name, rec.Code, body(rec), tc.want)
		}
	}

	createServer(t, sqlDB, "Test Helper", srv, "")
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", createBody("Test.Helper", srv.URL, ""))
	if rec.Code != http.StatusConflict {
		t.Fatalf("collision status = %d body %s, want 409", rec.Code, body(rec))
	}
	want := `{"message":"Another server already uses the tool prefix \"Test_Helper\". Change the name."}`
	if got := body(rec); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// A duplicate prefix is rejected before the install's side effects: no
// catalog lookup, no approval record, no connection check. The insert's
// constraints stay the authority for a concurrent install.
func TestCreatePrefixConflictHasNoSideEffects(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	first := createServer(t, sqlDB, "First Server", srv, "")
	dials, audit := srv.Initializes(), auditCount(t, sqlDB, first.Server.ID, "")

	// A dead endpoint behind a taken prefix answers the conflict, not a
	// connection failure.
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers",
		createBody("First Server", "http://127.0.0.1:1/mcp", ""))
	if rec.Code != http.StatusConflict {
		t.Fatalf("dead duplicate: status = %d body %s, want 409", rec.Code, body(rec))
	}
	want := `{"message":"Another server already uses the tool prefix \"First_Server\". Change the name."}`
	if got := body(rec); got != want {
		t.Errorf("dead duplicate: body = %s, want %s", got, want)
	}

	// A reachable duplicate writes and dials nothing: another spelling
	// of the prefix, and the same name in another letter case.
	for _, tc := range []struct{ name, prefix string }{
		{"First.Server", "First_Server"},
		{"first server", "first_server"},
	} {
		rec = do(t, sqlDB, http.MethodPost, "/mcp/servers", createBody(tc.name, srv.URL, ""))
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s duplicate: status = %d body %s, want 409", tc.name, rec.Code, body(rec))
		}
		want := fmt.Sprintf(`{"message":"Another server already uses the tool prefix \"%s\". Change the name."}`, tc.prefix)
		if got := body(rec); got != want {
			t.Errorf("%s duplicate: body = %s, want %s", tc.name, got, want)
		}
	}
	if got := srv.Initializes(); got != dials {
		t.Errorf("duplicate create dialed %d times, want 0", got-dials)
	}
	if got := auditCount(t, sqlDB, first.Server.ID, ""); got != audit {
		t.Errorf("duplicate create wrote %d audit rows, want 0", got-audit)
	}
}

// A rename onto another server's prefix is the unique column's answer:
// 409, with the row and its sealed secrets untouched.
func TestUpdateRenameToTakenPrefix(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	createServer(t, sqlDB, "First Server", srv, "")
	second := createServer(t, sqlDB, "Second Server", srv, `,"headers":{"X-Key":"second-secret"}`)

	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+second.Server.ID,
		`{"name":"first.server"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d body %s, want 409", rec.Code, body(rec))
	}
	want := `{"message":"Another server already uses the tool prefix \"first_server\". Change the name."}`
	if got := body(rec); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	row, err := db.New(sqlDB).GetMcpServer(t.Context(), second.Server.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Name != "Second Server" || row.ToolPrefix != "Second_Server" {
		t.Errorf("stored row = %q/%q, want the rename rejected", row.Name, row.ToolPrefix)
	}
	if got := unsealedHeaders(t, sqlDB, second.Server.ID)["X-Key"]; got != "second-secret" {
		t.Errorf("sealed X-Key = %q, want the stored credential", got)
	}
}

// A rejected rename bundled with a secret replacement leaves no trace:
// the blob and the row are one transaction, which the taken name rolls
// back.
func TestUpdateConflictRestoresSealedSecrets(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	createServer(t, sqlDB, "First Server", srv, "")
	second := createServer(t, sqlDB, "Second Server", srv, `,"headers":{"X-Key":"second-secret"}`)
	queries := db.New(sqlDB)

	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+second.Server.ID,
		`{"name":"first server","headers":{"X-Key":"replacement"}}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d body %s, want 409", rec.Code, body(rec))
	}

	row, err := queries.GetMcpServer(t.Context(), second.Server.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Name != "Second Server" {
		t.Errorf("stored name = %q, want the rename rejected", row.Name)
	}
	if got := unsealedHeaders(t, sqlDB, second.Server.ID)["X-Key"]; got != "second-secret" {
		t.Errorf("sealed X-Key = %q, want the stored credential", got)
	}
}

// A conflict that would have granted new authority withdraws it: nothing
// of the patch reaches the row or the trail.
func TestUpdateConflictWithdrawsNewAuthority(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	createServer(t, sqlDB, "First Server", srv, "")
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers",
		`{"name":"Second Server","url":"`+srv.URL+`","allowPrivateNetwork":true,"allowPlaintext":false,"timeoutMs":8000}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create second: status = %d body %s", rec.Code, body(rec))
	}
	secondID := createdID(t, rec)

	rec = do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+secondID,
		`{"name":"first server","allowPlaintext":true}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d body %s, want 409", rec.Code, body(rec))
	}
	row, err := db.New(sqlDB).GetMcpServer(t.Context(), secondID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Name != "Second Server" || row.AllowPlaintext != 0 {
		t.Errorf("row changed: name=%q plaintext=%d", row.Name, row.AllowPlaintext)
	}
	if got := auditCount(t, sqlDB, secondID, "plaintext_approved"); got != 1 {
		t.Errorf("plaintext_approved = %d, want 1", got)
	}
	if got := auditCount(t, sqlDB, secondID, "plaintext_not_activated"); got != 1 {
		t.Errorf("plaintext_not_activated = %d, want 1", got)
	}
}

// A rejected rename bundled with a withdrawal stays a conflict: the row
// keeps both its name and its switch.
func TestUpdateConflictRejectsBundledWithdrawal(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	createServer(t, sqlDB, "First Server", srv, "")
	second := createServer(t, sqlDB, "Second Server", srv, "")

	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+second.Server.ID,
		`{"name":"First Server","enabled":false}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d body %s, want 409", rec.Code, body(rec))
	}
	row, err := db.New(sqlDB).GetMcpServer(t.Context(), second.Server.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Name != "Second Server" || row.Enabled != 1 {
		t.Errorf("rejected patch applied: name=%q enabled=%d", row.Name, row.Enabled)
	}
}

// A present headers map replaces the stored one wholesale; a
// connection-breaking patch verifies first and writes nothing.
func TestUpdateReplaceSecretsAndReverify(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)
	id := createServer(t, sqlDB, "Test Helper", srv, `,"headers":{"Authorization":"Bearer canary-value-xyz"}`).Server.ID

	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id,
		`{"headers":{"X-Other-Key":"second-value"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch headers status = %d body %s", rec.Code, body(rec))
	}
	if strings.Contains(body(rec), "second-value") || strings.Contains(body(rec), "canary-value-xyz") {
		t.Fatal("patch leaked a secret value")
	}
	blob, _, err := newTestStore(t, sqlDB).Get(t.Context(), vault.NameRuntime, mcpserver.EntryName(id))
	if err != nil {
		t.Fatalf("blob after patch: %v", err)
	}
	var secrets mcpserver.Secrets
	if err := json.Unmarshal(blob, &secrets); err != nil {
		t.Fatalf("decode blob: %v", err)
	}
	if _, still := secrets.Headers["Authorization"]; still {
		t.Fatal("replace did not drop the old key")
	}
	if secrets.Headers["X-Other-Key"] != "second-value" {
		t.Fatalf("replaced headers = %v", secrets.Headers)
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || row.HeaderKeys != `["X-Other-Key"]` {
		t.Fatalf("header_keys column = %q err %v", row.HeaderKeys, err)
	}

	// A breaking destination is rejected before any write.
	rec = do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id,
		`{"url":"http://127.0.0.1:1/mcp"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("breaking patch status = %d body %s", rec.Code, body(rec))
	}
	row, err = queries.GetMcpServer(t.Context(), id)
	if err != nil || !row.Url.Valid || row.Url.String != srv.URL {
		t.Fatalf("rejected patch changed the row: %+v err %v", row, err)
	}

	// A rename keeps the id and needs no re-verify.
	rec = do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"name":"Renamed Helper"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename status = %d body %s", rec.Code, body(rec))
	}
	row, err = queries.GetMcpServer(t.Context(), id)
	if err != nil || row.Name != "Renamed Helper" || row.ToolPrefix != "Renamed_Helper" {
		t.Fatalf("rename row = %+v err %v", row, err)
	}
}

// A URL change invalidates both approvals; the same patch may re-approve
// them, and an explicit false clears one.
func TestUpdateURLChangeResetsApprovals(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)
	id := createServer(t, sqlDB, "Approvals", srv, "").Server.ID

	// Same endpoint, re-approved in the same request.
	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id,
		`{"url":"`+srv.URL+`","allowPrivateNetwork":true,"allowPlaintext":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-approve status = %d body %s", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || row.AllowPrivateNetwork != 1 || row.AllowPlaintext != 1 {
		t.Fatalf("row after re-approve = %+v err %v", row, err)
	}

	// Clearing plaintext touches no destination: no dial, flag cleared.
	rec = do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"allowPlaintext":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear plaintext status = %d body %s", rec.Code, body(rec))
	}
	row, err = queries.GetMcpServer(t.Context(), id)
	if err != nil || row.AllowPlaintext != 0 || row.AllowPrivateNetwork != 1 {
		t.Fatalf("row after clearing plaintext = %+v err %v", row, err)
	}

	// A destination change alone drops both approvals — the new endpoint
	// was never approved. The dial then fails (no private approval), and
	// nothing is written.
	rec = do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id,
		`{"url":"`+strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)+`"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("unapproved destination status = %d body %s, want 400", rec.Code, body(rec))
	}
	row, err = queries.GetMcpServer(t.Context(), id)
	if err != nil || row.Url.String != srv.URL || row.AllowPrivateNetwork != 1 {
		t.Fatalf("rejected url change wrote the row: %+v err %v", row, err)
	}
}

// Delete removes the row, its cascading tools and agent opt-outs, and
// the sealed blob.
func TestDeleteCascadesEverything(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)
	id := createServer(t, sqlDB, "Test Helper", srv, "").Server.ID
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "research", Name: "Research", Icon: "globe"})
	if err := queries.AddAgentDisabledTool(t.Context(), db.AddAgentDisabledToolParams{
		AgentID: "research", ToolID: mcp.CatalogID(id, "echo"),
	}); err != nil {
		t.Fatalf("opt out: %v", err)
	}

	rec := do(t, sqlDB, http.MethodDelete, "/mcp/servers/"+id, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d body %s", rec.Code, body(rec))
	}
	if _, err := queries.GetMcpServer(t.Context(), id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("row survived delete: %v", err)
	}
	if _, err := queries.GetTool(t.Context(), mcp.CatalogID(id, "echo")); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("tool survived delete: %v", err)
	}
	rows, err := queries.ListAgentTools(t.Context(), "research")
	if err != nil {
		t.Fatalf("list agent tools: %v", err)
	}
	for _, at := range rows {
		if at.ID == mcp.CatalogID(id, "echo") {
			t.Fatal("tool survived server delete")
		}
	}
	if _, _, err := newTestStore(t, sqlDB).Get(t.Context(), vault.NameRuntime, mcpserver.EntryName(id)); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("sealed blob survived delete: %v", err)
	}
}

// A failed row delete is a 500, never the empty 200 a bare error
// return leaves on the wire.
func TestDeleteAnswersARowDeleteFault(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := createServer(t, sqlDB, "Kept", mcptest.Start(t), "")
	mustExec(t, sqlDB, `CREATE TRIGGER fail_delete BEFORE DELETE ON mcp_servers
		BEGIN SELECT RAISE(ABORT, 'row delete down'); END;`)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)

	rec, err := doErr(t, sqlDB, manager, http.MethodDelete, "/mcp/servers/"+created.Server.ID, "")
	if rec.Code != http.StatusInternalServerError || body(rec) != `{"message":"Internal server error"}` {
		t.Fatalf("delete = %d %s, want 500 with the contract body", rec.Code, body(rec))
	}
	if err == nil || !strings.Contains(err.Error(), "row delete down") {
		t.Fatalf("handler error = %v, want the store fault for the log", err)
	}
	if row, err := db.New(sqlDB).GetMcpServer(t.Context(), created.Server.ID); err != nil || row.ID != created.Server.ID {
		t.Fatalf("row after the refused delete = %+v, %v", row, err)
	}
}

// The delete commits; a revoke record that cannot be written degrades
// the trail to a logged error, never the answer.
func TestDeleteReturnsAFailedRevokeRecord(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := createServer(t, sqlDB, "Audited", mcptest.Start(t), "")
	mustExec(t, sqlDB, `CREATE TRIGGER fail_audit BEFORE INSERT ON tool_audit_events
		BEGIN SELECT RAISE(ABORT, 'audit down'); END;`)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)

	rec, err := doErr(t, sqlDB, manager, http.MethodDelete, "/mcp/servers/"+created.Server.ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s, want 200", rec.Code, body(rec))
	}
	if err == nil || !strings.Contains(err.Error(), "audit down") {
		t.Fatalf("handler error = %v, want the audit fault for the log", err)
	}
	if _, err := db.New(sqlDB).GetMcpServer(t.Context(), created.Server.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("row after delete: %v, want gone", err)
	}
}

// An install undone after its approval records reports a revoke record
// it could not write.
func TestRollbackInstallReportsAFailedRevokeRecord(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := createServer(t, sqlDB, "Rolled", mcptest.Start(t), "")
	mustExec(t, sqlDB, `CREATE TRIGGER fail_audit BEFORE INSERT ON tool_audit_events
		BEGIN SELECT RAISE(ABORT, 'audit down'); END;`)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)

	err := rollbackInstall(t.Context(), db.New(sqlDB), newTestStore(t, sqlDB), manager, created.Server.ID)
	if err == nil || !strings.Contains(err.Error(), "audit down") {
		t.Fatalf("rollback error = %v, want the failed revoke record", err)
	}
	if _, err := db.New(sqlDB).GetMcpServer(t.Context(), created.Server.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("row after rollback: %v, want gone", err)
	}
}

// The removal snapshot decides which in-flight calls a publish
// cancels; a listing that cannot be read stops the request instead
// of publishing with nothing to cancel.
func TestRefreshAnswersAToolListingFault(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := createServer(t, sqlDB, "Listed", mcptest.Start(t), "")
	for _, table := range []string{"agent_disabled_tools", "tools"} {
		mustExec(t, sqlDB, `DROP TABLE `+table)
	}
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)

	rec, err := doErr(t, sqlDB, manager, http.MethodPost, "/mcp/servers/"+created.Server.ID+"/refresh", "")
	if rec.Code != http.StatusInternalServerError || body(rec) != `{"message":"Internal server error"}` {
		t.Fatalf("refresh = %d %s, want 500 with the contract body", rec.Code, body(rec))
	}
	if err == nil || !strings.Contains(err.Error(), "list tools") {
		t.Fatalf("handler error = %v, want the listing fault for the log", err)
	}
}

func TestEditAnswersAToolListingFault(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	created := createServerWith(t, sqlDB, manager, "Listed Edit", mcptest.Start(t))
	for _, table := range []string{"agent_disabled_tools", "tools"} {
		mustExec(t, sqlDB, `DROP TABLE `+table)
	}

	rec, err := doErr(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+created.Server.ID, `{"headers":{"X-Trace":"abc"}}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("edit = %d %s, want 500", rec.Code, body(rec))
	}
	if err == nil || !strings.Contains(err.Error(), "list tools") {
		t.Fatalf("handler error = %v, want the listing fault for the log", err)
	}
}

// Refresh re-discovers a healthy server; a dead one answers 502 and
// records the cause in its diagnostics.
func TestRefreshHealthyAndDead(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)
	id := createServer(t, sqlDB, "Test Helper", srv, "").Server.ID

	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d body %s", rec.Code, body(rec))
	}
	var out apitypes.McpServerWithToolsResponse
	if err := json.Unmarshal([]byte(body(rec)), &out); err != nil {
		t.Fatalf("decode refresh body: %v", err)
	}
	if len(out.Tools) == 0 || out.Server.LastError != nil {
		t.Fatalf("refresh tools = %+v lastError = %v", out.Tools, out.Server.LastError)
	}

	// Break the row behind the API's back: refresh must report, not
	// crash, and the row must say why it is inert.
	if err := queries.UpdateMcpServer(context.Background(), db.UpdateMcpServerParams{
		Transport: "http", Args: "[]", EnvKeys: "[]",
		Name:                "Test Helper",
		ToolPrefix:          "Test_Helper",
		Url:                 sql.NullString{String: "http://127.0.0.1:1/mcp", Valid: true},
		HeaderKeys:          "[]",
		TimeoutMs:           sql.NullInt64{Int64: 300, Valid: true},
		AllowPrivateNetwork: 1, ID: id,
	}); err != nil {
		t.Fatalf("break row: %v", err)
	}
	rec = do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
	if rec.Code != http.StatusBadGateway || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("dead refresh status = %d body %s, want 502", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || !row.LastError.Valid {
		t.Fatalf("dead refresh left no diagnostics: %+v err %v", row, err)
	}
}

// Refresh additions require a global enable, not a new agent choice:
// existing global switches, server authority and agent state survive.
func TestRefreshAddsToolsGloballyDisabled(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	ctx := t.Context()
	original := mcptest.Start(t, mcptest.WithToolNames("off"))
	id := createServer(t, sqlDB, "Test Helper", original, "").Server.ID
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	if _, err := queries.ToggleToolEnabled(ctx, db.ToggleToolEnabledParams{
		ID: id + ":off", Enabled: 0,
	}); err != nil {
		t.Fatalf("disable existing tool: %v", err)
	}
	if _, err := queries.SetAgentMcpEnabled(ctx, db.SetAgentMcpEnabledParams{
		AgentID: "research", ServerID: id, Enabled: 1,
	}); err != nil {
		t.Fatalf("enable agent server gate: %v", err)
	}
	if err := queries.AddAgentDisabledTool(ctx, db.AddAgentDisabledToolParams{
		AgentID: "research", ToolID: id + ":echo",
	}); err != nil {
		t.Fatalf("opt agent out of echo: %v", err)
	}

	// The next discovery reports one additional tool.
	grown := mcptest.Start(t, mcptest.WithToolNames("off", "fresh"))
	if _, err := sqlDB.ExecContext(ctx, "UPDATE mcp_servers SET url = ? WHERE id = ?",
		grown.URL, id); err != nil {
		t.Fatalf("repoint fixture: %v", err)
	}
	before, err := queries.GetMcpServer(ctx, id)
	if err != nil {
		t.Fatalf("read server before refresh: %v", err)
	}
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d body %s", rec.Code, body(rec))
	}
	for toolID, enabled := range map[string]int64{
		id + ":echo": 1, id + ":off": 0, id + ":fresh": 0,
	} {
		row, err := queries.GetTool(ctx, toolID)
		if err != nil || row.Enabled != enabled {
			t.Fatalf("%q enabled = %d err %v, want %d", toolID, row.Enabled, err, enabled)
		}
	}
	after, err := queries.GetMcpServer(ctx, id)
	if err != nil {
		t.Fatalf("read server after refresh: %v", err)
	}
	if after.Enabled != before.Enabled || after.AllowPrivateNetwork != before.AllowPrivateNetwork ||
		after.AllowPlaintext != before.AllowPlaintext || after.ProcessAck != before.ProcessAck {
		t.Fatal("refresh changed the server switch or authority approvals")
	}
	gates, err := queries.ListAgentMcps(ctx, "research")
	if err != nil || len(gates) != 1 || gates[0].ServerID != id || gates[0].Enabled != 1 {
		t.Fatalf("agent server gates = %+v err %v, want the existing enabled gate", gates, err)
	}
	rows, err := queries.ListAgentTools(ctx, "research")
	if err != nil {
		t.Fatalf("read agent tool choices: %v", err)
	}
	for _, row := range rows {
		if row.LocallyDisabled != (row.ID == id+":echo") {
			t.Fatalf("agent opt-out for %q changed: %v", row.ID, row.LocallyDisabled)
		}
	}
	var optOuts int
	if err := sqlDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM agent_disabled_tools").Scan(&optOuts); err != nil || optOuts != 1 {
		t.Fatalf("agent opt-outs = %d err %v, want the single existing opt-out", optOuts, err)
	}
	// Enabling the new tool globally is sufficient for the already-on
	// server gate; refresh must not manufacture a per-agent opt-out.
	if _, err := queries.ToggleToolEnabled(ctx, db.ToggleToolEnabledParams{
		ID: id + ":fresh", Enabled: 1,
	}); err != nil {
		t.Fatalf("enable new tool globally: %v", err)
	}
	effective, err := queries.ResolveAgentToolsDetailed(ctx, "research")
	if err != nil {
		t.Fatalf("resolve agent tools: %v", err)
	}
	for _, row := range effective {
		if row.ID == id+":fresh" {
			return
		}
	}
	t.Fatal("globally enabled new tool did not inherit the existing server gate")
}

// Viewing a definition clears the changed flag — and nothing else: the
// flag appears on refresh after a remote definition change, the
// reviewed baseline follows the stored definition on view, an unknown
// tool or server answers 404, and no switch or agent row moves.
func TestToolDefinitionViewedClearsFlag(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	ctx := t.Context()
	srv := mcptest.Start(t)
	id := createServer(t, sqlDB, "Test Helper", srv, "").Server.ID

	baseline, err := queries.GetTool(ctx, id+":echo")
	if err != nil {
		t.Fatalf("read baseline tool: %v", err)
	}
	if baseline.DefinitionDigest == "" || baseline.DefinitionDigest != baseline.ReviewedDigest {
		t.Fatalf("install digests = (%q, %q), want equal non-empty baseline",
			baseline.DefinitionDigest, baseline.ReviewedDigest)
	}

	// The endpoint advertises a changed definition; the next refresh
	// publishes it.
	srv.SetEcho("Echoes its input text, loudly.", "")
	if rec := do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/refresh", ""); rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d body %s", rec.Code, body(rec))
	}
	changed, err := queries.GetTool(ctx, id+":echo")
	if err != nil {
		t.Fatalf("read changed tool: %v", err)
	}
	if changed.DefinitionDigest == changed.ReviewedDigest {
		t.Fatal("changed definition left the review baseline equal")
	}

	// A review under another server's path is fenced out by the write
	// itself: 404, and the changed flag still stands.
	other := createServer(t, sqlDB, "Other Helper", mcptest.Start(t), "")
	if rec := do(t, sqlDB, http.MethodPost, "/mcp/servers/"+other.Server.ID+"/tools/"+id+":echo/definition/viewed", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("mismatched server status = %d, want 404", rec.Code)
	}
	if fenced, err := queries.GetTool(ctx, id+":echo"); err != nil || fenced.ReviewedDigest != changed.ReviewedDigest {
		t.Fatalf("a review under another server moved the baseline: %+v, %v", fenced.ReviewedDigest, err)
	}

	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/tools/"+id+":echo/definition/viewed", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("viewed status = %d body %s, want 204", rec.Code, body(rec))
	}
	viewed, err := queries.GetTool(ctx, id+":echo")
	if err != nil {
		t.Fatalf("read viewed tool: %v", err)
	}
	if viewed.DefinitionDigest != viewed.ReviewedDigest {
		t.Fatal("viewing did not clear the changed flag")
	}
	if viewed.Enabled != changed.Enabled {
		t.Fatal("viewing moved the global switch")
	}

	// Unknown tool and unknown server both answer 404.
	if rec := do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/tools/"+id+":ghost/definition/viewed", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown tool status = %d, want 404", rec.Code)
	}
	if rec := do(t, sqlDB, http.MethodPost, "/mcp/servers/other/tools/"+id+":echo/definition/viewed", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown server status = %d, want 404", rec.Code)
	}
}

// createServerWith installs one fixture through a caller-supplied
// manager, so the adopted client is observable afterwards.
func createServerWith(t *testing.T, sqlDB *sql.DB, manager *mcp.Manager, name string, srv *mcptest.Server) apitypes.McpServerWithToolsResponse {
	t.Helper()
	rec := doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers", createBody(name, srv.URL, ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d (body %s)", rec.Code, body(rec))
	}
	var out apitypes.McpServerWithToolsResponse
	if err := json.Unmarshal([]byte(body(rec)), &out); err != nil {
		t.Fatalf("decode create body: %v", err)
	}
	return out
}

// The global switch is a pure state flip: no verify, no config write,
// and disabling tears the live client down (the row's tools stay
// listed but inert). Re-enabling reconnects best-effort.
func TestPatchEnabledTogglesAndClosesClient(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)

	created := createServerWith(t, sqlDB, manager, "Toggle Helper", srv)
	id := created.Server.ID
	if _, ok := manager.Get(id); !ok {
		t.Fatalf("create did not adopt a client for %q", id)
	}

	rec := doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id, `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status = %d: %s", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || row.Enabled != 0 {
		t.Fatalf("row after disable: enabled=%d err=%v", row.Enabled, err)
	}
	if _, ok := manager.Get(id); ok {
		t.Fatal("disabled server kept a live client")
	}
	var count int64
	if count, err = queries.CountMcpServerTools(t.Context(), sql.NullString{String: id, Valid: true}); err != nil || count == 0 {
		t.Fatalf("disable pruned the catalog: count=%d err=%v", count, err)
	}

	rec = doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id, `{"enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable status = %d: %s", rec.Code, body(rec))
	}
	row, err = queries.GetMcpServer(t.Context(), id)
	if err != nil || row.Enabled != 1 {
		t.Fatalf("row after enable: enabled=%d err=%v", row.Enabled, err)
	}
	if _, ok := manager.Get(id); !ok {
		t.Fatal("enable did not reconnect a client")
	}
}

// A stored URL that predates today's validator (credential userinfo)
// must not block its own restriction: a pure disable persists with no
// dial and no 400 from the stored shape.
func TestPatchDisableSurvivesLegacyStoredURL(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)

	id := testdb.SeedMcpServer(t, sqlDB, "legacy", "https://user:pass@example.test/mcp")

	rec := doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id, `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status = %d: %s", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || row.Enabled != 0 {
		t.Fatalf("row after disable: enabled=%d err=%v", row.Enabled, err)
	}
}

// A disable bundled with a URL move is not withdrawal-only: the new
// endpoint must verify like any other connection edit, and a failed
// check persists neither the URL nor the disable.
func TestDisableWithURLMoveVerifies(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)

	created := createServerWith(t, sqlDB, manager, "Move Helper", srv)
	id := created.Server.ID
	before, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read row: %v", err)
	}

	rec := doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id,
		`{"enabled":false,"url":"http://127.0.0.1:9/mcp"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("disable+move status = %d body %s, want 400 connection check", rec.Code, body(rec))
	}
	after, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("reread row: %v", err)
	}
	if after.Url != before.Url {
		t.Fatalf("failed patch persisted url %+v, want %+v", after.Url, before.Url)
	}
	if after.Enabled != before.Enabled {
		t.Fatalf("failed patch flipped enabled to %d", after.Enabled)
	}
}

// Creation is an activation: the install commits with its server_enabled
// record, atomically.
func TestCreateRecordsServerEnabled(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)

	rec := doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers",
		createBody("Enabled Helper", srv.URL, ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body %s", rec.Code, body(rec))
	}
	var enabled int
	if err := sqlDB.QueryRow(
		`SELECT COUNT(*) FROM tool_audit_events WHERE server_id = ? AND reason_code = 'server_enabled'`,
		createdID(t, rec)).Scan(&enabled); err != nil || enabled != 1 {
		t.Fatalf("server_enabled records = %d err %v, want 1", enabled, err)
	}
}

// A pure switch patch must not dial: the stored config is untouched and
// the request answers immediately even when the stored endpoint is dead.
func TestPureEnabledPatchSkipsVerify(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)
	created := createServer(t, sqlDB, "Pure Toggle", srv, "")
	id := created.Server.ID

	manager := mcp.NewManager() // fresh: nothing cached, nothing to close
	t.Cleanup(manager.CloseAll)

	start := time.Now()
	rec := doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id, `{"enabled":false}`)
	elapsed := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, body(rec))
	}
	if elapsed > 2*time.Second {
		t.Fatalf("pure switch took %v: it verified the connection", elapsed)
	}
	if _, ok := manager.Get(id); ok {
		t.Fatal("pure switch dialed a client")
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || row.Enabled != 0 {
		t.Fatalf("row after switch: enabled=%d err=%v", row.Enabled, err)
	}
}

// TestPatchFailedVerifyAnswersInTime: an endpoint that never answers must
// fail the patch inside the verify budget, not the configured timeout,
// and write nothing.
func TestPatchFailedVerifyAnswersInTime(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	created := createServer(t, sqlDB, "Fast Fail", srv, "")

	slow := mcptest.Start(t, mcptest.WithDelay(20*time.Second))
	start := time.Now()
	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+created.Server.ID,
		`{"url":"`+slow.URL+`"}`)
	elapsed := time.Since(start)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("status = %d body %s, want 400 connection-check failure", rec.Code, body(rec))
	}
	if elapsed > mcp.VerifyTimeout+2*time.Second {
		t.Fatalf("failure answered after %v, want <= %v", elapsed, mcp.VerifyTimeout)
	}
	row, err := db.New(sqlDB).GetMcpServer(t.Context(), created.Server.ID)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if row.Url.String != srv.URL {
		t.Fatalf("failed patch rewrote the stored url: %q", row.Url.String)
	}
}

// A catalog-write failure after the verified dial rolls the whole install
// back: no row, no sealed blob, no cached client, no catalog tools —
// and the name is free for a clean retry.
func TestCreateRollsBackWhenDiscoveryFails(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	// Verification's listing is published as-is, so the failure has
	// to come from the catalog write itself.
	srv := mcptest.Start(t)
	if _, err := sqlDB.Exec(`CREATE TRIGGER fail_tool_insert BEFORE INSERT ON tools
		BEGIN SELECT RAISE(ABORT, 'catalog down'); END;`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}

	rec := doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers", createBody("Flaky", srv.URL, ""))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d body %s, want 500", rec.Code, body(rec))
	}
	if servers, err := queries.ListMcpServers(t.Context()); err != nil || len(servers) != 0 {
		t.Fatalf("rollback left %d rows (err %v)", len(servers), err)
	}
	if blobs := sealedServerBlobs(t, sqlDB); len(blobs) != 0 {
		t.Fatalf("rollback left sealed secrets: %v", blobs)
	}
	if n := countTools(t, sqlDB); n != 0 {
		t.Fatalf("rollback left %d tools", n)
	}
	if _, err := sqlDB.Exec(`DROP TRIGGER fail_tool_insert;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	// The failed install left no trace: the same name installs cleanly.
	createServer(t, sqlDB, "Flaky", mcptest.Start(t), "")
}

// Concurrent installs of the same name: one wins, the other reads 409
// (the name check or the insert's constraint) — never a 500.
func TestCreateDuplicateNameRace(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store := newTestStore(t, sqlDB)
	logger := zerolog.Nop()
	srv := mcptest.Start(t)

	const attempts = 3
	for round := range attempts {
		name := fmt.Sprintf("Race%d", round)
		req := createBody(name, srv.URL, "")
		managers := [2]*mcp.Manager{mcp.NewManager(), mcp.NewManager()}
		for _, manager := range managers {
			t.Cleanup(manager.CloseAll)
		}
		codes := make(chan int, 2)
		var wg sync.WaitGroup
		for i := range managers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				mux := http.NewServeMux()
				mux.Handle("POST /mcp/servers", api.Log(logger, Create(managers[i], newTestSupervisor(t), sqlDB, queries, store, stubCatalog{err: errNoCatalogStub}, zerolog.Nop())))
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp/servers", strings.NewReader(req)))
				codes <- rec.Code
			}()
		}
		wg.Wait()
		close(codes)
		got := map[int]int{}
		for code := range codes {
			got[code]++
		}
		if got[http.StatusInternalServerError] != 0 {
			t.Fatalf("round %d: concurrent create answered 500 (%v)", round, got)
		}
		if got[http.StatusCreated] != 1 || got[http.StatusConflict] != 1 {
			t.Fatalf("round %d: codes = %v, want one 201 and one 409", round, got)
		}
	}
}

// mustExec applies one DDL statement; tests use triggers to fail a
// specific table's writes while the rest of the database stays healthy.
func mustExec(t *testing.T, sqlDB *sql.DB, statement string) {
	t.Helper()
	if _, err := sqlDB.Exec(statement); err != nil {
		t.Fatalf("exec %q: %v", statement, err)
	}
}

// unsealedHeaders reads the runtime blob's headers — the values the next
// dial would use.
func unsealedHeaders(t *testing.T, sqlDB *sql.DB, serverID string) map[string]string {
	t.Helper()
	raw, _, err := newTestStore(t, sqlDB).Get(t.Context(), vault.NameRuntime, mcpserver.EntryName(serverID))
	if err != nil {
		t.Fatalf("unseal %q: %v", serverID, err)
	}
	var secrets mcpserver.Secrets
	if err := json.Unmarshal(raw, &secrets); err != nil {
		t.Fatalf("decode secrets %q: %v", serverID, err)
	}
	return secrets.Headers
}

// A seal failure after the row insert must not orphan the install: the
// row would block the name while the vault holds nothing it promises.
// Nothing is left behind and a clean retry installs.
func TestCreateSealFailureLeavesNothing(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)

	mustExec(t, sqlDB, `CREATE TRIGGER fail_vault_write BEFORE INSERT ON vault_entries BEGIN SELECT RAISE(ABORT, 'vault down'); END;`)
	rec := doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers",
		createBody("Flaky", srv.URL, `,"headers":{"Authorization":"Bearer canary-value-xyz"}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d body %s, want 500", rec.Code, body(rec))
	}
	if servers, err := queries.ListMcpServers(t.Context()); err != nil || len(servers) != 0 {
		t.Fatalf("seal failure left %d rows (err %v)", len(servers), err)
	}
	if blobs := sealedServerBlobs(t, sqlDB); len(blobs) != 0 {
		t.Fatalf("seal failure left sealed secrets: %v", blobs)
	}
	if n := countTools(t, sqlDB); n != 0 {
		t.Fatalf("seal failure left %d tools", n)
	}
	// The failed install left no trace: the same name installs cleanly.
	mustExec(t, sqlDB, `DROP TRIGGER fail_vault_write;`)
	createServer(t, sqlDB, "Flaky", srv, "")
}

// A seal failure during a secrets-replacing patch writes nothing: the
// row keeps its stored config and the blob keeps the stored values —
// key-name columns never promise values the vault lacks.
func TestUpdateSealFailureKeepsStoredState(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)
	id := createServer(t, sqlDB, "Seal Fail", srv, `,"headers":{"Authorization":"Bearer canary-value-xyz"}`).Server.ID

	mustExec(t, sqlDB, `CREATE TRIGGER fail_vault_write BEFORE INSERT ON vault_entries BEGIN SELECT RAISE(ABORT, 'vault down'); END;`)
	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"headers":{"X-Other":"rotated"}}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d body %s, want 500", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	if row.HeaderKeys != `["Authorization"]` {
		t.Fatalf("row header keys = %s, want the stored key names untouched", row.HeaderKeys)
	}
	if headers := unsealedHeaders(t, sqlDB, id); headers["Authorization"] != "Bearer canary-value-xyz" || headers["X-Other"] != "" {
		t.Fatalf("sealed headers = %v, want the stored values untouched", headers)
	}
}

// A row-write failure after a successful re-seal restores the previously
// sealed values: row and blob move together or not at all.
func TestUpdateRowFailureRestoresSealedSecrets(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)
	id := createServer(t, sqlDB, "Row Fail", srv, `,"headers":{"Authorization":"Bearer canary-value-xyz"}`).Server.ID

	mustExec(t, sqlDB, `CREATE TRIGGER fail_row_write BEFORE UPDATE ON mcp_servers BEGIN SELECT RAISE(ABORT, 'db down'); END;`)
	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"headers":{"X-Other":"rotated"}}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d body %s, want 500", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	if row.HeaderKeys != `["Authorization"]` {
		t.Fatalf("row header keys = %s, want the stored key names", row.HeaderKeys)
	}
	if headers := unsealedHeaders(t, sqlDB, id); headers["Authorization"] != "Bearer canary-value-xyz" || headers["X-Other"] != "" {
		t.Fatalf("sealed headers = %v, want the stored values restored", headers)
	}
}

// The review write carries the server fence itself: called with a
// tool of another server it affects no row, whatever the handler
// read beforehand.
func TestToolReviewWriteIsFencedOnTheServer(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := createServer(t, sqlDB, "Owner", mcptest.Start(t), "")
	other := createServer(t, sqlDB, "Other", mcptest.Start(t), "")
	queries := db.New(sqlDB)

	rows, err := queries.SetToolReviewedDigest(t.Context(), db.SetToolReviewedDigestParams{
		ID: other.Server.ID + ":echo", ServerID: sql.NullString{String: created.Server.ID, Valid: true},
	})
	if err != nil || rows != 0 {
		t.Fatalf("mismatched review = rows %d, err %v; want no row", rows, err)
	}
	rows, err = queries.SetToolReviewedDigest(t.Context(), db.SetToolReviewedDigestParams{
		ID: other.Server.ID + ":echo", ServerID: sql.NullString{String: other.Server.ID, Valid: true},
	})
	if err != nil || rows != 1 {
		t.Fatalf("own review = rows %d, err %v; want one row", rows, err)
	}
}

// The definition endpoint returns the stored, sanitized definition for
// inspection, and nothing across server bounds.
func TestToolDefinitionEndpoint(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	defs := createServer(t, sqlDB, "Defs", srv, "")

	rec := do(t, sqlDB, http.MethodGet, "/mcp/servers/"+defs.Server.ID+"/tools/"+defs.Server.ID+":echo/definition", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body %s", rec.Code, body(rec))
	}
	var out apitypes.McpToolDefinitionResponse
	if err := json.Unmarshal([]byte(body(rec)), &out); err != nil {
		t.Fatalf("decode definition: %v", err)
	}
	if !strings.Contains(out.DefinitionJSON, `"echo"`) || !strings.Contains(out.DefinitionJSON, `"inputSchema"`) {
		t.Fatalf("definition = %s, want the advertised tool", out.DefinitionJSON)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(out.DefinitionJSON), &decoded); err != nil {
		t.Fatalf("definition is not a JSON object: %v", err)
	}
	// The response is the stored definition only: connection facts
	// live in the server config, not here.

	// The definition must not leak the sealed credential.
	const credential = "canary-definition-value"
	withCreds := createServer(t, sqlDB, "Creds", mcptest.Start(t),
		`,"headers":{"Authorization":"Bearer `+credential+`"}`)
	rec = do(t, sqlDB, http.MethodGet,
		"/mcp/servers/"+withCreds.Server.ID+"/tools/"+withCreds.Server.ID+":echo/definition", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("credentialed definition status = %d body %s", rec.Code, body(rec))
	}
	if strings.Contains(body(rec), credential) {
		t.Fatalf("definition response leaked the credential: %s", body(rec))
	}

	// A tool from another server is a 404, never a cross-server read.
	other := createServer(t, sqlDB, "Other", mcptest.Start(t), "")
	if rec := do(t, sqlDB, http.MethodGet,
		"/mcp/servers/"+defs.Server.ID+"/tools/"+other.Server.ID+":echo/definition", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-server definition = %d, want 404", rec.Code)
	}
	if rec := do(t, sqlDB, http.MethodGet, "/mcp/servers/ghost/tools/x/definition", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown server definition = %d, want 404", rec.Code)
	}
}

// Credential-bearing plaintext to a public destination is denied before
// any write — by the dial policy, not by a UI-only rule.
func TestCreateRejectsPublicPlaintextCredentials(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)

	// A literal public address: the class check runs before connecting,
	// so no network is involved.
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", `{
		"name": "Public Plain",
		"url": "http://93.184.216.34/mcp",
		"headers": {"Authorization": "Bearer canary"},
		"allowPrivateNetwork": true,
		"allowPlaintext": true
	}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("status = %d body %s, want the connection-check 400", rec.Code, body(rec))
	}
	if !strings.Contains(body(rec), "insecure transport denied") {
		t.Fatalf("body %s does not name the plaintext-credential denial", body(rec))
	}
	if servers, err := queries.ListMcpServers(t.Context()); err != nil || len(servers) != 0 {
		t.Fatalf("denied create wrote %d rows (err %v)", len(servers), err)
	}
}

// A link-local / metadata destination is denied even with the private
// exception.
func TestCreateRejectsMetadataDestination(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", `{
		"name": "Metadata",
		"url": "http://169.254.169.254/mcp",
		"allowPrivateNetwork": true,
		"timeoutMs": 300
	}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "link-local") {
		t.Fatalf("status = %d body %s, want the link-local denial", rec.Code, body(rec))
	}
}

// A loopback endpoint without its destination approval fails verification:
// the policy is enforced before anything is written.
func TestCreateRejectsUnapprovedDestination(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)

	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers",
		`{"name":"No Approval","url":"`+srv.URL+`","timeoutMs":1000}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("status = %d body %s, want the connection-check 400", rec.Code, body(rec))
	}
	if !strings.Contains(body(rec), "non-public address") {
		t.Fatalf("body %s does not name the destination denial", body(rec))
	}
	if servers, err := queries.ListMcpServers(t.Context()); err != nil || len(servers) != 0 {
		t.Fatalf("denied create wrote %d rows (err %v)", len(servers), err)
	}

	// The same endpoint with its approval installs.
	createServer(t, sqlDB, "With Approval", srv, "")
}

// A refresh whose listing has one defective tool publishes the rest, stays
// active, and answers the skipped entry.
func TestRefreshPublishesPartialListing(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	good := mcptest.Start(t)
	id := createServer(t, sqlDB, "Paused Helper", good, "").Server.ID

	partial := mcptest.Start(t, mcptest.WithSchemaDepth(64))
	if err := queries.UpdateMcpServer(t.Context(), db.UpdateMcpServerParams{
		Transport: "http", Args: "[]", EnvKeys: "[]",
		Name:                "Paused Helper",
		ToolPrefix:          "Paused_Helper",
		Url:                 sql.NullString{String: partial.URL, Valid: true},
		HeaderKeys:          "[]",
		TimeoutMs:           sql.NullInt64{Int64: 5000, Valid: true},
		AllowPrivateNetwork: 1, AllowPlaintext: 1, ID: id,
	}); err != nil {
		t.Fatalf("repoint row: %v", err)
	}

	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d body %s, want 200", rec.Code, body(rec))
	}
	var out apitypes.McpServerWithToolsResponse
	if err := json.Unmarshal([]byte(body(rec)), &out); err != nil {
		t.Fatalf("decode refresh body: %v", err)
	}
	if out.Server.CatalogState != "active" || out.Server.SkippedToolCount != 1 ||
		len(out.Server.SkippedTools) != 1 ||
		out.Server.SkippedTools[0] != (apitypes.McpSkippedTool{
			Position: 1, Name: "deep", Message: "input schema nests deeper than 32 levels",
		}) {
		t.Fatalf("server = %+v skipped = %+v", out.Server, out.Server.SkippedTools)
	}
	if len(out.Tools) != 1 || out.Tools[0].Name != "echo" {
		t.Fatalf("refresh tools = %+v, want only echo", out.Tools)
	}
	if _, err := queries.GetTool(t.Context(), id+":deep"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a skipped tool got a row: %v", err)
	}
}

// A refresh whose listing rejects every tool answers 502, pauses the
// catalog, and keeps the previous tools listed.
func TestRefreshPausesWhenEveryToolIsRejected(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	good := mcptest.Start(t)
	id := createServer(t, sqlDB, "Paused Helper", good, "").Server.ID

	bomb := mcptest.Start(t)
	deep := strings.Repeat(`{"type":"array","items":`, 64) + `{"type":"string"}` + strings.Repeat("}", 64)
	bomb.SetEcho("", deep)
	if err := queries.UpdateMcpServer(t.Context(), db.UpdateMcpServerParams{
		Transport: "http", Args: "[]", EnvKeys: "[]",
		Name:                "Paused Helper",
		ToolPrefix:          "Paused_Helper",
		Url:                 sql.NullString{String: bomb.URL, Valid: true},
		HeaderKeys:          "[]",
		TimeoutMs:           sql.NullInt64{Int64: 5000, Valid: true},
		AllowPrivateNetwork: 1, AllowPlaintext: 1, ID: id,
	}); err != nil {
		t.Fatalf("repoint row: %v", err)
	}

	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("refresh status = %d body %s, want 502", rec.Code, body(rec))
	}
	if !strings.Contains(body(rec), mcp.CodeCatalogInvalidSchema) {
		t.Fatalf("body %s does not carry the catalog code", body(rec))
	}
	if !strings.Contains(body(rec), "every tool was rejected: echo: input schema nests deeper than 32 levels") {
		t.Fatalf("body %s does not name what it rejected", body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || row.CatalogState != "paused" {
		t.Fatalf("catalog state = %+v err %v, want paused", row.CatalogState, err)
	}
	if _, err := queries.GetTool(t.Context(), id+":echo"); err != nil {
		t.Fatalf("paused catalog lost its previous rows: %v", err)
	}

	// A healthy refresh unpauses.
	if err := queries.UpdateMcpServer(t.Context(), db.UpdateMcpServerParams{
		Transport: "http", Args: "[]", EnvKeys: "[]",
		Name:                "Paused Helper",
		ToolPrefix:          "Paused_Helper",
		Url:                 sql.NullString{String: good.URL, Valid: true},
		HeaderKeys:          "[]",
		TimeoutMs:           sql.NullInt64{Int64: 5000, Valid: true},
		AllowPrivateNetwork: 1, AllowPlaintext: 1, ID: id,
	}); err != nil {
		t.Fatalf("restore row: %v", err)
	}
	rec = do(t, sqlDB, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("recovery refresh = %d body %s, want 200", rec.Code, body(rec))
	}
	row, err = queries.GetMcpServer(t.Context(), id)
	if err != nil || row.CatalogState != "active" {
		t.Fatalf("catalog state after recovery = %q err %v", row.CatalogState, err)
	}
}

// A listing with one defective tool installs the rest and says on the
// row what it skipped.
func TestCreatePublishesPartialListing(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	created := createServer(t, sqlDB, "Partial Helper", mcptest.Start(t, mcptest.WithSchemaDepth(64)), "")
	if created.Server.SkippedToolCount != 1 {
		t.Fatalf("skippedToolCount = %d, want 1", created.Server.SkippedToolCount)
	}
	if len(created.Server.SkippedTools) != 1 ||
		created.Server.SkippedTools[0] != (apitypes.McpSkippedTool{Position: 1, Name: "deep", Message: "input schema nests deeper than 32 levels"}) {
		t.Fatalf("skippedTools = %+v", created.Server.SkippedTools)
	}
	if len(created.Tools) != 1 || created.Tools[0].ID != mcp.CatalogID(created.Server.ID, "echo") {
		t.Fatalf("tools = %+v, want only echo", created.Tools)
	}
}

// An install whose every tool is rejected refuses the save and writes
// nothing.
func TestCreateRefusesWhenEveryToolIsRejected(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	all := mcptest.Start(t)
	deep := strings.Repeat(`{"type":"array","items":`, 64) + `{"type":"string"}` + strings.Repeat("}", 64)
	all.SetEcho("", deep)
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", createBody("All Bad", all.URL, ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body %s, want 400", rec.Code, body(rec))
	}
	if want := "Connection check failed: catalog_invalid_schema: every tool was rejected: echo: input schema nests deeper than 32 levels"; !strings.Contains(body(rec), want) {
		t.Fatalf("body %s does not carry %q", body(rec), want)
	}
	if n := countTools(t, sqlDB); n != 0 {
		t.Fatalf("refused install wrote %d tool rows", n)
	}
	if servers, err := queries.ListMcpServers(t.Context()); err != nil || len(servers) != 0 {
		t.Fatalf("refused install wrote %d servers (err %v)", len(servers), err)
	}
}

// A skipped tool whose name holds a credential never echoes it, neither
// in the answer nor in the stored row.
func TestSkippedNameNeverCarriesACredential(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	const secret = "canary-api-token"
	srv := mcptest.Start(t, mcptest.WithToolNames("leak_"+secret))
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", createBody("Leak Helper", srv.URL, `,"headers":{"Authorization":"Bearer `+secret+`"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d body %s, want 201", rec.Code, body(rec))
	}
	if strings.Contains(body(rec), secret) {
		t.Fatalf("answer leaked the credential: %s", body(rec))
	}
	id := createdID(t, rec)
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	want := `{"total":1,"tools":[{"position":2,"name":"","message":"its name contains a credential, so the name is not shown"}]}`
	if row.SkippedTools != want {
		t.Fatalf("skipped_tools = %s, want %s", row.SkippedTools, want)
	}
}

// A row that never published carries the column default and still renders
// with count 0 and no skippedTools field.
func TestGetServerRendersARowThatNeverPublished(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	id := testdb.SeedMcpServer(t, sqlDB, "Unpublished", srv.URL)
	rec := do(t, sqlDB, http.MethodGet, "/mcp/servers/"+id, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body %s, want 200", rec.Code, body(rec))
	}
	var out apitypes.GetMcpServerResponse
	if err := json.Unmarshal([]byte(body(rec)), &out); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if out.Server.SkippedToolCount != 0 || out.Server.SkippedTools != nil {
		t.Fatalf("skipped = %d %+v, want 0 and none", out.Server.SkippedToolCount, out.Server.SkippedTools)
	}
	if strings.Contains(body(rec), "skippedTools") {
		t.Fatalf("body %s carries skippedTools on an empty row", body(rec))
	}
}

// A listing the former size caps rejected installs. One definition
// over 64 KiB, a schema over 8,192 nodes and a string over 16 KiB each
// pass the install check, publish their row and leave the catalog
// active. Depth is the only schema bound left (the tests above).
func TestOversizedDefinitionsInstall(t *testing.T) {
	// 4,096 string properties: the root, its type and properties
	// objects, then two nodes per property — 8,195 nodes.
	properties := make([]string, 4096)
	for i := range properties {
		properties[i] = fmt.Sprintf(`"p%d":{"type":"string"}`, i)
	}
	wide := `{"type":"object","properties":{` + strings.Join(properties, ",") + `}}`
	long := `{"type":"object","properties":{"text":{"type":"string","description":"` +
		strings.Repeat("d", (16<<10)+1) + `"}}}`

	cases := []struct {
		name          string
		opts          []mcptest.Option
		minDefinition int
	}{
		{"definition over 64 KiB",
			[]mcptest.Option{mcptest.WithEchoDescription(strings.Repeat("d", 70<<10))}, (64 << 10) + 1},
		{"schema over 8,192 nodes",
			[]mcptest.Option{mcptest.WithEchoSchema(wide)}, 0},
		{"schema string over 16 KiB",
			[]mcptest.Option{mcptest.WithEchoSchema(long)}, (16 << 10) + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB := testdb.Open(t, true)
			srv := mcptest.Start(t, tc.opts...)
			created := createServer(t, sqlDB, "Big Helper", srv, "")
			server := created.Server
			if server.CatalogState != mcpserver.CatalogActive || server.LastError != nil {
				t.Fatalf("catalog state = %q, last error %v; want active and none",
					server.CatalogState, server.LastError)
			}
			if server.ToolCount != 1 || len(created.Tools) != 1 {
				t.Fatalf("tool count = %d with %d tools listed; want echo alone",
					server.ToolCount, len(created.Tools))
			}
			row, err := db.New(sqlDB).GetTool(t.Context(), server.ID+":echo")
			if err != nil {
				t.Fatalf("read the stored tool: %v", err)
			}
			if len(row.DefinitionJson) < tc.minDefinition {
				t.Fatalf("stored definition is %d bytes, want at least %d",
					len(row.DefinitionJson), tc.minDefinition)
			}
		})
	}
}

// One listing per install — verification's listing is published, not
// repeated.
func TestCreateVerifiesWithSingleListing(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)

	createServer(t, sqlDB, "One Listing", srv, "")
	if got := srv.Lists(); got != 1 {
		t.Fatalf("tools/list requests = %d, want 1", got)
	}
}

// The whole check shares one 10-second budget across every listing
// page, so a slow server answers the request instead of hanging it.
func TestVerifyListingBudgetCapped(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t,
		mcptest.WithPageSize(1),
		mcptest.WithToolCount(2),
		mcptest.WithListPageDelay(6*time.Second))

	start := time.Now()
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", createBody("Slow Pages", srv.URL, ""))
	elapsed := time.Since(start)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("status = %d body %s, want 400 connection-check failure", rec.Code, body(rec))
	}
	if elapsed > mcp.VerifyTimeout+5*time.Second {
		t.Fatalf("slow listing answered after %v, want <= %v", elapsed, mcp.VerifyTimeout)
	}
	if servers, err := db.New(sqlDB).ListMcpServers(t.Context()); err != nil || len(servers) != 0 {
		t.Fatalf("failed verify wrote %d rows (err %v)", len(servers), err)
	}
}

// The approval record precedes the credential transmission that
// verification implies — an unauditable install never dials.
func TestCreateAuditsBeforeCredentialTransmission(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	if _, err := sqlDB.Exec(`CREATE TRIGGER fail_audit BEFORE INSERT ON tool_audit_events
		BEGIN SELECT RAISE(ABORT, 'audit down'); END;`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}

	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", createBody("Unaudited", srv.URL,
		`,"headers":{"Authorization":"Bearer canary-install"}`))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(body(rec), "audit unavailable") {
		t.Fatalf("status = %d body %s, want 500 audit unavailable", rec.Code, body(rec))
	}
	if got := srv.Initializes(); got != 0 {
		t.Fatalf("unaudited install dialed %d times, want 0", got)
	}
	if servers, err := db.New(sqlDB).ListMcpServers(t.Context()); err != nil || len(servers) != 0 {
		t.Fatalf("unaudited install wrote %d rows (err %v)", len(servers), err)
	}
}

// Withdrawing destination/plaintext authority needs no successful
// connection check — it persists and cancels against a dead endpoint.
func TestUpdateWithdrawalNeedsNoDial(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)

	rec := doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers", createBody("Restricted", srv.URL, ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body %s", rec.Code, body(rec))
	}
	id := createdID(t, rec)
	if _, ok := manager.Get(id); !ok {
		t.Fatal("create did not install the live client")
	}
	// The endpoint is gone: a withdrawal must not care.
	srv.Close()
	dials := srv.Initializes()

	rec = doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id,
		`{"allowPrivateNetwork":false,"allowPlaintext":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("withdrawal status = %d body %s", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if row.AllowPrivateNetwork != 0 || row.AllowPlaintext != 0 {
		t.Fatalf("withdrawal did not persist: private=%d plaintext=%d",
			row.AllowPrivateNetwork, row.AllowPlaintext)
	}
	if _, ok := manager.Get(id); ok {
		t.Fatal("withdrawal left the old client serving under the removed policy")
	}
	if got := srv.Initializes(); got != dials {
		t.Fatalf("withdrawal dialed %d times, want 0", got-dials)
	}

	var reasons []string
	if rows, err := queries.ListMcpServerTools(t.Context(), sql.NullString{String: id, Valid: true}); err != nil || len(rows) == 0 {
		t.Fatalf("catalog rows after withdrawal = %d (err %v)", len(rows), err)
	}
	audit, err := sqlDB.Query(`SELECT reason_code FROM tool_audit_events WHERE server_id = ? ORDER BY id`,
		id)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	defer func() { _ = audit.Close() }()
	for audit.Next() {
		var reason string
		if err := audit.Scan(&reason); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		reasons = append(reasons, reason)
	}
	for _, want := range []string{"destination_revoked", "plaintext_revoked"} {
		found := false
		for _, reason := range reasons {
			if reason == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("audit reasons = %v, want %q", reasons, want)
		}
	}
}

// Newly added authority is recorded before it activates; a failed
// record writes nothing and dials nothing.
func TestUpdateAuthorityAddAuditFailureBlocks(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)

	// Install without the plaintext exception, then add it.
	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers",
		`{"name":"Add Later","url":"`+srv.URL+`",`+
			`"allowPrivateNetwork":true,"allowPlaintext":false,"timeoutMs":8000}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body %s", rec.Code, body(rec))
	}
	id := createdID(t, rec)
	dials := srv.Initializes()
	if _, err := sqlDB.Exec(`CREATE TRIGGER fail_audit BEFORE INSERT ON tool_audit_events
		BEGIN SELECT RAISE(ABORT, 'audit down'); END;`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}

	rec = do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"allowPlaintext":true}`)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(body(rec), "audit unavailable") {
		t.Fatalf("status = %d body %s, want 500 audit unavailable", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if row.AllowPlaintext != 0 {
		t.Fatal("unaudited authority activated")
	}
	if got := srv.Initializes(); got != dials {
		t.Fatalf("unaudited patch dialed %d times, want 0", got-dials)
	}
}

// An authority addition that fails verification is withdrawn with an
// explicit record, and the row keeps its previous state.
func TestUpdateVerifyFailureCompensates(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)

	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers",
		`{"name":"Will Fail","url":"`+srv.URL+`",`+
			`"allowPrivateNetwork":true,"allowPlaintext":false,"timeoutMs":8000}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body %s", rec.Code, body(rec))
	}
	id := createdID(t, rec)

	rec = do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id,
		`{"url":"http://127.0.0.1:1/mcp","allowPrivateNetwork":true,"allowPlaintext":true}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("status = %d body %s, want 400 connection-check failure", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if row.Url.String != srv.URL || row.AllowPlaintext != 0 {
		t.Fatalf("failed patch persisted: url=%q plaintext=%d", row.Url.String, row.AllowPlaintext)
	}
	var notActivated bool
	rows, err := sqlDB.Query(`SELECT reason_code FROM tool_audit_events WHERE server_id = ?`, id)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var reason string
		if err := rows.Scan(&reason); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		if reason == "plaintext_not_activated" {
			notActivated = true
		}
	}
	if !notActivated {
		t.Fatal("failed verification did not withdraw the approval it wrote")
	}
}

// A client that disconnects while the connection check is in flight
// still gets its approvals withdrawn: the not-activated records belong
// to the audit trail, not to the request, so a cancelled request
// context must not leave an approve row standing without its revoke.
func TestPatchDisconnectMidCheckWithdrawsApprovals(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	id := createServer(t, sqlDB, "Slow Move", srv, "").Server.ID

	// The new URL takes the connection and holds the handshake until
	// released. Cleanup releases it before slow.Close, which waits for
	// outstanding requests — a failed run must not hang there.
	arrived, release := make(chan struct{}), make(chan struct{})
	var arriveOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		arriveOnce.Do(func() { close(arrived) })
		<-release
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(unblock)

	queries, vaultStore := db.New(sqlDB), newTestStore(t, sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	throttle := api.NewThrottle(time.Nanosecond)
	mux := http.NewServeMux()
	mux.Handle("PATCH /mcp/servers/{id}", api.Log(zerolog.Nop(),
		Update(throttle, manager, newTestSupervisor(t), sqlDB, queries, vaultStore, nil, zerolog.Nop(), nil)))

	reasonCount := func(reason string) int {
		t.Helper()
		var n int
		if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM tool_audit_events
			WHERE server_id = ? AND reason_code = ?`, id, reason).Scan(&n); err != nil {
			t.Fatalf("count %q records: %v", reason, err)
		}
		return n
	}
	// The install already recorded its own approvals: the patch adds
	// one more pair before it dials.
	approvedBefore := reasonCount("destination_approved")

	// The request's context stands in for the client: cancelling it is
	// the disconnect.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodPatch, "/mcp/servers/"+id, strings.NewReader(
			`{"url":"`+slow.URL+`/mcp","allowPrivateNetwork":true,"allowPlaintext":true}`)).
			WithContext(ctx)
		mux.ServeHTTP(httptest.NewRecorder(), req)
	}()

	// The patch's approval is on record once the count grew by one; the
	// handshake reaching the new URL pins the check in flight.
	deadline := time.Now().Add(time.Second)
	for reasonCount("destination_approved") != approvedBefore+1 {
		if time.Now().After(deadline) {
			t.Fatalf("the patch left %d approvals on record, want %d within 1s",
				reasonCount("destination_approved"), approvedBefore+1)
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-arrived:
	case <-time.After(time.Second):
		t.Fatal("the connection check did not reach the new URL within 1s")
	}

	cancel()
	unblock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not return after the disconnect")
	}
	for _, want := range []string{"destination_not_activated", "plaintext_not_activated"} {
		if got := reasonCount(want); got != 1 {
			t.Fatalf("reason %q recorded %d times, want 1: the approval was left unpaired", want, got)
		}
	}
}

// A missing server answers exactly one body: the "already answered" signal
// must stop the handler before a second write appends to the response.
func TestMissingServerAnswersOneBody(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	for _, tc := range []struct {
		method, target, body string
	}{
		{http.MethodPatch, "/mcp/servers/ghost", `{}`},
		{http.MethodDelete, "/mcp/servers/ghost", ""},
		{http.MethodPost, "/mcp/servers/ghost/refresh", ""},
		{http.MethodGet, "/mcp/servers/ghost/tools/ghost:x/definition", ""},
	} {
		rec := do(t, sqlDB, tc.method, tc.target, tc.body)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d body %s, want 404", tc.method, tc.target, rec.Code, body(rec))
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(body(rec)), &decoded); err != nil {
			t.Fatalf("%s %s body = %s, want exactly one JSON object", tc.method, tc.target, body(rec))
		}
		if want := `MCP server "ghost" not found`; decoded["message"] != want {
			t.Fatalf("%s %s message = %v, want %q", tc.method, tc.target, decoded["message"], want)
		}
	}
}

// A stored URL carrying credentials in its userinfo is never echoed
// back — the runtime rejects it, and the view masks it.
func TestUserinfoURLRowIsMasked(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	userinfoID := testdb.SeedMcpServer(t, sqlDB, "userinfo", "http://u:secret-pass@127.0.0.1:3333/mcp")
	passonlyID := testdb.SeedMcpServer(t, sqlDB, "passonly", "http://:only-pass@127.0.0.1:3333/mcp")

	for _, tc := range []struct{ label, id string }{
		{"userinfo", userinfoID},
		{"passonly", passonlyID},
	} {
		rec := do(t, sqlDB, http.MethodGet, "/mcp/servers/"+tc.id, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s read = %d body %s", tc.label, rec.Code, body(rec))
		}
		for _, leaked := range []string{"secret-pass", "only-pass", "u:", "u@", ":only-pass@"} {
			if strings.Contains(body(rec), leaked) {
				t.Fatalf("%s view leaked %q: %s", tc.label, leaked, body(rec))
			}
		}
		if !strings.Contains(body(rec), url.UserPassword("[redacted]", "[redacted]").String()) {
			t.Fatalf("%s view did not mask the userinfo: %s", tc.label, body(rec))
		}
	}

	// The runtime refuses to connect such a row at all.
	if _, err := managerConnect(t, sqlDB, userinfoID); err == nil {
		t.Fatal("a userinfo endpoint connected")
	}
}

// managerConnect dials one stored server the way boot discovery would.
func managerConnect(t *testing.T, sqlDB *sql.DB, id string) (*mcp.Client, error) {
	t.Helper()
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	row, err := db.New(sqlDB).GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read %s row: %v", id, err)
	}
	cfg, err := mcpserver.Config(t.Context(), row, newTestStore(t, sqlDB), nil)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return manager.Connect(t.Context(), cfg)
}

// A tightening persists even when its own audit record fails —
// the restriction is not held hostage by the trail it degrades,
// and it still needs no dial.
func TestTighteningAppliesWhenAuditFails(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)

	rec := doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers", createBody("Unlogged", srv.URL, ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body %s", rec.Code, body(rec))
	}
	id := createdID(t, rec)
	// The endpoint is gone and every audit write fails: the tightening
	// must not care about either.
	srv.Close()
	dials := srv.Initializes()
	mustExec(t, sqlDB, `CREATE TRIGGER fail_audit BEFORE INSERT ON tool_audit_events
		BEGIN SELECT RAISE(ABORT, 'audit down'); END;`)

	rec = doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id,
		`{"allowPrivateNetwork":false,"allowPlaintext":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("withdrawal status = %d body %s, want 200 despite the failed audit", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if row.AllowPrivateNetwork != 0 || row.AllowPlaintext != 0 {
		t.Fatalf("tightening did not persist: private=%d plaintext=%d",
			row.AllowPrivateNetwork, row.AllowPlaintext)
	}
	if _, ok := manager.Get(id); ok {
		t.Fatal("tightening left the live client serving under the removed policy")
	}
	if got := srv.Initializes(); got != dials {
		t.Fatalf("withdrawal dialed %d times, want 0", got-dials)
	}
	// The revoke records are exactly what failed: none may have landed.
	var revoked int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM tool_audit_events
		WHERE server_id = ? AND reason_code IN ('destination_revoked', 'plaintext_revoked')`,
		id).Scan(&revoked); err != nil {
		t.Fatalf("count revoke records: %v", err)
	}
	if revoked != 0 {
		t.Fatalf("failed audit still wrote %d revoke records, want 0", revoked)
	}
}

// A URL move's revocation tracks the persisted outcome: a failed
// verify writes nothing (the old endpoint keeps its approvals, so no
// revoke record may claim otherwise), a successful move records the
// old authority's end.
func TestUrlMoveRevocationMatchesPersistedOutcome(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)
	id := createServer(t, sqlDB, "Moving", srv, "").Server.ID

	// Failed move: dead endpoint, nothing persisted.
	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"url":"http://127.0.0.1:1/mcp"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("status = %d body %s, want 400 connection-check failure", rec.Code, body(rec))
	}
	var revoked int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM tool_audit_events
		WHERE server_id = ? AND reason_code IN ('destination_revoked', 'plaintext_revoked')`, id).
		Scan(&revoked); err != nil || revoked != 0 {
		t.Fatalf("failed move wrote %d revoke records, want 0 (err %v)", revoked, err)
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || row.Url.String != srv.URL || row.AllowPrivateNetwork != 1 || row.AllowPlaintext != 1 {
		t.Fatalf("failed move changed the row: %+v err %v", row, err)
	}

	// Successful move: the old endpoint's authority ends after the write.
	// The new loopback endpoint is only reachable re-approved in the same
	// patch, so the flags stay set — the revoke records cover the old
	// endpoint, not the flags.
	other := mcptest.Start(t)
	rec = do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id,
		`{"url":"`+other.URL+`","allowPrivateNetwork":true,"allowPlaintext":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("move status = %d body %s", rec.Code, body(rec))
	}
	for _, want := range []string{"destination_revoked", "plaintext_revoked"} {
		var found int
		if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM tool_audit_events
			WHERE server_id = ? AND reason_code = ?`, id, want).Scan(&found); err != nil || found < 1 {
			t.Fatalf("reason %q recorded %d times, want >= 1 (err %v)", want, found, err)
		}
	}
	moved, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || moved.Url.String != other.URL {
		t.Fatalf("move did not persist: %+v err %v", moved, err)
	}
}

// A URL move that re-approves already-set flags records the NEW
// endpoint's approvals before its credentials are transmitted — an
// unauditable one dials nothing.
func TestUrlMoveReapproveRecordsNewEndpoint(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	srv := mcptest.Start(t)
	other := mcptest.Start(t)
	id := createServer(t, sqlDB, "Moving Too", srv, "").Server.ID // flags start 1/1

	patch := `{"url":"` + other.URL + `","allowPrivateNetwork":true,"allowPlaintext":true}`
	rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, patch)
	if rec.Code != http.StatusOK {
		t.Fatalf("move status = %d body %s", rec.Code, body(rec))
	}
	for _, want := range []string{"destination_approved", "plaintext_approved"} {
		var found int
		if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM tool_audit_events
			WHERE server_id = ? AND reason_code = ?`, id, want).Scan(&found); err != nil || found < 1 {
			t.Fatalf("reason %q recorded %d times, want >= 1 (err %v)", want, found, err)
		}
	}

	// Same patch with auditing down: no record, no dial, nothing written.
	sqlDB2 := testdb.Open(t, true)
	id2 := createServer(t, sqlDB2, "Unauditable", srv, "").Server.ID
	dials := other.Initializes()
	mustExec(t, sqlDB2, `CREATE TRIGGER fail_audit BEFORE INSERT ON tool_audit_events
		BEGIN SELECT RAISE(ABORT, 'audit down'); END;`)
	rec = do(t, sqlDB2, http.MethodPatch, "/mcp/servers/"+id2,
		`{"url":"`+other.URL+`","allowPrivateNetwork":true,"allowPlaintext":true}`)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(body(rec), "audit unavailable") {
		t.Fatalf("status = %d body %s, want 500 audit unavailable", rec.Code, body(rec))
	}
	if got := other.Initializes(); got != dials {
		t.Fatalf("unaudited move dialed %d times, want 0", got-dials)
	}
}

// An install that fails verification compensates the approvals it
// wrote first — the append-only trail keeps both, so every approve
// record must be paired by a not_activated revocation; no approval
// stands unpaired as if authority had been granted.
func TestCreateVerifyFailureWithdrawsApprovals(t *testing.T) {
	sqlDB := testdb.Open(t, true)

	rec := do(t, sqlDB, http.MethodPost, "/mcp/servers", createBody("Denied", "http://127.0.0.1:1/mcp", ""))
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Connection check failed") {
		t.Fatalf("status = %d body %s, want 400 connection-check failure", rec.Code, body(rec))
	}
	var approved int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM tool_audit_events
		WHERE reason_code IN ('destination_approved', 'plaintext_approved')`).Scan(&approved); err != nil {
		t.Fatalf("count approve records: %v", err)
	}
	if approved != 2 {
		t.Fatalf("failed verify left %d approve records, want 2 (the approvals were written)", approved)
	}
	var withdrawn int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM tool_audit_events
		WHERE reason_code IN ('destination_not_activated', 'plaintext_not_activated')`).Scan(&withdrawn); err != nil {
		t.Fatalf("count withdrawal records: %v", err)
	}
	if withdrawn != 2 {
		t.Fatalf("failed verify wrote %d withdrawal records, want 2", withdrawn)
	}
}

// recordingCanceler records the catalog ids a write canceled (and the
// servers a whole-server revocation hit).
type recordingCanceler struct {
	mu      sync.Mutex
	tools   []string
	servers []string
}

func (c *recordingCanceler) record(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tools = append(c.tools, id)
	return 1
}

func (c *recordingCanceler) canceled() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.tools...)
}

func (c *recordingCanceler) canceledServers() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.servers...)
}

func (c *recordingCanceler) CancelServerTools(serverID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.servers = append(c.servers, serverID)
	return 1
}

func (c *recordingCanceler) CancelToolCalls(_, toolID string) int { return c.record(toolID) }

func (c *recordingCanceler) CancelAgentServerTools(string, string) int { return 0 }

func (c *recordingCanceler) CancelAgentToolCalls(_, _, toolID string) int { return c.record(toolID) }

// A newly discovered tool is globally on: discovery publishes the
// definition ready to call, and the operator's switch still gates it.
func TestNewServerToolsGloballyOn(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	out := createServer(t, sqlDB, "Fresh", mcptest.Start(t), "")
	if len(out.Tools) == 0 {
		t.Fatal("create published no tools")
	}
	for _, tool := range out.Tools {
		row, err := queries.GetTool(t.Context(), tool.ID)
		if err != nil {
			t.Fatalf("read %q: %v", tool.ID, err)
		}
		if row.Enabled != 1 {
			t.Fatalf("%q enabled = %d, want 1 (on by default)", tool.ID, row.Enabled)
		}
		if row.DefinitionJson == "" {
			t.Fatalf("%q carries no definition", tool.ID)
		}
	}
}

// A refresh reuses the healthy connection: a call already on the wire
// survives it and completes exactly once on the connection it started
// on. A later definition change lands in the catalog without touching
// any per-agent state.
func TestRefreshKeepsInFlightCall(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t, mcptest.WithBlockingEcho())
	rec := doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers",
		createBody("Held", srv.URL, ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body %s", rec.Code, body(rec))
	}
	id := createdID(t, rec)

	client, ok := manager.Get(id)
	if !ok {
		t.Fatal("create installed no client")
	}
	inv, ok := client.InvokableByRemote("echo")
	if !ok {
		t.Fatal("echo not cached after create")
	}

	done := make(chan struct {
		out string
		err error
	}, 1)
	go func() {
		out, err := inv.InvokableRun(context.Background(), `{"text":"kept"}`)
		done <- struct {
			out string
			err error
		}{out, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for srv.EchoCalls() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if srv.EchoCalls() == 0 {
		t.Fatal("the call never reached the fixture")
	}

	// A refresh lands while the call is on the wire.
	rec = doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d body %s", rec.Code, body(rec))
	}
	if got := srv.Initializes(); got != 1 {
		t.Fatalf("refresh dialed %d times, want the healthy connection reused", got)
	}
	select {
	case out := <-done:
		t.Fatalf("the refresh aborted the in-flight call: (%q, %v)", out.out, out.err)
	case <-time.After(100 * time.Millisecond):
	}

	srv.ReleaseEcho()
	select {
	case out := <-done:
		if out.err != nil || out.out != "kept" {
			t.Fatalf("in-flight call = (%q, %v), want it to complete on its own connection",
				out.out, out.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the in-flight call never returned")
	}
	if got := srv.EchoCalls(); got != 1 {
		t.Fatalf("fixture saw %d echo calls, want exactly one (no replay)", got)
	}

	// The endpoint now advertises a changed definition; the next refresh
	// publishes it, and no per-agent state moves: availability is the
	// switches, not a definition binding.
	srv.SetEcho("Echoes its input text, loudly.", "")
	rec = doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh after change status = %d body %s", rec.Code, body(rec))
	}
	tool, err := queries.GetTool(t.Context(), id+":echo")
	if err != nil {
		t.Fatalf("read tool: %v", err)
	}
	if !strings.Contains(tool.DefinitionJson, "loudly") {
		t.Fatalf("definition = %s, want the refreshed text", tool.DefinitionJson)
	}
	var agentRows int
	if err := sqlDB.QueryRowContext(t.Context(),
		`SELECT (SELECT COUNT(*) FROM agent_disabled_tools) + (SELECT COUNT(*) FROM agent_mcp_preferences)`).
		Scan(&agentRows); err != nil {
		t.Fatalf("count per-agent rows: %v", err)
	}
	if agentRows != 0 {
		t.Fatalf("a refresh wrote %d per-agent rows, want none", agentRows)
	}
}

// A refresh cancels the calls of the tools it pruned, and nothing else:
// a surviving tool's call keeps running.
func TestRemovedToolCancels(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	rec := doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers",
		createBody("Rem", srv.URL, ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body %s", rec.Code, body(rec))
	}
	id := createdID(t, rec)

	// A row the server no longer reports, as a prior discovery left it.
	if _, err := sqlDB.Exec(
		`INSERT INTO tools (id, name, description, kind, server_id) VALUES (?, 'vanished', 'gone', 'mcp', ?)`,
		id+":vanished", id); err != nil {
		t.Fatalf("seed vanished tool: %v", err)
	}

	canceler := &recordingCanceler{}
	rec = doWithCanceler(t, sqlDB, manager, canceler, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d body %s", rec.Code, body(rec))
	}
	if got := canceler.canceled(); len(got) != 1 || got[0] != id+":vanished" {
		t.Fatalf("canceled = %v, want only the vanished tool", got)
	}
	if _, err := queries.GetTool(t.Context(), id+":vanished"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("vanished tool survived the refresh: %v", err)
	}
	if _, err := queries.GetTool(t.Context(), id+":echo"); err != nil {
		t.Fatalf("surviving tool lost: %v", err)
	}
}

// An endpoint or credential change retires admitted work: the old client
// drains without aborting its calls, so the patch revokes them. A rename
// or a policy change leaves them running.
func TestConnectionEditCancelsAdmittedCalls(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	created := createServerWith(t, sqlDB, manager, "Cancel Helper", mcptest.Start(t))
	id := created.Server.ID
	canceler := &recordingCanceler{}

	patch := func(payload string) *httptest.ResponseRecorder {
		return doWithCanceler(t, sqlDB, manager, canceler, http.MethodPatch, "/mcp/servers/"+id, payload)
	}
	wantRevoked := func(step string, want int) {
		t.Helper()
		got := canceler.canceledServers()
		if len(got) != want {
			t.Fatalf("%s: revoked %v, want %d whole-server cancellation(s)", step, got, want)
		}
		for _, serverID := range got {
			if serverID != id {
				t.Fatalf("%s: revoked server %q, want %q", step, serverID, id)
			}
		}
	}

	if rec := patch(`{"name":"Renamed"}`); rec.Code != http.StatusOK {
		t.Fatalf("rename status = %d body %s", rec.Code, body(rec))
	}
	wantRevoked("rename", 0)

	// Narrowing an approval is a withdrawal: the client goes and every
	// admitted call with it.
	if rec := patch(`{"allowPrivateNetwork":false,"allowPlaintext":false}`); rec.Code != http.StatusOK {
		t.Fatalf("narrow status = %d body %s", rec.Code, body(rec))
	}
	wantRevoked("approval withdrawal", 1)

	// Widening them back dials nothing and revokes nothing.
	if rec := patch(`{"allowPrivateNetwork":true,"allowPlaintext":true}`); rec.Code != http.StatusOK {
		t.Fatalf("widen status = %d body %s", rec.Code, body(rec))
	}
	wantRevoked("approval widening", 1)

	// A credential change moves to a new connection: the calls admitted
	// on the old one are revoked.
	if rec := patch(`{"headers":{"X-Trace":"abc"}}`); rec.Code != http.StatusOK {
		t.Fatalf("header status = %d body %s", rec.Code, body(rec))
	}
	wantRevoked("credential change", 2)

	// An endpoint move likewise.
	moved := mcptest.Start(t)
	if rec := patch(`{"url":"` + moved.URL + `","allowPrivateNetwork":true,"allowPlaintext":true}`); rec.Code != http.StatusOK {
		t.Fatalf("url status = %d body %s", rec.Code, body(rec))
	}
	wantRevoked("endpoint move", 3)
	// A timeout change re-verifies the same authority: the connection
	// shape moved, but no credential or endpoint did, so nothing is
	// revoked.
	if rec := patch(`{"timeoutMs":15000}`); rec.Code != http.StatusOK {
		t.Fatalf("timeout status = %d body %s", rec.Code, body(rec))
	}
	wantRevoked("timeout change", 3)

	// Headers are write-only: a resubmission equal to the stored map is
	// still a credential change, so the admitted work is revoked again.
	if rec := patch(`{"headers":{"X-Trace":"abc"}}`); rec.Code != http.StatusOK {
		t.Fatalf("identical headers status = %d body %s", rec.Code, body(rec))
	}
	wantRevoked("identical headers", 4)
}

// A connection check lists the catalog once and that listing is what
// publishes — a same-config edit included, where a cached client with an
// older committed generation must not serve the new definition.
func TestConnectionCheckListsOnce(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	created := createServerWith(t, sqlDB, manager, "Once Helper", srv)
	id := created.Server.ID

	// A headers map equal to the stored (empty) one: a credential patch
	// that does not move the connection. The verified client replaces the
	// cached one — Replace retires it by draining, never aborting — and
	// the verified listing is what publishes.
	before := srv.Lists()
	rec := doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id, `{"headers":{}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("same-config patch status = %d body %s", rec.Code, body(rec))
	}
	if got := srv.Lists() - before; got != 1 {
		t.Fatalf("same-config patch listed the catalog %d times, want exactly verification's", got)
	}
	if _, ok := manager.Get(id); !ok {
		t.Fatalf("patch left no live client for %q", id)
	}
	var published apitypes.McpServerWithToolsResponse
	if err := json.Unmarshal([]byte(body(rec)), &published); err != nil {
		t.Fatalf("decode patch body: %v", err)
	}
	if len(published.Tools) != len(created.Tools) {
		t.Fatalf("published %d tools, want the verified listing's %d",
			len(published.Tools), len(created.Tools))
	}

	// A URL move publishes the verified client's listing; neither endpoint
	// is listed twice.
	before = srv.Lists()
	moved := mcptest.Start(t)
	rec = doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id,
		`{"url":"`+moved.URL+`","allowPrivateNetwork":true,"allowPlaintext":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("url patch status = %d body %s", rec.Code, body(rec))
	}
	if got := srv.Lists() - before; got != 0 {
		t.Fatalf("old endpoint listed %d times after the move, want 0", got)
	}
	if got := moved.Lists(); got != 1 {
		t.Fatalf("new endpoint listed %d times, want exactly verification's", got)
	}
}

// A rejected generation pauses the catalog in place: the remote answered
// with a listing the catalog refuses, so the healthy client stays
// installed and no reconnect is attempted to re-list the same rejection.
func TestRejectedGenerationKeepsCachedClient(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	created := createServerWith(t, sqlDB, manager, "Reject Helper", srv)
	id := created.Server.ID
	cached, ok := manager.Get(id)
	if !ok {
		t.Fatalf("create did not adopt a client for %q", id)
	}

	deep := strings.Repeat(`{"type":"array","items":`, 64) + `{"type":"string"}` + strings.Repeat("}", 64)
	srv.SetEcho("", deep)
	dials := srv.Initializes()

	rec := doWith(t, sqlDB, manager, http.MethodPost, "/mcp/servers/"+id+"/refresh", "")
	if rec.Code != http.StatusBadGateway || !strings.Contains(body(rec), mcp.CodeCatalogInvalidSchema) {
		t.Fatalf("refresh status = %d body %s, want 502 carrying %s",
			rec.Code, body(rec), mcp.CodeCatalogInvalidSchema)
	}
	if !strings.Contains(body(rec), "every tool was rejected: echo: input schema nests deeper than 32 levels") {
		t.Fatalf("body %s does not name what it rejected", body(rec))
	}
	if got := srv.Initializes() - dials; got != 0 {
		t.Fatalf("rejected generation reconnected %d time(s), want none", got)
	}
	if kept, ok := manager.Get(id); !ok || kept != cached {
		t.Fatal("rejected generation replaced the healthy client")
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || row.CatalogState != mcpserver.CatalogPaused {
		t.Fatalf("catalog state = %q err %v, want paused", row.CatalogState, err)
	}
	if want := `{"total":1,"tools":[{"position":1,"name":"echo","message":"input schema nests deeper than 32 levels"}]}`; row.SkippedTools != want {
		t.Fatalf("skipped_tools = %s, want %s", row.SkippedTools, want)
	}
	if _, err := queries.GetTool(t.Context(), id+":echo"); err != nil {
		t.Fatalf("paused catalog lost its previous rows: %v", err)
	}
}

// An edit whose verification rejects the listing writes nothing: the
// persisted configuration, its tools and the catalog state all stand.
func TestEditVerifyRejectionWritesNothing(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	created := createServerWith(t, sqlDB, manager, "Reject Edit", srv)
	id := created.Server.ID
	before, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read server: %v", err)
	}
	storedKeys := before.HeaderKeys

	// The endpoint now answers with a listing the catalog refuses.
	deep := strings.Repeat(`{"type":"array","items":`, 64) + `{"type":"string"}` + strings.Repeat("}", 64)
	srv.SetEcho("", deep)

	rec := doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id, `{"headers":{"X-Trace":"abc"}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), mcp.CodeCatalogInvalidSchema) {
		t.Fatalf("edit status = %d body %s, want 400 carrying %s",
			rec.Code, body(rec), mcp.CodeCatalogInvalidSchema)
	}
	if !strings.Contains(body(rec), "every tool was rejected") {
		t.Fatalf("body %s does not name the all-rejected cause", body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || row.CatalogState != mcpserver.CatalogActive {
		t.Fatalf("catalog state = %q err %v, want active", row.CatalogState, err)
	}
	if row.HeaderKeys != storedKeys {
		t.Fatalf("rejected edit stored header keys %q, want the stored %q", row.HeaderKeys, storedKeys)
	}
	if _, err := queries.GetTool(t.Context(), id+":echo"); err != nil {
		t.Fatalf("rejected edit lost its tool rows: %v", err)
	}
	if !strings.Contains(echoDefinition(t, queries, id), "Echoes its input text.") {
		t.Fatal("rejected edit published the poisoned definition")
	}
}

// echoDefinition returns the stored definition of a server's echo tool.
func echoDefinition(t *testing.T, queries *db.Queries, id string) string {
	t.Helper()
	tool, err := queries.GetTool(t.Context(), id+":echo")
	if err != nil {
		t.Fatalf("read %s:echo: %v", id, err)
	}
	return tool.DefinitionJson
}

// A publish fault after a successful verification answers 500, pauses
// nothing, and leaves the row explaining itself.
func TestEditPublishFaultAnswers500(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	created := createServerWith(t, sqlDB, manager, "Fault Edit", srv)
	id := created.Server.ID

	// A changed description forces the tool upsert to UPDATE, which the
	// trigger refuses: a database fault, not a generation rejection.
	srv.SetEcho("Changed description.", "")
	mustExec(t, sqlDB, `CREATE TRIGGER fail_tool_update BEFORE UPDATE ON tools
		BEGIN SELECT RAISE(ABORT, 'catalog write down'); END;`)

	rec := doWith(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+id, `{"headers":{"X-Trace":"abc"}}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("edit status = %d body %s, want 500", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || row.CatalogState != mcpserver.CatalogActive {
		t.Fatalf("catalog state = %q err %v, want active", row.CatalogState, err)
	}
	if !row.LastError.Valid || !strings.Contains(row.LastError.String, "catalog write down") {
		t.Fatalf("last error = %+v, want the publish fault recorded", row.LastError)
	}
}

// A failed publication leaves its diagnostics on the row; when that
// write fails too, the answer carries each fault for the log, once.
func TestEditPublishFaultReportsAFailedDiagnosticsWrite(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	created := createServerWith(t, sqlDB, manager, "Fault Edit", srv)
	srv.SetEcho("Changed description.", "")
	mustExec(t, sqlDB, `CREATE TRIGGER fail_tool_update BEFORE UPDATE ON tools
		BEGIN SELECT RAISE(ABORT, 'catalog write down'); END;`)
	mustExec(t, sqlDB, `CREATE TRIGGER fail_diag BEFORE UPDATE OF last_error ON mcp_servers
		BEGIN SELECT RAISE(ABORT, 'diagnostics down'); END;`)

	rec, err := doErr(t, sqlDB, manager, http.MethodPatch, "/mcp/servers/"+created.Server.ID, `{"headers":{"X-Trace":"abc"}}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("edit = %d %s, want 500", rec.Code, body(rec))
	}
	if err == nil || !strings.Contains(err.Error(), "diagnostics down") {
		t.Fatalf("handler error = %v, want the diagnostics fault joined for the log", err)
	}
	if strings.Count(err.Error(), "catalog write down") != 1 {
		t.Fatalf("handler error = %q, want the publish fault once", err)
	}
}

// Enabling a server is an activation: the switch and its
// approval-change record commit together, so a failing record rolls the
// enable back. Disabling is a restriction: it commits even when its
// record cannot be written.
func TestServerEnableAuditIsAtomic(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	created := createServer(t, sqlDB, "Audit Helper", mcptest.Start(t), "")
	id := created.Server.ID

	// The restriction lands with its record.
	if rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"enabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("disable status = %d body %s", rec.Code, body(rec))
	}
	mustExec(t, sqlDB, `CREATE TRIGGER fail_audit BEFORE INSERT ON tool_audit_events
		BEGIN SELECT RAISE(ABORT, 'audit down'); END;`)

	if rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"enabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("unauditable disable status = %d body %s, want the restriction to stand", rec.Code, body(rec))
	}
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil || row.Enabled != 0 {
		t.Fatalf("unauditable disable left enabled = %d err %v", row.Enabled, err)
	}

	if rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"enabled":true}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("unauditable enable status = %d body %s, want 500", rec.Code, body(rec))
	}
	row, err = queries.GetMcpServer(t.Context(), id)
	if err != nil || row.Enabled != 0 {
		t.Fatalf("unauditable enable left enabled = %d err %v, want 0", row.Enabled, err)
	}

	// A recorded enable lands both halves.
	mustExec(t, sqlDB, `DROP TRIGGER fail_audit`)
	if rec := do(t, sqlDB, http.MethodPatch, "/mcp/servers/"+id, `{"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("enable status = %d body %s", rec.Code, body(rec))
	}
	row, err = queries.GetMcpServer(t.Context(), id)
	if err != nil || row.Enabled != 1 {
		t.Fatalf("enable left enabled = %d err %v, want 1", row.Enabled, err)
	}
	var decision, reason string
	if err := sqlDB.QueryRowContext(t.Context(), `
SELECT decision, reason_code FROM tool_audit_events
WHERE server_id = ? ORDER BY id DESC LIMIT 1`, id).Scan(&decision, &reason); err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if decision != "approve" || reason != "server_enabled" {
		t.Fatalf("enable record = %s/%s, want approve/server_enabled", decision, reason)
	}
}

// overCapBody spreads head and tail apart so the body is exactly one
// byte over the 1 MiB body cap; the padding sits inside a string the
// decoder must read to the end.
func overCapBody(head, tail string) string {
	return head + strings.Repeat("x", 1<<20+1-len(head)-len(tail)) + tail
}

// A write body over the cap is a client error, like the agent
// endpoints: the decode fails before the server is read, verified or
// written.
func TestMcpBodiesTooLarge(t *testing.T) {
	big := overCapBody(`{"name":"`, `"}`)
	for _, tc := range []struct{ name, method, target string }{
		{"create", http.MethodPost, "/mcp/servers"},
		{"update", http.MethodPatch, "/mcp/servers/github"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, testdb.Open(t, true), tc.method, tc.target, big)
			if rec.Code != http.StatusBadRequest || body(rec) != `{"message":"Invalid request body"}` {
				t.Errorf("status = %d body %s, want 400 Invalid request body", rec.Code, body(rec))
			}
		})
	}
}
