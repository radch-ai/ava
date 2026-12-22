// Shared tool-management flow: one implementation for every settings
// owner (agent or subagent). The owner binding supplies only the
// owner-scoped reads, preference writes, audit subject and revocation
// target; validation, grant/revoke ordering, payloads and response
// mapping stay here.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/tooladmission"
)

// ToolOwner binds the shared flow to one settings owner. Every method
// is owner-scoped data or revocation; none changes the behavior the
// agent endpoints already define. Exactly one subject is non-empty.
type ToolOwner interface {
	lookup(ctx context.Context) error
	lookupError(w http.ResponseWriter, err error) error
	throttleKey(scope string) string
	tools(ctx context.Context) ([]apitypes.AgentTool, error)
	gates(ctx context.Context) (map[string]bool, error)
	writeOptOut(ctx context.Context, runner *db.Queries, toolID string, enabled bool) error
	writeGate(ctx context.Context, runner *db.Queries, serverID string, enabled bool) error
	subject() (agentID, subagentID string)
	cancelTool(serverID, toolID string)
	cancelServer(serverID string)
}

// GetOwnerTools answers the catalog as this owner sees it: every
// installed tool with its global switch and the owner's opt-out, plus
// every server's gate state (absent = off).
func GetOwnerTools(queries *db.Queries, ownerFor func(id string) ToolOwner) Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		owner := ownerFor(r.PathValue("id"))
		if err := owner.lookup(r.Context()); err != nil {
			return owner.lookupError(w, err)
		}
		return writeOwnerTools(w, r, queries, owner)
	}
}

// ToggleOwnerTool writes or clears one owner's opt-out for one tool and
// answers the saved view. Bursts on the same target draw a 429.
func ToggleOwnerTool(throttle *Throttle, sqlDB *sql.DB, queries *db.Queries, ownerFor func(id string) ToolOwner) Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, maxOwnerBodyBytes)
		var req apitypes.ToggleAgentToolRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return WriteError(w, http.StatusBadRequest, "Invalid request body")
		}
		if req.Enabled == nil {
			return WriteError(w, http.StatusBadRequest, "enabled is required")
		}
		owner := ownerFor(r.PathValue("id"))
		toolID := r.PathValue("toolId")

		if err := owner.lookup(r.Context()); err != nil {
			return owner.lookupError(w, err)
		}
		tool, err := queries.GetTool(r.Context(), toolID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return WriteError(w, http.StatusNotFound, fmt.Sprintf("Tool %q not found", toolID))
			}
			_ = WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("get tool %q: %w", toolID, err)
		}

		if !throttle.Allow(owner.throttleKey("tool:" + toolID)) {
			return WriteError(w, http.StatusTooManyRequests,
				"Toggling too fast — try again in a moment")
		}

		outcome, reason := "revoke", "locally_disabled"
		if *req.Enabled {
			outcome, reason = "approve", "locally_enabled"
		}
		serverID := ""
		if tool.ServerID.Valid {
			serverID = tool.ServerID.String
		}
		agentID, subagentID := owner.subject()
		auditErr, err := ApplyToggle(r.Context(), sqlDB, queries, *req.Enabled,
			tooladmission.Decision{
				Event:      tooladmission.EventApprovalChange,
				AgentID:    agentID,
				SubagentID: subagentID,
				ServerID:   serverID,
				ToolID:     toolID,
				Outcome:    outcome,
				Reason:     reason,
			},
			func(runner *db.Queries) error {
				return owner.writeOptOut(r.Context(), runner, toolID, *req.Enabled)
			},
			// The opt-out takes effect even when its record fails; the
			// cancellation is best-effort by nature. Builtin entries
			// (no server) match too.
			func() { owner.cancelTool(serverID, toolID) })
		if err != nil {
			_ = WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("toggle opt-out %q for %s: %w", toolID, ownerLabel(owner), err)
		}

		// The toggle answers the same listing shape as GET: the editor
		// re-renders every switch from one source.
		return errors.Join(writeOwnerTools(w, r, queries, owner), auditErr)
	}
}

// ToggleOwnerMcp flips one owner's parent gate over one MCP server and
// answers the refreshed listing. The gate decides whether the owner
// uses the server's globally enabled tools; it never seeds or revokes
// a per-tool choice. Bursts on the same target draw a 429.
func ToggleOwnerMcp(throttle *Throttle, sqlDB *sql.DB, queries *db.Queries, ownerFor func(id string) ToolOwner) Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, maxOwnerBodyBytes)
		var req apitypes.ToggleAgentMcpRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return WriteError(w, http.StatusBadRequest, "Invalid request body")
		}
		if req.Enabled == nil {
			return WriteError(w, http.StatusBadRequest, "enabled is required")
		}
		owner := ownerFor(r.PathValue("id"))
		serverID := r.PathValue("serverId")

		if err := owner.lookup(r.Context()); err != nil {
			return owner.lookupError(w, err)
		}
		if _, err := queries.GetMcpServer(r.Context(), serverID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return WriteError(w, http.StatusNotFound,
					fmt.Sprintf("MCP server %q not found", serverID))
			}
			_ = WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("get mcp server %q: %w", serverID, err)
		}

		if !throttle.Allow(owner.throttleKey("mcp:" + serverID)) {
			return WriteError(w, http.StatusTooManyRequests,
				"Toggling too fast — try again in a moment")
		}

		outcome, reason := "revoke", "mcp_disabled"
		if *req.Enabled {
			outcome, reason = "approve", "mcp_enabled"
		}
		agentID, subagentID := owner.subject()
		auditErr, err := ApplyToggle(r.Context(), sqlDB, queries, *req.Enabled,
			tooladmission.Decision{
				Event:      tooladmission.EventApprovalChange,
				AgentID:    agentID,
				SubagentID: subagentID,
				ServerID:   serverID,
				Outcome:    outcome,
				Reason:     reason,
			},
			func(runner *db.Queries) error {
				return owner.writeGate(r.Context(), runner, serverID, *req.Enabled)
			},
			// Closing the gate revokes this server's admitted calls for
			// this owner.
			func() { owner.cancelServer(serverID) })
		if err != nil {
			_ = WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("toggle mcp gate %q for %s: %w", serverID, ownerLabel(owner), err)
		}

		return errors.Join(writeOwnerTools(w, r, queries, owner), auditErr)
	}
}

// ownerLabel names the owner a wrapped error refers to: the agent or
// the subagent the flow was bound to.
func ownerLabel(owner ToolOwner) string {
	agentID, subagentID := owner.subject()
	if agentID != "" {
		return fmt.Sprintf("agent %q", agentID)
	}
	return fmt.Sprintf("subagent %q", subagentID)
}

// writeOwnerTools answers the owner's tool listing plus its MCP gate
// state -- the one shape every tool-mutating endpoint returns, so the
// editor re-renders from a single source of truth. Every server is
// listed with its gate state (absent = off), so the editor can explain
// a global blocker and link to where it is managed.
func writeOwnerTools(w http.ResponseWriter, r *http.Request, queries *db.Queries, owner ToolOwner) error {
	tools, err := owner.tools(r.Context())
	if err != nil {
		_ = WriteError(w, http.StatusInternalServerError, "Internal server error")
		return fmt.Errorf("list owner tools for %s: %w", ownerLabel(owner), err)
	}
	gates, err := owner.gates(r.Context())
	if err != nil {
		_ = WriteError(w, http.StatusInternalServerError, "Internal server error")
		return fmt.Errorf("list owner mcp gates for %s: %w", ownerLabel(owner), err)
	}
	servers, err := queries.ListMcpServers(r.Context())
	if err != nil {
		_ = WriteError(w, http.StatusInternalServerError, "Internal server error")
		return fmt.Errorf("list mcp servers: %w", err)
	}
	out := apitypes.GetAgentToolsResponse{
		Tools:   tools,
		Servers: make([]apitypes.AgentMcpPreference, 0, len(servers)),
	}
	for _, server := range servers {
		out.Servers = append(out.Servers, apitypes.AgentMcpPreference{
			ServerID:      server.ID,
			Name:          server.Name,
			AgentEnabled:  gates[server.ID],
			ServerEnabled: server.Enabled != 0,
			CatalogState:  server.CatalogState,
		})
	}
	return WriteJSON(w, http.StatusOK, out)
}

// agentToolOwner binds the shared flow to one agent's settings.
type agentToolOwner struct {
	queries  *db.Queries
	canceler Canceler
	id       string
}

// AgentToolOwner returns the agent-owned binding for the shared tool
// flow. A nil canceler disables revocation (the tool list read only).
func AgentToolOwner(queries *db.Queries, canceler Canceler, id string) ToolOwner {
	return agentToolOwner{queries: queries, canceler: canceler, id: id}
}

func (o agentToolOwner) lookup(ctx context.Context) error {
	_, err := o.queries.GetAgentConfig(ctx, o.id)
	return err
}

func (o agentToolOwner) lookupError(w http.ResponseWriter, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return WriteError(w, http.StatusNotFound, fmt.Sprintf("Agent %q not found", o.id))
	}
	_ = WriteError(w, http.StatusInternalServerError, "Internal server error")
	return fmt.Errorf("get agent %q: %w", o.id, err)
}

func (o agentToolOwner) throttleKey(scope string) string {
	return "agent:" + o.id + ":" + scope
}

func (o agentToolOwner) tools(ctx context.Context) ([]apitypes.AgentTool, error) {
	rows, err := o.queries.ListAgentTools(ctx, o.id)
	if err != nil {
		return nil, err
	}
	tools := make([]apitypes.AgentTool, 0, len(rows))
	for _, row := range rows {
		tools = append(tools, apitypes.AgentTool{
			ID:              row.ID,
			Name:            row.Name,
			Description:     row.Description,
			GlobalEnabled:   row.GloballyEnabled != 0,
			LocallyDisabled: row.LocallyDisabled,
			Kind:            row.Kind,
			ServerID:        ServerIDPtr(row.ServerID),
		})
	}
	return tools, nil
}

func (o agentToolOwner) gates(ctx context.Context) (map[string]bool, error) {
	rows, err := o.queries.ListAgentMcps(ctx, o.id)
	if err != nil {
		return nil, err
	}
	gates := make(map[string]bool, len(rows))
	for _, row := range rows {
		gates[row.ServerID] = row.Enabled != 0
	}
	return gates, nil
}

func (o agentToolOwner) writeOptOut(ctx context.Context, runner *db.Queries, toolID string, enabled bool) error {
	if enabled {
		// Enabling drops the opt-out: inheritance resumes.
		return runner.RemoveAgentDisabledTool(ctx, db.RemoveAgentDisabledToolParams{
			AgentID: o.id, ToolID: toolID,
		})
	}
	return runner.AddAgentDisabledTool(ctx, db.AddAgentDisabledToolParams{
		AgentID: o.id, ToolID: toolID,
	})
}

func (o agentToolOwner) writeGate(ctx context.Context, runner *db.Queries, serverID string, enabled bool) error {
	value := int64(0)
	if enabled {
		value = 1
	}
	_, err := runner.SetAgentMcpEnabled(ctx, db.SetAgentMcpEnabledParams{
		AgentID: o.id, ServerID: serverID, Enabled: value,
	})
	return err
}

func (o agentToolOwner) subject() (agentID, subagentID string) {
	return o.id, ""
}

func (o agentToolOwner) cancelTool(serverID, toolID string) {
	if o.canceler != nil {
		o.canceler.CancelAgentToolCalls(o.id, serverID, toolID)
	}
}

func (o agentToolOwner) cancelServer(serverID string) {
	if o.canceler != nil {
		o.canceler.CancelAgentServerTools(o.id, serverID)
	}
}

// subagentToolOwner binds the shared flow to one subagent's own
// settings. It never reads or inherits the calling agent's preferences.
type subagentToolOwner struct {
	queries  *db.Queries
	canceler SubagentCanceler
	id       string
}

// SubagentToolOwner returns the subagent-owned binding for the shared
// tool flow. A nil canceler disables revocation (the tool list read
// only).
func SubagentToolOwner(queries *db.Queries, canceler SubagentCanceler, id string) ToolOwner {
	return subagentToolOwner{queries: queries, canceler: canceler, id: id}
}

func (o subagentToolOwner) lookup(ctx context.Context) error {
	_, err := o.queries.GetSubagentID(ctx, o.id)
	return err
}

func (o subagentToolOwner) lookupError(w http.ResponseWriter, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return WriteError(w, http.StatusNotFound, fmt.Sprintf("Subagent %q not found", o.id))
	}
	_ = WriteError(w, http.StatusInternalServerError, "Internal server error")
	return fmt.Errorf("get subagent %q: %w", o.id, err)
}

func (o subagentToolOwner) throttleKey(scope string) string {
	return "subagent:" + o.id + ":" + scope
}

func (o subagentToolOwner) tools(ctx context.Context) ([]apitypes.AgentTool, error) {
	rows, err := o.queries.ListSubagentTools(ctx, o.id)
	if err != nil {
		return nil, err
	}
	tools := make([]apitypes.AgentTool, 0, len(rows))
	for _, row := range rows {
		tools = append(tools, apitypes.AgentTool{
			ID:              row.ID,
			Name:            row.Name,
			Description:     row.Description,
			GlobalEnabled:   row.GloballyEnabled != 0,
			LocallyDisabled: row.LocallyDisabled,
			Kind:            row.Kind,
			ServerID:        ServerIDPtr(row.ServerID),
		})
	}
	return tools, nil
}

func (o subagentToolOwner) gates(ctx context.Context) (map[string]bool, error) {
	rows, err := o.queries.ListSubagentMcps(ctx, o.id)
	if err != nil {
		return nil, err
	}
	gates := make(map[string]bool, len(rows))
	for _, row := range rows {
		gates[row.ServerID] = row.Enabled != 0
	}
	return gates, nil
}

func (o subagentToolOwner) writeOptOut(ctx context.Context, runner *db.Queries, toolID string, enabled bool) error {
	if enabled {
		return runner.RemoveSubagentDisabledTool(ctx, db.RemoveSubagentDisabledToolParams{
			SubagentID: o.id, ToolID: toolID,
		})
	}
	return runner.AddSubagentDisabledTool(ctx, db.AddSubagentDisabledToolParams{
		SubagentID: o.id, ToolID: toolID,
	})
}

func (o subagentToolOwner) writeGate(ctx context.Context, runner *db.Queries, serverID string, enabled bool) error {
	value := int64(0)
	if enabled {
		value = 1
	}
	_, err := runner.SetSubagentMcpEnabled(ctx, db.SetSubagentMcpEnabledParams{
		SubagentID: o.id, ServerID: serverID, Enabled: value,
	})
	return err
}

func (o subagentToolOwner) subject() (agentID, subagentID string) {
	return "", o.id
}

func (o subagentToolOwner) cancelTool(serverID, toolID string) {
	if o.canceler != nil {
		o.canceler.CancelSubagentToolCalls(o.id, serverID, toolID)
	}
}

func (o subagentToolOwner) cancelServer(serverID string) {
	if o.canceler != nil {
		o.canceler.CancelSubagentServerTools(o.id, serverID)
	}
}

// maxOwnerBodyBytes caps the write bodies the owner tool endpoints
// decode — the per-tool toggle and the MCP gate, for agents and
// subagents alike — at the providers' 1 MiB.
const maxOwnerBodyBytes = 1 << 20
