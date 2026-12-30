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

// catalogFetchTimeout bounds the catalog fetch a provider save runs
// before its connection check. The save must not wait on models.dev:
// the server's write deadline is 15 s and the UI abandons a request
// after 30 s, while the map download alone may take 60 s. A timed-out
// fetch saves the provider with no document; a resolver miss then
// schedules the background refresh that completes it.
var catalogFetchTimeout = 5 * time.Second

// ensureCatalog fetches the connection's catalog documents within the
// save path's budget. Failures are the store's to log and never block
// the save.
func ensureCatalog(ctx context.Context, catalog *modelcatalog.Store, baseURL string) {
	ctx, cancel := context.WithTimeout(ctx, catalogFetchTimeout)
	defer cancel()
	_ = catalog.Ensure(ctx, baseURL)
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
