package subagent

import (
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
)

// DeleteSubagent answers the UI's deleteSubagent(): remove one
// configuration, 404 on an unknown id. Its memberships, tool preferences,
// and private task records cascade with the row.
func DeleteSubagent(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")

		n, err := queries.DeleteSubagent(r.Context(), id)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("delete subagent %q: %w", id, err)
		}
		if n == 0 {
			return api.WriteError(w, http.StatusNotFound, fmt.Sprintf("Subagent %q not found", id))
		}

		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}
