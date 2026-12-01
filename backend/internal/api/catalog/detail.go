// GET /api/catalog/server - one registry entry's full display
// metadata: the page-facing sibling of the install template. Both
// resolve through the registry's exact-name lookup; this one only
// carries published display facts, never tools or connection
// instructions.
package catalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
)

// Registry strings are publisher-controlled; the detail bounds the
// large ones. The published description tops out at 100 characters and
// the version at 255 in the official schema — the description ceiling
// leaves room for registry drift without letting a hostile entry push
// unbounded text into a page.
const (
	maxDetailDescription = 1024
	maxDetailVersion     = 255
	// maxDetailURL caps the link and icon fields. A truncated URL is
	// not a link, so an over-long one is dropped at the trust boundary
	// instead of being cut.
	maxDetailURL = 2048
)

// Detail answers one entry's display metadata: fresh cache hits return
// directly, concurrent lookups of the same name share one upstream
// call, and a failed lookup is never cached.
func (s *Service) Detail(ctx context.Context, name string) (apitypes.CatalogServerDetail, error) {
	key := "detail:" + url.QueryEscape(name)
	if cached, ok := s.cache.get(key, s.now()); ok {
		return cached.(apitypes.CatalogServerDetail), nil
	}
	v, err, _ := s.sf.Do(key, func() (any, error) {
		// Detached from the initiating request: one caller's
		// disconnect must not fail flight-mates. The client timeout
		// still bounds the call.
		entry, err := resolveLatest(context.WithoutCancel(ctx), s.client, s.baseURL, name)
		if err != nil {
			return apitypes.CatalogServerDetail{}, err
		}
		detail := detailOf(entry)
		s.cache.set(key, detail, s.ttl, s.now())
		return detail, nil
	})
	if err != nil {
		return apitypes.CatalogServerDetail{}, err
	}
	return v.(apitypes.CatalogServerDetail), nil
}

// Detail answers one entry's display metadata. The name rides in a
// query parameter — registry names contain `/`, and a ServeMux wildcard
// must be terminal.
func Detail(service *Service) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" {
			_ = api.WriteError(w, http.StatusBadRequest, "Missing server name")
			return nil // handled client error
		}
		if len(name) > maxParamLen {
			_ = api.WriteError(w, http.StatusBadRequest, "Server name too long")
			return nil // handled client error
		}
		detail, err := service.Detail(r.Context(), name)
		if err != nil {
			if errors.Is(err, ErrNotExist) {
				_ = api.WriteError(w, http.StatusNotFound, "Server not found in registry")
				return nil // handled client error
			}
			_ = api.WriteError(w, http.StatusBadGateway, "Catalog unavailable")
			return fmt.Errorf("fetch catalog detail %q: %w", name, err)
		}
		return api.WriteJSON(w, http.StatusOK, detail)
	}
}
