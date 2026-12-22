// The per-subagent tool endpoints: GET /subagent/{id}/tools and the
// two live toggles. They are the agent tool surface with the subagent
// as settings owner — same validation, payloads, grant/revoke ordering
// and response shape (api/toolowner.go). No caller preferences are read
// or inherited.
package subagent

import (
	"database/sql"

	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
)

// GetSubagentTools answers the catalog as this subagent sees it: every
// installed tool with its global switch and this subagent's opt-out.
func GetSubagentTools(queries *db.Queries) api.Handler {
	return api.GetOwnerTools(queries, func(id string) api.ToolOwner {
		return api.SubagentToolOwner(queries, nil, id)
	})
}

// ToggleSubagentTool writes or clears one subagent's opt-out for one
// tool and answers the saved view. Bursts on the same target draw a 429.
func ToggleSubagentTool(throttle *api.Throttle, sqlDB *sql.DB, queries *db.Queries, canceler api.SubagentCanceler) api.Handler {
	return api.ToggleOwnerTool(throttle, sqlDB, queries, func(id string) api.ToolOwner {
		return api.SubagentToolOwner(queries, canceler, id)
	})
}

// ToggleSubagentMcp flips one subagent's parent gate over one MCP
// server and answers the refreshed tool listing.
func ToggleSubagentMcp(throttle *api.Throttle, sqlDB *sql.DB, queries *db.Queries, canceler api.SubagentCanceler) api.Handler {
	return api.ToggleOwnerMcp(throttle, sqlDB, queries, func(id string) api.ToolOwner {
		return api.SubagentToolOwner(queries, canceler, id)
	})
}
