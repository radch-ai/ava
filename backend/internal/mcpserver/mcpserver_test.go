package mcpserver_test

// Catalog admission: bounded listings versus security rejections, the
// publish fence, pause/unpause semantics, and discovery recovery from
// a dead session.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/mcptest"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

var masterKey = []byte("0123456789abcdef0123456789abcdef")

// newStore builds the runtime vault over one test database.
func newStore(t *testing.T, sqlDB *sql.DB) *vault.Store {
	t.Helper()
	master, err := vault.NewMasterAEAD(masterKey)
	if err != nil {
		t.Fatalf("master AEAD: %v", err)
	}
	store, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatalf("vault store: %v", err)
	}
	return store
}

// seedServer inserts one HTTP row pointing at url, approvals included so
// the loopback fixture is reachable. The id is the fixture's opaque label:
// this package's layer never parses it, and a fixed one keeps the tests
// readable (the API mints a UUID).
func seedServer(t *testing.T, sqlDB *sql.DB, id, url string) db.McpServer {
	t.Helper()
	queries := db.New(sqlDB)
	testdb.SeedMcpServer(t, sqlDB, id, url, func(params *db.CreateMcpServerParams) {
		params.ID = id
		params.TimeoutMs = sql.NullInt64{Int64: 5000, Valid: true}
	})
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read server %q: %v", id, err)
	}
	return row
}

// discover runs one discovery pass for the row's current state.
func discover(t *testing.T, sqlDB *sql.DB, manager *mcp.Manager, store *vault.Store, id string) ([]mcp.ListedTool, error) {
	t.Helper()
	queries := db.New(sqlDB)
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read server %q: %v", id, err)
	}
	return mcpserver.Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), row)
}

// catalogState reads one row's admission state.
func catalogState(t *testing.T, queries *db.Queries, id string) string {
	t.Helper()
	row, err := queries.GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read server %q: %v", id, err)
	}
	return row.CatalogState
}

// A healthy discovery pass publishes every tool with its definition,
// globally disabled until the operator enables it, and no diagnostics.
func TestDiscoverPublishesDefinitions(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	seedServer(t, sqlDB, "helper", mcptest.Start(t).URL)

	listed, err := discover(t, sqlDB, manager, store, "helper")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("listed=%d, want one tool", len(listed))
	}
	tool, err := queries.GetTool(t.Context(), "helper:echo")
	if err != nil {
		t.Fatalf("read tool: %v", err)
	}
	if tool.Enabled != 0 {
		t.Fatalf("discovered tool enabled = %d, want 0 (off until enabled)", tool.Enabled)
	}
	if !strings.Contains(tool.DefinitionJson, `"inputSchema"`) {
		t.Fatalf("stored definition = %s", tool.DefinitionJson)
	}
	server, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil || server.LastError.Valid {
		t.Fatalf("healthy pass recorded diagnostics: %+v err %v", server.LastError, err)
	}
	if server.CatalogState != mcpserver.CatalogActive {
		t.Fatalf("catalog state = %q, want active", server.CatalogState)
	}
	if server.SkippedTools != `{"total":0,"tools":[]}` {
		t.Fatalf("clean listing stored skipped tools %s", server.SkippedTools)
	}
}

// A refresh that reports a new tool lands it disabled while a stored
// opt-out survives: the conflict update never touches the switch.
func TestRefreshDisablesNewToolsPreservesOptOut(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	small := mcptest.Start(t)
	grown := mcptest.Start(t, mcptest.WithToolNames("fresh"))
	seedServer(t, sqlDB, "helper", small.URL)

	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("first discover: %v", err)
	}
	if n, err := queries.ToggleToolEnabled(t.Context(), db.ToggleToolEnabledParams{
		Enabled: 0, ID: "helper:echo",
	}); err != nil || n != 1 {
		t.Fatalf("opt out: rows=%d err=%v", n, err)
	}

	// The next listing reports one more tool.
	if err := queries.UpdateMcpServer(t.Context(), db.UpdateMcpServerParams{
		ToolPrefix: "helper",
		Transport:  "http", Args: "[]", EnvKeys: "[]",
		Name:                "helper",
		Url:                 sql.NullString{String: grown.URL, Valid: true},
		HeaderKeys:          "[]",
		TimeoutMs:           sql.NullInt64{Int64: 5000, Valid: true},
		AllowPrivateNetwork: 1, AllowPlaintext: 1, ID: "helper",
	}); err != nil {
		t.Fatalf("repoint row: %v", err)
	}
	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("refresh discover: %v", err)
	}

	echo, err := queries.GetTool(t.Context(), "helper:echo")
	if err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if echo.Enabled != 0 {
		t.Fatalf("opted-out tool enabled = %d, want the stored 0", echo.Enabled)
	}
	fresh, err := queries.GetTool(t.Context(), "helper:fresh")
	if err != nil {
		t.Fatalf("read fresh: %v", err)
	}
	if fresh.Enabled != 0 {
		t.Fatalf("newly reported tool enabled = %d, want 0", fresh.Enabled)
	}
}

// A catalog larger than the 100-row upsert chunk publishes completely:
// both statements run, the prune sees every kept id, and first and last
// rows land in the catalog.
func TestUpsertListingChunksLargeCatalog(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	// 150 fixture tools plus the baseline echo: two upsert chunks.
	seedServer(t, sqlDB, "big", mcptest.Start(t, mcptest.WithToolCount(150)).URL)

	listed, err := discover(t, sqlDB, manager, store, "big")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(listed) != 151 {
		t.Fatalf("listed=%d, want 151 tools", len(listed))
	}
	count, err := queries.CountMcpServerTools(t.Context(), sql.NullString{String: "big", Valid: true})
	if err != nil {
		t.Fatalf("count tools: %v", err)
	}
	if count != 151 {
		t.Fatalf("catalog holds %d tools, want 151", count)
	}
	for _, id := range []string{"big:tool-0", "big:tool-149"} {
		tool, err := queries.GetTool(t.Context(), id)
		if err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if tool.Kind != "mcp" || tool.Enabled != 0 {
			t.Fatalf("%s = kind %q enabled %d, want mcp and off", id, tool.Kind, tool.Enabled)
		}
	}
}

// Concurrent discovery passes on one server serialize: whichever
// finishes last leaves the catalog definition and the live client on
// the same generation.
func TestConcurrentDiscoverStaysCoherent(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	seedServer(t, sqlDB, "helper", srv.URL)

	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("seed discover: %v", err)
	}
	const n = 8
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			row, err := queries.GetMcpServer(t.Context(), "helper")
			if err != nil {
				errs <- err
				return
			}
			if _, err := mcpserver.Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), row); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent discover: %v", err)
	}

	tool, err := queries.GetTool(t.Context(), "helper:echo")
	if err != nil {
		t.Fatalf("read tool: %v", err)
	}
	client, ok := manager.Get("helper")
	if !ok {
		t.Fatal("no live client")
	}
	live, ok := client.InvokableByRemote("echo")
	if !ok {
		t.Fatal("echo not live")
	}
	info, err := live.Info(t.Context())
	if err != nil {
		t.Fatalf("live info: %v", err)
	}
	if tool.Description != info.Desc {
		t.Fatalf("catalog=%q live=%q: generations diverged", tool.Description, info.Desc)
	}
}

// An over-limit catalog is rejected as a generation: the catalog pauses,
// the previous rows stay inspectable, resolution returns nothing, and a
// valid refresh unpauses.
func TestOversizedCatalogPausesAndKeepsPriorRows(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	good := mcptest.Start(t)
	seedServer(t, sqlDB, "helper", good.URL)

	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("first discover: %v", err)
	}

	// Repoint the row at a catalog that exceeds the tool ceiling.
	huge := mcptest.Start(t, mcptest.WithToolCount(mcp.MaxCatalogTools+1))
	if err := queries.UpdateMcpServer(t.Context(), db.UpdateMcpServerParams{
		ToolPrefix: "helper",
		Transport:  "http", Args: "[]", EnvKeys: "[]",
		Name:                "helper",
		Url:                 sql.NullString{String: huge.URL, Valid: true},
		HeaderKeys:          "[]",
		TimeoutMs:           sql.NullInt64{Int64: 5000, Valid: true},
		AllowPrivateNetwork: 1, AllowPlaintext: 1, ID: "helper",
	}); err != nil {
		t.Fatalf("repoint row: %v", err)
	}

	_, err := discover(t, sqlDB, manager, store, "helper")
	var catalogErr *mcp.CatalogError
	if !errors.As(err, &catalogErr) || catalogErr.Code != mcp.CodeCatalogTooLarge {
		t.Fatalf("oversized discover err = %v, want catalog_too_large", err)
	}
	row, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil {
		t.Fatalf("read server: %v", err)
	}
	if row.CatalogState != mcpserver.CatalogPaused {
		t.Fatalf("catalog state = %q, want paused", row.CatalogState)
	}
	if !row.LastError.Valid || !strings.HasPrefix(row.LastError.String, mcp.CodeCatalogTooLarge) {
		t.Fatalf("last_error = %v, want the catalog_too_large code", row.LastError)
	}
	if _, err := queries.GetTool(t.Context(), "helper:echo"); err != nil {
		t.Fatalf("paused catalog lost its previous rows: %v", err)
	}
	if rows, err := queries.ResolveAgentToolsDetailed(t.Context(), "a1"); err != nil || len(rows) != 0 {
		t.Fatalf("paused catalog resolved %v (err %v), want nothing", rows, err)
	}

	// A valid refresh publishes and unpauses.
	if err := queries.UpdateMcpServer(t.Context(), db.UpdateMcpServerParams{
		ToolPrefix: "helper",
		Transport:  "http", Args: "[]", EnvKeys: "[]",
		Name:                "helper",
		Url:                 sql.NullString{String: good.URL, Valid: true},
		HeaderKeys:          "[]",
		TimeoutMs:           sql.NullInt64{Int64: 5000, Valid: true},
		AllowPrivateNetwork: 1, AllowPlaintext: 1, ID: "helper",
	}); err != nil {
		t.Fatalf("restore row: %v", err)
	}
	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("recover discover: %v", err)
	}
	if state := catalogState(t, queries, "helper"); state != mcpserver.CatalogActive {
		t.Fatalf("catalog state after recovery = %q, want active", state)
	}
}

// A schema bomb skips its own tool and nothing else: the rest of the
// listing publishes, the catalog stays active and the row says why.
func TestDeepSchemaSkipsTheTool(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t, mcptest.WithSchemaDepth(64))
	seedServer(t, sqlDB, "helper", srv.URL)

	listed, err := discover(t, sqlDB, manager, store, "helper")
	if err != nil || len(listed) != 1 || listed[0].Remote != "echo" {
		t.Fatalf("discover = %+v err %v, want only echo", listed, err)
	}
	row, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil || row.CatalogState != mcpserver.CatalogActive || row.LastError.Valid {
		t.Fatalf("row = %+v err %v, want active and healthy", row, err)
	}
	if want := `{"total":1,"tools":[{"position":1,"name":"deep","message":"input schema nests deeper than 32 levels"}]}`; row.SkippedTools != want {
		t.Fatalf("skipped_tools = %s, want %s", row.SkippedTools, want)
	}
	if _, err := queries.GetTool(t.Context(), "helper:deep"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a skipped tool got a row: %v", err)
	}
}

// A listing whose every tool fails is rejected as a whole: the catalog
// pauses, keeps its previous rows, and stores the list it rejected.
func TestAllToolsRejectedPausesTheCatalog(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	seedServer(t, sqlDB, "bomb", srv.URL)

	if _, err := discover(t, sqlDB, manager, store, "bomb"); err != nil {
		t.Fatalf("first discover: %v", err)
	}
	deep := strings.Repeat(`{"type":"array","items":`, 64) + `{"type":"string"}` + strings.Repeat("}", 64)
	srv.SetEcho("", deep)

	_, err := discover(t, sqlDB, manager, store, "bomb")
	var catalogErr *mcp.CatalogError
	if !errors.As(err, &catalogErr) || catalogErr.Code != mcp.CodeCatalogInvalidSchema {
		t.Fatalf("all-rejected discover err = %v, want catalog_invalid_schema", err)
	}
	row, err := queries.GetMcpServer(t.Context(), "bomb")
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	if row.CatalogState != mcpserver.CatalogPaused {
		t.Fatalf("catalog state = %q, want paused", row.CatalogState)
	}
	if want := "catalog_invalid_schema: mcp listing unavailable: catalog_invalid_schema: every tool was rejected: echo: input schema nests deeper than 32 levels"; row.LastError.String != want {
		t.Fatalf("last_error = %q, want %q", row.LastError.String, want)
	}
	if want := `{"total":1,"tools":[{"position":1,"name":"echo","message":"input schema nests deeper than 32 levels"}]}`; row.SkippedTools != want {
		t.Fatalf("skipped_tools = %s, want %s", row.SkippedTools, want)
	}
	if _, err := queries.GetTool(t.Context(), "bomb:echo"); err != nil {
		t.Fatalf("previous tool row disappeared: %v", err)
	}
}

// A transient failure leaves the last validated generation and its
// skipped list alone.
func TestTransientFailureLeavesSkippedTools(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t, mcptest.WithSchemaDepth(64))
	seedServer(t, sqlDB, "helper", srv.URL)

	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("first discover: %v", err)
	}
	before, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	srv.Close()
	_, err = discover(t, sqlDB, manager, store, "helper")
	var catalogErr *mcp.CatalogError
	if err == nil || errors.As(err, &catalogErr) {
		t.Fatalf("dead-server discover err = %v, want a transient failure", err)
	}
	after, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil {
		t.Fatalf("read row after failure: %v", err)
	}
	if after.SkippedTools != before.SkippedTools || after.CatalogState != before.CatalogState {
		t.Fatalf("transient failure changed skipped %s state %s, want %s and %s",
			after.SkippedTools, after.CatalogState, before.SkippedTools, before.CatalogState)
	}
}

// A skipped tool's catalog row is pruned like a vanished tool's; when a
// later refresh admits it again, it comes back disabled.
func TestSkippedToolRowIsPrunedAndReturnsDisabled(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t, mcptest.WithToolNames("fresh"))
	seedServer(t, sqlDB, "helper", srv.URL)

	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("first discover: %v", err)
	}
	if _, err := queries.ToggleToolEnabled(t.Context(), db.ToggleToolEnabledParams{
		Enabled: 1, ID: "helper:echo",
	}); err != nil {
		t.Fatalf("enable echo: %v", err)
	}
	deep := strings.Repeat(`{"type":"array","items":`, 64) + `{"type":"string"}` + strings.Repeat("}", 64)
	srv.SetEcho("", deep)
	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("skipping discover: %v", err)
	}
	if _, err := queries.GetTool(t.Context(), "helper:echo"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a skipped tool kept its row: %v", err)
	}
	srv.SetEcho("", "")
	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("return discover: %v", err)
	}
	echo, err := queries.GetTool(t.Context(), "helper:echo")
	if err != nil {
		t.Fatalf("returned tool missing: %v", err)
	}
	if echo.Enabled != 0 {
		t.Fatalf("returned tool enabled = %d, want 0", echo.Enabled)
	}
	row, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	if row.SkippedTools != `{"total":0,"tools":[]}` {
		t.Fatalf("skipped_tools = %s, want an empty list", row.SkippedTools)
	}
}

// A publication stores the skipped list beside the generation; a fenced
// rejection leaves the stored list alone.
func TestStaleGenerationLeavesSkippedTools(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store := newStore(t, sqlDB)
	srv := mcptest.Start(t)
	row := seedServer(t, sqlDB, "helper", srv.URL)

	cfg, err := mcpserver.Config(t.Context(), row, store, nil)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	listed := []mcp.ListedTool{{Remote: "echo", Description: "d", DefinitionJSON: `{}`}}
	first := mcp.SkippedTools{Total: 1, Tools: []mcp.SkippedTool{{Position: 2, Name: "deep", Message: "input schema nests deeper than 32 levels"}}}
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", cfg, listed, "Use me.", first, false); err != nil {
		t.Fatalf("publish: %v", err)
	}
	stored, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	want := `{"total":1,"tools":[{"position":2,"name":"deep","message":"input schema nests deeper than 32 levels"}]}`
	if stored.SkippedTools != want {
		t.Fatalf("skipped_tools = %s, want %s", stored.SkippedTools, want)
	}

	stale := cfg
	stale.URL = "http://127.0.0.1:9/mcp"
	other := mcp.SkippedTools{Total: 1, Tools: []mcp.SkippedTool{{Position: 3, Name: "other", Message: "has no name"}}}
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", stale, listed, "Replaced.", other, false); err == nil {
		t.Fatal("stale generation published")
	}
	stored, err = queries.GetMcpServer(t.Context(), "helper")
	if err != nil {
		t.Fatalf("read row after rejection: %v", err)
	}
	if stored.SkippedTools != want {
		t.Fatalf("a rejected publish overwrote the skipped list: %s", stored.SkippedTools)
	}
}

func TestEncodeSkippedToolsRoundTrip(t *testing.T) {
	if got, want := mcpserver.EncodeSkippedTools(mcp.SkippedTools{}), `{"total":0,"tools":[]}`; got != want {
		t.Fatalf("empty encode = %s, want %s", got, want)
	}
	empty, err := mcpserver.DecodeSkippedTools(`{"total":0,"tools":[]}`)
	if err != nil || empty.Total != 0 || empty.Tools == nil {
		t.Fatalf("empty decode = %+v err %v, want total 0 and an empty array", empty, err)
	}
	one := `{"total":1,"tools":[{"position":2,"name":"deep","message":"input schema nests deeper than 32 levels"}]}`
	decoded, err := mcpserver.DecodeSkippedTools(one)
	if err != nil {
		t.Fatalf("decode one: %v", err)
	}
	if got := mcpserver.EncodeSkippedTools(decoded); got != one {
		t.Fatalf("round trip = %s, want %s", got, one)
	}
	for _, raw := range []string{`[]`, `not json`} {
		if _, err := mcpserver.DecodeSkippedTools(raw); err == nil {
			t.Fatalf("DecodeSkippedTools(%q) accepted", raw)
		}
	}
}

// Two servers with adjacent ids ("a" reporting "b_c", "a_b" reporting
// "c") both publish and their tools dispatch under their own remote
// names: identity is the exact catalog row, so neither generation is
// rejected or renamed.
func TestCollidingCompositeNamesBothPublish(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	seedServer(t, sqlDB, "a", mcptest.Start(t, mcptest.WithToolNames("b_c")).URL)
	seedServer(t, sqlDB, "a_b", mcptest.Start(t, mcptest.WithToolNames("c")).URL)

	if _, err := discover(t, sqlDB, manager, store, "a"); err != nil {
		t.Fatalf("discover first server: %v", err)
	}
	if _, err := discover(t, sqlDB, manager, store, "a_b"); err != nil {
		t.Fatalf("discover colliding-composite server: %v", err)
	}
	for _, id := range []string{"a", "a_b"} {
		if state := catalogState(t, queries, id); state != mcpserver.CatalogActive {
			t.Fatalf("catalog state for %q = %q, want active", id, state)
		}
	}
	for _, id := range []string{"a:b_c", "a_b:c"} {
		tool, err := queries.GetTool(t.Context(), id)
		if err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if tool.Enabled != 0 {
			t.Fatalf("%s enabled = %d, want 0", id, tool.Enabled)
		}
	}
	for _, own := range []struct{ server, remote string }{
		{"a", "b_c"}, {"a_b", "c"},
	} {
		client, ok := manager.Get(own.server)
		if !ok {
			t.Fatalf("no live client for %q", own.server)
		}
		live, ok := client.InvokableByRemote(own.remote)
		if !ok {
			t.Fatalf("remote %q not live on %q", own.remote, own.server)
		}
		out, err := live.InvokableRun(t.Context(), `{"text":"ping"}`)
		if err != nil {
			t.Fatalf("call %s/%s: %v", own.server, own.remote, err)
		}
		if !strings.Contains(out, "ping") {
			t.Fatalf("call %s/%s = %q, want the echoed text", own.server, own.remote, out)
		}
	}
}

// A publication stores the initialize reply's instructions beside the
// generation; a fenced rejection leaves the stored text alone.
func TestPublishStoresInstructions(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store := newStore(t, sqlDB)
	srv := mcptest.Start(t)
	row := seedServer(t, sqlDB, "helper", srv.URL)

	cfg, err := mcpserver.Config(t.Context(), row, store, nil)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	listed := []mcp.ListedTool{{Remote: "echo", Description: "d", DefinitionJSON: `{}`}}
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", cfg, listed, "Use me.", mcp.SkippedTools{}, false); err != nil {
		t.Fatalf("publish: %v", err)
	}
	stored, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	if stored.Instructions != "Use me." {
		t.Fatalf("instructions = %q, want the published text", stored.Instructions)
	}

	stale := cfg
	stale.URL = "http://127.0.0.1:9/mcp"
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", stale, listed, "Replaced.", mcp.SkippedTools{}, false); err == nil {
		t.Fatal("stale generation published")
	}
	stored, err = queries.GetMcpServer(t.Context(), "helper")
	if err != nil {
		t.Fatalf("read row after rejection: %v", err)
	}
	if stored.Instructions != "Use me." {
		t.Fatalf("a rejected publish overwrote the instructions: %q", stored.Instructions)
	}
}

// The publish fence rejects a generation whose row moved underneath it:
// a disabled server publishes nothing, a changed destination publishes
// nothing.
func TestPublishFenceRejectsStaleGeneration(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store := newStore(t, sqlDB)
	srv := mcptest.Start(t)
	row := seedServer(t, sqlDB, "helper", srv.URL)

	cfg, err := mcpserver.Config(t.Context(), row, store, nil)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	listed := []mcp.ListedTool{{Remote: "echo", Description: "d", DefinitionJSON: `{}`}}

	// Disabled mid-flight.
	if _, err := queries.ToggleMcpServerEnabled(t.Context(), db.ToggleMcpServerEnabledParams{
		Enabled: 0, ID: "helper",
	}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", cfg, listed, "", mcp.SkippedTools{}, false); err == nil {
		t.Fatal("disabled server published a generation")
	}
	if _, err := queries.GetTool(t.Context(), "helper:echo"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("fenced publish wrote a tool: %v", err)
	}
	if _, err := queries.ToggleMcpServerEnabled(t.Context(), db.ToggleMcpServerEnabledParams{
		Enabled: 1, ID: "helper",
	}); err != nil {
		t.Fatalf("re-enable: %v", err)
	}

	// Destination changed mid-flight.
	stale := cfg
	stale.URL = "http://127.0.0.1:9/mcp"
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", stale, listed, "", mcp.SkippedTools{}, false); err == nil {
		t.Fatal("changed destination published a generation")
	}
	// Credential authority changed mid-flight.
	stale = cfg
	stale.Headers = map[string]string{"Authorization": "Bearer new"}
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", stale, listed, "", mcp.SkippedTools{}, false); err == nil {
		t.Fatal("changed credential authority published a generation")
	}
	// Credential values rotated mid-flight: same key names, new values —
	// the fence unseals the stored set and compares it whole.
	blob, err := json.Marshal(mcpserver.Secrets{Headers: map[string]string{"Authorization": "Bearer old"}})
	if err != nil {
		t.Fatalf("encode secrets: %v", err)
	}
	if err := store.Put(t.Context(), vault.NameRuntime, mcpserver.EntryName("helper"), mcpserver.Kind, blob, nil); err != nil {
		t.Fatalf("seal secrets: %v", err)
	}
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", stale, listed, "", mcp.SkippedTools{}, false); err == nil {
		t.Fatal("rotated credential values published a generation")
	}
	// The stored values still publish.
	current := cfg
	current.Headers = map[string]string{"Authorization": "Bearer old"}
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", current, listed, "", mcp.SkippedTools{}, false); err != nil {
		t.Fatalf("current generation rejected: %v", err)
	}
}

// The fence's stdio arms: a process shape changed mid-flight — the
// command, the arguments, the env inheritance, or the sealed env values —
// publishes nothing.
func TestPublishFenceRejectsChangedProcess(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store := newStore(t, sqlDB)
	testdb.SeedMcpServer(t, sqlDB, "helper", "", func(params *db.CreateMcpServerParams) {
		params.ID = "helper"
		params.Transport = "stdio"
		params.Command = sql.NullString{String: "/usr/bin/notes-server", Valid: true}
		params.Args = `["-y"]`
	})
	row, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil {
		t.Fatalf("read server: %v", err)
	}
	cfg, err := mcpserver.Config(t.Context(), row, store, nil)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	listed := []mcp.ListedTool{{Remote: "echo", Description: "d", DefinitionJSON: `{}`}}

	stale := cfg
	stale.Command = "/usr/bin/other-server"
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", stale, listed, "", mcp.SkippedTools{}, false); err == nil {
		t.Fatal("changed command published a generation")
	}
	stale = cfg
	stale.Args = []string{"-x"}
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", stale, listed, "", mcp.SkippedTools{}, false); err == nil {
		t.Fatal("changed args published a generation")
	}
	stale = cfg
	stale.InheritEnv = !stale.InheritEnv
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", stale, listed, "", mcp.SkippedTools{}, false); err == nil {
		t.Fatal("changed env inheritance published a generation")
	}
	// Sealed env values rotated mid-flight: the fence unseals the
	// stored set and compares it whole, exactly as it does for headers.
	blob, err := json.Marshal(mcpserver.Secrets{Env: map[string]string{"NOTES_TOKEN": "old"}})
	if err != nil {
		t.Fatalf("encode secrets: %v", err)
	}
	if err := store.Put(t.Context(), vault.NameRuntime, mcpserver.EntryName("helper"), mcpserver.Kind, blob, nil); err != nil {
		t.Fatalf("seal secrets: %v", err)
	}
	stale = cfg
	stale.Env = map[string]string{"NOTES_TOKEN": "new"}
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", stale, listed, "", mcp.SkippedTools{}, false); err == nil {
		t.Fatal("rotated env values published a generation")
	}
	// The stored values still publish.
	current := cfg
	current.Env = map[string]string{"NOTES_TOKEN": "old"}
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", current, listed, "", mcp.SkippedTools{}, false); err != nil {
		t.Fatalf("current generation rejected: %v", err)
	}
}

// A cached session the remote no longer knows (a server restart) is
// replaced by one freshly validated connection: the next discovery pass
// recovers instead of reporting the dead session forever.
func TestDiscoveryReplacesDeadSession(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	seedServer(t, sqlDB, "helper", srv.URL)

	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("first discover: %v", err)
	}
	if _, err := queries.ToggleToolEnabled(t.Context(), db.ToggleToolEnabledParams{
		Enabled: 1, ID: "helper:echo",
	}); err != nil {
		t.Fatalf("enable discovered tool: %v", err)
	}
	if got := srv.Initializes(); got != 1 {
		t.Fatalf("first discover dialed %d times, want 1", got)
	}

	// The server forgot the session: the cached connection is refused.
	srv.ExpireSession()
	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("recovering discover: %v", err)
	}
	if got := srv.Initializes(); got != 2 {
		t.Fatalf("recovering discover dialed %d times, want a replacement dial", got)
	}
	tool, err := queries.GetTool(t.Context(), "helper:echo")
	if err != nil {
		t.Fatalf("catalog lost its tool: %v", err)
	}
	if tool.Enabled != 1 {
		t.Fatalf("recovered tool enabled = %d, want the stored switch untouched (1)", tool.Enabled)
	}
	if state := catalogState(t, queries, "helper"); state != mcpserver.CatalogActive {
		t.Fatalf("catalog state = %q, want active", state)
	}
}

// A reconnect whose re-publish is rejected keeps the previous client
// serving from its committed generation: the replacement commits the
// catalog before it is installed, exactly like a verified publish.
func TestReconnectFailureKeepsServingClient(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	row := seedServer(t, sqlDB, "helper", srv.URL)

	if _, err := mcpserver.Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), row); err != nil {
		t.Fatalf("first discover: %v", err)
	}
	live, ok := manager.Get("helper")
	if !ok {
		t.Fatal("discover did not install a client")
	}

	// The cached session dies, and the row moves before the replacement
	// publishes: the reconnect arm dials, the fence rejects, and the
	// previous client must survive the rejected replacement.
	srv.ExpireSession()
	if err := queries.UpdateMcpServer(t.Context(), db.UpdateMcpServerParams{
		ToolPrefix: "helper",
		Transport:  "http", Args: "[]", EnvKeys: "[]",
		Name:       row.Name,
		Url:        sql.NullString{String: srv.URL + "/moved", Valid: true},
		HeaderKeys: row.HeaderKeys, TimeoutMs: row.TimeoutMs,
		AllowPrivateNetwork: row.AllowPrivateNetwork, AllowPlaintext: row.AllowPlaintext,
		ID: "helper",
	}); err != nil {
		t.Fatalf("move row: %v", err)
	}
	if _, err := mcpserver.Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), row); err == nil {
		t.Fatal("reconnect past a moved row succeeded")
	}
	after, ok := manager.Get("helper")
	if !ok || after != live {
		t.Fatal("rejected re-publish replaced the live client")
	}
	if _, ok := after.InvokableByRemote("echo"); !ok {
		t.Fatal("previous generation stopped serving")
	}
}

// A transient network failure keeps the last validated generation active:
// only an observed security violation pauses the catalog.
func TestTransientFailureKeepsCatalogActive(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	good := mcptest.Start(t)
	seedServer(t, sqlDB, "helper", good.URL)

	if _, err := discover(t, sqlDB, manager, store, "helper"); err != nil {
		t.Fatalf("first discover: %v", err)
	}
	if err := queries.UpdateMcpServer(t.Context(), db.UpdateMcpServerParams{
		ToolPrefix: "helper",
		Transport:  "http", Args: "[]", EnvKeys: "[]",
		Name:                "helper",
		Url:                 sql.NullString{String: "http://127.0.0.1:1/mcp", Valid: true},
		HeaderKeys:          "[]",
		TimeoutMs:           sql.NullInt64{Int64: 500, Valid: true},
		AllowPrivateNetwork: 1, AllowPlaintext: 1, ID: "helper",
	}); err != nil {
		t.Fatalf("break row: %v", err)
	}
	manager.Close("helper")

	_, err := discover(t, sqlDB, manager, store, "helper")
	var catalogErr *mcp.CatalogError
	if err == nil || errors.As(err, &catalogErr) {
		t.Fatalf("dead endpoint err = %v, want a transient failure", err)
	}
	if state := catalogState(t, queries, "helper"); state != mcpserver.CatalogActive {
		t.Fatalf("catalog state = %q, want active after a transient failure", state)
	}
	if _, err := queries.GetTool(t.Context(), "helper:echo"); err != nil {
		t.Fatalf("transient failure pruned the last generation: %v", err)
	}
}

// Diagnostics carry a static code plus a sanitized, bounded detail —
// never an error body.
func TestDiagnosticsSanitizedAndCoded(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t, mcptest.WithStatus(500))
	seedServer(t, sqlDB, "helper", srv.URL)

	if _, err := discover(t, sqlDB, manager, store, "helper"); err == nil {
		t.Fatal("500 endpoint discovered")
	}
	row, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil || !row.LastError.Valid {
		t.Fatalf("diagnostics missing: %+v err %v", row.LastError, err)
	}
	if !strings.HasPrefix(row.LastError.String, mcp.CodeTransient+":") {
		t.Fatalf("last_error = %q, want the transient code", row.LastError.String)
	}
	for _, leaked := range []string{mcptest.PatternCanary} {
		if strings.Contains(row.LastError.String, leaked) {
			t.Fatalf("diagnostics carry a raw credential: %q", row.LastError.String)
		}
	}
	if len(row.LastError.String) > 1200 {
		t.Fatalf("diagnostics not bounded: %d bytes", len(row.LastError.String))
	}
}

// Publication is staged — a failed catalog write leaves the previous
// committed implementation serving, not a replacement under an older
// approved definition.
func TestFailedUpsertKeepsOldGeneration(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	row := seedServer(t, sqlDB, "helper", srv.URL)

	if _, err := mcpserver.Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), row); err != nil {
		t.Fatalf("first discover: %v", err)
	}
	client, ok := manager.Get("helper")
	if !ok {
		t.Fatal("discover did not install a client")
	}
	before, ok := client.InvokableByRemote("echo")
	if !ok {
		t.Fatal("echo not cached after discovery")
	}
	beforeInfo, err := before.Info(t.Context())
	if err != nil {
		t.Fatalf("info: %v", err)
	}

	// The endpoint advertises a new definition, then the row moves before
	// the publish: the fence rejects the generation.
	srv.SetEcho("changed description", `{"type":"object","properties":{"text":{"type":"string"}}}`)
	if _, err := client.SyncStaged(t.Context()); err != nil {
		t.Fatalf("staged sync: %v", err)
	}
	if err := queries.UpdateMcpServer(t.Context(), db.UpdateMcpServerParams{
		ToolPrefix: "helper",
		Transport:  "http", Args: "[]", EnvKeys: "[]",
		Name:       row.Name,
		Url:        sql.NullString{String: srv.URL + "/moved", Valid: true},
		HeaderKeys: row.HeaderKeys, TimeoutMs: row.TimeoutMs,
		AllowPrivateNetwork: row.AllowPrivateNetwork, AllowPlaintext: row.AllowPlaintext,
		ID: "helper",
	}); err != nil {
		t.Fatalf("move row: %v", err)
	}
	if _, err := mcpserver.Publish(t.Context(), sqlDB, store, row, client); err == nil {
		t.Fatal("publish past a moved row succeeded")
	}
	if _, ok := client.StagedListing(); ok {
		t.Fatal("rejected generation stayed staged")
	}
	after, ok := client.InvokableByRemote("echo")
	if !ok {
		t.Fatal("failed publish dropped the live tool")
	}
	afterInfo, err := after.Info(t.Context())
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	if afterInfo.Desc != beforeInfo.Desc {
		t.Fatalf("live description = %q, want the previous generation %q",
			afterInfo.Desc, beforeInfo.Desc)
	}
}

// A staged listing is published instead of listing the server twice.
func TestPublishReusesStagedListing(t *testing.T) {
	sqlDB := testdb.Open(t, true)

	store := newStore(t, sqlDB)
	srv := mcptest.Start(t)
	row := seedServer(t, sqlDB, "helper", srv.URL)

	cfg, err := mcpserver.Config(t.Context(), row, store, nil)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	client, err := mcp.BoundedDial(t.Context(), cfg)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.SyncStaged(t.Context()); err != nil {
		t.Fatalf("staged sync: %v", err)
	}
	if _, err := mcpserver.Publish(t.Context(), sqlDB, store, row, client); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := srv.Lists(); got != 1 {
		t.Fatalf("tools/list requests = %d, want 1 (the staged listing)", got)
	}
	if _, ok := client.InvokableByRemote("echo"); !ok {
		t.Fatal("publish did not commit the staged generation")
	}
}

// A verified publish commits the catalog before installing the
// candidate: a rejected generation leaves the manager untouched — the
// previous client keeps serving — and the candidate stays uninstalled.
func TestPublishVerifiedRejectKeepsServingClient(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	srv := mcptest.Start(t)
	row := seedServer(t, sqlDB, "helper", srv.URL)

	if _, err := mcpserver.Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), row); err != nil {
		t.Fatalf("first discover: %v", err)
	}
	live, ok := manager.Get("helper")
	if !ok {
		t.Fatal("discover did not install a client")
	}

	cfg, err := mcpserver.Config(t.Context(), row, store, nil)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	candidate, err := mcp.BoundedDial(t.Context(), cfg)
	if err != nil {
		t.Fatalf("dial candidate: %v", err)
	}
	t.Cleanup(func() { _ = candidate.Close() })
	if _, err := candidate.SyncStaged(t.Context()); err != nil {
		t.Fatalf("stage candidate: %v", err)
	}

	// The row moves before the publish: the fence rejects the generation.
	if err := queries.UpdateMcpServer(t.Context(), db.UpdateMcpServerParams{
		ToolPrefix: "helper",
		Transport:  "http", Args: "[]", EnvKeys: "[]",
		Name:       row.Name,
		Url:        sql.NullString{String: srv.URL + "/moved", Valid: true},
		HeaderKeys: row.HeaderKeys, TimeoutMs: row.TimeoutMs,
		AllowPrivateNetwork: row.AllowPrivateNetwork, AllowPlaintext: row.AllowPlaintext,
		ID: "helper",
	}); err != nil {
		t.Fatalf("move row: %v", err)
	}
	if _, err := mcpserver.PublishVerified(t.Context(), sqlDB, store, manager, row, candidate, false); err == nil {
		t.Fatal("verified publish past a moved row succeeded")
	}
	if _, ok := candidate.StagedListing(); ok {
		t.Fatal("rejected candidate stayed staged")
	}
	after, ok := manager.Get("helper")
	if !ok || after != live {
		t.Fatal("rejected publish replaced the live client")
	}
	if _, ok := after.InvokableByRemote("echo"); !ok {
		t.Fatal("previous generation stopped serving")
	}
}

// Definition review digests: the first publish seeds the baseline (no
// change), a same-content republish in different key order or spacing
// still reads as unchanged, and a real content change moves only the
// definition digest — the reviewed baseline stays.
func TestDefinitionDigests(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := newStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	row := seedServer(t, sqlDB, "helper", mcptest.Start(t).URL)

	cfg, err := mcpserver.Config(t.Context(), row, store, nil)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	publish := func(definitionJSON string) {
		t.Helper()
		listed := []mcp.ListedTool{{Remote: "echo", Description: "d", DefinitionJSON: definitionJSON}}
		if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, "helper", cfg, listed, "", mcp.SkippedTools{}, true); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}

	publish(`{"b":1,"a":2}`)
	baseline, err := queries.GetTool(t.Context(), "helper:echo")
	if err != nil {
		t.Fatalf("read tool: %v", err)
	}
	if baseline.DefinitionDigest == "" || baseline.DefinitionDigest != baseline.ReviewedDigest {
		t.Fatalf("first publish digests = (%q, %q), want equal non-empty baseline",
			baseline.DefinitionDigest, baseline.ReviewedDigest)
	}

	publish("{\n  \"a\": 2,\n  \"b\": 1\n}")
	reordered, err := queries.GetTool(t.Context(), "helper:echo")
	if err != nil {
		t.Fatalf("read reordered tool: %v", err)
	}
	if reordered.DefinitionDigest != baseline.DefinitionDigest {
		t.Fatalf("reordered definition changed the digest: %q != %q",
			reordered.DefinitionDigest, baseline.DefinitionDigest)
	}

	publish(`{"a":2,"b":3}`)
	changed, err := queries.GetTool(t.Context(), "helper:echo")
	if err != nil {
		t.Fatalf("read changed tool: %v", err)
	}
	if changed.DefinitionDigest == changed.ReviewedDigest {
		t.Fatal("changed definition left the review baseline equal")
	}
	if changed.ReviewedDigest != baseline.DefinitionDigest {
		t.Fatal("republish moved the reviewed baseline")
	}
}

// An oauth row must never resolve as manual: a missing grant resolver
// is an error, and only the explicit static read skips the grant.
func TestConfigRequiresAGrantResolverForOAuthRows(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	testdb.SeedMcpServer(t, sqlDB, "helper", "http://127.0.0.1:1/mcp", func(params *db.CreateMcpServerParams) {
		params.ID = "helper"
	})
	if n, err := queries.SetMcpServerAuth(t.Context(), db.SetMcpServerAuthParams{
		AuthMode: mcp.AuthModeOAuth, OauthGeneration: "gen-1", HeaderKeys: "[]",
		ID: "helper", ExpectAuthMode: mcp.AuthModeManual,
		ExpectUrl: sql.NullString{String: "http://127.0.0.1:1/mcp", Valid: true},
	}); err != nil || n != 1 {
		t.Fatalf("set auth: rows=%d err=%v", n, err)
	}
	row, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mcpserver.Config(t.Context(), row, newStore(t, sqlDB), nil); err == nil {
		t.Fatal("an oauth row resolved without a grant resolver")
	}
	cfg, err := mcpserver.ConfigStatic(t.Context(), row, newStore(t, sqlDB))
	if err != nil || cfg.AuthMode == mcp.AuthModeOAuth || cfg.Tokens != nil {
		t.Fatalf("static read of an oauth row = %+v, %v; want a manual config", cfg, err)
	}
}

// The cutover's fence is the write's own: the row must still carry
// the endpoint the caller verified against, NULL for a stdio row.
func TestSetMcpServerAuthFencesOnTheStoredEndpoint(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	testdb.SeedMcpServer(t, sqlDB, "helper", "http://127.0.0.1:1/mcp", func(params *db.CreateMcpServerParams) {
		params.ID = "helper"
	})
	cutover := func(expectUrl sql.NullString) int64 {
		n, err := queries.SetMcpServerAuth(t.Context(), db.SetMcpServerAuthParams{
			AuthMode: mcp.AuthModeOAuth, OauthGeneration: "gen-1", HeaderKeys: "[]",
			ID: "helper", ExpectAuthMode: mcp.AuthModeManual, ExpectOauthGeneration: "",
			ExpectUrl: expectUrl,
		})
		if err != nil {
			t.Fatalf("set auth: %v", err)
		}
		return n
	}
	endpoint := sql.NullString{String: "http://127.0.0.1:1/mcp", Valid: true}
	if n := cutover(sql.NullString{String: "http://127.0.0.1:9/other", Valid: true}); n != 0 {
		t.Fatalf("a moved endpoint matched %d rows, want none", n)
	}
	if n := cutover(sql.NullString{}); n != 0 {
		t.Fatalf("a NULL expectation matched %d rows, want none", n)
	}
	if n := cutover(endpoint); n != 1 {
		t.Fatalf("the stored endpoint matched %d rows, want one", n)
	}
}
