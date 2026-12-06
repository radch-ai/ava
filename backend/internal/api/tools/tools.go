// The tool catalog endpoints: GET /api/tools/{id} (one row — the
// built-in plugin page's read) and PATCH /api/tools/{id} — the global
// switch the page edits.
package tools

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/tooladmission"
)

// GetTool answers one catalog row: the built-in plugin page's read. The
// id is the stable catalog identifier; unknown ids are a real 404.
func GetTool(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		row, err := queries.GetTool(r.Context(), id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return api.WriteError(w, http.StatusNotFound, fmt.Sprintf("Tool %q not found", id))
			}
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("get tool %q: %w", id, err)
		}
		return api.WriteJSON(w, http.StatusOK, ToolFromRow(row))
	}
}

// ToggleTool flips one tool's global switch and answers the saved
// record. An enable is an activation: the switch and its approval-change
// record commit together, so a global enable is never live unrecorded. A
// disable is a restriction: the switch commits on its own and the record
// is best-effort, so a failing audit can never keep a disabled tool live.
// Bursts on the same tool draw a 429.
func ToggleTool(throttle *api.Throttle, sqlDB *sql.DB, queries *db.Queries, canceler api.Canceler) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, maxToolBodyBytes)
		var req apitypes.ToggleToolRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return api.WriteError(w, http.StatusBadRequest, "Invalid request body")
		}
		if req.Enabled == nil {
			return api.WriteError(w, http.StatusBadRequest, "enabled is required")
		}
		id := r.PathValue("id")

		if !throttle.Allow("tool:" + id) {
			return api.WriteError(w, http.StatusTooManyRequests,
				"Toggling too fast — try again in a moment")
		}

		enabled := int64(0)
		if *req.Enabled {
			enabled = 1
		}
		tool, err := queries.GetTool(r.Context(), id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return api.WriteError(w, http.StatusNotFound, fmt.Sprintf("Tool %q not found", id))
			}
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("get tool %q: %w", id, err)
		}
		outcome, reason := "revoke", "global_disabled"
		if *req.Enabled {
			outcome, reason = "approve", "global_enabled"
		}
		serverID := ""
		if tool.ServerID.Valid {
			serverID = tool.ServerID.String
		}

		auditErr, err := api.ApplyToggle(r.Context(), sqlDB, queries, *req.Enabled,
			tooladmission.Decision{
				Event:    tooladmission.EventApprovalChange,
				ServerID: serverID,
				ToolID:   id,
				Outcome:  outcome,
				Reason:   reason,
			},
			func(runner *db.Queries) error {
				_, err := runner.ToggleToolEnabled(r.Context(), db.ToggleToolEnabledParams{
					Enabled: enabled, ID: id,
				})
				return err
			},
			// Builtin entries have no server and still cancel.
			func() {
				if canceler != nil {
					canceler.CancelToolCalls(serverID, id)
				}
			})
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("toggle tool %q: %w", id, err)
		}

		row, err := queries.GetTool(r.Context(), id)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("read tool %q after save: %w", id, err)
		}
		return errors.Join(api.WriteJSON(w, http.StatusOK, ToolFromRow(row)), auditErr)
	}
}

// ToolFromRow maps one stored catalog row to the wire shape: the single
// translation every tool read shares.
func ToolFromRow(row db.Tool) apitypes.Tool {
	return apitypes.Tool{
		ID:                row.ID,
		Name:              row.Name,
		Description:       row.Description,
		Enabled:           row.Enabled != 0,
		DefinitionChanged: row.DefinitionDigest != row.ReviewedDigest,
		Kind:              row.Kind,
		ServerID:          api.ServerIDPtr(row.ServerID),
	}
}

// maxToolBodyBytes caps the write body the tool endpoints decode — the
// global switch — at the providers' 1 MiB.
const maxToolBodyBytes = 1 << 20
