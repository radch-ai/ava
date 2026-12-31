// POST /api/providers - add a connection. Custom models arrive
// later, via PATCH on the created provider.
package providers

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// CreateProvider validates the body (non-empty name, http(s) base
// URL), verifies the connection — keyed or keyless — with one prompt
// probe when a model is known, before anything is written, and answers
// 201 with the minted uuid id. The row and its sealed key commit in one
// transaction: a failed key write leaves no provider behind.
func CreateProvider(queries *db.Queries, sqlDB *sql.DB, vaultStore *vault.Store, catalog *modelcatalog.Store) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, maxProviderBodyBytes)
		var req apitypes.CreateProviderRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return api.WriteError(w, http.StatusBadRequest, "Invalid request body")
		}

		if strings.TrimSpace(req.Name) == "" {
			return api.WriteError(w, http.StatusBadRequest,
				"Provider name is required")
		}
		if !isValidBaseURL(req.BaseURL) {
			return api.WriteError(w, http.StatusBadRequest,
				"Invalid baseUrl: must be an http(s) URL")
		}
		protocol, ok := parseProviderProtocol(req.Protocol)
		if !ok {
			return api.WriteError(w, http.StatusBadRequest,
				"protocol must be openai-responses or anthropic")
		}

		// The saved value is the SDK base URL: the one candidate is
		// normalized for the protocol and verified before saving. A
		// rejected key or URL writes nothing. The provider's missing
		// catalog documents are fetched before the connection check —
		// the save waits a short budget for them, the fetch itself is
		// detached — so the probe model can come from the stored
		// document; a failed or slow fetch never blocks the save.
		baseURL := NormalizeBaseURL(protocol, req.BaseURL)
		fetchCatalogDocuments(catalog, baseURL)
		if err := verifySave(r.Context(), baseURL, req.APIKey, protocol, catalog, nil); err != nil {
			return api.WriteError(w, http.StatusBadRequest,
				"Connection check failed: "+err.Error())
		}

		id := uuid.NewString()

		tx, err := sqlDB.BeginTx(r.Context(), nil)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("begin provider create: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		qtx := queries.WithTx(tx)
		if err := qtx.CreateProvider(r.Context(), db.CreateProviderParams{
			ID:       id,
			Name:     req.Name,
			BaseUrl:  baseURL,
			Protocol: string(protocol),
			Models:   "[]",
		}); err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("insert provider: %w", err)
		}

		// The key, when there is one, is sealed as the provider's
		// runtime-vault entry in the same transaction.
		if req.APIKey != "" {
			if err := vaultStore.PutThrough(r.Context(), qtx, vault.NameRuntime,
				ProviderEntryName(id), kindProvider, []byte(req.APIKey), nil); err != nil {
				_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
				return fmt.Errorf("seal key for provider %q: %w", id, err)
			}
		}
		if err := tx.Commit(); err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("commit provider create %q: %w", id, err)
		}

		return api.WriteJSON(w, http.StatusCreated, apitypes.CreateProviderResponse{ID: id})
	}
}
