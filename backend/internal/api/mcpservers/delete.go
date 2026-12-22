// DELETE /api/mcp/servers/{id} - remove a server: its catalog rows
// and their agent opt-outs cascade away, the secrets blob goes, and the
// live client is torn down.
package mcpservers

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/supervisor"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// Delete removes one server and everything it owns. grants retires the
// server's managed OAuth source; nil when OAuth is not wired.
func Delete(throttle *api.Throttle, manager *mcp.Manager, sup *supervisor.Manager, queries *db.Queries, vaultStore *vault.Store, canceler api.Canceler, grants mcpserver.GrantResolver) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")

		if _, ok, fault := readServer(r.Context(), queries, w, id); !ok {
			return fault
		}
		if !throttle.Allow("mcp:" + id) {
			return api.WriteError(w, http.StatusTooManyRequests,
				"Deleting too fast — try again in a moment")
		}

		// Units first: a watcher that saw its client die would respawn
		// the server. Stop on an unknown key returns at once.
		_ = sup.Stop(mcpserver.StdioKey(id), mcpserver.StdioStopWait)

		// The commit section holds the publication lock: no verified
		// publication can install a client for a row being deleted, and
		// no credential cutover interleaves.
		defer mcpserver.Lock(id)()
		// The secrets entry goes first: a failed row delete then
		// leaves a secrets-less server (re-enterable), never a stale
		// sealed blob.
		if err := vaultStore.Delete(r.Context(), vault.NameRuntime,
			mcpserver.EntryName(id)); err != nil && !errors.Is(err, vault.ErrNotFound) {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("delete secrets for %q: %w", id, err)
		}
		// Row delete cascades the server's tools and their opt-outs.
		if _, err := queries.DeleteMcpServer(r.Context(), id); err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("delete mcp server %q: %w", id, err)
		}

		// Removal revokes every admitted call for the server.
		manager.Close(id)
		if canceler != nil {
			canceler.CancelServerTools(id)
		}
		if grants != nil {
			grants.Retire(id)
		}
		auditErr := auditApproval(r.Context(), queries, id, "revoke", "server_deleted")
		return errors.Join(api.WriteJSON(w, http.StatusOK,
			apitypes.DeleteMcpServerResponse{Message: "MCP server deleted"}), auditErr)
	}
}
