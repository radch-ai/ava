// MCP-server rules: the DB-enforced shape of server-owned catalog rows
// -- cascades that uninstall a server completely, discovery sync and
// prune semantics, and the two switches (global, per-agent gate) that
// decide run resolution.
package schema_test

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// schemaTestKey seals the discovery fence's vault reads in these tests.
var schemaTestKey = []byte("0123456789abcdef0123456789abcdef")

// seedMcpServer inserts one server row and returns its id. Approvals
// stay off — these tests toggle them per scenario.
func seedMcpServer(t *testing.T, sqlDB *sql.DB, name string) string {
	t.Helper()
	return testdb.SeedMcpServer(t, sqlDB, name, "https://"+name+".example/mcp",
		func(arg *db.CreateMcpServerParams) {
			arg.AllowPrivateNetwork = 0
			arg.AllowPlaintext = 0
		})
}

// upsertMcpTool lands one server-owned catalog row through the
// discovery sync path (mcpserver.UpsertListing) -- composite id
// {id}:{remoteName}. The production writer is the only path: the
// insert's SQL constants live there, not in a test twin.
func upsertMcpTool(t *testing.T, sqlDB *sql.DB, id, serverID string) {
	t.Helper()
	row, err := db.New(sqlDB).GetMcpServer(t.Context(), serverID)
	if err != nil {
		t.Fatalf("read server %q: %v", serverID, err)
	}
	master, err := vault.NewMasterAEAD(schemaTestKey)
	if err != nil {
		t.Fatalf("master AEAD: %v", err)
	}
	store, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatalf("vault store: %v", err)
	}
	cfg := mcp.ServerConfig{
		ID:                  serverID,
		Transport:           row.Transport,
		URL:                 row.Url.String,
		Command:             row.Command.String,
		InheritEnv:          row.InheritEnv != 0,
		AllowPrivateNetwork: row.AllowPrivateNetwork != 0,
		AllowPlaintext:      row.AllowPlaintext != 0,
	}
	if cfg.Args, err = mcpserver.DecodeStrings(row.Args); err != nil {
		t.Fatalf("decode args for %q: %v", serverID, err)
	}
	_, remote, _ := strings.Cut(id, ":")
	// The listing unions the server's existing rows: a discovery pass
	// prunes what it does not report, and this helper only ever adds.
	queries := db.New(sqlDB)
	rows, err := queries.ListMcpServerTools(t.Context(), sql.NullString{String: serverID, Valid: true})
	if err != nil {
		t.Fatalf("list %q tools: %v", serverID, err)
	}
	listed := make([]mcp.ListedTool, 0, len(rows)+1)
	for _, existing := range rows {
		if existing.ID == id {
			continue // replaced by the entry below
		}
		listed = append(listed, mcp.ListedTool{
			Remote: existing.Name, Description: existing.Description,
			DefinitionJSON: existing.DefinitionJson,
		})
	}
	listed = append(listed, mcp.ListedTool{Remote: remote, Description: "", DefinitionJSON: "{}"})
	if err := mcpserver.UpsertListing(t.Context(), sqlDB, store, serverID, cfg, listed, "", mcp.SkippedTools{}, true); err != nil {
		t.Fatalf("upsert mcp tool %q: %v", id, err)
	}
}

// enableTool flips one tool's global switch on.
func enableTool(t *testing.T, sqlDB *sql.DB, toolID string) {
	t.Helper()
	if _, err := db.New(sqlDB).ToggleToolEnabled(t.Context(), db.ToggleToolEnabledParams{
		Enabled: 1, ID: toolID,
	}); err != nil {
		t.Fatalf("enable %s: %v", toolID, err)
	}
}

// resolveIDs reads the run's effective tool set for one agent.
func resolveIDs(t *testing.T, sqlDB *sql.DB, agentID string) []string {
	t.Helper()
	rows, err := db.New(sqlDB).ResolveAgentToolsDetailed(t.Context(), agentID)
	if err != nil {
		t.Fatalf("resolve agent tools: %v", err)
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

// sameIDs compares two id sets: ids are opaque, so the query's row order
// is not part of the contract.
func sameIDs(got []string, want ...string) bool {
	slices.Sort(got)
	slices.Sort(want)
	return slices.Equal(got, want)
}

// Deleting a server uninstalls it completely: its catalog rows and,
// through them, every agent opt-out -- two cascade hops.
func TestServerDeleteCascadesToolsAndOptOuts(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	id := seedMcpServer(t, sqlDB, "github")
	seedBuiltinAndAgent(t, sqlDB, "ddg", "a1")
	upsertMcpTool(t, sqlDB, id+":search", id)
	upsertMcpTool(t, sqlDB, id+":issues", id)

	for _, tool := range []string{id + ":search", id + ":issues"} {
		disableTool(t, sqlDB, "a1", tool)
	}

	if n, err := queries.DeleteMcpServer(t.Context(), id); err != nil || n != 1 {
		t.Fatalf("delete server: rows=%d err=%v", n, err)
	}
	if n, err := queries.CountMcpServerTools(t.Context(), sql.NullString{String: id, Valid: true}); err != nil || n != 0 {
		t.Errorf("server tools survived delete: count=%d err=%v", n, err)
	}
	if isDisabled(t, sqlDB, "a1", id+":search") || isDisabled(t, sqlDB, "a1", id+":issues") {
		t.Error("opt-outs survived server delete")
	}
	if countAgentOptOuts(t, sqlDB, "a1") != 0 {
		t.Errorf("opt-outs left behind: %d, want 0", countAgentOptOuts(t, sqlDB, "a1"))
	}
	if _, err := queries.GetMcpServer(t.Context(), id); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("server row survived delete: err=%v", err)
	}
	if countAgentMcps(t, sqlDB, "a1") != 0 {
		t.Error("per-agent server gates survived delete")
	}
}

// Pruning vanished tools removes their rows -- and the opt-outs die
// with them; an empty kept-list prunes everything.
func TestVanishedToolPruneCascadesOptOuts(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	id := seedMcpServer(t, sqlDB, "github")
	seedBuiltinAndAgent(t, sqlDB, "ddg", "a1")
	upsertMcpTool(t, sqlDB, id+":search", id)
	upsertMcpTool(t, sqlDB, id+":issues", id)
	for _, tool := range []string{id + ":search", id + ":issues"} {
		disableTool(t, sqlDB, "a1", tool)
	}

	prune := func(kept string) int64 {
		t.Helper()
		n, err := queries.DeleteVanishedMcpTools(t.Context(), db.DeleteVanishedMcpToolsParams{
			ServerID: sql.NullString{String: id, Valid: true}, KeptIds: kept,
		})
		if err != nil {
			t.Fatalf("prune: %v", err)
		}
		return n
	}

	if n := prune(fmt.Sprintf("[%q]", id+":search")); n != 1 {
		t.Fatalf("prune removed %d rows, want 1", n)
	}
	if isDisabled(t, sqlDB, "a1", id+":issues") {
		t.Error("pruned tool's opt-out survived")
	}
	if !isDisabled(t, sqlDB, "a1", id+":search") {
		t.Error("kept tool's opt-out was disturbed")
	}

	if n := prune(`[]`); n != 1 {
		t.Fatalf("final prune removed %d rows, want 1", n)
	}
	if isDisabled(t, sqlDB, "a1", id+":search") {
		t.Error("empty kept-list left a tool behind")
	}
}

// The server kill switch gates run resolution: a disabled server's
// tools resolve to nothing while built-ins stay live -- same
// inertness as the global tool switch, one join.
func TestDisabledServerResolvesNothing(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	id := seedMcpServer(t, sqlDB, "github")
	seedBuiltinAndAgent(t, sqlDB, "ddg", "a1")
	upsertMcpTool(t, sqlDB, id+":search", id)
	enableTool(t, sqlDB, id+":search")
	approveAgentMcp(t, sqlDB, "a1", id)

	if got := resolveIDs(t, sqlDB, "a1"); !sameIDs(got, "ddg", id+":search") {
		t.Fatalf("resolve before toggle: %v, want ddg and %s:search", got, id)
	}

	if _, err := queries.ToggleMcpServerEnabled(t.Context(), db.ToggleMcpServerEnabledParams{Enabled: 0, ID: id}); err != nil {
		t.Fatalf("disable server: %v", err)
	}
	if got := resolveIDs(t, sqlDB, "a1"); !sameIDs(got, "ddg") {
		t.Fatalf("resolve while disabled: %v, want ddg", got)
	}

	if _, err := queries.ToggleMcpServerEnabled(t.Context(), db.ToggleMcpServerEnabledParams{Enabled: 1, ID: id}); err != nil {
		t.Fatalf("enable server: %v", err)
	}
	if got := resolveIDs(t, sqlDB, "a1"); !sameIDs(got, "ddg", id+":search") {
		t.Fatalf("resolve after re-enable: %v, want ddg and %s:search", got, id)
	}
}

// approveAgentMcp turns the per-agent parent gate on without touching
// any tool choice: configured, choices kept.
func approveAgentMcp(t *testing.T, sqlDB *sql.DB, agentID, serverID string) {
	t.Helper()
	if _, err := db.New(sqlDB).SetAgentMcpEnabled(t.Context(), db.SetAgentMcpEnabledParams{
		AgentID: agentID, ServerID: serverID, Enabled: 1,
	}); err != nil {
		t.Fatalf("approve mcp %s/%s: %v", agentID, serverID, err)
	}
}

func countAgentMcps(t *testing.T, sqlDB *sql.DB, agentID string) int {
	t.Helper()
	var n int
	if err := sqlDB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM agent_mcp_preferences WHERE agent_id = ?`, agentID).Scan(&n); err != nil {
		t.Fatalf("mcp gate count %s: %v", agentID, err)
	}
	return n
}

// The per-agent parent gate gates resolution: a globally enabled tool
// is not enough -- an agent with no gate row resolves none of the
// server's tools, and the agent's own opt-out survives every gate
// toggle (a gate never writes a tool choice).
func TestResolveHonorsParentGate(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	id := seedMcpServer(t, sqlDB, "github")
	seedBuiltinAndAgent(t, sqlDB, "ddg", "a1")
	upsertMcpTool(t, sqlDB, id+":search", id)
	upsertMcpTool(t, sqlDB, id+":issues", id)
	enableTool(t, sqlDB, id+":search")
	enableTool(t, sqlDB, id+":issues")

	// Gate absent: the server's tools resolve to nothing.
	if got := resolveIDs(t, sqlDB, "a1"); !sameIDs(got, "ddg") {
		t.Fatalf("resolve without a gate row: %v, want ddg", got)
	}

	// Gate on: both globally enabled tools inherit, no per-tool rows.
	approveAgentMcp(t, sqlDB, "a1", id)
	if got := resolveIDs(t, sqlDB, "a1"); !sameIDs(got, "ddg", id+":issues", id+":search") {
		t.Fatalf("resolve with gate on: %v, want ddg and both tools", got)
	}
	// One tool opted out, then gate off/on: the opt-out stays.
	disableTool(t, sqlDB, "a1", id+":issues")
	if _, err := queries.SetAgentMcpEnabled(t.Context(), db.SetAgentMcpEnabledParams{AgentID: "a1", ServerID: id, Enabled: 0}); err != nil {
		t.Fatalf("gate off: %v", err)
	}
	if got := resolveIDs(t, sqlDB, "a1"); !sameIDs(got, "ddg") {
		t.Fatalf("resolve with gate off: %v, want ddg", got)
	}
	if _, err := queries.SetAgentMcpEnabled(t.Context(), db.SetAgentMcpEnabledParams{AgentID: "a1", ServerID: id, Enabled: 1}); err != nil {
		t.Fatalf("gate on: %v", err)
	}
	if got := resolveIDs(t, sqlDB, "a1"); !sameIDs(got, "ddg", id+":search") {
		t.Fatalf("resolve after gate re-enable: %v, want ddg and the kept tool (the opt-out must survive)", got)
	}
}

// Deleting an agent takes its parent gates with it.
func TestAgentDeleteCascadesMcpGates(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	id := seedMcpServer(t, sqlDB, "github")
	seedBuiltinAndAgent(t, sqlDB, "ddg", "a1")
	approveAgentMcp(t, sqlDB, "a1", id)

	if _, err := sqlDB.ExecContext(t.Context(), `DELETE FROM agents WHERE id = 'a1'`); err != nil {
		t.Fatalf("delete agent: %v", err)
	}
	if countAgentMcps(t, sqlDB, "a1") != 0 {
		t.Error("gates survived agent delete")
	}
}

// A paused catalog resolves nothing while its rows stay
// listed for inspection -- and an unpause restores availability.
func TestPausedCatalogResolvesNothing(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	id := seedMcpServer(t, sqlDB, "github")
	seedBuiltinAndAgent(t, sqlDB, "ddg", "a1")
	upsertMcpTool(t, sqlDB, id+":search", id)
	enableTool(t, sqlDB, id+":search")
	approveAgentMcp(t, sqlDB, "a1", id)

	if _, err := queries.SetMcpServerState(t.Context(), db.SetMcpServerStateParams{
		CatalogState: "paused", ID: id,
	}); err != nil {
		t.Fatalf("pause catalog: %v", err)
	}
	if got := resolveIDs(t, sqlDB, "a1"); !sameIDs(got, "ddg") {
		t.Fatalf("resolve with a paused catalog: %v, want ddg", got)
	}
	if n, err := queries.CountMcpServerTools(t.Context(), sql.NullString{String: id, Valid: true}); err != nil || n != 1 {
		t.Fatalf("paused catalog lost its rows: count=%d err=%v", n, err)
	}
	if _, err := queries.SetMcpServerState(t.Context(), db.SetMcpServerStateParams{
		CatalogState: "active", ID: id,
	}); err != nil {
		t.Fatalf("unpause catalog: %v", err)
	}
	if got := resolveIDs(t, sqlDB, "a1"); !sameIDs(got, "ddg", id+":search") {
		t.Fatalf("resolve after unpause: %v, want ddg and %s:search", got, id)
	}
}

// The catalog state column is enum-checked: an unknown state cannot be
// stored, so no reader has to guess what it means.
func TestMcpServerCatalogStateChecked(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	id := seedMcpServer(t, sqlDB, "github")
	if _, err := db.New(sqlDB).SetMcpServerState(t.Context(), db.SetMcpServerStateParams{
		CatalogState: "broken", ID: id,
	}); err == nil {
		t.Error("catalog_state 'broken' accepted, want CHECK rejection")
	}
}

// Destination authority and catalog admission default to deny/active:
// a fresh row grants no private-network or plaintext exception and
// starts with an active catalog.
func TestMcpServerPolicyDefaults(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	id := seedMcpServer(t, sqlDB, "github")
	row, err := db.New(sqlDB).GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("get server: %v", err)
	}
	if row.CatalogState != "active" {
		t.Fatalf("fresh row catalog_state = %q, want active", row.CatalogState)
	}
	if row.AllowPrivateNetwork != 0 || row.AllowPlaintext != 0 {
		t.Fatalf("fresh row flags = %d/%d, want 0/0 (default deny)",
			row.AllowPrivateNetwork, row.AllowPlaintext)
	}
}

// The transport column is enum-checked and stdio rows must name a
// command: an unknown transport or a process row without one cannot be
// stored, so no reader has to guess what a row runs. An http row needs
// no command, and a fresh row lands on the http defaults.
func TestMcpServerTransportChecked(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	insert := func(id string, arg db.CreateMcpServerParams) error {
		arg.ID, arg.Name, arg.HeaderKeys = id, id, "[]"
		arg.ToolPrefix = mcp.ServerPrefix(arg.Name)
		return db.New(sqlDB).CreateMcpServer(t.Context(), arg)
	}

	for _, tc := range []struct {
		name string
		arg  db.CreateMcpServerParams
		ok   bool
	}{
		{"sse transport", db.CreateMcpServerParams{Transport: "sse"}, false},
		{"stdio without command", db.CreateMcpServerParams{Transport: "stdio"}, false},
		{"http without command", db.CreateMcpServerParams{Transport: "http",
			Url: sql.NullString{String: "https://a.example/mcp", Valid: true}}, true},
		{"stdio with command", db.CreateMcpServerParams{Transport: "stdio",
			Command: sql.NullString{String: "/bin/true", Valid: true}}, true},
	} {
		err := insert(strings.ReplaceAll(tc.name, " ", "-"), tc.arg)
		if tc.ok && err != nil {
			t.Errorf("%s: rejected, want stored: %v", tc.name, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%s: accepted, want CHECK rejection", tc.name)
		}
	}

	if _, err := sqlDB.ExecContext(t.Context(),
		`INSERT INTO mcp_servers (id, name, tool_prefix, url) VALUES ('defaults', 'defaults', 'defaults', 'https://d.example/mcp')`); err != nil {
		t.Fatalf("insert row with defaulted columns: %v", err)
	}
	row, err := db.New(sqlDB).GetMcpServer(t.Context(), "defaults")
	if err != nil {
		t.Fatalf("get http row: %v", err)
	}
	if row.Transport != "http" || row.Args != "[]" || row.EnvKeys != "[]" ||
		row.InheritEnv != 0 || row.ProcessAck.Valid {
		t.Fatalf("fresh row shape = %q/%q/%q/%d/ack=%q, want http/[]/[]/0/NULL",
			row.Transport, row.Args, row.EnvKeys, row.InheritEnv, row.ProcessAck.String)
	}
}

// The server display name is unique ignoring case; the tool prefix is
// unique ignoring case too, and the id is opaque.
func TestMcpServerNameUniqueIgnoringCase(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedMcpServer(t, sqlDB, "notes-mcp")

	for i, name := range []string{"notes-mcp", "Notes-MCP", "NOTES-MCP"} {
		_, err := sqlDB.Exec(
			`INSERT INTO mcp_servers (id, name, tool_prefix, transport, args, env_keys, header_keys,
			                          catalog_transports, allow_private_network, allow_plaintext, url)
			 VALUES (?, ?, ?, 'http', '[]', '[]', '[]', '[]', 1, 1, 'https://x.example/mcp')`,
			fmt.Sprintf("u%d", i), name, fmt.Sprintf("p%d", i))
		if err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed: mcp_servers.name") {
			t.Errorf("insert %q err = %v, want mcp_servers.name UNIQUE rejection", name, err)
		}
	}
}

// The tool prefix is unique ignoring case: two servers never advertise
// tools under one prefix, and the column is required.
func TestMcpServerToolPrefixUniqueIgnoringCase(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedMcpServer(t, sqlDB, "Notes MCP")

	for _, prefix := range []string{"notes_mcp", "Notes_MCP", "NOTES_MCP"} {
		_, err := sqlDB.Exec(
			`INSERT INTO mcp_servers (id, name, tool_prefix, transport, args, env_keys, header_keys,
			                          catalog_transports, allow_private_network, allow_plaintext, url)
			 VALUES (?, ?, ?, 'http', '[]', '[]', '[]', '[]', 0, 0, 'https://x.example/mcp')`,
			uuid.NewString(), "Other "+prefix, prefix)
		if err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed: mcp_servers.tool_prefix") {
			t.Errorf("insert prefix %q err = %v, want mcp_servers.tool_prefix UNIQUE rejection", prefix, err)
		}
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO mcp_servers (id, name, transport, args, env_keys, header_keys,
		                          catalog_transports, allow_private_network, allow_plaintext, url)
		 VALUES (?, 'No Prefix', 'http', '[]', '[]', '[]', '[]', 0, 0, 'https://x.example/mcp')`,
		uuid.NewString()); err == nil || !strings.Contains(err.Error(), "NOT NULL constraint failed: mcp_servers.tool_prefix") {
		t.Errorf("insert without tool_prefix err = %v, want NOT NULL rejection", err)
	}
}

// Catalog provenance is all-or-nothing on the name: the DB refuses a
// snapshot payload without its registry name, while a named entry may
// keep optional facts absent.
func TestCatalogSnapshotColumnsRequireRegistryName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	base := func(id string) db.CreateMcpServerParams {
		return db.CreateMcpServerParams{
			ID: id, Name: id, ToolPrefix: mcp.ServerPrefix(id), Transport: "http",
			Args: "[]", EnvKeys: "[]", HeaderKeys: "[]",
			Url: sql.NullString{String: "https://" + id + ".example/mcp", Valid: true},
		}
	}

	orphan := base("orphan")
	orphan.CatalogTitle = sql.NullString{String: "Leaked title", Valid: true}
	err := db.New(sqlDB).CreateMcpServer(t.Context(), orphan)
	if err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Fatalf("name-less snapshot payload: err = %v, want CHECK rejection", err)
	}

	named := base("named")
	named.CatalogName = sql.NullString{String: "io.demo/named", Valid: true}
	if err := db.New(sqlDB).CreateMcpServer(t.Context(), named); err != nil {
		t.Fatalf("named snapshot with absent optionals rejected: %v", err)
	}
}
