// The per-agent tool endpoints: GET /agent/{id}/tools and PATCH
// /agent/{id}/tools/{toolId} — live opt-outs over the inheritance model,
// kept out of the config save the way cron jobs are. The flow itself is
// shared with subagent owners in api/toolowner.go.
package agent

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
)

// GetAgentTools answers the catalog as this agent sees it: every
// installed tool with its global switch and this agent's opt-out.
func GetAgentTools(queries *db.Queries) api.Handler {
	return api.GetOwnerTools(queries, func(id string) api.ToolOwner {
		return api.AgentToolOwner(queries, nil, id)
	})
}

// ToggleAgentTool writes or clears one agent's opt-out for one tool and
// answers the saved view. Bursts on the same target draw a 429.
func ToggleAgentTool(throttle *api.Throttle, sqlDB *sql.DB, queries *db.Queries, canceler api.Canceler) api.Handler {
	return api.ToggleOwnerTool(throttle, sqlDB, queries, func(id string) api.ToolOwner {
		return api.AgentToolOwner(queries, canceler, id)
	})
}

// agentLookupErr maps the agent-row read to 404 or a server fault.
func agentLookupErr(w http.ResponseWriter, id string, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return api.WriteError(w, http.StatusNotFound, fmt.Sprintf("Agent %q not found", id))
	}
	_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
	return fmt.Errorf("get agent %q: %w", id, err)
}
