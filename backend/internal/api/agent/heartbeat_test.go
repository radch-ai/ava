package agent

// UpdateHeartbeat handler tests: upsert singletons and the model
// entry column rule (see entryToDB), read back raw.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func TestUpdateHeartbeatUnknownAgent(t *testing.T) {
	queries := db.New(testdb.Open(t, true))

	rec, err := serve(t, "PATCH /agent/{id}/heartbeat", UpdateHeartbeat(queries),
		http.MethodPatch, "/agent/ghost/heartbeat",
		`{"model":null,"enabled":false,"duration":"1hr","content":""}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestUpdateHeartbeatUpsertsSingleRow(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})

	patch := `{"model":null,"enabled":true,"duration":"30m","content":"first"}`
	for _, body := range []string{patch,
		`{"model":null,"enabled":false,"duration":"1hr","content":"second"}`} {
		rec, err := serve(t, "PATCH /agent/{id}/heartbeat", UpdateHeartbeat(queries),
			http.MethodPatch, "/agent/research/heartbeat", body)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	}

	var n int
	if err := sqlDB.QueryRow(
		`SELECT COUNT(*) FROM heartbeat WHERE agent_id = 'research'`,
	).Scan(&n); err != nil {
		t.Fatalf("count heartbeat: %v", err)
	}
	if n != 1 {
		t.Fatalf("heartbeat rows = %d, want 1 (upsert, no duplicates)", n)
	}
	var content string
	if err := sqlDB.QueryRow(
		`SELECT content FROM heartbeat WHERE agent_id = 'research'`,
	).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != "second" {
		t.Errorf("content = %q, want second (last write wins)", content)
	}
}

func TestUpdateHeartbeatModelPair(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	providerID := saveFixtureProvider(t, sqlDB)

	patchBody := func(t *testing.T, body string) {
		t.Helper()
		rec, err := serve(t, "PATCH /agent/{id}/heartbeat", UpdateHeartbeat(queries),
			http.MethodPatch, "/agent/research/heartbeat", body)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", rec.Code, body)
		}
	}
	model := func(t *testing.T) (any, any) {
		t.Helper()
		var model, provider any
		if err := sqlDB.QueryRow(
			`SELECT model, provider_id FROM heartbeat WHERE agent_id = 'research'`,
		).Scan(&model, &provider); err != nil {
			t.Fatal(err)
		}
		return model, provider
	}

	patchBody(t, `{"model":null,"enabled":false,"duration":"1hr","content":""}`)
	if m, p := model(t); m != nil || p != nil {
		t.Errorf("model = %v, provider = %v, want NULL/NULL (null model)", m, p)
	}
	rec, err := serve(t, "PATCH /agent/{id}/heartbeat", UpdateHeartbeat(queries),
		http.MethodPatch, "/agent/research/heartbeat", `{"model":{"id":"m1"},"enabled":false,"duration":"1hr","content":""}`)
	if err != nil || rec.Code != http.StatusBadRequest ||
		strings.TrimSpace(rec.Body.String()) != `{"message":"model needs both id and providerId"}` {
		t.Fatalf("half a model = %d %s %v, want 400", rec.Code, rec.Body, err)
	}
	if m, p := model(t); m != nil || p != nil {
		t.Errorf("a refused patch moved the pair: %v, %v", m, p)
	}
	patchBody(t, `{"model":{"id":"m1","providerId":"`+providerID+`"},"enabled":false,"duration":"1hr","content":""}`)
	if m, p := model(t); m != "m1" || p != providerID {
		t.Errorf("model = %v, provider = %v, want m1/%s (concrete pair)", m, p, providerID)
	}

	patchBody(t, `{"model":null,"enabled":false,"duration":"1hr","content":""}`)
	if m, p := model(t); m != nil || p != nil {
		t.Errorf("model = %v, provider = %v, want NULL/NULL (cleared)", m, p)
	}
}

// A store failure in the agent-row read is the contract 500, never
// net/http's implicit empty 200.
func TestUpdateHeartbeatStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	breakAgentStore(t, sqlDB)

	rec, err := serve(t, "PATCH /agent/{id}/heartbeat", UpdateHeartbeat(db.New(sqlDB)),
		http.MethodPatch, "/agent/research/heartbeat", `{"model":null,"enabled":false,"duration":"1hr","content":""}`)
	expectInternalError(t, rec, err)
}

// A write body over the cap is a client error, like the subagent endpoints.
func TestUpdateHeartbeatBodyTooLarge(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})

	big := overCapBody(`{"model":null,"enabled":true,"duration":"1hr","content":"`, "x", `"}`)
	rec, err := serve(t, "PATCH /agent/{id}/heartbeat", UpdateHeartbeat(db.New(sqlDB)),
		http.MethodPatch, "/agent/research/heartbeat", big)
	expectInvalidBody(t, rec, err)
}

// The read-back after the upsert fails: the answer is the contract
// 500, and the heartbeat row keeps what the write sent.
func TestUpdateHeartbeatReadBackStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	// The agent read passes; the read-back after the upsert fails.
	fault := &readBackFaultDB{DB: sqlDB, failAt: 2}

	rec, err := serve(t, "PATCH /agent/{id}/heartbeat", UpdateHeartbeat(db.New(fault)),
		http.MethodPatch, "/agent/research/heartbeat",
		`{"model":null,"enabled":true,"duration":"1hr","content":"c"}`)
	expectInternalError(t, rec, err)
	if fault.reads != 2 {
		t.Fatalf("single-row reads = %d, want 2: the agent read, then the read-back", fault.reads)
	}
	var enabled int
	var duration, content string
	if err := sqlDB.QueryRow(
		`SELECT enabled, duration, content FROM heartbeat WHERE agent_id = 'research'`,
	).Scan(&enabled, &duration, &content); err != nil {
		t.Fatal(err)
	}
	if enabled != 1 || duration != "1hr" || content != "c" {
		t.Errorf("stored heartbeat = (%d, %q, %q): the write must land before the read-back fails",
			enabled, duration, content)
	}
}
