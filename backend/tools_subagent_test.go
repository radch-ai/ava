package backend_test

// SubagentTools: the agent tool resolution under a subagent owner —
// its own gate and opt-outs decide the set, admission and audit key on
// the subagent, and a child set carries no agent-only read tool. The
// fixtures use a subagent whose id is the agent's, so every assertion
// also proves the two owners stay apart.

import (
	"database/sql"
	"testing"

	"github.com/cloudwego/eino/components/tool"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// seedSubagentTwin installs a subagent configuration with the fixture
// agent's id.
func seedSubagentTwin(t *testing.T, sqlDB *sql.DB) {
	t.Helper()
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "research", Name: "Research", Icon: "globe",
		CallingAgentDescription: "child research",
		SoulPersonality:         "p", SoulIdentity: "i",
		OperatingInstructions: "o", ToolsContext: "t",
	})
}

// implNamed returns one tool's wrapped invokable from a resolved set.
func implNamed(t *testing.T, tools backend.RunTools, name string) (tool.InvokableTool, bool) {
	t.Helper()
	for i, impl := range tools.Impls {
		if tools.Infos[i].Name == name {
			return impl, true
		}
	}
	return nil, false
}

func TestSubagentToolsResolveUnderTheirOwnSettings(t *testing.T) {
	setup := newAdmissionSetup(t, backend.DefaultToolLimits())
	seedSubagentTwin(t, setup.sqlDB)
	queries := db.New(setup.sqlDB)
	ctx := t.Context()
	echo := mcp.ToolName("helper", "echo")

	// Off until this subagent enables the server, while the same-named
	// agent's gate (on since the fixture) admits its own call.
	tools, err := setup.svc.SubagentTools(ctx, "research")
	if err != nil {
		t.Fatalf("subagent tools: %v", err)
	}
	if _, found := implNamed(t, tools, echo); found {
		t.Fatalf("ungated subagent advertises %s", echo)
	}
	// Built-ins ride beside the set for every owner; what the gate
	// decides is the server's tools. A child set carries no internal
	// read tool: no task thread is ever shaken, so it has nothing to
	// restore.
	if _, found := implNamed(t, tools, "read_tool_output"); found {
		t.Fatalf("subagent set advertises the agent-only read tool")
	}
	if _, found := implNamed(t, mustAgentTools(t, setup), echo); !found {
		t.Fatalf("the agent's own set lost %s", echo)
	}

	// Gate on: the fixture tool is admitted under the subagent owner
	// and the audit row names the subagent alone.
	if _, err := queries.SetSubagentMcpEnabled(ctx, db.SetSubagentMcpEnabledParams{
		SubagentID: "research", ServerID: "helper", Enabled: 1,
	}); err != nil {
		t.Fatalf("subagent gate: %v", err)
	}
	tools, err = setup.svc.SubagentTools(ctx, "research")
	if err != nil {
		t.Fatalf("gated subagent tools: %v", err)
	}
	echoImpl, found := implNamed(t, tools, echo)
	if !found {
		t.Fatalf("gated subagent set lacks %s", echo)
	}
	if result, err := echoImpl.InvokableRun(ctx, `{"text":"x"}`); err != nil || result != "x" {
		t.Fatalf("subagent call = (%q, %v), want the echo", result, err)
	}
	var agentCol, subagentCol sql.NullString
	if err := setup.sqlDB.QueryRow(
		`SELECT agent_id, subagent_id FROM tool_audit_events WHERE event = 'admission' ORDER BY id DESC LIMIT 1`,
	).Scan(&agentCol, &subagentCol); err != nil {
		t.Fatalf("read audit subject: %v", err)
	}
	if agentCol.Valid || !subagentCol.Valid || subagentCol.String != "research" {
		t.Fatalf("audit subject = agent %v / subagent %v, want the subagent alone", agentCol, subagentCol)
	}

	// The subagent's opt-out removes the tool from its set only.
	if err := queries.AddSubagentDisabledTool(ctx, db.AddSubagentDisabledToolParams{
		SubagentID: "research", ToolID: "helper:echo",
	}); err != nil {
		t.Fatalf("subagent opt-out: %v", err)
	}
	tools, err = setup.svc.SubagentTools(ctx, "research")
	if err != nil {
		t.Fatalf("opted-out subagent tools: %v", err)
	}
	if _, found := implNamed(t, tools, echo); found {
		t.Fatalf("opted-out subagent still advertises %s", echo)
	}
	if _, found := implNamed(t, mustAgentTools(t, setup), echo); !found {
		t.Fatalf("the agent's set lost %s to the subagent's opt-out", echo)
	}
}

func mustAgentTools(t *testing.T, setup *admissionSetup) backend.RunTools {
	t.Helper()
	tools, err := setup.svc.AgentTools(t.Context(), "research", "user", false)
	if err != nil {
		t.Fatalf("agent tools: %v", err)
	}
	return tools
}
