// Package subagent serves POST /api/subagent — subagent configuration
// creation.
package subagent

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"modernc.org/sqlite"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/names"
)

// Identity follows internal/names (the UI mock mirrors it): the client
// never derives ids — it sends a name, the server owns the mapping.

// CreateSubagent answers the UI's createSubagent(): derive the id from
// the display name, reject invalid names (400) and colliding ids (409)
// — never auto-suffixed — then insert the configuration. No thread or
// heartbeat rows exist for subagents, so a single insert stands alone.
func CreateSubagent(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, maxSubagentBodyBytes)
		var req apitypes.CreateSubagentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return api.WriteError(w, http.StatusBadRequest, "Invalid request body")
		}

		if !names.Valid(req.Name) {
			return api.WriteError(w, http.StatusBadRequest,
				"Invalid subagent name: use letters, digits and single spaces only")
		}
		id := names.Slug(req.Name)

		if _, err := queries.GetSubagentID(r.Context(), id); err == nil {
			return api.WriteError(w, http.StatusConflict,
				fmt.Sprintf("A subagent named \"%s\" already exists", req.Name))
		} else if !errors.Is(err, sql.ErrNoRows) {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("subagent id collision check: %w", err)
		}

		if err := queries.CreateSubagent(r.Context(), db.CreateSubagentParams{
			ID:                    id,
			Name:                  req.Name,
			Icon:                  req.Icon,
			SoulPersonality:       req.Soul.Personality,
			SoulIdentity:          req.Soul.Identity,
			OperatingInstructions: req.OperatingInstructions,
			ToolsContext:          req.ToolsContext,
		}); err != nil {
			// The pre-check races other writers; the constraint is the
			// authority and answers the same 409 body.
			if isSubagentIDConflict(err) {
				return api.WriteError(w, http.StatusConflict,
					fmt.Sprintf("A subagent named \"%s\" already exists", req.Name))
			}
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("insert subagent: %w", err)
		}

		return api.WriteJSON(w, http.StatusCreated, apitypes.CreateSubagentResponse{ID: id})
	}
}

// The SQLITE_CONSTRAINT extended codes a contended subagent id insert
// can raise (subagents.id is the primary key; TEXT keys report either).
const (
	sqliteConstraintPrimaryKey = 1555
	sqliteConstraintUnique     = 2067
)

// maxSubagentBodyBytes caps the write bodies the subagent endpoints
// decode, at the providers' 1 MiB.
const maxSubagentBodyBytes = 1 << 20

// isSubagentIDConflict reports whether a contended insert lost the id
// race: the typed constraint code decides, never the driver's message
// text.
func isSubagentIDConflict(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	code := sqliteErr.Code()
	return code == sqliteConstraintPrimaryKey || code == sqliteConstraintUnique
}
