// DELETE /api/providers/{id} - remove a stored connection.
package providers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// DeleteProvider removes the provider's stored row (custom model
// array included) and drops the catalog documents its base URL claimed
// when no other row claims them. Stored model strings elsewhere
// survive — staleness is caught at call time.
func DeleteProvider(queries *db.Queries, vaultStore *vault.Store, catalog *modelcatalog.Store) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")

		row, err := queries.GetProvider(r.Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			return api.WriteError(w, http.StatusNotFound,
				fmt.Sprintf("Provider %q not found", id))
		} else if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("read provider %q: %w", id, err)
		}
		// The key entry goes first: a failed row delete then leaves a
		// keyless provider (re-enterable), never a stale sealed key.
		if err := vaultStore.Delete(r.Context(), vault.NameRuntime,
			ProviderEntryName(id)); err != nil && !errors.Is(err, vault.ErrNotFound) {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("delete key entry for provider %q: %w", id, err)
		}

		if err := queries.DeleteProvider(r.Context(), id); err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("delete provider %q: %w", id, err)
		}
		// The deleted row leaves no cached listing behind either, and
		// its catalog documents go once no remaining row claims them.
		evictModelCache(apitypes.ProviderProtocol(row.Protocol), row.BaseUrl)
		dropUnclaimed(r.Context(), queries, catalog, row.BaseUrl)

		return api.WriteJSON(w, http.StatusOK,
			apitypes.DeleteProviderResponse{Message: "Provider deleted"})
	}
}

// dropUnclaimed removes the documents oldBaseURL claims that no stored
// provider row claims anymore — the edit and delete rule for documents
// shared by rows on one base URL. A ListProviders failure leaves the
// documents in place and reports nothing: the row change already
// succeeded.
func dropUnclaimed(ctx context.Context, queries *db.Queries, catalog *modelcatalog.Store, oldBaseURL string) {
	old := catalog.Claimants(oldBaseURL)
	if len(old) == 0 {
		return
	}
	rows, err := queries.ListProviders(ctx)
	if err != nil {
		return
	}
	keep := map[string]bool{}
	for _, row := range rows {
		for _, id := range catalog.Claimants(row.BaseUrl) {
			keep[id] = true
		}
	}
	for _, id := range old {
		if !keep[id] {
			catalog.Remove(id)
		}
	}
}
