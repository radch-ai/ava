// The subagent team read: GET /api/subagent/{id}/agents — every agent
// identity and whether it uses this subagent (the UI's Used by list).
package subagent

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
)

// GetSubagentAgents answers the UI's getSubagentAgents(): a complete
// team list, not the sidebar's user-agent list — the system superagent
// is included. Absent membership rows read as disabled. Only an
// unknown subagent is a 404; an agent without a pair is not missing.
func GetSubagentAgents(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")

		if _, err := queries.GetSubagentID(r.Context(), id); errors.Is(err, sql.ErrNoRows) {
			return api.WriteError(w, http.StatusNotFound, fmt.Sprintf("Subagent %q not found", id))
		} else if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("get subagent %q: %w", id, err)
		}

		rows, err := queries.ListSubagentAgents(r.Context(), id)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("list agents for subagent %q: %w", id, err)
		}
		agents := make([]apitypes.AgentWithMembership, len(rows))
		for i, row := range rows {
			agents[i] = apitypes.AgentWithMembership{
				AgentIdentity: apitypes.AgentIdentity{
					ID:   row.ID,
					Name: row.Name,
					Icon: row.Icon,
				},
				Enabled: row.Enabled != 0,
			}
		}
		return api.WriteJSON(w, http.StatusOK, apitypes.GetSubagentAgentsResponse{Agents: agents})
	}
}
