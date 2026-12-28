package main

import (
	"context"
	"fmt"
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
			serveOrFatal(logger, nil)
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
			serveOrFatal(logger, ui)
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

// serveOrFatal runs serve and fails the process on a server error,
// after serve's defers have unwound.
func serveOrFatal(logger zerolog.Logger, ui http.Handler) {
	if err := serve(logger, ui); err != nil {
		logger.Fatal().Err(err).Msg("Server failed")
	}
}

// serve runs the server; ui is nil when the web client is not served.
// It answers a failure instead of exiting, so its defers unwind before
// the caller logs and fails the process.
func serve(logger zerolog.Logger, ui http.Handler) error {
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
		return fmt.Errorf("open store: %w", err)
	}
	// Cleanup runs on every return path below; the caller logs and
	// exits only after the defers have unwound.
	defer func() { _ = sqlDB.Close() }()

	// The catalog's cache lives beside the database: the directory is
	// the one this process owns and already exists for a file-backed
	// store. An in-memory database has no such directory.
	catalogCache := ""
	if cfg.DBPath != ":memory:" {
		catalogCache = filepath.Join(filepath.Dir(cfg.DBPath), "model-catalog.json")
	}
	catalog, err := backend.LoadModelCatalog(cfg.ModelCatalogURL, catalogCache, logger)
	if err != nil {
		return fmt.Errorf("model catalog load: %w", err)
	}

	apiRouter, authSessions, runSvc, err := backend.New(sqlDB, logger, cfg.MasterKey, cfg.ToolLimits, cfg.RegistryURL, catalog, cfg.OAuth, cfg.DataDir)
	if err != nil {
		return fmt.Errorf("backend init: %w", err)
	}
	if err := seedDevProviders(context.Background(), apiRouter, logger); err != nil {
		return fmt.Errorf("seed providers: %w", err)
	}
	authMiddleware, err := auth.NewMiddleware(cfg.Token, authSessions)
	if err != nil {
		return fmt.Errorf("auth setup: %w", err)
	}
	apiHandler := authMiddleware.Authenticate(apiRouter, backend.OAuthCallbackRoute)

	gw, err := gateway.New(&gateway.Config{
		ResolveModel:        runSvc.ResolveModel,
		Journal:             runSvc,
		GetAgentConfig:      runSvc.GetAgentConfig,
		Tools:               runSvc.AgentTools,
		ActiveThreadID:      runSvc.ActiveThreadID,
		GetAgentThread:      runSvc.GetAgentThread,
		Memory:              runSvc,
		Subagents:           runSvc.EnabledSubagents,
		SubagentRuntime:     runSvc.SubagentRuntime,
		Tasks:               runSvc,
		SubagentConcurrency: cfg.SubagentConcurrency,
	}, logger)
	if err != nil {
		return fmt.Errorf("gateway init: %w", err)
	}
	// The boot check's second branch: subagent results the previous
	// process saved but never handed over ride host-started runs now.
	// A failure is logged and serving continues — the rows stay running
	// with finished_ms set and are delivered at the next restart.
	if err := gw.DeliverPendingSubagentResults(context.Background()); err != nil {
		logger.Error().Err(err).Msg("deliver pending subagent results")
	}

	if ui != nil {
		logger.Info().Msg("web UI mounted (embedded build)")
	}
	root := newRootMux(apiHandler, authMiddleware.Guard(gw), ui)

	// Memory readiness never gates chat or the API: the saved local
	// runtime starts in the background and reports its own failures.
	runSvc.StartMemory(ctx)

	serveErr := utils.Serve(ctx, root, cfg.Addr, logger)
	// Retire the signal handler now that Serve returned: a second
	// Ctrl-C during the drain below otherwise lands in a channel
	// nobody reads.
	cancel()

	// The server closed its connections; give in-progress runs a
	// bounded moment to settle their partial answers into the
	// thread before the process exits.
	gw.Drain(10 * time.Second)

	// Stop the owned runtime tree before the tool layer and database
	// go away: a fresh context, because the signal context is already
	// cancelled. 85s covers stopProcess's worst case — a 60s drain
	// grace and a 20s marker sweep — with headroom.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 85*time.Second)
	defer shutdownCancel()
	runSvc.CloseMemory(shutdownCtx)

	// Close the tool layer: live MCP clients are torn down and the audit
	// retention ticker stops.
	runSvc.CloseTools()

	if serveErr != nil {
		return fmt.Errorf("server: %w", serveErr)
	}
	return nil
}
