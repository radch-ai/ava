// The agent's team endpoints: GET /api/agent/{id}/subagents and PATCH
// /api/agent/{id}/subagents/{subagentId} — every subagent with its
// desired state, and the single desired-state write. Membership is not
// part of either configuration save; it never copies configuration or
// transfers tools.
package agent

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
)

// GetAgentSubagents answers the UI's getAgentSubagents(): every
// subagent configuration with this agent's membership state, absent
// pairs included as disabled.
func GetAgentSubagents(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		if _, err := queries.GetAgentConfig(r.Context(), id); err != nil {
			return agentLookupErr(w, id, err)
		}

		rows, err := queries.ListAgentSubagents(r.Context(), id)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("list subagents for agent %q: %w", id, err)
		}
		subagents := make([]apitypes.SubagentWithMembership, len(rows))
		for i, row := range rows {
			subagents[i] = apitypes.SubagentWithMembership{
				SubagentIdentity: apitypes.SubagentIdentity{
					ID:   row.ID,
					Name: row.Name,
					Icon: row.Icon,
				},
				Enabled: row.Enabled != 0,
			}
		}
		return api.WriteJSON(w, http.StatusOK, apitypes.GetAgentSubagentsResponse{Subagents: subagents})
	}
}

// SetAgentSubagentEnabled answers the UI's setAgentSubagentEnabled():
// set one pair's desired state. An omitted enabled is a 400 — never an
// implicit disable. The upsert's returning row is the confirmed pair;
// no configuration is read, saved, or copied here.
func SetAgentSubagentEnabled(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, maxAgentBodyBytes)
		agentID := r.PathValue("id")
		subagentID := r.PathValue("subagentId")

		var req apitypes.SetAgentSubagentEnabledRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return api.WriteError(w, http.StatusBadRequest, "Invalid request body")
		}
		if req.Enabled == nil {
			return api.WriteError(w, http.StatusBadRequest, "enabled is required")
		}

		if _, err := queries.GetAgentConfig(r.Context(), agentID); err != nil {
			return agentLookupErr(w, agentID, err)
		}
		if _, err := queries.GetSubagentID(r.Context(), subagentID); errors.Is(err, sql.ErrNoRows) {
			return api.WriteError(w, http.StatusNotFound, fmt.Sprintf("Subagent %q not found", subagentID))
		} else if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("get subagent %q: %w", subagentID, err)
		}

		enabled := int64(0)
		if *req.Enabled {
			enabled = 1
		}
		row, err := queries.SetAgentSubagentEnabled(r.Context(), db.SetAgentSubagentEnabledParams{
			AgentID:    agentID,
			SubagentID: subagentID,
			Enabled:    enabled,
		})
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("set membership %q/%q: %w", agentID, subagentID, err)
		}
		return api.WriteJSON(w, http.StatusOK, apitypes.AgentSubagentMembership{
			AgentID:    row.AgentID,
			SubagentID: row.SubagentID,
			Enabled:    row.Enabled != 0,
		})
	}
}

// maxAgentBodyBytes caps every write body the agent endpoints decode —
// create, config, heartbeat, cron jobs and membership — at the
// providers' 1 MiB. The tool and MCP-gate toggles cap in the shared
// owner flow (api/toolowner.go).
const maxAgentBodyBytes = 1 << 20
