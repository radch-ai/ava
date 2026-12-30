// Package backend is the backend's public surface: internal/ is
// invisible outside this subtree, so this package and sqlstore are the
// importable entry points.
package backend

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/auth"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/api/agent"
	"github.com/radch-ai/ava/backend/internal/api/agents"
	mcpcatalog "github.com/radch-ai/ava/backend/internal/api/catalog"
	"github.com/radch-ai/ava/backend/internal/api/installed"
	mcpservers "github.com/radch-ai/ava/backend/internal/api/mcpservers"
	memoryapi "github.com/radch-ai/ava/backend/internal/api/memory"
	"github.com/radch-ai/ava/backend/internal/api/providers"
	"github.com/radch-ai/ava/backend/internal/api/subagent"
	"github.com/radch-ai/ava/backend/internal/api/subagents"
	"github.com/radch-ai/ava/backend/internal/api/tools"
	"github.com/radch-ai/ava/backend/internal/api/vaults"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcpauth"
	mcpserver "github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/memories"
	mem "github.com/radch-ai/ava/backend/internal/memory"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/supervisor"
	"github.com/radch-ai/ava/backend/internal/tooladmission"
	toolreg "github.com/radch-ai/ava/backend/internal/tools"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// ModelCatalog is the per-provider models.dev document store the
// resolver and the model picker read. The binary builds one at boot;
// nil disables that tier.
type ModelCatalog = modelcatalog.Store

// NewModelCatalog builds the store over dir; it fetches the models.dev
// catalog through client and loads nothing itself — New starts the
// refresh loop that keeps it current.
func NewModelCatalog(dir string, client *http.Client, logger zerolog.Logger) *ModelCatalog {
	return modelcatalog.NewStore(dir, client, logger)
}

// New builds the backend's route table over an already-open,
// already-migrated database: agents, heartbeat and cron jobs,
// providers, user secrets, and the tool catalog.
//
// New builds the registry's built-ins and syncs them into the tools
// table: missing entries are created with their defaults, code-owned
// metadata is refreshed, and saved global switches are never
// overwritten. A built-in that fails to construct fails here, at boot;
// MCP server discovery is best-effort per server — a down server
// degrades to inert listings with its diagnostics recorded, never a
// boot failure.
//
// It also returns the vault-backed session store (auth.NewVaultSessions)
// the binary's auth layer consumes, and the RunService whose method
// values the binary binds into the gateway.
//
// Routes are mount-relative and carry no auth of their own: the
// binary wires the backend/auth middleware around them, mounting
// under /api with the prefix stripped.
//
// masterKey unlocks the secret vault: a key that does not unwrap the
// stored keyset fails here, at boot.
//
// oauth is the sign-in configuration (OAuthConfig); the zero value
// keeps ordinary operation. The provider callback is chosen per
// attempt from the page the user is on.
//
// limits is the admission budget: operator-set starting defaults,
// never model- or server-influenced.
//
// Wire types live in backend/apitypes — the UI's TypeScript types are
// generated from it (`just typegen`).
//
// catalog is the per-provider models.dev document store the resolver
// reads; nil disables that tier. When non-nil, New starts the refresh
// loop that keeps it current: one pass at boot, then one every 24 h.
//
// registryURL overrides the MCP Registry the plugins catalog resolves
// against; empty takes the official registry.
//
// dataDir is the binary's writable data root (AVA_DATA_DIR): the local
// runtime defaults and ava's installation receipts live under it. An
// empty value disables local-runtime path defaults, not memory itself.
func New(sqlDB *sql.DB, logger zerolog.Logger, masterKey []byte, limits ToolLimits, registryURL string, catalog *ModelCatalog, oauth OAuthConfig, dataDir string) (http.Handler, auth.Sessions, *RunService, error) {
	if err := oauth.Validate(); err != nil {
		return nil, nil, nil, err
	}
	master, err := vault.NewMasterAEAD(masterKey)
	if err != nil {
		return nil, nil, nil, err
	}
	vaultStore, err := vault.NewStore(sqlDB, master)
	if err != nil {
		return nil, nil, nil, err
	}
	// Managed OAuth grants: boot discovery and the MCP routes resolve
	// them through this one store, so every connection uses the same
	// credentials.
	grants := mcpauth.NewGrantStore(sqlDB, vaultStore, mcpauth.GrantOptions{})
	queries := db.New(sqlDB)
	registry, err := toolreg.New()
	if err != nil {
		return nil, nil, nil, err
	}
	// The writer's watermark starts at the highest stored timestamp:
	// a restart into a backwards-corrected clock must never mint
	// created_at values that sort before existing rows.
	watermark, err := queries.MaxThreadCreatedAt(context.Background())
	if err != nil {
		return nil, nil, nil, fmt.Errorf("seed thread watermark: %w", err)
	}
	// Migration 0012 guarantees the singleton history row exists, so a
	// read failure here is a broken database, not an empty one.
	historyID, err := queries.GetSyncHistory(context.Background())
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read sync history: %w", err)
	}
	// The MCP catalog service: the embedded featured snapshot plus the
	// official registry behind a short-lived in-process cache. A broken
	// embedded snapshot is a build-time mistake, so it fails here —
	// before the prune worker below starts.
	registryBaseURL := mcpcatalog.DefaultBaseURL
	if registryURL != "" {
		registryBaseURL = registryURL
	}
	catalogService, err := mcpcatalog.New(registryBaseURL, mcpcatalog.DefaultTTL, time.Now)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("catalog service: %w", err)
	}
	// The invocation boundary: one admitter and one cancellation
	// registry per process, shared by every run.
	registry2 := tooladmission.NewCancelRegistry()
	admitter := tooladmission.New(queries, limits, registry2, logger)
	sup := supervisor.New("ava", logger)
	booted := false
	defer func() {
		if !booted {
			ctx, cancel := context.WithTimeout(context.Background(), supervisor.DefaultStopTimeout)
			defer cancel()
			_ = sup.Close(ctx)
		}
	}()
	runs := &RunService{
		queries:         queries,
		sqlDB:           sqlDB,
		vaultStore:      vaultStore,
		registry:        registry,
		logger:          logger,
		admitter:        admitter,
		catalog:         catalog,
		lastPersistedMs: watermark,
		historyID:       historyID,
		supervisor:      sup,
	}
	runs.grants = grants
	memMgr := mem.New(sqlDB, queries, vaultStore, dataDir, logger,
		func(ctx context.Context, entry *apitypes.ModelEntry) (mem.ModelConfig, error) {
			resolved, err := runs.ResolveModel(ctx, entry)
			if err != nil {
				return mem.ModelConfig{}, err
			}
			return mem.ModelConfig{
				BaseURL:  resolved.BaseURL,
				APIKey:   resolved.APIKey,
				Model:    resolved.Model,
				Protocol: resolved.ProviderProtocol,
			}, nil
		}, sup)
	runs.memory = memMgr
	runs.memSvc = memories.NewService(sqlDB, memMgr.Connection, logger)
	runs.memDeliver = memories.NewDeliverer(sqlDB, memMgr.Connection, logger)
	if err := runs.recoverUnfinished(context.Background()); err != nil {
		return nil, nil, nil, err
	}
	if err := runs.RecoverStaleSubagentTaskRuns(context.Background()); err != nil {
		return nil, nil, nil, err
	}
	// Retention must expire by age without waiting for traffic. Each
	// later boot step stops the ticker on its failure — a rejected boot
	// leaks nothing.
	runs.stopPrune = admitter.StartPrune(time.Hour)
	if err := syncToolCatalog(queries, registry.Catalog()); err != nil {
		runs.stopPrune()
		return nil, nil, nil, err
	}
	// MCP discovery is best-effort per server: a down server's
	// tools stay listed but inert; boot never fails on it.
	if err := mcpserver.SyncEnabled(context.Background(), sqlDB, queries, registry.MCP(), vaultStore, logger, sup, grants); err != nil {
		runs.stopPrune()
		return nil, nil, nil, err
	}
	// Toggle endpoints absorb bursts: one accepted write per target
	// per window — human pace never trips it.
	toggleThrottle := api.NewThrottle(200 * time.Millisecond)
	mux := http.NewServeMux()

	// Agents.
	mux.Handle("GET /agents", api.Log(logger, agents.GetAgents(queries)))
	mux.Handle("POST /agent", api.Log(logger, agent.CreateAgent(sqlDB, queries)))
	mux.Handle("GET /agent/{id}/config", api.Log(logger, agent.GetAgentConfig(queries)))
	mux.Handle("PATCH /agent/{id}/config", api.Log(logger, agent.UpdateAgentConfig(queries)))

	// Subagents: configuration CRUD — no threads, heartbeat, or cron.
	mux.Handle("GET /subagents", api.Log(logger, subagents.GetSubagents(queries)))
	mux.Handle("POST /subagent", api.Log(logger, subagent.CreateSubagent(queries)))
	mux.Handle("GET /subagent/{id}/config", api.Log(logger, subagent.GetSubagentConfig(queries)))
	mux.Handle("PATCH /subagent/{id}/config", api.Log(logger, subagent.UpdateSubagentConfig(queries)))
	mux.Handle("DELETE /subagent/{id}", api.Log(logger, subagent.DeleteSubagent(queries)))

	// Team memberships: both read directions plus the one desired-state
	// write. Independent of the configuration saves above.
	mux.Handle("GET /subagent/{id}/agents", api.Log(logger, subagent.GetSubagentAgents(queries)))
	mux.Handle("GET /agent/{id}/subagents", api.Log(logger, agent.GetAgentSubagents(queries)))
	mux.Handle("PATCH /agent/{id}/subagents/{subagentId}",
		api.Log(logger, agent.SetAgentSubagentEnabled(queries)))

	// Heartbeat and cron jobs.
	mux.Handle("PATCH /agent/{id}/heartbeat", api.Log(logger, agent.UpdateHeartbeat(queries)))
	mux.Handle("GET /agent/{id}/cron-jobs", api.Log(logger, agent.GetCronJobs(queries)))
	mux.Handle("POST /agent/{id}/cron-jobs", api.Log(logger, agent.CreateCronJob(queries)))
	mux.Handle("PATCH /agent/{id}/cron-jobs/{jobId}",
		api.Log(logger, agent.UpdateCronJob(queries)))
	mux.Handle("DELETE /agent/{id}/cron-jobs/{jobId}",
		api.Log(logger, agent.DeleteCronJob(queries)))

	// Thread and activity.
	mux.Handle("GET /agent/{id}/thread", api.Log(logger, agent.GetThread(queries)))
	mux.Handle("GET /agent/{id}/activity", api.Log(logger, agent.GetAgentActivity(queries)))

	// Per-agent tool preferences — live toggles, like cron jobs.
	mux.Handle("GET /agent/{id}/tools", api.Log(logger, agent.GetAgentTools(queries)))
	mux.Handle("PATCH /agent/{id}/mcp/{serverId}",
		api.Log(logger, agent.ToggleAgentMcp(toggleThrottle, sqlDB, queries, runs)))
	mux.Handle("PATCH /agent/{id}/tools/{toolId}",
		api.Log(logger, agent.ToggleAgentTool(toggleThrottle, sqlDB, queries, runs)))

	// Per-subagent tool preferences: the same live surface owned by the
	// subagent's own identity. Revocation targets the subagent, never an
	// agent that happens to share its textual id.
	mux.Handle("GET /subagent/{id}/tools", api.Log(logger, subagent.GetSubagentTools(queries)))
	mux.Handle("PATCH /subagent/{id}/mcp/{serverId}",
		api.Log(logger, subagent.ToggleSubagentMcp(toggleThrottle, sqlDB, queries, runs)))
	mux.Handle("PATCH /subagent/{id}/tools/{toolId}",
		api.Log(logger, subagent.ToggleSubagentTool(toggleThrottle, sqlDB, queries, runs)))

	// Tool catalog: one row by id (the built-in plugin page's read) plus
	// the global switch. The whole-catalog list died with its only
	// consumer.
	mux.Handle("GET /tools/{id}", api.Log(logger, tools.GetTool(queries)))
	mux.Handle("PATCH /tools/{id}", api.Log(logger, tools.ToggleTool(toggleThrottle, sqlDB, queries, runs)))

	// MCP servers: CRUD + refresh; writes throttled per server.
	mcpThrottle := api.NewThrottle(500 * time.Millisecond)
	mux.Handle("GET /mcp/servers/{id}", api.Log(logger, mcpservers.Get(queries)))
	mux.Handle("POST /mcp/servers", api.Log(logger, mcpservers.Create(registry.MCP(), sup, sqlDB, queries, vaultStore, catalogService, logger)))
	mux.Handle("PATCH /mcp/servers/{id}",
		api.Log(logger, mcpservers.Update(mcpThrottle, registry.MCP(), sup, sqlDB, queries, vaultStore, runs, logger, grants)))
	mux.Handle("DELETE /mcp/servers/{id}",
		api.Log(logger, mcpservers.Delete(mcpThrottle, registry.MCP(), sup, queries, vaultStore, runs, grants)))
	mux.Handle("POST /mcp/servers/{id}/refresh",
		api.Log(logger, mcpservers.Refresh(mcpThrottle, registry.MCP(), sup, sqlDB, queries, vaultStore, runs, logger, grants)))
	mux.Handle("GET /mcp/servers/{id}/tools/{toolId}/definition",
		api.Log(logger, mcpservers.ToolDefinition(queries)))
	mux.Handle("POST /mcp/servers/{id}/tools/{toolId}/definition/viewed",
		api.Log(logger, mcpservers.ToolDefinitionViewed(toggleThrottle, queries)))

	// Catalog routes are read-only; an install reuses the MCP create
	// flow.
	mux.Handle("GET /catalog/servers", api.Log(logger, mcpcatalog.List(catalogService)))
	mux.Handle("GET /catalog/server", api.Log(logger, mcpcatalog.Detail(catalogService)))
	mux.Handle("GET /catalog/install", api.Log(logger, mcpcatalog.Install(catalogService)))

	// Plugins sidebar: the lean installed listing — entries and global
	// switches only; detail data is the pages' own reads.
	mux.Handle("GET /plugins/installed", api.Log(logger, installed.Get(queries)))

	// OAuth sign-in for HTTP MCP servers. The provider callback is the
	// one route the session guard does not wrap (OAuthCallbackRoute):
	// it arrives cross-site without the Strict cookie and validates a
	// pending attempt instead.
	sessions := auth.NewVaultSessions(vaultStore)
	oauthService := mcpauth.NewService(sqlDB, queries, vaultStore, mcpauth.Config{
		Sessions:     sessions,
		Catalog:      catalogService,
		Grants:       grants,
		MetadataURLs: oauth.ClientMetadataURLs,
	})
	oauthHandlers := mcpservers.OAuthDeps{
		Service: oauthService, Grants: grants, Manager: registry.MCP(),
		SQLDB: sqlDB, Queries: queries, Vault: vaultStore, Canceler: runs,
		Logger: logger,
	}
	mux.Handle("POST /mcp/oauth/prepare", api.Log(logger, oauthHandlers.Prepare))
	mux.Handle("POST /mcp/oauth/attempts/{id}/start", api.Log(logger, oauthHandlers.Start))
	mux.Handle(OAuthCallbackRoute, api.Log(logger, oauthHandlers.Callback))

	// Providers.
	mux.Handle("GET /providers", api.Log(logger, providers.GetProviders(queries, vaultStore)))
	mux.Handle("GET /models", api.Log(logger, providers.GetModels(queries, vaultStore, catalog)))
	mux.Handle("GET /providers/{id}/models",
		api.Log(logger, providers.GetProviderModels(queries, vaultStore, catalog)))
	mux.Handle("POST /providers", api.Log(logger, providers.CreateProvider(queries, sqlDB, vaultStore, catalog)))
	mux.Handle("PATCH /providers/{id}",
		api.Log(logger, providers.UpdateProvider(queries, sqlDB, vaultStore, catalog)))
	mux.Handle("DELETE /providers/{id}",
		api.Log(logger, providers.DeleteProvider(queries, vaultStore, catalog)))

	// User secrets.
	mux.Handle("GET /vault", api.Log(logger, vaults.GetVault(vaultStore)))
	mux.Handle("PUT /vault/{name}", api.Log(logger, vaults.PutSecret(vaultStore)))
	mux.Handle("DELETE /vault/{name}", api.Log(logger, vaults.DeleteSecret(vaultStore)))

	// Memory plugin: saved configuration, connection test, and explicit
	// runtime updates. An enabled save re-tests server-side.
	mux.Handle("GET /memory", api.Log(logger, memoryapi.Get(memMgr)))
	mux.Handle("POST /memory/test", api.Log(logger, memoryapi.Test(memMgr)))
	mux.Handle("PUT /memory", api.Log(logger, memoryapi.Put(memMgr)))
	mux.Handle("POST /memory/updates/check", api.Log(logger, memoryapi.CheckUpdates(memMgr)))
	mux.Handle("POST /memory/updates/apply", api.Log(logger, memoryapi.ApplyUpdate(memMgr)))
	mux.Handle("DELETE /memory/api-key", api.Log(logger, memoryapi.DeleteAPIKey(memMgr)))

	// Started last, so no later boot failure can leak it.
	if catalog != nil {
		runs.stopCatalog = runs.startCatalogRefresh(catalogRefreshInterval)
	}

	booted = true
	return mux, sessions, runs, nil
}
