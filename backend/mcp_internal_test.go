package backend

// The per-turn tool-name copy stays per turn: AgentTools never mutates
// the registry's cached *schema.ToolInfo, and each turn's Infos and
// wrapped implementation agree on the advertised name.

import (
	"bytes"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcptest"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func TestAgentToolsDoesNotMutateRegistryToolInfo(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "research", Name: "Research", Icon: "globe"})
	srv := mcptest.Start(t)
	helperID := testdb.SeedMcpServer(t, sqlDB, "Helper", srv.URL)
	_, _, svc, err := New(sqlDB, zerolog.Nop(), bytes.Repeat([]byte{0x42}, 32),
		DefaultToolLimits(), "", nil, OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(svc.CloseTools)
	queries := db.New(sqlDB)
	ctx := t.Context()
	if _, err := queries.SetAgentMcpEnabled(ctx, db.SetAgentMcpEnabledParams{
		AgentID: "research", ServerID: helperID, Enabled: 1,
	}); err != nil {
		t.Fatalf("approve mcp gate: %v", err)
	}
	if _, err := queries.ToggleToolEnabled(ctx, db.ToggleToolEnabledParams{
		Enabled: 1, ID: mcp.CatalogID(helperID, "echo"),
	}); err != nil {
		t.Fatalf("enable echo: %v", err)
	}

	client, ok := svc.registry.MCP().Get(helperID)
	if !ok {
		t.Fatalf("no live client for %q", helperID)
	}
	raw, ok := client.InvokableByRemote("echo")
	if !ok {
		t.Fatal("echo not cached on the client")
	}
	rawInfo, err := raw.Info(ctx)
	if err != nil {
		t.Fatalf("raw info: %v", err)
	}
	if rawInfo.Name != "echo" {
		t.Fatalf("adapter info name = %q, want remote name", rawInfo.Name)
	}

	want := mcp.ToolName(mcp.ServerPrefix("Helper"), "echo")
	resolved, err := svc.AgentTools(ctx, "research", "user", false)
	if err != nil {
		t.Fatalf("agent tools: %v", err)
	}
	idx := -1
	for i, info := range resolved.Infos {
		if info.Name == want {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("turn names = %v, want %q", resolved.Infos, want)
	}
	wrapperInfo, err := resolved.Impls[idx].Info(ctx)
	if err != nil {
		t.Fatalf("wrapper info: %v", err)
	}
	if wrapperInfo.Name != resolved.Infos[idx].Name {
		t.Fatalf("wrapper name = %q, Infos name = %q", wrapperInfo.Name, resolved.Infos[idx].Name)
	}

	if _, err := svc.AgentTools(ctx, "research", "user", false); err != nil {
		t.Fatalf("second agent tools: %v", err)
	}
	if resolved.Infos[idx].Name != want || wrapperInfo.Name != want {
		t.Fatalf("first turn renamed: Infos=%q wrapper=%q, want %q",
			resolved.Infos[idx].Name, wrapperInfo.Name, want)
	}
	afterInfo, err := raw.Info(ctx)
	if err != nil {
		t.Fatalf("raw info after turns: %v", err)
	}
	if afterInfo != rawInfo || afterInfo.Name != "echo" {
		t.Fatalf("registry Info mutated: pointer changed=%v name=%q", afterInfo != rawInfo, afterInfo.Name)
	}
}
