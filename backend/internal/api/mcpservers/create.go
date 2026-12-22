// POST /api/mcp/servers - install a server: verify the connection
// against the real (unsealed) config before anything is written, then
// save the row, seal the secrets blob, and sync the catalog.
package mcpservers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/api/catalog"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/supervisor"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// Create installs one MCP server. A candidate that fails to connect or
// initialize writes nothing.
func Create(manager *mcp.Manager, sup *supervisor.Manager, sqlDB *sql.DB, queries *db.Queries, vaultStore *vault.Store,
	resolver CatalogResolver, logger zerolog.Logger) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, maxMcpBodyBytes)
		var req apitypes.CreateMcpServerRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return api.WriteError(w, http.StatusBadRequest, "Invalid request body")
		}
		name, problem := api.CheckServerName(req.Name)
		if problem != "" {
			return api.WriteError(w, http.StatusBadRequest, problem)
		}
		prefix := mcp.ServerPrefix(name)
		id := uuid.NewString()
		if msg := timeoutProblem(req.TimeoutMs); msg != "" {
			return api.WriteError(w, http.StatusBadRequest, msg)
		}
		cfg, problem := createConfig(id, req)
		if problem != "" {
			return api.WriteError(w, http.StatusBadRequest, problem)
		}

		// The prefix is checked once, before the work this handler does on
		// the way to the insert: a conflict may not trigger the catalog
		// lookup, the approval records or the connection check (the audit
		// rows are keyed by the id, which for a concurrent duplicate
		// belongs to the live server). The insert's constraints stay the
		// authority for a concurrent install.
		taken, err := queries.McpServerPrefixTaken(r.Context(), prefix)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return fmt.Errorf("prefix check for %q: %w", prefix, err)
		}
		if taken {
			return api.WriteError(w, http.StatusConflict, prefixConflictBody(prefix))
		}

		// A catalog-origin install records the entry's display snapshot
		// with the row. Resolution happens before any dial or audit
		// write: a metadata failure leaves nothing to clean up.
		var snapshot *apitypes.CatalogServerDetail
		if catalogName := strings.TrimSpace(req.CatalogName); catalogName != "" {
			if len(catalogName) > catalog.MaxParamLen {
				_ = api.WriteError(w, http.StatusBadRequest, "Catalog name too long")
				return nil // handled client error
			}
			detail, err := resolver.Metadata(r.Context(), catalogName)
			if err != nil {
				if errors.Is(err, catalog.ErrNotExist) {
					_ = api.WriteError(w, http.StatusBadRequest,
						"That plugin is no longer available in the catalog")
					return nil // handled client error
				}
				_ = api.WriteError(w, http.StatusBadGateway, "Catalog unavailable")
				return fmt.Errorf("resolve catalog entry %q: %w", catalogName, err)
			}
			snapshot = &detail
		}

		// A new authority — the destination exception or the process
		// acknowledgment — is recorded before the privilege it implies
		// is exercised: verification included.
		if err := approveAuthority(r.Context(), queries, id,
			cfg.AllowPrivateNetwork, cfg.AllowPlaintext); err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "audit unavailable")
			return fmt.Errorf("audit approvals for %q: %w", id, err)
		}
		if cfg.Transport == mcp.TransportStdio {
			if err := auditApproval(r.Context(), queries, id, "approve", "process_acknowledged"); err != nil {
				_ = api.WriteError(w, http.StatusInternalServerError, "audit unavailable")
				return errors.Join(
					fmt.Errorf("audit process acknowledgment for %q: %w", id, err),
					withdrawAuthority(r.Context(), queries, id,
						cfg.AllowPrivateNetwork, cfg.AllowPlaintext))
			}
		}
		// Nothing installs on a rejection or a defect, so the approvals
		// written above are withdrawn with an explicit record: authority
		// that never activated must not read as granted.
		withdraw := func() error {
			var errs error
			if cfg.Transport == mcp.TransportStdio {
				errs = errors.Join(errs, auditApproval(r.Context(), queries, id,
					"revoke", "process_ack_not_activated"))
			}
			return errors.Join(errs, withdrawAuthority(r.Context(), queries, id,
				cfg.AllowPrivateNetwork, cfg.AllowPlaintext))
		}
		client, err := verify(r.Context(), cfg)
		if err != nil {
			return errors.Join(
				api.WriteError(w, http.StatusBadRequest, "Connection check failed: "+err.Error()),
				withdraw())
		}
		// The verified process serves the live server too: every failure
		// before adoption closes it; adoption transfers ownership.
		adopted := false
		defer func() {
			if !adopted {
				_ = client.Close()
			}
		}()

		timeout := sql.NullInt64{}
		if req.TimeoutMs != nil {
			timeout = sql.NullInt64{Int64: *req.TimeoutMs, Valid: true}
		}
		snap := snapshotFor(snapshot)
		// Install and its enable-record commit together: creation is an
		// activation, exactly like PATCH-enable, so no server goes live
		// unrecorded. A failure here leaves no row and no record.
		tx, err := sqlDB.BeginTx(r.Context(), nil)
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return errors.Join(fmt.Errorf("begin install %q: %w", id, err), withdraw())
		}
		defer func() { _ = tx.Rollback() }()
		txq := db.New(tx)
		if err := txq.CreateMcpServer(r.Context(), db.CreateMcpServerParams{
			ID:                   id,
			Name:                 name,
			ToolPrefix:           prefix,
			Transport:            cfg.Transport,
			Command:              storedCommand(cfg.Transport, cfg.Command),
			Args:                 mcpserver.EncodeStrings(cfg.Args),
			EnvKeys:              mcpserver.EnvKeys(cfg.Env),
			InheritEnv:           boolInt(cfg.InheritEnv),
			ProcessAck:           storedAck(cfg.Transport, cfg.Command, cfg.Args),
			Url:                  storedURL(cfg.Transport, cfg.URL),
			HeaderKeys:           mcpserver.HeaderKeys(cfg.Headers),
			TimeoutMs:            timeout,
			AllowPrivateNetwork:  boolInt(cfg.AllowPrivateNetwork),
			AllowPlaintext:       boolInt(cfg.AllowPlaintext),
			CatalogName:          snap.name,
			CatalogTitle:         snap.title,
			CatalogDescription:   snap.description,
			CatalogIconUrl:       snap.iconURL,
			CatalogTransports:    snap.transports,
			CatalogRepositoryUrl: snap.repositoryURL,
			CatalogWebsiteUrl:    snap.websiteURL,
			CatalogVersion:       snap.version,
		}); err != nil {
			// Release the transaction before any error arm runs: withdraw()
			// and rollbackInstall() use the connection pool, which a
			// still-open transaction holds.
			_ = tx.Rollback()
			// Two installs of the same name race past the prefix check; the
			// loser's insert hits the unique name or prefix constraint and
			// must read as the same 409, never a 500. Nothing activated on
			// any arm here, so the approvals written above are withdrawn.
			if api.IsUniqueConstraint(err) {
				return errors.Join(api.WriteError(w, http.StatusConflict,
					prefixConflictBody(prefix)), withdraw())
			}
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return errors.Join(fmt.Errorf("insert mcp server %q: %w", id, err), withdraw())
		}
		if err := auditApproval(r.Context(), txq, id, "approve",
			"server_enabled"); err != nil {
			_ = tx.Rollback()
			_ = api.WriteError(w, http.StatusInternalServerError, "audit unavailable")
			return errors.Join(fmt.Errorf("audit server enable for %q: %w", id, err), withdraw())
		}
		if err := tx.Commit(); err != nil {
			_ = tx.Rollback()
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return errors.Join(fmt.Errorf("commit install %q: %w", id, err), withdraw())
		}

		// Always seal the effective set, even when empty: every row owns
		// its blob from the start.
		if err := sealSecrets(r.Context(), vaultStore, id, mcpserver.Secrets{
			Headers: cfg.Headers,
			Env:     cfg.Env,
		}); err != nil {
			// The row without its secrets is unusable and blocks the
			// name; nothing was adopted and Put cannot have partially
			// written, so those rollback arms are no-ops. The
			// approvals never activated either — withdrawn with the row.
			rollback := rollbackInstall(r.Context(), queries, vaultStore, manager, id)
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return errors.Join(fmt.Errorf("seal secrets for %q: %w", id, err), rollback, withdraw())
		}
		// The catalog write publishes the listing verification already
		// staged — one listing, no second pass — and installs the same
		// client under the same critical section: the definition and the
		// implementation are one generation.
		row, err := queries.GetMcpServer(r.Context(), id)
		if err != nil {
			rollback := rollbackInstall(r.Context(), queries, vaultStore, manager, id)
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return errors.Join(fmt.Errorf("read back mcp server %q: %w", id, err), rollback, withdraw())
		}
		discoverCtx, cancel := requestContext(r.Context())
		listed, err := mcpserver.PublishVerified(discoverCtx, sqlDB, vaultStore, manager, row, client, true)
		cancel()
		if err != nil {
			// The row and its secrets are written; a retry would collide
			// with them. Roll both back so a failed install leaves nothing
			// behind and a clean retry is possible.
			rollback := rollbackInstall(r.Context(), queries, vaultStore, manager, id)
			_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return errors.Join(fmt.Errorf("discover mcp server %q: %w", id, err), rollback, withdraw())
		}
		adopted = true
		if cfg.Transport == mcp.TransportStdio {
			sup.Ensure(mcpserver.StdioKey(id), mcpserver.NewStdioService(id, sqlDB, queries, manager, vaultStore, logger, nil))
		}

		return respondServer(r.Context(), w, http.StatusCreated, queries, id, listed)
	}
}

// createConfig folds a create request into the config verification dials,
// or the 400 message explaining why the shape is unusable. Transport
// defaults to http (the schema's default); the fields of the other
// transport are rejected by mcp's validator, never silently dropped, and a
// stdio server additionally needs the explicit acknowledgment.
func createConfig(id string, req apitypes.CreateMcpServerRequest) (mcp.ServerConfig, string) {
	transport := req.Transport
	if transport == "" {
		transport = mcp.TransportHTTP
	}
	cfg := mcp.ServerConfig{
		ID:                  id,
		Transport:           transport,
		URL:                 strings.TrimSpace(req.URL),
		Command:             strings.TrimSpace(req.Command),
		Args:                req.Args,
		Env:                 req.Env,
		InheritEnv:          req.InheritEnv,
		Headers:             req.Headers,
		AllowPrivateNetwork: req.AllowPrivateNetwork != nil && *req.AllowPrivateNetwork,
		AllowPlaintext:      req.AllowPlaintext != nil && *req.AllowPlaintext,
	}
	if req.TimeoutMs != nil {
		cfg.Timeout = msDuration(*req.TimeoutMs)
	}
	if msg := configProblem(cfg); msg != "" {
		return cfg, msg
	}
	if transport == mcp.TransportStdio && !req.AcknowledgeProcessExecution {
		return cfg, ackRequired
	}
	if transport == mcp.TransportHTTP && req.AcknowledgeProcessExecution {
		return cfg, ackNotApplicable
	}
	return cfg, ""
}

// storedCommand is the command column for a connection: set for stdio
// rows, NULL for http.
func storedCommand(transport, command string) sql.NullString {
	if transport != mcp.TransportStdio {
		return sql.NullString{}
	}
	return sql.NullString{String: command, Valid: true}
}

// storedURL is the endpoint column for a connection: set for http rows,
// NULL for stdio.
func storedURL(transport, endpoint string) sql.NullString {
	if transport == mcp.TransportStdio || endpoint == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: endpoint, Valid: true}
}

// storedAck is the acknowledgment fingerprint for a connection: set for
// stdio rows, NULL for http.
func storedAck(transport, command string, args []string) sql.NullString {
	if transport != mcp.TransportStdio {
		return sql.NullString{}
	}
	return sql.NullString{String: processAck(command, args), Valid: true}
}

// rollbackInstall undoes a partially-written install: the live client,
// the row (cascading its catalog tools and agent opt-outs), and the sealed
// blob. Best effort — each arm's failure is reported, never masking
// the original error. Unknown ids are no-ops, so arms for things a
// failure path never wrote stay silent.
func rollbackInstall(ctx context.Context, queries *db.Queries, vaultStore *vault.Store, manager *mcp.Manager, id string) error {
	manager.Close(id)
	// The committed install recorded server_enabled: its rollback
	// revokes that enablement — same shape as Delete — so the trail
	// never shows a live server that no longer exists. The revoke
	// record's failure is reported with the other arms.
	rollback := auditApproval(ctx, queries, id, "revoke", "server_deleted")
	if _, err := queries.DeleteMcpServer(ctx, id); err != nil {
		rollback = errors.Join(rollback, fmt.Errorf("rollback row: %w", err))
	}
	if err := vaultStore.Delete(ctx, vault.NameRuntime, mcpserver.EntryName(id)); err != nil && !errors.Is(err, vault.ErrNotFound) {
		rollback = errors.Join(rollback, fmt.Errorf("rollback secrets: %w", err))
	}
	return rollback
}

// maxMcpBodyBytes caps the write bodies the MCP server endpoints
// decode — install, edit and OAuth prepare — at the providers' 1 MiB.
const maxMcpBodyBytes = 1 << 20
