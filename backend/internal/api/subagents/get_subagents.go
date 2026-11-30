// Package subagents serves GET /api/subagents — the subagent list.
package subagents

import (
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
)

// GetSubagents answers the UI's getSubagents(): every subagent
// configuration in creation order. emit_empty_slices in
// backend/sqlc.yaml keeps an empty list an array, never null.
func GetSubagents(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		rows, err := queries.GetSubagents(r.Context())
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("list subagents: %w", err)
		}
		return api.WriteJSON(w, http.StatusOK, apitypes.GetSubagentsResponse{Subagents: rows})
	}
}
