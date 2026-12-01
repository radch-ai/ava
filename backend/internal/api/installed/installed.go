// Package installed serves GET /api/plugins/installed: the Plugins
// sidebar's lean listing — one row per configured MCP server and one per
// built-in tool, each with its name and global switch. Descriptions,
// connection config, catalog snapshots and per-server tool rows belong
// to the detail pages' own reads, never to this surface.
package installed

import (
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
)

// Get answers the sidebar's entire diet: servers in creation order, then
// built-in tools, identity and switch only.
func Get(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		servers, err := queries.ListMcpServerRefs(r.Context())
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("list installed servers: %w", err)
		}
		builtins, err := queries.ListBuiltinToolRefs(r.Context())
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("list installed built-in tools: %w", err)
		}
		out := apitypes.GetInstalledResponse{
			Servers:      make([]apitypes.InstalledServerRef, 0, len(servers)),
			BuiltinTools: make([]apitypes.InstalledToolRef, 0, len(builtins)),
		}
		for _, row := range servers {
			out.Servers = append(out.Servers, apitypes.InstalledServerRef{
				ID:      row.ID,
				Name:    row.Name,
				Enabled: row.Enabled != 0,
			})
		}
		for _, row := range builtins {
			out.BuiltinTools = append(out.BuiltinTools, apitypes.InstalledToolRef{
				ID:      row.ID,
				Name:    row.Name,
				Enabled: row.Enabled != 0,
			})
		}
		return api.WriteJSON(w, http.StatusOK, out)
	}
}
