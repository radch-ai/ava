// The subagent config endpoints: GET and PATCH /api/subagent/{id}/config
// — the server side of the UI's services/subagent/config.ts.
package subagent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/names"
)

// GetSubagentConfig answers the UI's getSubagentConfig(): the
// configuration row, identity and editable fields at one level.
func GetSubagentConfig(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")

		bundle, found, err := loadSubagentBundle(r.Context(), queries, id)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return err
		}
		if !found {
			return api.WriteError(w, http.StatusNotFound, fmt.Sprintf("Subagent %q not found", id))
		}

		return api.WriteJSON(w, http.StatusOK, bundle)
	}
}

// UpdateSubagentConfig answers the UI's updateSubagentConfig(): read
// the row, replace the columns the patch carries, rewrite the row. A
// rename must pass the create endpoint's name convention, and its
// derived id may not belong to another subagent; the stored id itself
// never changes. Subagents carry no heartbeat, cron jobs, or user
// context: those fields do not exist here.
func UpdateSubagentConfig(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, maxSubagentBodyBytes)
		var req apitypes.SubagentEditableFields
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return api.WriteError(w, http.StatusBadRequest, "Invalid request body")
		}
		id := r.PathValue("id")

		row, err := queries.GetSubagentConfig(r.Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			return api.WriteError(w, http.StatusNotFound, fmt.Sprintf("Subagent %q not found", id))
		} else if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("get subagent %q: %w", id, err)
		}

		// Shallow merge onto the read row; soul replaces both columns
		// as one unit. A rename keeps the stored id, so its pre-check
		// mirrors create's: the derived id must be free (or the row's
		// own).
		if req.Name != nil {
			if !names.Valid(*req.Name) {
				return api.WriteError(w, http.StatusBadRequest,
					"Invalid subagent name: use letters, digits and single spaces only")
			}
			if newID := names.Slug(*req.Name); newID != id {
				if _, err := queries.GetSubagentID(r.Context(), newID); err == nil {
					return api.WriteError(w, http.StatusConflict,
						fmt.Sprintf("A subagent named \"%s\" already exists", *req.Name))
				} else if !errors.Is(err, sql.ErrNoRows) {
					_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
					return fmt.Errorf("subagent id collision check: %w", err)
				}
			}
			row.Name = *req.Name
		}
		if req.Icon != nil {
			row.Icon = *req.Icon
		}
		if req.Soul != nil {
			row.SoulPersonality = req.Soul.Personality
			row.SoulIdentity = req.Soul.Identity
		}
		if req.OperatingInstructions != nil {
			row.OperatingInstructions = *req.OperatingInstructions
		}
		if req.ToolsContext != nil {
			row.ToolsContext = *req.ToolsContext
		}

		if err := queries.UpdateSubagentConfig(r.Context(), db.UpdateSubagentConfigParams{
			Name:                  row.Name,
			Icon:                  row.Icon,
			SoulPersonality:       row.SoulPersonality,
			SoulIdentity:          row.SoulIdentity,
			OperatingInstructions: row.OperatingInstructions,
			ToolsContext:          row.ToolsContext,
			ID:                    id,
		}); err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("update subagent %q: %w", id, err)
		}

		bundle, found, err := loadSubagentBundle(r.Context(), queries, id)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return err
		}
		if !found {
			return api.WriteError(w, http.StatusNotFound, fmt.Sprintf("Subagent %q not found", id))
		}
		return api.WriteJSON(w, http.StatusOK, bundle)
	}
}

// loadSubagentBundle reads one configuration into the detail body:
// identity populated, name/icon pointers nil, the prompt texts carried.
func loadSubagentBundle(ctx context.Context, queries *db.Queries, id string) (apitypes.SubagentConfigWithIdentity, bool, error) {
	row, err := queries.GetSubagentConfig(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return apitypes.SubagentConfigWithIdentity{}, false, nil
	}
	if err != nil {
		return apitypes.SubagentConfigWithIdentity{}, false, fmt.Errorf("get subagent %q: %w", id, err)
	}

	return apitypes.SubagentConfigWithIdentity{
		SubagentIdentity: apitypes.SubagentIdentity{
			ID:   row.ID,
			Name: row.Name,
			Icon: row.Icon,
		},
		SubagentConfig: apitypes.SubagentConfig{
			SubagentEditableFields: apitypes.SubagentEditableFields{
				Soul:                  &apitypes.SoulConfig{Personality: row.SoulPersonality, Identity: row.SoulIdentity},
				OperatingInstructions: &row.OperatingInstructions,
				ToolsContext:          &row.ToolsContext,
			},
		},
	}, true, nil
}
