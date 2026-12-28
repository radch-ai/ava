//go:build dev

package main

import (
	"context"
	"net/http"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
)

// seedDevProviders seeds the AVA_DEV_* providers at boot (`just run-dev`,
// `just test-ui-e2e`, `just memory-acceptance`).
func seedDevProviders(ctx context.Context, api http.Handler, logger zerolog.Logger) error {
	return backend.SeedDevProviders(ctx, api, logger)
}
