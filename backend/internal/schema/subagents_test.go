// Subagents-table rules: created_at is stamped by the DB on insert.
package schema_test

import (
	"strings"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func TestSubagentCreatedAtStampedByDatabase(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	// SeedSubagent omits created_at — the insert path never supplies it.
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "Finds sources and returns cited findings",
	})

	var createdAt int64
	if err := sqlDB.QueryRow(
		`SELECT created_at FROM subagents WHERE id = 'librarian'`,
	).Scan(&createdAt); err != nil {
		t.Fatalf("read created_at: %v", err)
	}
	// Micros since epoch, within 10s of now — the stamp comes from
	// the database clock, not the test.
	if delta := createdAt - time.Now().UnixMicro(); delta < -10*time.Second.Microseconds() || delta > 10*time.Second.Microseconds() {
		t.Errorf("created_at delta = %dµs, want within ±10s of now", delta)
	}
}

// Subagent names are unique ignoring case.
func TestSubagentNameUniqueIgnoringCase(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "Finds sources and returns cited findings",
	})

	for _, name := range []string{"Librarian", "librarian", "LIBRARIAN"} {
		_, err := sqlDB.Exec(
			`INSERT INTO subagents (id, name, icon, calling_agent_description,
			                        soul_personality, soul_identity, operating_instructions, tools_context)
			 VALUES (?, ?, 'globe', 'finds sources', '', '', '', '')`, "u-"+name, name)
		if err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed: subagents.name") {
			t.Errorf("insert %q err = %v, want subagents.name UNIQUE rejection", name, err)
		}
	}
}

// The model override is one all-or-nothing pair: a half-written pair
// would make the stored selection ambiguous.
func TestSubagentModelPairIsAllOrNothing(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	insert := func(model, providerID any) error {
		_, err := sqlDB.Exec(
			`INSERT INTO subagents (id, name, icon, calling_agent_description,
				soul_personality, soul_identity, operating_instructions,
				tools_context, model, provider_id)
			 VALUES ('librarian', 'Librarian', 'globe', 'finds sources',
				's', 's', 'o', 't', ?, ?)`, model, providerID)
		return err
	}

	if err := insert(nil, nil); err != nil {
		t.Fatalf("both NULL: %v", err)
	}
	if _, err := sqlDB.Exec(`DELETE FROM subagents`); err != nil {
		t.Fatalf("clear table: %v", err)
	}
	if err := insert("gpt-5", "p-openai"); err != nil {
		t.Fatalf("both set: %v", err)
	}
	if _, err := sqlDB.Exec(`DELETE FROM subagents`); err != nil {
		t.Fatalf("clear table: %v", err)
	}
	for _, half := range [][2]any{{"gpt-5", nil}, {nil, "p-openai"}} {
		if err := insert(half[0], half[1]); err == nil {
			t.Errorf("half pair %v inserted, want CHECK violation", half)
		}
	}
}
