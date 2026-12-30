//go:build dev

package main

import (
	"context"
	"net/http"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
)

// devSeedCatalogWait lets the boot catalog pass store the models.dev URL
// map before the rows are saved: a save fetches its own provider
// documents, but only for base URLs the stored map names, and never the
// map itself, so a row saved too early waits for the next pass (24 h) or
// a restart. The map download measured ~1.3 s.
const devSeedCatalogWait = 5 * time.Second

// seedDevProviders seeds the AVA_DEV_* providers at boot (`just run-dev`,
// `just test-ui-e2e`, `just memory-acceptance`).
func seedDevProviders(ctx context.Context, api http.Handler, logger zerolog.Logger) error {
	time.Sleep(devSeedCatalogWait)
	return backend.SeedDevProviders(ctx, api, logger)
}
