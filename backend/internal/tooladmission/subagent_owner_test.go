package tooladmission_test

// The subagent as a settings owner: a child run's calls authorize,
// audit, and revoke under the subagent configuration — never under an
// agent with the same textual id.

import (
	"bytes"
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/tooladmission"
)

// seedSameNamedSubagent installs a subagent configuration whose id is
// the harness agent's: every rule below must keep the two apart.
func seedSameNamedSubagent(t *testing.T, h *harness) tooladmission.Options {
	t.Helper()
	testdb.SeedSubagent(t, h.sqlDB, db.CreateSubagentParams{
		ID: "a1", Name: "Subagent 1", Icon: "globe",
		CallingAgentDescription: "child work",
		SoulPersonality:         "p", SoulIdentity: "i",
		OperatingInstructions: "o", ToolsContext: "t",
	})
	return tooladmission.Options{
		SubagentID: "a1",
		ServerID:   "gh",
		CatalogID:  "gh:search",
		Timeout:    time.Second,
	}
}

// latestSubject reads the owner named by the newest audit row.
func latestSubject(t *testing.T, h *harness) (agent, subagent sql.NullString) {
	t.Helper()
	if err := h.sqlDB.QueryRow(
		`SELECT agent_id, subagent_id FROM tool_audit_events ORDER BY id DESC LIMIT 1`,
	).Scan(&agent, &subagent); err != nil {
		t.Fatalf("read latest audit subject: %v", err)
	}
	return agent, subagent
}

// The subagent's own gate and opt-out decide its calls; the same-named
// agent's settings are never read; the audit row names the subagent.
func TestSubagentOwnerAuthorizesUnderItsOwnSettings(t *testing.T) {
	h := newHarness(t, tooladmission.DefaultLimits())
	opts := seedSameNamedSubagent(t, h)
	ctx := t.Context()
	fake := &fakeTool{run: func(context.Context, string) (string, error) { return "ran", nil }}
	wrapped := h.admitter.Wrap(fake, fake.toolInfo(), opts)

	// The server gate is off for the subagent: denied, never
	// dispatched — while the agent's gate, on since the harness, admits
	// its own call to the same tool.
	if result, err := wrapped.InvokableRun(ctx, `{"q":"x"}`); err != nil {
		t.Fatalf("ungated subagent call errored: %v", err)
	} else if code := noticeReason(t, result); code != tooladmission.CodePolicyDenied {
		t.Fatalf("ungated subagent denial code = %q, want policy_denied", code)
	}
	if fake.calls.Load() != 0 {
		t.Fatalf("denied subagent call dispatched %d times", fake.calls.Load())
	}
	if result, err := h.wrap(fake).InvokableRun(ctx, `{"q":"x"}`); err != nil || result != "ran" {
		t.Fatalf("agent call = (%q, %v), want admitted", result, err)
	}

	// Gate on: admitted, and the audit row names the subagent alone.
	if _, err := h.queries.SetSubagentMcpEnabled(ctx, db.SetSubagentMcpEnabledParams{
		SubagentID: "a1", ServerID: "gh", Enabled: 1,
	}); err != nil {
		t.Fatalf("subagent gate: %v", err)
	}
	if result, err := wrapped.InvokableRun(ctx, `{"q":"x"}`); err != nil || result != "ran" {
		t.Fatalf("gated subagent call = (%q, %v), want admitted", result, err)
	}
	if agent, subagent := latestSubject(t, h); agent.Valid || !subagent.Valid || subagent.String != "a1" {
		t.Fatalf("audit subject = agent %v / subagent %v, want the subagent alone", agent, subagent)
	}

	// The subagent's opt-out denies it again; the agent keeps the tool.
	if err := h.queries.AddSubagentDisabledTool(ctx, db.AddSubagentDisabledToolParams{
		SubagentID: "a1", ToolID: "gh:search",
	}); err != nil {
		t.Fatalf("subagent opt-out: %v", err)
	}
	if result, err := wrapped.InvokableRun(ctx, `{"q":"x"}`); err != nil {
		t.Fatalf("opted-out subagent call errored: %v", err)
	} else if code := noticeReason(t, result); code != tooladmission.CodePolicyDenied {
		t.Fatalf("opted-out subagent denial code = %q, want policy_denied", code)
	}
	if result, err := h.wrap(fake).InvokableRun(ctx, `{"q":"x"}`); err != nil || result != "ran" {
		t.Fatalf("agent call after subagent opt-out = (%q, %v), want admitted", result, err)
	}
}

// The policy view joins subagents: an unknown subagent resolves to no
// rows — a clean denial, not an "unreadable policy" error log.
func TestUnknownSubagentDeniedWithoutErrorLog(t *testing.T) {
	h := newHarness(t, tooladmission.DefaultLimits())
	fake := &fakeTool{run: func(context.Context, string) (string, error) { return "ran", nil }}

	var logBuf bytes.Buffer
	admitter := tooladmission.New(h.queries, tooladmission.DefaultLimits(),
		h.registry, zerolog.New(&logBuf))
	result, err := admitter.Wrap(fake, fake.toolInfo(), tooladmission.Options{
		SubagentID: "ghost", ServerID: "gh", CatalogID: "gh:search", Timeout: time.Second,
	}).InvokableRun(t.Context(), `{"q":"x"}`)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if code := noticeReason(t, result); code != tooladmission.CodePolicyDenied {
		t.Fatalf("denial code = %q, want policy_denied", code)
	}
	if fake.calls.Load() != 0 {
		t.Fatalf("denied call dispatched %d times", fake.calls.Load())
	}
	if strings.Contains(logBuf.String(), "authorization unreadable") {
		t.Fatalf("unknown subagent logged as unreadable policy: %s", logBuf.String())
	}
}

// A wrapped subagent call is registered under the subagent's
// cancellation key: an agent-scoped withdrawal of the same textual id
// spares it, a subagent-scoped one cancels it.
func TestSubagentScopedCancelSparesSameNamedAgent(t *testing.T) {
	h := newHarness(t, tooladmission.DefaultLimits())
	opts := seedSameNamedSubagent(t, h)
	if _, err := h.queries.SetSubagentMcpEnabled(t.Context(), db.SetSubagentMcpEnabledParams{
		SubagentID: "a1", ServerID: "gh", Enabled: 1,
	}); err != nil {
		t.Fatalf("subagent gate: %v", err)
	}

	started := make(chan struct{}, 2)
	victim := &fakeTool{run: func(ctx context.Context, _ string) (string, error) {
		started <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	}}
	spared := &fakeTool{run: func(ctx context.Context, _ string) (string, error) {
		started <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	}}

	done := make(chan structural, 2)
	for _, call := range []struct {
		fake *fakeTool
		opts tooladmission.Options
	}{{victim, opts}, {spared, h.opts}} {
		go func(fake *fakeTool, opts tooladmission.Options) {
			result, err := h.admitter.Wrap(fake, fake.toolInfo(), opts).InvokableRun(context.Background(), `{}`)
			done <- structural{result: result, err: err}
		}(call.fake, call.opts)
	}
	<-started
	<-started

	// The agent's withdrawal hits exactly the agent's call.
	if n := h.registry.CancelAgentServer("a1", "gh"); n != 1 {
		t.Fatalf("agent-scoped cancel hit %d calls, want exactly the agent's", n)
	}
	outcome := <-done
	if outcome.err == nil || !strings.Contains(outcome.err.Error(), "remote outcome unknown") {
		t.Fatalf("first outcome = (%q, %v), want the canceled agent call", outcome.result, outcome.err)
	}
	if got := h.registry.Len(); got != 1 {
		t.Fatalf("registry holds %d calls after the agent withdrawal, want the subagent's", got)
	}

	if n := h.registry.CancelSubagentServer("a1", "gh"); n != 1 {
		t.Fatalf("subagent-scoped cancel hit %d calls, want exactly the subagent's", n)
	}
	outcome = <-done
	if outcome.err == nil || !strings.Contains(outcome.err.Error(), "remote outcome unknown") {
		t.Fatalf("second outcome = (%q, %v), want the canceled subagent call", outcome.result, outcome.err)
	}
	if got := h.registry.Len(); got != 0 {
		t.Fatalf("registry holds %d calls after both returned", got)
	}
}
