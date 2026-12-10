package testdb

import (
	"database/sql"
	"testing"

	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
)

// SeedMcpServer inserts one server row the way Create does: a fresh UUID
// id, the given display name, and the tool prefix generated from that
// name. It returns the id. opts mutate the params before the insert
// (URL, timeout, approvals); a different Name set there gets its own
// prefix.
func SeedMcpServer(t *testing.T, sqlDB *sql.DB, name, url string, opts ...func(*db.CreateMcpServerParams)) string {
	t.Helper()
	arg := db.CreateMcpServerParams{
		ID:                  uuid.NewString(),
		Name:                name,
		Transport:           "http",
		Args:                "[]",
		EnvKeys:             "[]",
		Url:                 sql.NullString{String: url, Valid: url != ""},
		HeaderKeys:          "[]",
		CatalogTransports:   "[]",
		AllowPrivateNetwork: 1,
		AllowPlaintext:      1,
	}
	for _, opt := range opts {
		opt(&arg)
	}
	arg.ToolPrefix = mcp.ServerPrefix(arg.Name)
	if err := db.New(sqlDB).CreateMcpServer(t.Context(), arg); err != nil {
		t.Fatalf("seed mcp server %q: %v", name, err)
	}
	return arg.ID
}
