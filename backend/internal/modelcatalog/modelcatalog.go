// Package modelcatalog answers a model's context window and output cap
// from the models.dev document of the provider the operator configured.
// It is the middle tier of limit resolution: a model the operator did
// not declare may still be known here; the endpoint's own live listing
// is the last tier.
package modelcatalog

import (
	"net/url"
	"strings"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
)

const (
	// catalogBaseURL is models.dev, the catalog's only source: the store
	// reads its v2 document shapes, which no other host serves.
	catalogBaseURL = "https://models.dev"
	// The v2 catalog endpoints under catalogBaseURL: the whole catalog
	// the URL map is reduced from, the per-provider hash index, and the
	// provider documents by id (providerEndpoint appends <id>.json).
	apiEndpoint       = catalogBaseURL + "/experimental/v2.0/api.json"
	indexEndpoint     = catalogBaseURL + "/experimental/v2.0/index.json"
	providersEndpoint = catalogBaseURL + "/experimental/v2.0/providers/"
	// fetchTimeout bounds one catalog GET of the index or a provider
	// document.
	fetchTimeout = 10 * time.Second
	// catalogMaxBytes caps one catalog body (download or stored file):
	// the largest provider document is under a MB, so anything larger
	// is an attack or corruption, not a catalog.
	catalogMaxBytes = 32 << 20
	// refreshInterval spaces the map, index and document refreshes: a
	// miss is rare, and providers publish models at model-release pace.
	refreshInterval = 24 * time.Hour
	// cacheFileMode keeps the stored catalog private to this process.
	cacheFileMode = 0o600
)

// providerEndpoint is one provider document's URL.
func providerEndpoint(id string) string {
	return providersEndpoint + id + ".json"
}

// Limits are the two token limits a model entry can state: the input
// context window and the output cap. Zero means the entry did not
// report that limit — the values are independent, and a missing one
// never borrows the other.
type Limits struct {
	Context int `json:"context,omitempty"`
	Output  int `json:"output,omitempty"`
}

// validLimit maps one stated number to a usable limit; absent, zero, or
// absurd values mean "not reported".
func validLimit(value *int) int {
	if value == nil || *value <= 0 || *value > apitypes.MaxModelContextWindow {
		return 0
	}
	return *value
}

// normalizeAPIBase reduces a base URL to scheme://host/path for matching:
// userinfo, query and fragment dropped, host lowercased, trailing slash
// removed. Anything that is not an http(s) URL with a host is rejected.
func normalizeAPIBase(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = strings.TrimSuffix(u.Path, "/")
	return u.String(), true
}
