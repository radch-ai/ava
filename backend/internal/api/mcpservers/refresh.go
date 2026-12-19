// POST /api/mcp/servers/{id}/refresh - re-discover: upsert the server's
// current listing, prune vanished tools, update diagnostics. The healthy
// cached connection is reused, so a refresh never interrupts calls
// already on the wire; only a broken connection is replaced. A dead
// server answers 502 with its cause; the row's last_error says the same
// thing for later.
package mcpservers

import (
	"database/sql"
	"net/http"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/supervisor"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// Refresh re-runs discovery for one enabled server. grants resolves the
// managed OAuth grant of an oauth row.
func Refresh(throttle *api.Throttle, manager *mcp.Manager, sup *supervisor.Manager, sqlDB *sql.DB, queries *db.Queries, vaultStore *vault.Store, canceler api.Canceler, logger zerolog.Logger, grants mcpserver.GrantResolver) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")

		row, ok, fault := readServer(r.Context(), queries, w, id)
		if !ok {
			return fault
		}
		if !throttle.Allow("mcp:" + id) {
			return api.WriteError(w, http.StatusTooManyRequests,
				"Refreshing too fast — try again in a moment")
		}
		if row.Enabled == 0 {
			return api.WriteError(w, http.StatusBadRequest,
				"Server is disabled — enable it before refreshing")
		}

		// The expected survivors before the publish: only the tools that
		// vanished have their in-flight calls canceled.
		before, err := toolIDs(r.Context(), queries, id)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return err
		}
		discoverCtx, cancel := requestContext(r.Context())
		listed, err := mcpserver.Discover(discoverCtx, sqlDB, queries, manager, vaultStore, logger, row, grants)
		cancel()
		if err != nil {
			return api.WriteError(w, http.StatusBadGateway,
				"Connection check failed: "+err.Error())
		}
		// A successful refresh re-arms supervision: a watcher retired on a
		// permanent failure gets a fresh start, and a live one is replaced.
		if row.Transport == mcp.TransportStdio {
			sup.Ensure(mcpserver.StdioKey(id), mcpserver.NewStdioService(id, sqlDB, queries, manager, vaultStore, logger, grants))
		}

		cancelRemovedTools(canceler, id, before, keptFromListing(id, listed))

		return respondServer(r.Context(), w, http.StatusOK, queries, id, listed)
	}
}
