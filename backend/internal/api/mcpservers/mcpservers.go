// Package mcpservers serves the MCP server endpoints under
// /api/mcp/servers: CRUD plus refresh. Creation and every
// connection-affecting patch verify the connection before anything is
// written (the provider template); secret values are write-only —
// sealed into the runtime vault on save, never echoed back.
package mcpservers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/tooladmission"
	"github.com/radch-ai/ava/backend/internal/vault"
)

const (
	// maxTimeoutMs is the administrator's call ceiling in
	// milliseconds — one source for the bound.
	maxTimeoutMs = int64(tooladmission.MaxCallTimeout / time.Millisecond)
)

// prefixConflictBody is the one 409 of a taken prefix.
func prefixConflictBody(prefix string) string {
	return fmt.Sprintf("Another server already uses the tool prefix %q. Change the name.", prefix)
}

// boolInt maps a policy flag to its 0/1 column form.
func boolInt(v bool) int64 {
	if v {
		return 1
	}
	return 0
}

// msDuration converts a timeoutMs column value to a duration.
func msDuration(ms int64) time.Duration {
	return time.Duration(ms) * time.Millisecond
}

// configProblem returns the 400 message for a server config that cannot be
// dialed as described; "" when it is usable. The rule itself is mcp's one
// validator — the transport matrix included.
func configProblem(cfg mcp.ServerConfig) string {
	if err := cfg.Validate(); err != nil {
		return err.Error()
	}
	return ""
}

// ackRequired rejects a stdio install or process edit made without the
// acknowledgment: running a process with the administrator's privileges is
// never granted silently.
const ackRequired = "stdio servers run a process with your privileges: acknowledge required"

// ackNotApplicable rejects the stdio acknowledgment on an http row: the
// flag grants process execution, which http servers never do.
const ackNotApplicable = "acknowledgeProcessExecution applies to stdio servers only"

// processAck fingerprints a stdio server's process shape — command plus
// args — as stored in process_ack: any change to either clears the
// acknowledgment until the next save acknowledges again. The JSON array
// encoding keeps the fingerprint injective: JSON strings escape every
// separator, so no two distinct shapes serialize alike.
func processAck(command string, args []string) string {
	if args == nil {
		args = []string{}
	}
	shape, _ := json.Marshal([]any{command, args})
	sum := sha256.Sum256(shape)
	return hex.EncodeToString(sum[:])
}

func timeoutProblem(ms *int64) string {
	if ms == nil {
		return ""
	}
	if *ms <= 0 || *ms > maxTimeoutMs {
		return fmt.Sprintf("timeoutMs must be between 1 and %d", maxTimeoutMs)
	}
	return ""
}

// requestContext bounds one request-bound dial or discovery. The
// install-time budget keeps the answer inside the http.Server write
// deadline, so a slow or dead server receives a 400/502 instead of a
// killed connection (mcp.VerifyTimeout's doc).
func requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, mcp.VerifyTimeout)
}

// verify dials cfg directly — no manager, no cache — and stages the
// candidate's catalog under the admission bounds: a server that cannot
// connect or initialize, or whose listing cannot be staged, is refused
// before anything is written. On success it returns
// the connected client with its staged listing, and the caller publishes
// that listing instead of listing twice; on any failure nothing is
// left running.
//
// The whole check shares one 10-second budget — DNS, TLS, initialization
// and every listing page — so a slow server answers the request
// instead of outliving the http.Server write deadline.
func verify(ctx context.Context, cfg mcp.ServerConfig) (*mcp.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, mcp.VerifyTimeout)
	defer cancel()
	client, err := mcp.BoundedDial(ctx, cfg)
	if err != nil {
		return nil, err
	}
	// Stage the listing here: the caller publishes the staged generation
	// instead of listing twice, and publication re-reads it.
	if _, err := client.SyncStaged(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

// CatalogResolver resolves one catalog entry's display metadata for a
// catalog-origin install; *catalog.Service implements it. Metadata never
// probes the entry's endpoint: capability belongs to the detail request.
type CatalogResolver interface {
	Metadata(ctx context.Context, name string) (apitypes.CatalogServerDetail, error)
}

// catalogSnapshot is one server's catalog provenance in column form.
type catalogSnapshot struct {
	name, title, description, iconURL, repositoryURL, websiteURL, version sql.NullString
	transports                                                            string
}

// snapshotFor maps a resolved catalog detail onto column values; a nil
// detail is a manual install with no association.
func snapshotFor(detail *apitypes.CatalogServerDetail) catalogSnapshot {
	if detail == nil {
		return catalogSnapshot{transports: "[]"}
	}
	return catalogSnapshot{
		name:          nullText(detail.Name),
		title:         nullText(detail.Title),
		description:   nullText(detail.Description),
		iconURL:       nullText(detail.IconURL),
		repositoryURL: nullText(detail.RepositoryURL),
		websiteURL:    nullText(detail.WebsiteURL),
		version:       nullText(detail.Version),
		transports:    mcpserver.EncodeStrings(detail.Transports),
	}
}

// snapshotOfRow round-trips a stored row's association unchanged.
func snapshotOfRow(row db.McpServer) catalogSnapshot {
	return catalogSnapshot{
		name:          row.CatalogName,
		title:         row.CatalogTitle,
		description:   row.CatalogDescription,
		iconURL:       row.CatalogIconUrl,
		repositoryURL: row.CatalogRepositoryUrl,
		websiteURL:    row.CatalogWebsiteUrl,
		version:       row.CatalogVersion,
		transports:    row.CatalogTransports,
	}
}

// nullText stores "" as NULL: absent facts stay absent.
func nullText(value string) sql.NullString {
	if value == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: value, Valid: true}
}

// buildServer renders one server row with its tool count; secret
// values never appear, only the key names the row stores.
func buildServer(ctx context.Context, queries *db.Queries, row db.McpServer) (apitypes.McpServer, error) {
	count, err := queries.CountMcpServerTools(ctx, sql.NullString{String: row.ID, Valid: true})
	if err != nil {
		return apitypes.McpServer{}, fmt.Errorf("count tools for %q: %w", row.ID, err)
	}
	return serverView(row, count)
}

// serverView maps one row plus its tool count to the wire shape. Corrupt
// JSON columns are a server fault, not a silent empty list (one decode
// policy across every reader).
func serverView(row db.McpServer, toolCount int64) (apitypes.McpServer, error) {
	out := apitypes.McpServer{
		ID:                  row.ID,
		Name:                row.Name,
		Transport:           row.Transport,
		Enabled:             row.Enabled != 0,
		ToolCount:           toolCount,
		CatalogState:        row.CatalogState,
		InheritEnv:          row.InheritEnv != 0,
		Instructions:        row.Instructions,
		AuthMode:            row.AuthMode,
		AllowPrivateNetwork: row.AllowPrivateNetwork != 0,
		AllowPlaintext:      row.AllowPlaintext != 0,
	}
	if row.Command.Valid {
		out.Command = row.Command.String
	}
	if row.Url.Valid {
		// A stored URL may carry credentials in its userinfo. The
		// runtime rejects it; the view never echoes it either.
		out.URL = maskedURL(row.Url.String)
	}
	if row.TimeoutMs.Valid {
		ms := row.TimeoutMs.Int64
		out.TimeoutMs = &ms
	}
	if row.LastError.Valid {
		msg := row.LastError.String
		out.LastError = &msg
	}
	skipped, err := mcpserver.DecodeSkippedTools(row.SkippedTools)
	if err != nil {
		return apitypes.McpServer{}, fmt.Errorf("decode skippedTools for %q: %w", row.ID, err)
	}
	out.SkippedToolCount = int64(skipped.Total)
	if len(skipped.Tools) > 0 {
		out.SkippedTools = make([]apitypes.McpSkippedTool, 0, len(skipped.Tools))
		for _, entry := range skipped.Tools {
			out.SkippedTools = append(out.SkippedTools, apitypes.McpSkippedTool{
				Position: entry.Position, Name: entry.Name, Message: entry.Message,
			})
		}
	}
	if out.HeaderKeys, err = mcpserver.DecodeStrings(row.HeaderKeys); err != nil {
		return apitypes.McpServer{}, fmt.Errorf("decode headerKeys for %q: %w", row.ID, err)
	}
	if out.Args, err = mcpserver.DecodeStrings(row.Args); err != nil {
		return apitypes.McpServer{}, fmt.Errorf("decode args for %q: %w", row.ID, err)
	}
	if out.EnvKeys, err = mcpserver.DecodeStrings(row.EnvKeys); err != nil {
		return apitypes.McpServer{}, fmt.Errorf("decode envKeys for %q: %w", row.ID, err)
	}
	if row.CatalogName.Valid {
		transports, err := mcpserver.DecodeStrings(row.CatalogTransports)
		if err != nil {
			return apitypes.McpServer{}, fmt.Errorf("decode catalog transports for %q: %w", row.ID, err)
		}
		// The snapshot is display metadata captured at install time:
		// the row's own name and connection stay authoritative.
		out.Catalog = &apitypes.CatalogServerDetail{
			Name:          row.CatalogName.String,
			Title:         row.CatalogTitle.String,
			Description:   row.CatalogDescription.String,
			Transports:    transports,
			RepositoryURL: row.CatalogRepositoryUrl.String,
			WebsiteURL:    row.CatalogWebsiteUrl.String,
			IconURL:       row.CatalogIconUrl.String,
			Version:       row.CatalogVersion.String,
		}
	}
	return out, nil
}

// maskedURL hides userinfo in a stored endpoint: credentials ride the
// sealed header channel only, so neither the runtime nor a view may show
// them.
func maskedURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = url.UserPassword("[redacted]", "[redacted]")
	return u.String()
}

// discoveredTools renders a listing for create/refresh responses.
func discoveredTools(id string, listed []mcp.ListedTool) []apitypes.McpDiscoveredTool {
	out := make([]apitypes.McpDiscoveredTool, 0, len(listed))
	for _, t := range listed {
		out = append(out, apitypes.McpDiscoveredTool{
			ID:          mcp.CatalogID(id, t.Remote),
			Name:        t.Remote,
			Description: t.Description,
		})
	}
	return out
}

// sealSecrets seals the one runtime blob for a server. Called
// with the full effective secrets: a patch that replaces only the
// header map clears the rest.
func sealSecrets(ctx context.Context, vaultStore *vault.Store, id string, secrets mcpserver.Secrets) error {
	return sealSecretsVia(ctx, id, secrets, func(kind string, blob []byte) error {
		return vaultStore.Put(ctx, vault.NameRuntime, mcpserver.EntryName(id), kind, blob, nil)
	})
}

// sealSecretsThrough is sealSecrets inside the caller's open transaction,
// so the blob commits with the row it belongs to.
func sealSecretsThrough(ctx context.Context, vaultStore *vault.Store, queries *db.Queries, id string, secrets mcpserver.Secrets) error {
	return sealSecretsVia(ctx, id, secrets, func(kind string, blob []byte) error {
		return vaultStore.PutThrough(ctx, queries, vault.NameRuntime, mcpserver.EntryName(id), kind, blob, nil)
	})
}

// sealSecretsVia encodes the blob and hands it to put.
func sealSecretsVia(ctx context.Context, id string, secrets mcpserver.Secrets, put func(kind string, blob []byte) error) error {
	blob, err := json.Marshal(secrets)
	if err != nil {
		return fmt.Errorf("encode secrets: %w", err)
	}
	return put(mcpserver.Kind, blob)
}

// storedSecretsThrough reads a server's static blob inside the caller's
// transaction: a cutover fences the snapshot it verified against.
func storedSecretsThrough(ctx context.Context, vaultStore *vault.Store, queries *db.Queries, id string) (mcpserver.Secrets, bool, error) {
	blob, _, err := vaultStore.GetThrough(ctx, queries, vault.NameRuntime, mcpserver.EntryName(id))
	if errors.Is(err, vault.ErrNotFound) {
		return mcpserver.Secrets{}, false, nil
	}
	if err != nil {
		return mcpserver.Secrets{}, false, err
	}
	var secrets mcpserver.Secrets
	if err := json.Unmarshal(blob, &secrets); err != nil {
		return mcpserver.Secrets{}, false, err
	}
	return secrets, true, nil
}

// hasAuthorization reports whether a headers map claims the
// Authorization header — the one a managed OAuth grant owns alone.
func hasAuthorization(headers map[string]string) bool {
	for key := range headers {
		if strings.EqualFold(key, "Authorization") {
			return true
		}
	}
	return false
}

// withoutAuthorization is headers minus the Authorization header — the
// one a managed OAuth grant owns alone.
func withoutAuthorization(headers map[string]string) map[string]string {
	var kept map[string]string
	for key, value := range headers {
		if strings.EqualFold(key, "Authorization") {
			continue
		}
		if kept == nil {
			kept = make(map[string]string, len(headers))
		}
		kept[key] = value
	}
	return kept
}

// readServer maps the row read to 404 or a server fault. The bool is the
// "already answered" signal: the caller returns nil instead of running on
// with a zero row, which would append a second body to the same response.
// The error is the server fault the caller must log and report.
func readServer(ctx context.Context, queries *db.Queries, w http.ResponseWriter, id string) (row db.McpServer, ok bool, fault error) {
	row, err := queries.GetMcpServer(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			_ = api.WriteError(w, http.StatusNotFound,
				fmt.Sprintf("MCP server %q not found", id))
			return db.McpServer{}, false, nil
		}
		_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return db.McpServer{}, false, fmt.Errorf("read mcp server %q: %w", id, err)
	}
	return row, true, nil
}

// respondServer answers one saved server with the listing its pass
// knows: the rebuilt row plus the discovery view (tools).
func respondServer(ctx context.Context, w http.ResponseWriter, status int, queries *db.Queries, id string,
	listed []mcp.ListedTool) error {
	saved, err := queries.GetMcpServer(ctx, id)
	if err != nil {
		_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return fmt.Errorf("read back mcp server %q: %w", id, err)
	}
	server, err := buildServer(ctx, queries, saved)
	if err != nil {
		_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return fmt.Errorf("build server %q: %w", id, err)
	}
	return api.WriteJSON(w, status, apitypes.McpServerWithToolsResponse{
		Server: server,
		Tools:  discoveredTools(id, listed),
	})
}
