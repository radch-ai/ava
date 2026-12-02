package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/auth"
	"github.com/radch-ai/ava/backend/sqlstore"
	"github.com/radch-ai/ava/gateway"
	"github.com/radch-ai/ava/ui/web"
	"github.com/radch-ai/ava/utils"
)

// newServeCmd serves the API and the gateway only.
func newServeCmd(logger zerolog.Logger) *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Serve the API (/api) and the gateway (/ws)",
		Args:  cobra.NoArgs,
		Run: func(*cobra.Command, []string) {
			serve(logger, nil)
		},
	}
}

// newWebCmd serves the embedded web client from the same origin as the API
// and the gateway. A binary built without the client build fails before any
// port is bound.
func newWebCmd(logger zerolog.Logger) *cobra.Command {
	return &cobra.Command{
		Use:   "web",
		Short: "Serve the web UI, the API (/api) and the gateway (/ws) from one origin",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			ui, err := web.Packed()
			if err != nil {
				return err
			}
			serve(logger, ui)
			return nil
		},
	}
}

// newRootMux mounts the components both server modes share: the API under
// /api (prefix stripped on the way in) and the gateway at /ws behind the
// session guard (the upgrade carries the cookie). The web client, when
// present, owns every other path — the mux prefers the more specific /api/
// and GET /ws patterns. /healthz comes from utils.Serve.
func newRootMux(api, ws, ui http.Handler) *http.ServeMux {
	root := http.NewServeMux()
	root.Handle("/api/", http.StripPrefix("/api", api))
	root.Handle("GET /ws", ws)
	if ui != nil {
		root.Handle("/", ui)
	}
	return root
}

// serve runs the server; ui is nil when the web client is not served.
func serve(logger zerolog.Logger, ui http.Handler) {
	logger.Info().Str("version", Version).Msg("starting ava")

	// Load configuration
	cfg := loadConfig(logger)

	// Create cancellable context for graceful shutdown
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	logger.Info().
		Str("addr", cfg.Addr).
		Msg("Configuration loaded")

	// Open the store here so the backend stays engine-agnostic.
	sqlDB, err := sqlstore.OpenSQLite(cfg.DBPath)
	if err != nil {
		logger.Fatal().Err(err).Msg("Failed to open store")
	}

	// The catalog's cache lives beside the database: the directory is
	// the one this process owns and already exists for a file-backed
	// store. An in-memory database has no such directory.
	catalogCache := ""
	if cfg.DBPath != ":memory:" {
		catalogCache = filepath.Join(filepath.Dir(cfg.DBPath), "model-catalog.json")
	}
	catalog, err := backend.LoadModelCatalog(cfg.ModelCatalogURL, catalogCache, logger)
	if err != nil {
		logger.Fatal().Err(err).Msg("Model catalog load failed")
	}

	apiRouter, authSessions, turnSvc, err := backend.New(sqlDB, logger, cfg.MasterKey, cfg.ToolLimits, cfg.RegistryURL, catalog, cfg.OAuth)
	if err != nil {
		logger.Fatal().Err(err).Msg("Backend init failed")
	}
	authMiddleware, err := auth.NewMiddleware(cfg.Token, authSessions)
	if err != nil {
		logger.Fatal().Err(err).Msg("Auth setup failed")
	}
	apiHandler := authMiddleware.Authenticate(apiRouter, backend.OAuthCallbackRoute)

	gw, err := gateway.New(&gateway.Config{
		ResolveModel:         turnSvc.ResolveModel,
		Journal:              turnSvc,
		GetAgentConfig:       turnSvc.GetAgentConfig,
		Tools:                turnSvc.AgentTools,
		GetAgentThread:       turnSvc.GetAgentThread,
		NoteDiscoveredWindow: turnSvc.RecordDiscoveredWindow,
	}, logger)
	if err != nil {
		logger.Fatal().Err(err).Msg("Gateway init failed")
	}

	if ui != nil {
		logger.Info().Msg("web UI mounted (embedded build)")
	}
	root := newRootMux(apiHandler, authMiddleware.Guard(gw), ui)

	if err := utils.Serve(ctx, root, cfg.Addr, logger); err != nil {
		logger.Fatal().Err(err).Msg("Server failed")
	}
	// Retire the signal handler now that Serve returned: a second
	// Ctrl-C during the drain below otherwise lands in a channel
	// nobody reads.
	cancel()

	// The server closed its connections; give running turns a
	// bounded moment to settle their partial answers into the
	// thread before the process exits.
	gw.Drain(10 * time.Second)

	// Close the tool layer: live MCP clients are torn down and the audit
	// retention ticker stops.
	turnSvc.CloseTools()
}
