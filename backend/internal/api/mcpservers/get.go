// GET /api/mcp/servers/{id} - one server with its persisted catalog
// rows: the installed MCP plugin page's read. No discovery, no dial,
// no writes.
package mcpservers

import (
	"database/sql"
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/api/tools"
	"github.com/radch-ai/ava/backend/internal/db"
)

// Get answers one configured server plus its stored tool rows. The rows
// carry the saved global switch and the changed-definition flag the
// page renders — the same Tool shape the by-id tool read answers, not
// the discovery report the write responses carry.
func Get(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		row, ok, fault := readServer(r.Context(), queries, w, id)
		if !ok {
			return fault
		}
		server, err := buildServer(r.Context(), queries, row)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("build server %q: %w", id, err)
		}
		rows, err := queries.ListMcpServerTools(r.Context(), sql.NullString{String: id, Valid: true})
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("list tools of %q: %w", id, err)
		}
		out := apitypes.GetMcpServerResponse{
			Server: server,
			Tools:  make([]apitypes.Tool, 0, len(rows)),
		}
		for _, tool := range rows {
			out.Tools = append(out.Tools, tools.ToolFromRow(tool))
		}
		return api.WriteJSON(w, http.StatusOK, out)
	}
}
