package backend_test

// End-to-end admission through the backend's public surface: the budget
// code paths, cancellation of admitted calls, a toolset too large for the
// former budget, and the audit rows the chain leaves behind. The chain's
// unit behavior lives in internal/tooladmission; this file proves it is
// composed where runs resolve tools.

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcptest"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// admissionSetup seeds one authorized MCP tool over a live fixture and
// boots the backend with the given limits.
type admissionSetup struct {
	sqlDB *sql.DB
	svc   *backend.RunService
	srv   *mcptest.Server
}

// newAdmissionSetup builds the setup; an optional fixture option list
// customizes the server.
func newAdmissionSetup(t *testing.T, limits backend.ToolLimits, opts ...mcptest.Option) *admissionSetup {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	srv := mcptest.Start(t, opts...)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	testdb.SeedMcpServer(t, sqlDB, "helper", srv.URL, func(params *db.CreateMcpServerParams) {
		params.ID = "helper"
		params.TimeoutMs = sql.NullInt64{Int64: 5000, Valid: true}
	})
	_, _, svc, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, limits, "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	t.Cleanup(svc.CloseTools)
	// These fixtures exercise admitted calls, so enable their catalog
	// tools explicitly after boot discovery.
	if _, err := sqlDB.ExecContext(t.Context(), "UPDATE tools SET enabled = 1 WHERE server_id = 'helper'"); err != nil {
		t.Fatalf("enable fixture tools: %v", err)
	}

	// Selecting the server inherits its already-enabled tools.
	if _, err := queries.SetAgentMcpEnabled(t.Context(), db.SetAgentMcpEnabledParams{
		AgentID: "research", ServerID: "helper", Enabled: 1,
	}); err != nil {
		t.Fatalf("approve gate: %v", err)
	}
	return &admissionSetup{sqlDB: sqlDB, svc: svc, srv: srv}
}

// toolNamed returns the wrapped invokable for one remote fixture tool.
func (s *admissionSetup) toolNamed(t *testing.T, remote string) tool.InvokableTool {
	t.Helper()
	resolved, err := s.svc.AgentTools(t.Context(), "research", "user", false)
	if err != nil {
		t.Fatalf("agent tools: %v", err)
	}
	modelName := mcp.ToolName("helper", remote)
	for i, impl := range resolved.Impls {
		if resolved.Infos[i].Name == modelName {
			return impl
		}
	}
	t.Fatalf("tool %q not in the run set (%d tools)", modelName, len(resolved.Impls))
	return nil
}

// A full per-server concurrency budget delays a call instead of failing
// it: both callers are admitted, through the composed chain, and the
// audit trail pairs each admission with its terminal outcome.
func TestAgentToolsConcurrencyWaits(t *testing.T) {
	limits := backend.DefaultToolLimits()
	limits.ConcurrencyPerServer = 1
	setup := newAdmissionSetup(t, limits, mcptest.WithDelay(50*time.Millisecond))
	echo := setup.toolNamed(t, "echo")

	// Two simultaneous callers, one slot: both complete.
	start := make(chan struct{})
	results := make(chan string, 2)
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			result, err := echo.InvokableRun(context.Background(), `{"text":"x"}`)
			results <- result
			errs <- err
		}()
	}
	close(start)

	for range 2 {
		result, err := <-results, <-errs
		if err != nil {
			t.Fatalf("call errored: %v", err)
		}
		if result != "x" {
			t.Fatalf("call result = %q, want both callers admitted", result)
		}
	}

	rows, err := setup.sqlDB.Query(`SELECT event, decision, reason_code, state, tool_id
		FROM tool_audit_events ORDER BY id`)
	if err != nil {
		t.Fatalf("select audit: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var terminal int
	for rows.Next() {
		var event, decision, reason, state, toolID string
		if err := rows.Scan(&event, &decision, &reason, &state, &toolID); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		if toolID != "helper:echo" {
			t.Fatalf("audit row for %q, want the catalog id", toolID)
		}
		if state == "terminal" {
			terminal++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("audit rows: %v", err)
	}
	if terminal != 2 {
		t.Fatalf("terminal audit rows = %d, want one per admitted call", terminal)
	}
}

// Revocation cancels admitted calls through their real request contexts
// and never claims the remote action was rolled back.
func TestRevocationCancelsInFlight(t *testing.T) {
	setup := newAdmissionSetup(t, backend.DefaultToolLimits(), mcptest.WithDelay(1500*time.Millisecond))
	echo := setup.toolNamed(t, "echo")

	type outcome struct {
		result string
		err    error
	}
	base := setup.srv.Calls()
	done := make(chan outcome, 1)
	go func() {
		result, err := echo.InvokableRun(context.Background(), `{"text":"slow"}`)
		done <- outcome{result: result, err: err}
	}()
	// Wait until the invocation's own request reached the fixture.
	deadline := time.Now().Add(5 * time.Second)
	for setup.srv.Calls() <= base && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if setup.srv.Calls() <= base {
		t.Fatal("the invocation never reached the fixture")
	}
	if cancelled := setup.svc.CancelServerTools("helper"); cancelled != 1 {
		t.Fatalf("cancelled %d calls, want 1", cancelled)
	}
	select {
	case out := <-done:
		if out.err == nil {
			t.Fatalf("cancelled call returned %q with no error", out.result)
		}
		if !strings.Contains(out.err.Error(), "remote outcome unknown") {
			t.Fatalf("error = %q, want the unknown-outcome wording", out.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("revocation did not reach the invocation")
	}
}

// A toolset's size never fails a run: the same 160 KiB the former
// budget rejected resolves whole. Whether it fits the model's request
// is the provider's answer, not a setup failure.
func TestLargeToolsetResolves(t *testing.T) {
	// 40 tools × 4 KiB descriptions ≈ 160 KiB, over the former 128 KiB budget.
	setup := newAdmissionSetup(t, backend.DefaultToolLimits(),
		mcptest.WithDescribedTools(40, 4<<10))

	resolved, err := setup.svc.AgentTools(t.Context(), "research", "user", false)
	if err != nil {
		t.Fatalf("agent tools: %v", err)
	}
	if len(resolved.Impls) != len(resolved.Infos) {
		t.Fatalf("%d implementations for %d definitions", len(resolved.Impls), len(resolved.Infos))
	}
	described, total := 0, 0
	for _, info := range resolved.Infos {
		if strings.HasPrefix(info.Desc, "described-") {
			described++
		}
		encoded, err := json.Marshal(info)
		if err != nil {
			t.Fatalf("encode %q: %v", info.Name, err)
		}
		total += len(encoded)
	}
	if described != 40 {
		t.Fatalf("resolved %d of the 40 described tools", described)
	}
	if total <= 128<<10 {
		t.Fatalf("the fixture advertises %d bytes, want over the former 128 KiB budget", total)
	}
}
