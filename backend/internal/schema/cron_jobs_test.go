// Cron-jobs-table rules: a schedule expression belongs to the custom
// cadence alone.
package schema_test

import (
	"testing"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// The expression belongs to the custom cadence alone: the row
// refuses any other pairing, whatever wrote it.
func TestCronExpressionRequiresCustomFrequency(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "research", Name: "Research", Icon: "globe"})
	insert := func(id, frequency string, expression any) error {
		_, err := sqlDB.Exec(`INSERT INTO cron_jobs (id, agent_id, time, frequency, cron_expression, prompt)
			VALUES (?, 'research', '09:00', ?, ?, 'hi')`, id, frequency, expression)
		return err
	}
	if err := insert("daily-expr", "daily", "0 9 * * *"); err == nil {
		t.Error("a daily job with an expression was accepted, want CHECK rejection")
	}
	if err := insert("custom-expr", "custom", "0 9 * * *"); err != nil {
		t.Errorf("a custom job with an expression was refused: %v", err)
	}
	if err := insert("daily-plain", "daily", nil); err != nil {
		t.Errorf("a daily job without an expression was refused: %v", err)
	}
}
