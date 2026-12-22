package schema_test

// Memory owner and delivery-queue invariants: one owner namespace row,
// delivery rows that go with their agent, and a closed set of delivery
// states.

import (
	"database/sql"
	"testing"

	"github.com/radch-ai/ava/backend/internal/testdb"
)

func seedMemoryAgent(t *testing.T, sqlDB *sql.DB, id string) {
	t.Helper()
	seedAgentRow(t, sqlDB, id)
}

func seedDelivery(t *testing.T, sqlDB *sql.DB, id, agentID, state string) {
	t.Helper()
	_, err := sqlDB.Exec(
		`INSERT INTO memory_deliveries
		 (id, agent_id, bank_id, destination, document_id, trigger_kind, source_kind,
		  item_id, messages, operation_id, state, created_ms, updated_ms)
		 VALUES (?, ?, ?, 'http://localhost:8888', 'doc-' || ?, 'user', 'conversation',
		         ?, '[]', '00000000-0000-0000-0000-000000000001', ?, 1, 1)`,
		id, agentID, "ns-"+agentID, id, id, state,
	)
	if err != nil {
		t.Fatalf("seed delivery %q: %v", id, err)
	}
}

func TestMemoryOwnerIsSingleton(t *testing.T) {
	sqlDB := testdb.Open(t, true)

	if _, err := sqlDB.Exec(
		`INSERT INTO memory_owner (id, namespace) VALUES (1, 'ns')`,
	); err != nil {
		t.Fatalf("insert owner row: %v", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO memory_owner (id, namespace) VALUES (2, 'other')`,
	); err == nil {
		t.Fatal("second owner row succeeded, want singleton rejection")
	}
}

func TestMemoryRowsLeaveWithTheirAgent(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedMemoryAgent(t, sqlDB, "a")
	seedDelivery(t, sqlDB, "d1", "a", "pending")

	if _, err := sqlDB.Exec(`DELETE FROM agents WHERE id = 'a'`); err != nil {
		t.Fatalf("delete agent: %v", err)
	}

	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM memory_deliveries`).Scan(&n); err != nil {
		t.Fatalf("count memory_deliveries: %v", err)
	}
	if n != 0 {
		t.Errorf("memory_deliveries kept %d rows after agent deletion, want 0", n)
	}
}

func TestMemoryDeliveryStateIsClosed(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedMemoryAgent(t, sqlDB, "a")

	for _, state := range []string{"pending", "accepted", "done", "failed"} {
		seedDelivery(t, sqlDB, "ok-"+state, "a", state)
	}
	for _, state := range []string{"stuck", "submitting", "paused"} {
		if _, err := sqlDB.Exec(
			`INSERT INTO memory_deliveries
			 (id, agent_id, bank_id, destination, document_id, trigger_kind, source_kind,
			  item_id, messages, operation_id, state, created_ms, updated_ms)
			 VALUES ('bad-`+state+`', 'a', 'ns-a', 'http://localhost:8888', 'doc-2', 'user', 'conversation',
			         'item-`+state+`', '[]', '00000000-0000-0000-0000-000000000002', ?,
			         1, 1)`, state,
		); err == nil {
			t.Fatalf("delivery state %q succeeded, want CHECK rejection", state)
		}
	}
}
