// GET /api/models - the selector-facing grouped catalog.
package providers

import (
	"net/http"
	"slices"
	"strings"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// GetModels answers the catalog: one group per stored provider
// (rows in creation order), entries per ModelGroup's rule.
func GetModels(queries *db.Queries, vaultStore *vault.Store, catalog *modelcatalog.Catalog) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		rows, err := queries.ListProviders(r.Context())
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return err
		}

		var names []string
		grouped := map[string][]apitypes.ModelEntry{}
		for _, row := range rows {
			custom, err := DecodeModels(row.Models)
			if err != nil {
				_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
				return err
			}
			key, err := providerKey(r.Context(), vaultStore, row.ID)
			if err != nil {
				_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
				return err
			}
			models, _ := systemModelsWithSource(r.Context(), row.BaseUrl, key,
				apitypes.ProviderProtocol(row.Protocol), catalog)
			entries := mergeEntries(row.ID, custom, systemModelIDs(models))
			if len(entries) == 0 {
				continue
			}
			if existing, ok := grouped[row.Name]; ok {
				existing = append(existing, entries...)
				// Stable: equal ids from different rows keep row
				// creation order and stay adjacent.
				slices.SortStableFunc(existing, func(a, b apitypes.ModelEntry) int {
					return strings.Compare(a.ID, b.ID)
				})
				grouped[row.Name] = existing
			} else {
				names = append(names, row.Name)
				grouped[row.Name] = entries
			}
		}

		out := apitypes.GetModelsResponse{Groups: make([]apitypes.ModelGroup, 0, len(names))}
		for _, name := range names {
			out.Groups = append(out.Groups, apitypes.ModelGroup{
				ProviderName: name,
				Models:       grouped[name],
			})
		}
		return api.WriteJSON(w, http.StatusOK, out)
	}
}

// mergeEntries tags one provider row's custom ∪ system ids with the
// row's id: earlier arguments win the dedupe, result sorted by id.
func mergeEntries(providerID string, custom []apitypes.ProviderModel, system []string) []apitypes.ModelEntry {
	seen := make(map[string]bool, len(custom)+len(system))
	entries := make([]apitypes.ModelEntry, 0, len(custom)+len(system))
	add := func(id string) {
		if seen[id] {
			return
		}
		seen[id] = true
		entries = append(entries, apitypes.ModelEntry{ID: id, ProviderID: providerID})
	}
	for _, model := range custom {
		add(model.ID)
	}
	for _, id := range system {
		add(id)
	}
	slices.SortFunc(entries, func(a, b apitypes.ModelEntry) int {
		return strings.Compare(a.ID, b.ID)
	})
	return entries
}
