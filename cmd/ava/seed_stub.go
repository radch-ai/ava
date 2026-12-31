//go:build !dev

package main

import (
	"context"
	"net/http"

	"github.com/rs/zerolog"
)

// seedDevProviders is the production no-op: seeding is compiled only with
// -tags dev.
func seedDevProviders(context.Context, http.Handler, zerolog.Logger) error { return nil }
