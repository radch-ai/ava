package schema_test

// Memory configuration invariants: one seeded Off row, enum/boolean
// checks, and a deleted provider leaving no dangling model pair.

import (
	"database/sql"
	"testing"

	"github.com/radch-ai/ava/backend/internal/testdb"
)

func TestMemoryConfigSeedAndChecks(t *testing.T) {
	sqlDB := testdb.Open(t, true)

	var mode string
	var install int
	if err := sqlDB.QueryRow(
		`SELECT mode, install_if_missing FROM memory_config WHERE id = 1`,
	).Scan(&mode, &install); err != nil {
		t.Fatalf("read seeded row: %v", err)
	}
	if mode != "off" || install != 0 {
		t.Errorf("seed = (%q, %d), want (off, 0)", mode, install)
	}

	for _, stmt := range []string{
		`INSERT INTO memory_config (id) VALUES (2)`,
		`UPDATE memory_config SET mode = 'bogus' WHERE id = 1`,
		`UPDATE memory_config SET install_if_missing = 2 WHERE id = 1`,
	} {
		if _, err := sqlDB.Exec(stmt); err == nil {
			t.Errorf("%q succeeded, want a constraint failure", stmt)
		}
	}
}

func TestMemoryConfigProviderDeleteUnsetsModel(t *testing.T) {
	sqlDB := testdb.Open(t, true)

	if _, err := sqlDB.Exec(
		`INSERT INTO providers (id, name, base_url) VALUES ('p1', 'P1', 'https://p1.dev/v1')`,
	); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	if _, err := sqlDB.Exec(
		`UPDATE memory_config SET model = 'glm-4.7', provider_id = 'p1' WHERE id = 1`,
	); err != nil {
		t.Fatalf("set memory model: %v", err)
	}
	if _, err := sqlDB.Exec(`DELETE FROM providers WHERE id = 'p1'`); err != nil {
		t.Fatalf("delete provider: %v", err)
	}

	var providerID sql.NullString
	if err := sqlDB.QueryRow(
		`SELECT provider_id FROM memory_config WHERE id = 1`,
	).Scan(&providerID); err != nil {
		t.Fatalf("read memory config: %v", err)
	}
	if providerID.Valid {
		t.Errorf("provider_id = %q after delete, want NULL", providerID.String)
	}
}
