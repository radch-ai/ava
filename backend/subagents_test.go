package backend_test

// The parent run's subagent surface: the advertisement set (metadata
// only, per agent) and one child run's runtime resolution (override or
// inheritance, never a silent default).

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func newSubagentFixture(t *testing.T) (*sql.DB, *backend.RunService) {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	ctx := context.Background()
	for _, agent := range []string{"parent", "other"} {
		testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
			ID: agent, Name: agent, Icon: "globe",
			SoulPersonality: "p", SoulIdentity: "i",
			OperatingInstructions: "o", ToolsContext: "t",
		})
	}
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "Finds sources and returns cited findings",
		SoulPersonality:         "patient", SoulIdentity: "shelves",
		OperatingInstructions: "cite", ToolsContext: "card",
	})
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "scout", Name: "Scout", Icon: "globe",
		CallingAgentDescription: "Quick lookups",
		SoulPersonality:         "quick", SoulIdentity: "paths",
		OperatingInstructions: "look", ToolsContext: "none",
	})
	// The parent may call the librarian only; the other agent, the scout.
	for _, m := range []struct{ agent, subagent string }{{"parent", "librarian"}, {"other", "scout"}} {
		if _, err := queries.SetAgentSubagentEnabled(ctx, db.SetAgentSubagentEnabledParams{
			AgentID: m.agent, SubagentID: m.subagent, Enabled: 1,
		}); err != nil {
			t.Fatalf("enable %s -> %s: %v", m.agent, m.subagent, err)
		}
	}
	_, _, svc, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	return sqlDB, svc
}

// The advertisement set is the agent's enabled memberships alone, with
// the caller-facing routing text — never another agent's subagents.
func TestEnabledSubagentsListsOnlyEnabledMemberships(t *testing.T) {
	_, svc := newSubagentFixture(t)
	ctx := context.Background()

	refs, err := svc.EnabledSubagents(ctx, "parent")
	if err != nil {
		t.Fatalf("enabled subagents: %v", err)
	}
	if len(refs) != 1 || refs[0] != (backend.SubagentRef{
		ID: "librarian", Name: "Librarian", Description: "Finds sources and returns cited findings",
	}) {
		t.Fatalf("parent refs = %+v, want the librarian alone with its routing text", refs)
	}
	refs, err = svc.EnabledSubagents(ctx, "other")
	if err != nil {
		t.Fatalf("enabled subagents: %v", err)
	}
	if len(refs) != 1 || refs[0].ID != "scout" {
		t.Fatalf("other refs = %+v, want the scout alone", refs)
	}
	// An agent with no membership advertises nothing.
	if refs, err := svc.EnabledSubagents(ctx, "stranger"); err != nil {
		t.Fatalf("stranger's subagents: %v", err)
	} else if len(refs) != 0 {
		t.Fatalf("stranger's subagents = %+v, want none", refs)
	}
}

// The child's model is its explicit override, else the invoking run's
// selection — never the app-wide default behind the caller's back.
func TestSubagentRuntimeResolvesOverrideOrInherits(t *testing.T) {
	sqlDB, svc := newSubagentFixture(t)
	ctx := context.Background()
	for _, provider := range []string{"prov-a", "prov-b"} {
		seedProvider(t, sqlDB, provider, "https://"+provider+".example/v1")
	}
	seedProviderKey(t, sqlDB, "prov-a", "sk-a")
	seedProviderKey(t, sqlDB, "prov-b", "sk-b")
	seedProviderModels(t, sqlDB, "prov-a", `[{"id":"glm-4.7","contextWindow":200000}]`)
	seedProviderModels(t, sqlDB, "prov-b", `[{"id":"other-model","contextWindow":128000}]`)
	inherited := &apitypes.ModelEntry{ID: "glm-4.7", ProviderID: "prov-a"}

	// No override: the invoking run's selection is inherited, and the
	// editable fields come from the subagent's own row.
	runtime, err := svc.SubagentRuntime(ctx, "librarian", inherited)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	if runtime.Model.ProviderID != "prov-a" || runtime.Model.Model != "glm-4.7" || runtime.Model.APIKey != "sk-a" {
		t.Errorf("inherited model = %+v, want prov-a/glm-4.7", runtime.Model)
	}
	if runtime.Config == nil || runtime.Config.ID != "librarian" ||
		runtime.Config.OperatingInstructions == nil || *runtime.Config.OperatingInstructions != "cite" {
		t.Errorf("config = %+v, want the subagent's own prompt fields", runtime.Config)
	}
	if len(runtime.Tools.Impls) == 0 || len(runtime.Tools.Infos) != len(runtime.Tools.Impls) {
		t.Fatalf("tools = %d impls / %d infos", len(runtime.Tools.Impls), len(runtime.Tools.Infos))
	}
	for _, info := range runtime.Tools.Infos {
		if info.Name == "read_tool_output" {
			t.Error("a child's set must not advertise the agent-only read tool")
		}
	}

	// An explicit override wins over inheritance.
	if _, err := sqlDB.ExecContext(ctx,
		`UPDATE subagents SET model = 'other-model', provider_id = 'prov-b' WHERE id = 'librarian'`); err != nil {
		t.Fatalf("set override: %v", err)
	}
	runtime, err = svc.SubagentRuntime(ctx, "librarian", inherited)
	if err != nil {
		t.Fatalf("runtime with override: %v", err)
	}
	if runtime.Model.ProviderID != "prov-b" || runtime.Model.Model != "other-model" || runtime.Model.APIKey != "sk-b" {
		t.Errorf("override model = %+v, want prov-b/other-model", runtime.Model)
	}

	// An override that cannot resolve fails outright — it never falls
	// back to the inherited selection.
	if _, err := sqlDB.ExecContext(ctx,
		`UPDATE subagents SET provider_id = 'prov-gone' WHERE id = 'librarian'`); err != nil {
		t.Fatalf("point override at an unknown provider: %v", err)
	}
	if _, err := svc.SubagentRuntime(ctx, "librarian", inherited); err == nil {
		t.Fatal("unresolvable override succeeded, want an error")
	}

	// No override and nothing to inherit is an error, even with a
	// global default set: inheritance needs an invoking selection.
	if _, err := sqlDB.ExecContext(ctx,
		`UPDATE subagents SET model = NULL, provider_id = NULL WHERE id = 'librarian'`); err != nil {
		t.Fatalf("clear override: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx,
		`INSERT INTO default_model (id, model, provider_id) VALUES (1, 'glm-4.7', 'prov-a')`); err != nil {
		t.Fatalf("set default model: %v", err)
	}
	if _, err := svc.SubagentRuntime(ctx, "librarian", nil); err == nil ||
		!strings.Contains(err.Error(), "no invoking model to inherit") {
		t.Errorf("runtime without inheritance err = %v, want the inheritance error", err)
	}

	// An unknown subagent is reported as such.
	if _, err := svc.SubagentRuntime(ctx, "ghost", inherited); !errors.Is(err, backend.ErrUnknownSubagent) {
		t.Errorf("unknown subagent err = %v, want ErrUnknownSubagent", err)
	}
}
