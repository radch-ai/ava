package schema_test

// Mid-loop compaction's reference table: membership is ordered, unique,
// and owned — one position and one message per successor thread, same
// agent on both sides, and the whole set dies with the thread it
// belongs to. The is_summary marker accepts only its two states.

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/testdb"
)

// seedRefThread seeds one agent whose initial thread holds one message
// row, plus a successor compact thread to carry references: the minimal
// shape every ref assertion needs.
func seedRefThread(t *testing.T, sqlDB *sql.DB, agent string) {
	t.Helper()
	seedAgentRow(t, sqlDB, agent)
	tx, err := sqlDB.Begin()
	if err != nil {
		t.Fatalf("begin seed: %v", err)
	}
	seed := []string{
		`INSERT INTO thread_messages (id, agent_id, role, content, turn_id, thread_id, created_at)
		 VALUES ('` + agent + `-m1', '` + agent + `', 'user', 'prompt', '', '` + agent + `-t1', 1)`,
		`INSERT INTO threads (id, agent_id, previous_thread_id, kind, created_at)
		 VALUES ('` + agent + `-succ', '` + agent + `', '` + agent + `-t1', 'compact', 2)`,
	}
	for _, q := range seed {
		if _, err := tx.Exec(q); err != nil {
			_ = tx.Rollback()
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed: %v", err)
	}
}

func insertRef(t *testing.T, sqlDB *sql.DB, agent, thread, message string, position int) error {
	t.Helper()
	_, err := sqlDB.Exec(
		`INSERT INTO thread_context_refs (agent_id, thread_id, position, message_id)
		 VALUES (?, ?, ?, ?)`, agent, thread, position, message)
	return err
}

func TestContextRefPositionUniquePerThread(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedRefThread(t, sqlDB, "a")
	if err := insertRef(t, sqlDB, "a", "a-succ", "a-m1", 0); err != nil {
		t.Fatalf("insert ref: %v", err)
	}
	err := insertRef(t, sqlDB, "a", "a-succ", "a-m1", 0)
	if err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("duplicate position err = %v, want UNIQUE rejection", err)
	}
}

func TestContextRefMessageUniquePerThread(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedRefThread(t, sqlDB, "a")
	// A second message row: the same source cannot be referenced twice
	// by one successor, at any position.
	if _, err := sqlDB.Exec(
		`INSERT INTO thread_messages (id, agent_id, role, content, turn_id, thread_id, created_at)
		 VALUES ('a-m2', 'a', 'tool', '{}', '', 'a-t1', 3)`); err != nil {
		t.Fatalf("seed second message: %v", err)
	}
	if err := insertRef(t, sqlDB, "a", "a-succ", "a-m1", 0); err != nil {
		t.Fatalf("insert ref: %v", err)
	}
	err := insertRef(t, sqlDB, "a", "a-succ", "a-m1", 1)
	if err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("duplicate message err = %v, want UNIQUE rejection", err)
	}
}

func TestContextRefRejectsForeignAgentAndUnknownMessage(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedRefThread(t, sqlDB, "a")
	seedRefThread(t, sqlDB, "b")

	// b's successor is not a's to fill: the composite thread FK rejects.
	err := insertRef(t, sqlDB, "a", "b-succ", "a-m1", 0)
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("foreign thread err = %v, want foreign key rejection", err)
	}

	// A row of another agent is not a's to reference: the composite
	// message FK rejects.
	err = insertRef(t, sqlDB, "a", "a-succ", "b-m1", 0)
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("foreign message err = %v, want foreign key rejection", err)
	}
}

func TestContextRefsCascadeWithThread(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedRefThread(t, sqlDB, "a")
	if err := insertRef(t, sqlDB, "a", "a-succ", "a-m1", 0); err != nil {
		t.Fatalf("insert ref: %v", err)
	}
	if _, err := sqlDB.Exec(`DELETE FROM threads WHERE id = 'a-succ'`); err != nil {
		t.Fatalf("delete thread: %v", err)
	}
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM thread_context_refs`).Scan(&n); err != nil {
		t.Fatalf("count refs: %v", err)
	}
	if n != 0 {
		t.Errorf("refs surviving thread deletion = %d, want 0", n)
	}
}

func TestThreadMessageSummaryCheck(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedAgentRow(t, sqlDB, "a")
	_, err := sqlDB.Exec(
		`INSERT INTO thread_messages (id, agent_id, role, content, turn_id, thread_id, is_summary)
		 VALUES ('s', 'a', 'user', 'x', '', 'a-t1', 2)`)
	if err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Fatalf("is_summary=2 err = %v, want CHECK constraint failure", err)
	}
}
