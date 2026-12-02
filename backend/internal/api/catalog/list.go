package catalog

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/radch-ai/ava/backend/internal/api"
)

// MaxParamLen bounds the pass-through search and cursor values and the
// registry names the detail, install and create handlers resolve:
// generous for any real query, small enough to keep the upstream
// request, cache keys and stored snapshot bounded.
const MaxParamLen = 256

// List answers one catalog page. `source=featured` pages the embedded
// curated snapshot locally; `source=registry` (or none) fetches the
// official registry with the shared search/cursor/limit semantics.
func List(service *Service) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		query := r.URL.Query()
		source := query.Get("source")
		if source != "" && source != "featured" && source != "registry" {
			_ = api.WriteError(w, http.StatusBadRequest, "Unknown catalog source")
			return nil // handled client error
		}
		limit := DefaultLimit
		if raw := query.Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > MaxLimit {
				_ = api.WriteError(w, http.StatusBadRequest, "Invalid limit")
				return nil // handled client error
			}
			limit = n
		}
		search := strings.TrimSpace(query.Get("search"))
		cursor := query.Get("cursor")
		if l := len(search); l > 0 && l < 3 {
			_ = api.WriteError(w, http.StatusBadRequest, "Search must contain at least 3 characters")
			return nil // handled client error
		}
		if len(search) > MaxParamLen || len(cursor) > MaxParamLen {
			_ = api.WriteError(w, http.StatusBadRequest, "Search or cursor too long")
			return nil // handled client error
		}
		if source == "featured" {
			page, err := featuredPage(service.featured, search, cursor, limit)
			if err != nil {
				_ = api.WriteError(w, http.StatusBadRequest, "Invalid featured cursor")
				return nil // handled client error
			}
			return api.WriteJSON(w, http.StatusOK, page)
		}
		page, err := service.Fetch(r.Context(), search, cursor, limit)
		if err != nil {
			_ = api.WriteError(w, http.StatusBadGateway, "Catalog unavailable")
			return fmt.Errorf("fetch catalog (search %q, cursor %q): %w", search, cursor, err)
		}
		return api.WriteJSON(w, http.StatusOK, page)
	}
}
