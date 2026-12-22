// The per-agent MCP gate endpoint: PATCH /agent/{id}/mcp/{serverId}
// flips the parent switch over one server's tools. The gate decides
// whether the agent uses the server's globally enabled tools; it never
// seeds or revokes a per-tool choice, so the agent's opt-outs survive
// every gate toggle. The flow is shared with subagent owners in
// api/toolowner.go.
package agent

import (
	"database/sql"

	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
)

// ToggleAgentMcp flips one agent's parent gate over one MCP server and
// answers the refreshed tool listing. Bursts on the same target draw a
// 429, like the per-tool toggle.
func ToggleAgentMcp(throttle *api.Throttle, sqlDB *sql.DB, queries *db.Queries, canceler api.Canceler) api.Handler {
	return api.ToggleOwnerMcp(throttle, sqlDB, queries, func(id string) api.ToolOwner {
		return api.AgentToolOwner(queries, canceler, id)
	})
}
