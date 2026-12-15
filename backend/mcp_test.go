package backend_test

// MCP boot discovery pins the wiring: registry routing, catalog
// upsert/prune, enabled discovery, diagnostics. The server is the
// in-process streamable-HTTP fixture (backend/internal/mcptest).

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcptest"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// bootBackend boots over an already-seeded database; every boot owns its
// MCP clients, so each one registers its own teardown.
func bootBackend(t *testing.T, sqlDB *sql.DB) *backend.RunService {
	t.Helper()
	_, _, svc, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	t.Cleanup(svc.CloseTools)
	return svc
}

// seedMcpServer inserts one HTTP server row pointing at url; the fixture
// listens on loopback, so the destination approval is part of the row.
// The id is the fixture's opaque label: boot discovery never parses it.
func seedMcpServer(t *testing.T, sqlDB *sql.DB, id, url string, timeoutMs int64) {
	t.Helper()
	testdb.SeedMcpServer(t, sqlDB, id, url, func(arg *db.CreateMcpServerParams) {
		arg.ID = id
		arg.Name = "Test " + id
		arg.TimeoutMs = sql.NullInt64{Int64: timeoutMs, Valid: true}
	})
}

// Boot-discovered tools start globally off, run once explicitly enabled,
// keep that state through re-sync/prune, and die with CloseTools.
func TestMcpBootDiscoveryLiveServer(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	ctx := t.Context()
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "research", Name: "Research", Icon: "globe"})
	long := strings.Repeat("x", 90)
	srv := mcptest.Start(t, mcptest.WithToolNames(long))
	seedMcpServer(t, sqlDB, "helper", srv.URL, 5000)

	svc := bootBackend(t, sqlDB)

	// Discovery upserted the server's tools as MCP catalog rows.
	echo, err := queries.GetTool(ctx, "helper:echo")
	if err != nil {
		t.Fatalf("get helper:echo: %v", err)
	}
	if echo.Kind != "mcp" || !echo.ServerID.Valid || echo.ServerID.String != "helper" {
		t.Fatalf("tool row = kind %q server %v", echo.Kind, echo.ServerID)
	}

	// Discovery must not expand an agent's authority on its own.
	if echo.Enabled != 0 {
		t.Fatal("boot-discovered mcp tool installed globally on")
	}
	rows, err := queries.ListAgentTools(ctx, "research")
	if err != nil {
		t.Fatalf("agent view: %v", err)
	}
	var locallyDisabled bool
	for _, row := range rows {
		if row.ID == "helper:echo" {
			locallyDisabled = row.LocallyDisabled
		}
	}
	if locallyDisabled {
		t.Fatal("fresh tool holds a per-agent opt-out")
	}

	// Selecting the server does not bypass a new tool's global switch.
	if _, err := queries.SetAgentMcpEnabled(ctx, db.SetAgentMcpEnabledParams{
		AgentID: "research", ServerID: "helper", Enabled: 1,
	}); err != nil {
		t.Fatalf("approve mcp gate: %v", err)
	}
	gated, err := svc.AgentTools(ctx, "research", "user", false)
	if err != nil {
		t.Fatalf("agent tools before global enable: %v", err)
	}
	for _, remote := range []string{"echo", long} {
		for _, info := range gated.Infos {
			if info.Name == mcp.ToolName("Test_helper", remote) {
				t.Fatalf("globally disabled tool %q entered the run set", remote)
			}
		}
		if _, err := queries.ToggleToolEnabled(ctx, db.ToggleToolEnabledParams{
			Enabled: 1, ID: mcp.CatalogID("helper", remote),
		}); err != nil {
			t.Fatalf("enable %q globally: %v", remote, err)
		}
	}
	resolved, err := svc.AgentTools(ctx, "research", "user", false)
	if err != nil {
		t.Fatalf("agent tools: %v", err)
	}
	for _, remote := range []string{"echo", long} {
		var found tool.InvokableTool
		for i, impl := range resolved.Impls {
			if resolved.Infos[i].Name == mcp.ToolName("Test_helper", remote) {
				found = impl
			}
		}
		if found == nil {
			t.Fatalf("remote tool %q not in the run set: %d tools", remote, len(resolved.Impls))
		}
		out, err := found.InvokableRun(ctx, `{"text":"boot round"}`)
		if err != nil {
			t.Fatalf("run %q: %v", remote, err)
		}
		if out != "boot round" {
			t.Fatalf("result %q = %q, want the bare text", remote, out)
		}
	}

	// Diagnostics: healthy sync recorded, no error.
	server, err := queries.GetMcpServer(ctx, "helper")
	if err != nil {
		t.Fatalf("get server: %v", err)
	}
	if server.LastError.Valid {
		t.Fatalf("healthy sync recorded error %q", server.LastError.String)
	}

	// Prune: a row the server no longer reports cascades away with its
	// agent opt-out on the next boot's sync.
	if _, err := sqlDB.Exec(
		`INSERT INTO tools (id, name, description, kind, server_id, definition_json) VALUES ('helper:ghost', 'ghost', 'stale', 'mcp', 'helper', '{}')`); err != nil {
		t.Fatalf("seed stale tool: %v", err)
	}
	if err := queries.AddAgentDisabledTool(ctx, db.AddAgentDisabledToolParams{
		AgentID: "research", ToolID: "helper:ghost",
	}); err != nil {
		t.Fatalf("opt out of stale tool: %v", err)
	}
	svc.CloseTools()
	bootBackend(t, sqlDB)

	if _, err := queries.GetTool(ctx, "helper:ghost"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale tool survived prune: %v", err)
	}
	tools, err := queries.ListAgentTools(ctx, "research")
	if err != nil {
		t.Fatalf("list agent tools: %v", err)
	}
	for _, at := range tools {
		if at.ID == "helper:ghost" {
			t.Fatal("stale tool still in the agent's list after prune")
		}
	}
}

// A rename reaches the very next prompt: names are built per turn from
// the stored prefix, not fixed at discovery.
func TestRenameChangesTheNextPromptNames(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	ctx := t.Context()
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "research", Name: "Research", Icon: "globe"})
	srv := mcptest.Start(t)
	seedMcpServer(t, sqlDB, "helper", srv.URL, 5000)
	svc := bootBackend(t, sqlDB)

	if _, err := queries.SetAgentMcpEnabled(ctx, db.SetAgentMcpEnabledParams{
		AgentID: "research", ServerID: "helper", Enabled: 1,
	}); err != nil {
		t.Fatalf("approve mcp gate: %v", err)
	}
	if _, err := queries.ToggleToolEnabled(ctx, db.ToggleToolEnabledParams{
		Enabled: 1, ID: mcp.CatalogID("helper", "echo"),
	}); err != nil {
		t.Fatalf("enable echo: %v", err)
	}

	resolved, err := svc.AgentTools(ctx, "research", "user", false)
	if err != nil {
		t.Fatalf("agent tools: %v", err)
	}
	if !advertises(resolved, "Test_helper__echo") {
		t.Fatalf("first-prompt names = %v, want Test_helper__echo", advertisedNames(resolved))
	}
	if len(resolved.Servers) != 1 || resolved.Servers[0] != (backend.RunServer{
		ID: "helper", Name: "Test helper", Prefix: "Test_helper",
	}) {
		t.Fatalf("servers = %+v", resolved.Servers)
	}

	row, err := queries.GetMcpServer(ctx, "helper")
	if err != nil {
		t.Fatalf("get server: %v", err)
	}
	if err := queries.UpdateMcpServer(ctx, db.UpdateMcpServerParams{
		ID: row.ID, Name: "Renamed Helper", ToolPrefix: mcp.ServerPrefix("Renamed Helper"),
		Transport: row.Transport, Command: row.Command, Args: row.Args, EnvKeys: row.EnvKeys,
		InheritEnv: row.InheritEnv, ProcessAck: row.ProcessAck, Url: row.Url,
		HeaderKeys: row.HeaderKeys, TimeoutMs: row.TimeoutMs,
		AllowPrivateNetwork: row.AllowPrivateNetwork, AllowPlaintext: row.AllowPlaintext,
		CatalogName: row.CatalogName, CatalogTitle: row.CatalogTitle,
		CatalogDescription: row.CatalogDescription, CatalogIconUrl: row.CatalogIconUrl,
		CatalogTransports: row.CatalogTransports, CatalogRepositoryUrl: row.CatalogRepositoryUrl,
		CatalogWebsiteUrl: row.CatalogWebsiteUrl, CatalogVersion: row.CatalogVersion,
	}); err != nil {
		t.Fatalf("rename: %v", err)
	}

	renamed, err := svc.AgentTools(ctx, "research", "user", false)
	if err != nil {
		t.Fatalf("agent tools after rename: %v", err)
	}
	if !advertises(renamed, "Renamed_Helper__echo") {
		t.Fatalf("post-rename names = %v, want Renamed_Helper__echo", advertisedNames(renamed))
	}
	if renamed.Servers[0].Name != "Renamed Helper" || renamed.Servers[0].Prefix != "Renamed_Helper" {
		t.Fatalf("post-rename servers = %+v", renamed.Servers)
	}
	if _, err := queries.GetTool(ctx, mcp.CatalogID("helper", "echo")); err != nil {
		t.Fatalf("rename moved the catalog id: %v", err)
	}
}

// Two tools of one server whose names sanitise alike stay as they are:
// both publish, advertise the shared model-facing name, and each call
// reaches its own remote tool.
func TestSameServerSanitisedNamesBothDispatch(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	ctx := t.Context()
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "research", Name: "Research", Icon: "globe"})
	srv := mcptest.Start(t, mcptest.WithToolNames("notes.search", "notes_search"), mcptest.WithToolNameResults())
	seedMcpServer(t, sqlDB, "helper", srv.URL, 5000)
	svc := bootBackend(t, sqlDB)

	if _, err := queries.SetAgentMcpEnabled(ctx, db.SetAgentMcpEnabledParams{
		AgentID: "research", ServerID: "helper", Enabled: 1,
	}); err != nil {
		t.Fatalf("approve mcp gate: %v", err)
	}
	for _, remote := range []string{"notes.search", "notes_search"} {
		if _, err := queries.ToggleToolEnabled(ctx, db.ToggleToolEnabledParams{
			Enabled: 1, ID: mcp.CatalogID("helper", remote),
		}); err != nil {
			t.Fatalf("enable %q: %v", remote, err)
		}
		if _, err := queries.GetTool(ctx, mcp.CatalogID("helper", remote)); err != nil {
			t.Fatalf("catalog row for remote %q: %v", remote, err)
		}
	}
	prefix := mcp.ServerPrefix("Test helper")
	want := mcp.ToolName(prefix, "notes.search")
	if other := mcp.ToolName(prefix, "notes_search"); other != want {
		t.Fatalf("fixture names do not collide: %q vs %q", want, other)
	}

	resolved, err := svc.AgentTools(ctx, "research", "user", false)
	if err != nil {
		t.Fatalf("agent tools: %v", err)
	}
	advertised := 0
	reached := map[string]bool{}
	for i, info := range resolved.Infos {
		if info.Name != want {
			continue
		}
		advertised++
		out, err := resolved.Impls[i].InvokableRun(ctx, `{}`)
		if err != nil {
			t.Fatalf("same-name tool call: %v", err)
		}
		reached[out] = true
	}
	if advertised != 2 {
		t.Fatalf("advertised %d tools under %q, want both", advertised, want)
	}
	if len(reached) != 2 || !reached["notes.search"] || !reached["notes_search"] {
		t.Fatalf("same-name dispatch reached %v, want both fixture remotes", reached)
	}
}

// Boot discovery stores the server's initialize instructions, and the
// turn's RunServer carries the stored text for the prompt section.
func TestBootStoresInstructionsAndAgentToolsCarriesThem(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	ctx := t.Context()
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "research", Name: "Research", Icon: "globe"})
	const text = "Use the echo tool.\nSecond line."
	srv := mcptest.Start(t, mcptest.WithInstructions(text))
	seedMcpServer(t, sqlDB, "helper", srv.URL, 5000)

	svc := bootBackend(t, sqlDB)
	row, err := queries.GetMcpServer(ctx, "helper")
	if err != nil {
		t.Fatalf("read boot row: %v", err)
	}
	if row.Instructions != text {
		t.Fatalf("boot stored instructions = %q, want %q", row.Instructions, text)
	}
	if _, err := queries.SetAgentMcpEnabled(ctx, db.SetAgentMcpEnabledParams{
		AgentID: "research", ServerID: "helper", Enabled: 1,
	}); err != nil {
		t.Fatalf("approve mcp gate: %v", err)
	}
	if _, err := queries.ToggleToolEnabled(ctx, db.ToggleToolEnabledParams{
		Enabled: 1, ID: mcp.CatalogID("helper", "echo"),
	}); err != nil {
		t.Fatalf("enable echo: %v", err)
	}
	resolved, err := svc.AgentTools(ctx, "research", "user", false)
	if err != nil {
		t.Fatalf("agent tools: %v", err)
	}
	if len(resolved.Servers) != 1 {
		t.Fatalf("servers = %+v, want one", resolved.Servers)
	}
	want := backend.RunServer{
		ID: "helper", Name: "Test helper", Prefix: "Test_helper", Instructions: text,
	}
	if resolved.Servers[0] != want {
		t.Fatalf("server = %+v, want %+v", resolved.Servers[0], want)
	}
}

func advertises(tts backend.RunTools, name string) bool {
	for _, info := range tts.Infos {
		if info.Name == name {
			return true
		}
	}
	return false
}

func advertisedNames(tts backend.RunTools) []string {
	names := make([]string, 0, len(tts.Infos))
	for _, info := range tts.Infos {
		names = append(names, info.Name)
	}
	return names
}

// A dead server never fails boot: its row explains itself, and no tools
// are listed.
func TestMcpBootSurvivesDeadServer(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	seedMcpServer(t, sqlDB, "dead", "http://127.0.0.1:1/mcp", 300)

	bootBackend(t, sqlDB)

	server, err := queries.GetMcpServer(t.Context(), "dead")
	if err != nil {
		t.Fatalf("get server: %v", err)
	}
	if !server.LastError.Valid || !strings.Contains(server.LastError.String, "mcp server dead") {
		t.Fatalf("last_error = %v, want the connect failure", server.LastError)
	}
	count, err := queries.CountMcpServerTools(t.Context(), sql.NullString{String: "dead", Valid: true})
	if err != nil {
		t.Fatalf("count tools: %v", err)
	}
	if count != 0 {
		t.Fatalf("dead server listed %d tools", count)
	}
}

// The kill switch skips a disabled server entirely: no connect, no
// discovery, no diagnostics write.
func TestMcpDisabledServerNeverAttempted(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t)
	seedMcpServer(t, sqlDB, "off", srv.URL, 5000)
	if _, err := queries.ToggleMcpServerEnabled(t.Context(), db.ToggleMcpServerEnabledParams{Enabled: 0, ID: "off"}); err != nil {
		t.Fatalf("disable: %v", err)
	}

	bootBackend(t, sqlDB)

	if count, err := queries.CountMcpServerTools(t.Context(), sql.NullString{String: "off", Valid: true}); err != nil || count != 0 {
		t.Fatalf("disabled server listed %d tools (err %v)", count, err)
	}
	if srv.Initializes() != 0 {
		t.Fatalf("disabled server was dialed %d times", srv.Initializes())
	}
}
