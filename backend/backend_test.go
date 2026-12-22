package backend_test

// Routing pins over New's route table, plus its boot contract: the
// master key must unwrap the keyset. Endpoint behavior is pinned in
// each endpoint package's own tests.

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

var testMasterKey = bytes.Repeat([]byte{0x42}, 32)

func TestRoutes(t *testing.T) {
	handler, _, _, err := backend.New(testdb.Open(t, true), zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}

	do := func(method, path, body string) int {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec.Code
	}

	if code := do(http.MethodPost, "/agents", ""); code != http.StatusMethodNotAllowed {
		t.Errorf("POST /agents = %d, want 405", code)
	}
	if code := do(http.MethodGet, "/agents", ""); code != http.StatusOK {
		t.Errorf("GET /agents = %d, want 200", code)
	}
	if code := do(http.MethodGet, "/nope", ""); code != http.StatusNotFound {
		t.Errorf("GET /nope = %d, want 404", code)
	}
	// The save surface's per-agent routes.
	if code := do(http.MethodGet, "/agent/_superagent/config", ""); code != http.StatusOK {
		t.Errorf("GET /agent/_superagent/config = %d, want 200", code)
	}
	if code := do(http.MethodGet, "/agent/ghost/config", ""); code != http.StatusNotFound {
		t.Errorf("GET /agent/ghost/config = %d, want 404", code)
	}
	// The subagent configuration surface — list, create, detail, delete.
	if code := do(http.MethodGet, "/subagents", ""); code != http.StatusOK {
		t.Errorf("GET /subagents = %d, want 200", code)
	}
	if code := do(http.MethodPost, "/subagents", ""); code != http.StatusMethodNotAllowed {
		t.Errorf("POST /subagents = %d, want 405", code)
	}
	if code := do(http.MethodGet, "/subagent/ghost/config", ""); code != http.StatusNotFound {
		t.Errorf("GET /subagent/ghost/config = %d, want 404", code)
	}
	if code := do(http.MethodDelete, "/subagent/ghost", ""); code != http.StatusNotFound {
		t.Errorf("DELETE /subagent/ghost = %d, want 404", code)
	}
	// Team memberships: the inverse list and the desired-state write.
	if code := do(http.MethodGet, "/subagent/ghost/agents", ""); code != http.StatusNotFound {
		t.Errorf("GET /subagent/ghost/agents = %d, want 404", code)
	}
	if code := do(http.MethodGet, "/agent/ghost/subagents", ""); code != http.StatusNotFound {
		t.Errorf("GET /agent/ghost/subagents = %d, want 404", code)
	}
	if code := do(http.MethodPatch, "/agent/ghost/subagents/ghost", `{"enabled":true}`); code != http.StatusNotFound {
		t.Errorf("PATCH /agent/ghost/subagents/ghost = %d, want 404", code)
	}
	if code := do(http.MethodPatch, "/agent/_superagent/config", "{}"); code != http.StatusOK {
		t.Errorf("PATCH /agent/_superagent/config = %d, want 200", code)
	}
	if code := do(http.MethodPatch, "/agent/_superagent/heartbeat",
		`{"model":null,"enabled":true,"duration":"30m","content":"x"}`); code != http.StatusOK {
		t.Errorf("PATCH /agent/_superagent/heartbeat = %d, want 200", code)
	}
	if code := do(http.MethodGet, "/agent/_superagent/cron-jobs", ""); code != http.StatusOK {
		t.Errorf("GET /agent/_superagent/cron-jobs = %d, want 200", code)
	}
	if code := do(http.MethodGet, "/agent/ghost/cron-jobs", ""); code != http.StatusNotFound {
		t.Errorf("GET /agent/ghost/cron-jobs = %d, want 404", code)
	}
	// The read-only conversation surfaces.
	if code := do(http.MethodGet, "/agent/_superagent/thread", ""); code != http.StatusOK {
		t.Errorf("GET /agent/_superagent/thread = %d, want 200", code)
	}
	if code := do(http.MethodGet, "/agent/ghost/thread", ""); code != http.StatusNotFound {
		t.Errorf("GET /agent/ghost/thread = %d, want 404", code)
	}
	if code := do(http.MethodGet, "/agent/_superagent/activity", ""); code != http.StatusOK {
		t.Errorf("GET /agent/_superagent/activity = %d, want 200", code)
	}
	if code := do(http.MethodGet, "/agent/ghost/activity", ""); code != http.StatusNotFound {
		t.Errorf("GET /agent/ghost/activity = %d, want 404", code)
	}
	if code := do(http.MethodDelete, "/agent/_superagent/cron-jobs/nope", ""); code != http.StatusNotFound {
		t.Errorf("DELETE /agent/_superagent/cron-jobs/nope = %d, want 404", code)
	}
	// The selector catalog and per-provider system models.
	if code := do(http.MethodGet, "/models", ""); code != http.StatusOK {
		t.Errorf("GET /models = %d, want 200", code)
	}
	if code := do(http.MethodGet, "/providers/nope/models", ""); code != http.StatusNotFound {
		t.Errorf("GET /providers/nope/models = %d, want 404", code)
	}
}

// tamperedVault seeds one entry in vaultName, then corrupts its envelope
// via the query layer — tests use generated queries wherever one exists;
// raw SQL is reserved for what queries can't express (teardown DDL,
// schema introspection) and must hold under foreign_keys=ON.
func tamperedVault(t *testing.T, vaultName string) *sql.DB {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	master, err := vault.NewMasterAEAD(testMasterKey)
	if err != nil {
		t.Fatalf("master AEAD: %v", err)
	}
	vaultStore, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatalf("vault store: %v", err)
	}
	if err := vaultStore.Put(context.Background(), "runtime",
		"entry-1", "kind", []byte("value"), nil); err != nil {
		t.Fatalf("seed entry: %v", err)
	}
	// Corrupt through the app's own update-only write path.
	n, err := db.New(sqlDB).ReplaceVaultEntry(context.Background(), db.ReplaceVaultEntryParams{
		Envelope:  "AAAA",
		Meta:      "",
		UpdatedAt: time.Now().UnixMilli(),
		Vault:     vaultName,
		Name:      "entry-1",
	})
	if err != nil || n != 1 {
		t.Fatalf("tamper envelope: rows=%d err=%v", n, err)
	}
	return sqlDB
}

// Configuration mistakes fail before any store work: New validates the
// OAuth mapping.
func TestNewRejectsInvalidOAuthConfig(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	_, _, _, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil,
		backend.OAuthConfig{ClientMetadataURLs: map[string]string{"http://as.example.com": "https://ava.example.com/client.json"}}, "")
	if err == nil {
		t.Fatal("an invalid OAuth mapping booted")
	}
}

// The subagent tool surface is mounted with its own owner adapter: a
// live read/write answers for a subagent, and the agent route for the
// same textual id stays a separate namespace.
func TestSubagentToolRoutes(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	handler, _, _, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "finds sources",
		SoulPersonality:         "patient", SoulIdentity: "shelves",
		OperatingInstructions: "cite", ToolsContext: "card",
	})
	tools, err := db.New(sqlDB).ListBuiltinToolRefs(t.Context())
	if err != nil || len(tools) == 0 {
		t.Fatalf("list tools: %v (%d rows)", err, len(tools))
	}
	toolID := tools[0].ID
	githubID := testdb.SeedMcpServer(t, sqlDB, "github", "https://github.example/mcp")

	do := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}

	if rec := do(http.MethodGet, "/subagent/librarian/tools", ""); rec.Code != http.StatusOK {
		t.Errorf("GET subagent tools = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPatch, "/subagent/librarian/tools/"+toolID, `{"enabled":false}`); rec.Code != http.StatusOK {
		t.Errorf("PATCH subagent tool = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	// The write is durable on the same route, and the gate route is
	// bound to the subagent adapter too.
	if rec := do(http.MethodGet, "/subagent/librarian/tools", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"locallyDisabled":true`) {
		t.Errorf("GET after PATCH = %d, want 200 carrying the opt-out: %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPatch, "/subagent/librarian/mcp/"+githubID, `{"enabled":true}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"agentEnabled":true`) {
		t.Errorf("PATCH subagent mcp gate = %d, want 200 with the gate on: %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/subagent/ghost/tools", ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET ghost subagent tools = %d, want 404", rec.Code)
	}
	if rec := do(http.MethodGet, "/agent/librarian/tools", ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET same-id agent tools = %d, want 404 (separate namespace)", rec.Code)
	}
}

// Boot checks exactly one thing: the master key unwraps the stored
// keyset. No envelope walk runs — a tampered entry fails its own read,
// not the plane.
func TestNewBootChecksMasterKeyOnly(t *testing.T) {
	if _, _, _, err := backend.New(tamperedVault(t, "runtime"), zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, ""); err != nil {
		t.Errorf("tampered entry must not fail boot: %v", err)
	}

	sqlDB := testdb.Open(t, true)
	if _, _, _, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, ""); err != nil {
		t.Fatalf("first boot: %v", err)
	}
	if _, _, _, err := backend.New(sqlDB, zerolog.Nop(), bytes.Repeat([]byte{0x43}, 32),
		backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, ""); err == nil {
		t.Error("wrong master key: New succeeded, want boot failure")
	}
}
