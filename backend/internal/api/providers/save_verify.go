// Save-time verification of a provider connection: the listing decides
// nothing but the model set; one ephemeral prompt probe verifies the
// effective base URL, key and model.
package providers

import (
	"context"
	"net/http"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
)

// catalogFetchTimeout bounds how long a provider save waits for its
// missing catalog documents. The save must not wait on models.dev: the
// server's write deadline is 15 s and the UI abandons a request after
// 30 s. The fetch itself runs under catalogFetchBudget.
var catalogFetchTimeout = 5 * time.Second

// catalogFetchBudget bounds the detached document fetch a save starts:
// it outlives the request, so it needs a deadline of its own.
const catalogFetchBudget = 60 * time.Second

// fetchCatalogDocuments starts the save's document fetch and waits at
// most catalogFetchTimeout for it. The stored map names the claimants
// and only a missing document is downloaded; a base URL the map does
// not know fetches nothing. The fetch is detached from the request, so
// a slow models.dev never costs the save more than the wait and is
// never cancelled by it. Failures are the store's to log and never
// block the save.
func fetchCatalogDocuments(catalog *modelcatalog.Store, baseURL string) {
	if catalog == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), catalogFetchBudget)
		defer cancel()
		_ = catalog.FetchMissing(ctx, baseURL)
	}()
	select {
	case <-done:
	case <-time.After(catalogFetchTimeout):
	}
}

// verifySave is the save-time verification of a provider connection. A
// listing that answers 401/403, or a host that gives no answer at all,
// fails before any prompt is sent: those statuses can be relied on.
// Every other listing answer — absent (404/405), empty, another shape,
// a 2xx error body — only means the listing contributed no models.
//
// The probed model is the first system model (live listing, else
// catalog), else the first of custom, else none — and none means no
// probe: the provider saves as is, adding nothing to the selector until
// a custom model is saved (which probes with the stored URL and key).
func verifySave(ctx context.Context, baseURL, apiKey string, protocol apitypes.ProviderProtocol, catalog *modelcatalog.Store, custom []apitypes.ProviderModel) error {
	models, _, err := resolveModels(ctx, baseURL, apiKey, protocol, catalog)
	if err != nil {
		if st := listingStatus(err); st == http.StatusUnauthorized || st == http.StatusForbidden || st == 0 {
			return err
		}
	}
	var model string
	if len(models) > 0 {
		model = models[0].ID
	} else if len(custom) > 0 {
		model = custom[0].ID
	}
	if model == "" {
		return nil
	}
	return probePrompt(ctx, baseURL, apiKey, protocol, model)
}
