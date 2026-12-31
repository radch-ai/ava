// Package testdb opens migrated stores for tests — the one piece of
// bootstrap every store-backed test needs. Tests get their databases
// from Open only; sqlstore's openers are production paths, not test
// fixtures. The package holds no tests and crosses no package
// boundary: each test builds its own queries and handlers from the
// store it gets.
package testdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"

	_ "modernc.org/sqlite" // registers the "sqlite" driver (pure Go)

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/schema"
)

// fileDirs hands each test one temp directory, so ephemeral=false
// opens in that test address the same file.
var fileDirs sync.Map // *testing.T → dir

// Open returns a migrated store, closed on test cleanup.
//
// ephemeral picks the store's lifetime. true is a fresh in-memory
// database, capped to one connection — each pooled connection would
// otherwise get its own empty memory database. false is a file under
// this test's temp directory: every call in a test addresses the same
// file, so close/reopen keeps the data and the file disappears with
// the test. The cap is a memory constraint; it stays off for files.
func Open(t *testing.T, ephemeral bool) *sql.DB {
	t.Helper()
	dsn := ":memory:?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	if !ephemeral {
		dir, ok := fileDirs.Load(t)
		if !ok {
			dir = t.TempDir()
			fileDirs.Store(t, dir)
			t.Cleanup(func() { fileDirs.Delete(t) })
		}
		dsn = filepath.Join(dir.(string), "ava.db") +
			"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)" +
			"&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)"
	}
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if ephemeral {
		sqlDB.SetMaxOpenConns(1)
	}

	if err := sqlDB.Ping(); err != nil {
		t.Fatalf("ping sqlite: %v", err)
	}
	if err := schema.MigrateSQLite(sqlDB); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return sqlDB
}

// ThreadID is the id of the thread SeedAgent creates — the fixture
// convention every test that seeds a thread reuses.
func ThreadID(agentID string) string { return agentID + "-t1" }

// SeedAgent inserts an agent and its initial thread in one
// transaction, the agent row first (the active pointer's foreign key
// is deferred). ActiveThreadID is filled from ThreadID, so callers
// seed identity and conversation together and no fixture can leave an
// agent without a thread.
func SeedAgent(t *testing.T, sqlDB *sql.DB, arg db.CreateAgentParams) {
	t.Helper()
	threadID := ThreadID(arg.ID)
	arg.ActiveThreadID = threadID
	tx, err := sqlDB.Begin()
	if err != nil {
		t.Fatalf("seed agent: begin: %v", err)
	}
	q := db.New(sqlDB).WithTx(tx)
	if err := q.CreateAgent(context.Background(), arg); err != nil {
		_ = tx.Rollback()
		t.Fatalf("seed agent: insert agent: %v", err)
	}
	if err := q.InsertThread(context.Background(), db.InsertThreadParams{
		ID:               threadID,
		AgentID:          sql.NullString{String: arg.ID, Valid: true},
		TaskID:           sql.NullString{},
		PreviousThreadID: sql.NullString{},
		Kind:             "new",
	}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("seed agent: insert thread: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("seed agent: commit: %v", err)
	}
}

// SeedProvider inserts one provider row — a single row, as a save leaves
// it: protocol and models take their column defaults.
func SeedProvider(t *testing.T, sqlDB *sql.DB, id, name, baseURL string) {
	t.Helper()
	if _, err := sqlDB.ExecContext(context.Background(),
		`INSERT INTO providers (id, name, base_url) VALUES (?, ?, ?)`,
		id, name, baseURL); err != nil {
		t.Fatalf("seed provider: insert: %v", err)
	}
}

// SeedSubagent inserts one subagent configuration — a single row:
// subagents have no thread or heartbeat fixtures.
func SeedSubagent(t *testing.T, sqlDB *sql.DB, arg db.CreateSubagentParams) {
	t.Helper()
	if err := db.New(sqlDB).CreateSubagent(context.Background(), arg); err != nil {
		t.Fatalf("seed subagent: insert: %v", err)
	}
}
