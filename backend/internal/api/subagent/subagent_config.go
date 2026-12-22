// The subagent config endpoints: GET and PATCH /api/subagent/{id}/config
// — the server side of the UI's services/subagent/config.ts.
package subagent

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/subagentconfig"
)

// updateSubagentRequest is the PATCH body: the editable fields plus the
// raw model value. The shadow field keeps an absent model (keep the
// stored selection) distinguishable from an explicit null (clear it) —
// the pointer field alone decodes both to nil.
type updateSubagentRequest struct {
	apitypes.SubagentEditableFields
	Model json.RawMessage `json:"model"`
}

// GetSubagentConfig answers the UI's getSubagentConfig(): the
// configuration row, identity and editable fields at one level.
func GetSubagentConfig(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")

		bundle, found, err := subagentconfig.Load(r.Context(), queries, id)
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
// the row, replace the columns the patch carries, rewrite the row. The
// unique index on the name answers a rename onto a taken name; the
// stored id itself never changes. Subagents carry no heartbeat, cron
// jobs, or user context: those fields do not exist here.
func UpdateSubagentConfig(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, maxSubagentBodyBytes)
		var req updateSubagentRequest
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
		// as one unit. A rename is a plain column write: the unique
		// index answers a taken name.
		if req.Name != nil {
			name, problem := api.CheckName(*req.Name)
			if name == "" {
				return api.WriteError(w, http.StatusBadRequest, "Subagent name is required")
			}
			if problem != "" {
				return api.WriteError(w, http.StatusBadRequest, problem)
			}
			row.Name = name
		}
		if req.Icon != nil {
			row.Icon = *req.Icon
		}
		if req.CallingAgentDescription != nil {
			if problem := validateCallingAgentDescription(*req.CallingAgentDescription); problem != "" {
				return api.WriteError(w, http.StatusBadRequest, problem)
			}
			row.CallingAgentDescription = *req.CallingAgentDescription
		}
		// Absent keeps the stored selection; null clears it back to
		// parent-model inheritance.
		if len(req.Model) > 0 {
			var selection *apitypes.ModelEntry
			if !bytes.Equal(req.Model, []byte("null")) {
				selection = &apitypes.ModelEntry{}
				if err := json.Unmarshal(req.Model, selection); err != nil {
					return api.WriteError(w, http.StatusBadRequest, "Invalid model selection")
				}
			}
			model, providerID, ok, err := resolveModelSelection(r.Context(), queries, w, selection)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			row.Model = model
			row.ProviderID = providerID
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
			Name:                    row.Name,
			Icon:                    row.Icon,
			CallingAgentDescription: row.CallingAgentDescription,
			SoulPersonality:         row.SoulPersonality,
			SoulIdentity:            row.SoulIdentity,
			OperatingInstructions:   row.OperatingInstructions,
			ToolsContext:            row.ToolsContext,
			Model:                   row.Model,
			ProviderID:              row.ProviderID,
			ID:                      id,
		}); err != nil {
			if api.IsUniqueConstraint(err) {
				return api.WriteError(w, http.StatusConflict,
					fmt.Sprintf("A subagent named \"%s\" already exists", row.Name))
			}
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("update subagent %q: %w", id, err)
		}

		bundle, found, err := subagentconfig.Load(r.Context(), queries, id)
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

// validateCallingAgentDescription checks the one-line routing text shown
// in the task tool's subagent list: it must be non-blank and carry no
// control or invisible characters that would break the list row.
func validateCallingAgentDescription(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "Calling agent description is required"
	}
	if api.ContainsControlOrInvisible(raw) {
		return "Calling agent description cannot contain control or invisible characters"
	}
	return ""
}

// resolveModelSelection maps a supplied override onto the stored
// model/provider pair. A nil selection means inheritance (both NULL).
// A malformed selection or unknown provider is a client error: the
// error is written and ok is false. A provider's live model list is
// not consulted — system-discovered ids are legitimate choices.
func resolveModelSelection(ctx context.Context, queries *db.Queries, w http.ResponseWriter, selection *apitypes.ModelEntry) (sql.NullString, sql.NullString, bool, error) {
	if selection == nil {
		return sql.NullString{}, sql.NullString{}, true, nil
	}
	if selection.ID == "" || selection.ProviderID == "" {
		_ = api.WriteError(w, http.StatusBadRequest, "Invalid model selection")
		return sql.NullString{}, sql.NullString{}, false, nil
	}
	if _, err := queries.GetProvider(ctx, selection.ProviderID); errors.Is(err, sql.ErrNoRows) {
		_ = api.WriteError(w, http.StatusBadRequest, "Unknown model provider")
		return sql.NullString{}, sql.NullString{}, false, nil
	} else if err != nil {
		_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return sql.NullString{}, sql.NullString{}, false, fmt.Errorf("get provider %q: %w", selection.ProviderID, err)
	}
	return sql.NullString{String: selection.ID, Valid: true},
		sql.NullString{String: selection.ProviderID, Valid: true}, true, nil
}
