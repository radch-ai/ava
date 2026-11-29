// MCP tool definitions: GET /api/mcp/servers/{id}/tools/{toolId}/
// definition answers the stored, sanitized definition for the plugins
// page's inspector; POST …/definition/viewed records that the operator
// viewed it, clearing the changed-since-review flag. Viewing is a pure
// review-state write: no switch, gate or approval moves.
package mcpservers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
)

// readTool loads one catalog tool behind its server, folding the shared
// 404s: unknown server, unknown tool, and a server/tool mismatch.
func readTool(ctx context.Context, queries *db.Queries, w http.ResponseWriter, serverID, toolID string) (db.Tool, bool, error) {
	_, ok, fault := readServer(ctx, queries, w, serverID)
	if !ok {
		return db.Tool{}, false, fault
	}
	row, err := queries.GetTool(ctx, toolID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return db.Tool{}, false, api.WriteError(w, http.StatusNotFound,
				fmt.Sprintf("Tool %q not found", toolID))
		}
		_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return db.Tool{}, false, fmt.Errorf("read tool %q: %w", toolID, err)
	}
	// A tool belongs to exactly one server: a mismatched path pair is
	// a client error, not a cross-server read or write.
	if !row.ServerID.Valid || row.ServerID.String != serverID {
		return db.Tool{}, false, api.WriteError(w, http.StatusNotFound,
			fmt.Sprintf("Tool %q not found on server %q", toolID, serverID))
	}
	return row, true, nil
}

// ToolDefinition answers one tool's stored definition.
func ToolDefinition(queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		row, ok, fault := readTool(r.Context(), queries, w, r.PathValue("id"), r.PathValue("toolId"))
		if !ok {
			return fault
		}
		return api.WriteJSON(w, http.StatusOK, apitypes.McpToolDefinitionResponse{
			DefinitionJSON: row.DefinitionJson,
		})
	}
}

// ToolDefinitionViewed marks the tool's currently stored definition as
// viewed: the review baseline becomes what is stored now, in one
// statement, so a definition landing mid-flight is reviewed as its
// stored version, never a stale one. Bursts on the same tool draw a
// 429, like the toggles; the check sits after the reads, so only a
// real tool takes a throttle slot.
func ToolDefinitionViewed(throttle *api.Throttle, queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		serverID := r.PathValue("id")
		toolID := r.PathValue("toolId")

		_, ok, fault := readTool(r.Context(), queries, w, serverID, toolID)
		if !ok {
			return fault
		}
		if !throttle.Allow("tool-definition:" + toolID) {
			return api.WriteError(w, http.StatusTooManyRequests,
				"Viewing too fast — try again in a moment")
		}
		rows, err := queries.SetToolReviewedDigest(r.Context(), toolID)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("review tool %q definition: %w", toolID, err)
		}
		if rows == 0 {
			// Pruned between the read and the write: the review
			// found nothing to record, so it is not a success.
			return api.WriteError(w, http.StatusNotFound,
				fmt.Sprintf("Tool %q not found", toolID))
		}
		// 204 forbids a body, so the status goes out bare (WriteJSON
		// would encode null after the header and fail).
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}
