// Package subagent serves POST /api/subagent — subagent configuration
// creation.
package subagent

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
)

// CreateSubagent answers the UI's createSubagent(): mint an id, trim and
// require a display name, then insert the configuration. A taken name
// answers 409. No thread or heartbeat rows exist for subagents, so a
// single insert stands alone.
func CreateSubagent(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, maxSubagentBodyBytes)
		var req apitypes.CreateSubagentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return api.WriteError(w, http.StatusBadRequest, "Invalid request body")
		}

		name, problem := api.CheckName(req.Name)
		if name == "" {
			return api.WriteError(w, http.StatusBadRequest, "Subagent name is required")
		}
		if problem != "" {
			return api.WriteError(w, http.StatusBadRequest, problem)
		}
		if problem := validateCallingAgentDescription(req.CallingAgentDescription); problem != "" {
			return api.WriteError(w, http.StatusBadRequest, problem)
		}
		model, providerID, ok, err := resolveModelSelection(r.Context(), queries, w, req.Model)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		id := uuid.NewString()

		if err := queries.CreateSubagent(r.Context(), db.CreateSubagentParams{
			ID:                      id,
			Name:                    name,
			Icon:                    req.Icon,
			CallingAgentDescription: req.CallingAgentDescription,
			SoulPersonality:         req.Soul.Personality,
			SoulIdentity:            req.Soul.Identity,
			OperatingInstructions:   req.OperatingInstructions,
			ToolsContext:            req.ToolsContext,
			Model:                   model,
			ProviderID:              providerID,
		}); err != nil {
			// The unique index on the name is the authority; the
			// driver's constraint code is the only thing read.
			if api.IsUniqueConstraint(err) {
				return api.WriteError(w, http.StatusConflict,
					fmt.Sprintf("A subagent named \"%s\" already exists", name))
			}
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("insert subagent: %w", err)
		}

		return api.WriteJSON(w, http.StatusCreated, apitypes.CreateSubagentResponse{ID: id})
	}
}

// maxSubagentBodyBytes caps the write bodies the subagent endpoints
// decode, at the providers' 1 MiB.
const maxSubagentBodyBytes = 1 << 20
