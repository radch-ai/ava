// Package agent serves POST /api/agent — agent creation.
package agent

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
)

// CreateAgent answers the UI's createAgent(): mint an id, trim and
// require a display name, then insert the agent and its initial thread
// in one transaction, the agent row first (the pointer FK is deferred).
// A taken name answers 409; a half-created agent is never visible.
func CreateAgent(sqlDB *sql.DB, queries *db.Queries) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		// The same cap the subagent endpoints use: a write body is bounded.
		r.Body = http.MaxBytesReader(w, r.Body, maxAgentBodyBytes)
		var req apitypes.CreateAgentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return api.WriteError(w, http.StatusBadRequest, "Invalid request body")
		}

		name, problem := api.CheckName(req.Name)
		if name == "" {
			return api.WriteError(w, http.StatusBadRequest, "Agent name is required")
		}
		if problem != "" {
			return api.WriteError(w, http.StatusBadRequest, problem)
		}
		id := uuid.NewString()

		// Absent userContext stores NULL; the create form sends the
		// field only when set.
		userContext := sql.NullString{}
		if req.UserContext != nil {
			userContext = sql.NullString{String: *req.UserContext, Valid: true}
		}
		threadID := uuid.NewString()
		tx, err := sqlDB.BeginTx(r.Context(), nil)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("begin create agent: %w", err)
		}
		qtx := queries.WithTx(tx)
		if err := qtx.CreateAgent(r.Context(), db.CreateAgentParams{
			ID:                    id,
			Name:                  name,
			Icon:                  req.Icon,
			SoulPersonality:       req.Soul.Personality,
			SoulIdentity:          req.Soul.Identity,
			UserContext:           userContext,
			OperatingInstructions: req.OperatingInstructions,
			ToolsContext:          req.ToolsContext,
			ActiveThreadID:        threadID,
		}); err != nil {
			_ = tx.Rollback()
			// The unique index on the name is the authority; the
			// driver's constraint code is the only thing read.
			if api.IsUniqueConstraint(err) {
				return api.WriteError(w, http.StatusConflict,
					fmt.Sprintf("An agent named \"%s\" already exists", name))
			}
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("insert agent: %w", err)
		}
		if err := qtx.InsertThread(r.Context(), db.InsertThreadParams{
			ID:      threadID,
			AgentID: sql.NullString{String: id, Valid: true},
			TaskID:  sql.NullString{},
			// The initial thread has no predecessor: it is the
			// start of the agent's display chain.
			PreviousThreadID: sql.NullString{},
			Kind:             "new",
		}); err != nil {
			_ = tx.Rollback()
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("insert initial thread: %w", err)
		}
		if err := tx.Commit(); err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("commit create agent: %w", err)
		}

		return api.WriteJSON(w, http.StatusCreated, apitypes.CreateAgentResponse{ID: id})
	}
}
