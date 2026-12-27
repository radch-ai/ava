//go:build !dev

package backend

import (
	"context"
	"net/http"

	"github.com/rs/zerolog"
)

// seedProviders is the production no-op: seeding from AVA_DEV_* is
// compiled only with -tags dev (just run-dev).
func seedProviders(context.Context, http.Handler, zerolog.Logger) error { return nil }
