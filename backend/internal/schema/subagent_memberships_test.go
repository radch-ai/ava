// Team membership rules: pair uniqueness, both parent FKs, the
// boolean check, and cascades from either side. Endpoint behavior
// lives in internal/api's tests; these pin only DB-enforced rules.
package schema_test

import (
	"database/sql"
	"testing"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// seedMembershipParents inserts one agent and one subagent.
func seedMembershipParents(t *testing.T, sqlDB *sql.DB) {
	t.Helper()
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "Finds sources and returns cited findings",
	})
}

func TestSubagentMembershipPairIsUnique(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedMembershipParents(t, sqlDB)
	insert := func(enabled int) error {
		_, err := sqlDB.Exec(
			`INSERT INTO agent_subagent_memberships (agent_id, subagent_id, enabled)
			 VALUES ('research', 'librarian', ?)`, enabled)
		return err
	}

	if err := insert(1); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if err := insert(0); err == nil {
		t.Fatal("duplicate pair accepted, want primary-key violation")
	}

	var count int
	if err := sqlDB.QueryRow(
		`SELECT COUNT(*) FROM agent_subagent_memberships
		 WHERE agent_id = 'research' AND subagent_id = 'librarian'`,
	).Scan(&count); err != nil {
		t.Fatalf("count pairs: %v", err)
	}
	if count != 1 {
		t.Errorf("pair count = %d, want 1", count)
	}
}

func TestSubagentMembershipRequiresBothParents(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedMembershipParents(t, sqlDB)

	for name, q := range map[string]string{
		"unknown agent": `INSERT INTO agent_subagent_memberships (agent_id, subagent_id)
			VALUES ('ghost', 'librarian')`,
		"unknown subagent": `INSERT INTO agent_subagent_memberships (agent_id, subagent_id)
			VALUES ('research', 'ghost')`,
	} {
		if _, err := sqlDB.Exec(q); err == nil {
			t.Errorf("%s: insert accepted, want foreign-key violation", name)
		}
	}
}

func TestSubagentMembershipEnabledIsBoolean(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedMembershipParents(t, sqlDB)

	for _, enabled := range []int{-1, 2} {
		if _, err := sqlDB.Exec(
			`INSERT INTO agent_subagent_memberships (agent_id, subagent_id, enabled)
			 VALUES ('research', 'librarian', ?)`, enabled); err == nil {
			t.Errorf("enabled = %d accepted, want check violation", enabled)
		}
	}
}

func TestSubagentMembershipCascadesFromBothParents(t *testing.T) {
	// Reseed for each parent kind: one cascade must not mask the other.
	for name, q := range map[string]string{
		"agent":    `DELETE FROM agents WHERE id = 'research'`,
		"subagent": `DELETE FROM subagents WHERE id = 'librarian'`,
	} {
		t.Run(name, func(t *testing.T) {
			sqlDB := testdb.Open(t, true)
			seedMembershipParents(t, sqlDB)
			// A second pair proves the cascade removes only the named
			// parent's rows.
			testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
				ID: "scribe", Name: "Scribe", Icon: "pencil",
			})
			if _, err := sqlDB.Exec(
				`INSERT INTO agent_subagent_memberships (agent_id, subagent_id, enabled)
				 VALUES ('research', 'librarian', 1), ('scribe', 'librarian', 1)`); err != nil {
				t.Fatalf("seed pairs: %v", err)
			}

			if _, err := sqlDB.Exec(q); err != nil {
				t.Fatalf("delete %s: %v", name, err)
			}

			var count int
			if err := sqlDB.QueryRow(
				`SELECT COUNT(*) FROM agent_subagent_memberships`,
			).Scan(&count); err != nil {
				t.Fatalf("count pairs: %v", err)
			}
			want := 1
			if name == "subagent" {
				want = 0
			}
			if count != want {
				t.Errorf("pair count after deleting %s = %d, want %d", name, count, want)
			}
		})
	}
}
