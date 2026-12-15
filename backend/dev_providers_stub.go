//go:build !dev

package backend

import (
	"context"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/db"
)

// seedDevProviders is the production no-op: the dev provider fixture is
// compiled only with -tags dev (just run-dev).
func seedDevProviders(context.Context, *db.Queries, zerolog.Logger) error { return nil }
