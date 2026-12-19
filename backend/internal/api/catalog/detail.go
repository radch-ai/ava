// GET /api/catalog/server - one registry entry's full display
// metadata: the page-facing sibling of the install template. Both
// resolve through the registry's exact-name lookup; this one only
// carries display facts — a featured entry's title may be the curated
// one — never tools or connection instructions.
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

// Detail answers one entry's display metadata plus its advertised OAuth
// support. Display facts are cached and concurrent lookups share one
// upstream call; the capability is composed per request — an authored
// Featured value, or a fresh probe of the selected entry's own HTTP
// endpoint (no OAuth caching). A failed lookup is never cached.
func (s *Service) Detail(ctx context.Context, name string) (apitypes.CatalogServerDetail, error) {
	entry, err := s.resolveDetailEntry(ctx, name)
	if err != nil {
		return apitypes.CatalogServerDetail{}, err
	}
	return s.detailWithCapability(ctx, entry), nil
}

// Metadata answers one entry's display metadata without probing its
// endpoint. Install snapshots and sign-in preparation only need the
// display facts; capability stays on the detail request.
func (s *Service) Metadata(ctx context.Context, name string) (apitypes.CatalogServerDetail, error) {
	entry, err := s.resolveDetailEntry(ctx, name)
	if err != nil {
		return apitypes.CatalogServerDetail{}, err
	}
	return s.namedDetail(entry), nil
}

// resolveDetailEntry returns one entry's cached registry facts, sharing
// one upstream lookup among concurrent callers.
func (s *Service) resolveDetailEntry(ctx context.Context, name string) (registryEntry, error) {
	key := "detail:" + url.QueryEscape(name)
	entry, ok := s.cachedEntry(key)
	if !ok {
		v, err, _ := s.sf.Do(key, func() (any, error) {
			// Detached from the initiating request: one caller's
			// disconnect must not fail flight-mates. The client timeout
			// still bounds the call.
			entry, err := resolveLatest(context.WithoutCancel(ctx), s.client, s.baseURL, name)
			if err != nil {
				return registryEntry{}, err
			}
			s.cache.set(key, entry, s.ttl, s.now())
			return entry, nil
		})
		if err != nil {
			return registryEntry{}, err
		}
		entry = v.(registryEntry)
	}
	return entry, nil
}

// cachedEntry returns a fresh cached registry entry, if any.
func (s *Service) cachedEntry(key string) (registryEntry, bool) {
	if cached, ok := s.cache.get(key, s.now()); ok {
		return cached.(registryEntry), true
	}
	return registryEntry{}, false
}

// namedDetail is detailOf under the entry's display title: a featured
// entry that published no title is named by its curated one, so the page
// header, the sign-in target name and the stored catalog title agree with
// the card.
func (s *Service) namedDetail(entry registryEntry) apitypes.CatalogServerDetail {
	entry.Server.Title = s.displayTitle(entry.Server.Name, entry.Server.Title)
	return detailOf(entry)
}

// detailWithCapability composes the response: the authored Featured
// value when the identity is curated; otherwise a fresh probe of the
// selected HTTP endpoint; explicit false when the entry has no
// installable HTTP endpoint. Inconclusive stays omitted.
func (s *Service) detailWithCapability(ctx context.Context, entry registryEntry) apitypes.CatalogServerDetail {
	detail := s.namedDetail(entry)
	if authored, ok := s.featuredByName[detail.Name]; ok {
		if authored.OAuthSupported != nil {
			supported := *authored.OAuthSupported
			detail.OAuthSupported = &supported
		}
		return detail
	}
	if remote, ok := firstHTTPRemote(entry.Server); ok {
		endpoint := safeURL(remote.URL)
		// A catalog Connect always requires HTTPS, so a plaintext
		// remote cannot advertise it: probing it would offer an action
		// the sign-in refuses.
		if u, err := url.Parse(endpoint); err == nil && u.Scheme == "https" {
			detail.OAuthSupported = s.probe(ctx, endpoint)
			return detail
		}
	}
	unsupported := false
	detail.OAuthSupported = &unsupported
	return detail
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
		if len(name) > MaxParamLen {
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
