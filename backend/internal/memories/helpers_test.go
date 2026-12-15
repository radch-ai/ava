package memories

import (
	"database/sql"
	"testing"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func seedAgentRowFor(t *testing.T, sqlDB *sql.DB, id string) {
	t.Helper()
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID:                    id,
		Name:                  id,
		Icon:                  "globe",
		SoulPersonality:       "p",
		SoulIdentity:          "i",
		OperatingInstructions: "o",
		ToolsContext:          "t",
	})
}
