// Package mcpserver syncs MCP server rows into the tool catalog:
// connect, discover, upsert, prune, diagnostics. Boot and the API's
// create/patch/refresh paths both write through it, so catalog state
// is identical wherever it starts. A server that is down degrades to
// an inert listing.
package mcpserver

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/sync/errgroup"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/security"
	"github.com/radch-ai/ava/backend/internal/supervisor"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// Kind is the vault kind of an MCP server's secrets entry.
const Kind = "mcp-server"

// Secrets is the sealed blob under runtime/{EntryName}: one entry per
// server. Headers ride http connections, Env values reach a stdio child;
// one blob carries whichever the server uses.
type Secrets struct {
	Headers map[string]string `json:"headers"`
	Env     map[string]string `json:"env"`
}

// EntryName is the runtime-vault entry holding a server's secrets.
func EntryName(id string) string { return "mcp-server/" + id }

// bootDiscoveryParallel bounds concurrent boot dials: one hung or slow
// server costs its own handshake timeout, never a serial queue of them.
const bootDiscoveryParallel = 4

// SyncEnabled runs discovery for every enabled server at boot, bounded
// parallel, and registers a watcher unit for every enabled stdio row.
// Only a broken catalog read fails the boot; per-server failures land
// in the row's diagnostics. grants resolves managed OAuth grants (at
// most one; absent leaves oauth rows unconnectable here).
func SyncEnabled(ctx context.Context, sqlDB *sql.DB, queries *db.Queries, manager *mcp.Manager, vaultStore *vault.Store, logger zerolog.Logger, sup *supervisor.Manager, grants ...GrantResolver) error {
	servers, err := queries.ListMcpServers(ctx)
	if err != nil {
		return fmt.Errorf("list mcp servers: %w", err)
	}
	var group errgroup.Group
	group.SetLimit(bootDiscoveryParallel)
	for _, server := range servers {
		if server.Enabled == 0 {
			// Kill switch: tools stay listed but inert, and this boot
			// does not touch the row's diagnostics.
			continue
		}
		group.Go(func() error {
			// One bounded pass per server: initialization, pagination and
			// every protocol exchange share the discovery budget.
			discoverCtx, cancel := context.WithTimeout(ctx, mcp.DiscoveryTimeout)
			_, err := Discover(discoverCtx, sqlDB, queries, manager, vaultStore, logger, server, grants...)
			cancel()
			if err != nil {
				logger.Warn().Err(err).Str("server", server.ID).Msg("mcp discovery failed")
			}
			// Whether or not the boot dial succeeded, an enabled stdio
			// server gets a watcher: a failed boot dial retries in the
			// background instead of staying down until a refresh.
			if server.Transport == mcp.TransportStdio {
				sup.Ensure(StdioKey(server.ID), NewStdioService(server.ID, sqlDB, queries, manager, vaultStore, logger, firstGrant(grants)))
			}
			return nil
		})
	}
	return group.Wait()
}

// Discover connects one server (cached when unchanged), publishes its
// listing into the catalog, prunes rows it no longer reports — agent
// opt-outs cascade away with them — and records diagnostics. Errors are returned
// for the caller to answer or log; the row always explains itself.
//
// A listing the catalog rejects as a whole — over its bounds, a repeated
// cursor, or every tool skipped — pauses the catalog: the previous tool
// rows stay inspectable, new calls resolve nothing, and a valid refresh
// unpauses. One defective tool pauses nothing: it is skipped and listed
// on the row. A transient failure leaves the last validated generation
// active.
//
// grants resolves managed OAuth grants (at most one).
func Discover(ctx context.Context, sqlDB *sql.DB, queries *db.Queries, manager *mcp.Manager, vaultStore *vault.Store, logger zerolog.Logger, server db.McpServer, grants ...GrantResolver) ([]mcp.ListedTool, error) {
	defer pubLocks.Lock(server.ID)()
	return DiscoverHeld(ctx, sqlDB, queries, manager, vaultStore, logger, server, firstGrant(grants))
}

// DiscoverHeld is Discover for a caller that already holds the server's
// publication lock (Lock).
func DiscoverHeld(ctx context.Context, sqlDB *sql.DB, queries *db.Queries, manager *mcp.Manager, vaultStore *vault.Store, logger zerolog.Logger, server db.McpServer, grants GrantResolver) ([]mcp.ListedTool, error) {
	listed, err := discover(ctx, sqlDB, queries, manager, vaultStore, server, grants)
	if err != nil {
		return nil, RecordPublishFailure(ctx, queries, server.ID, err)
	}
	// The listing is committed and serving: a diagnostics write that
	// fails after it degrades the row's explanation, not the publish.
	// Only pre-publish failures reach the caller as errors.
	if diagErr := SetDiagnostics(ctx, queries, server.ID, nil); diagErr != nil {
		logger.Warn().Err(diagErr).Str("server", server.ID).
			Msg("mcp diagnostics write failed after a committed publish")
	}
	return listed, nil
}

// firstGrant reads the optional grant resolver.
func firstGrant(grants []GrantResolver) GrantResolver {
	if len(grants) == 0 {
		return nil
	}
	return grants[0]
}

// isCatalogRejection reports whether err rejects the generation as a
// whole (as opposed to a transient network failure): the catalog must
// pause.
func isCatalogRejection(err error) bool {
	var catalog *mcp.CatalogError
	return errors.As(err, &catalog)
}

// RecordPublishFailure leaves the row explaining a failed publication: a
// rejected generation pauses the catalog — the previous tool rows stay
// inspectable, new calls resolve nothing, and a valid listing unpauses —
// stores the tools an all-rejected listing named, and every failure
// records its diagnostics. The error is returned for the caller to answer.
func RecordPublishFailure(ctx context.Context, queries *db.Queries, id string, err error) error {
	if isCatalogRejection(err) {
		if stateErr := SetCatalogState(ctx, queries, id, CatalogPaused); stateErr != nil {
			err = errors.Join(err, stateErr)
		}
		// An all-rejected listing names what it rejected; the row keeps
		// the list beside the pause that explains it.
		var catalog *mcp.CatalogError
		if errors.As(err, &catalog) && catalog.Skipped.Total > 0 {
			if skipErr := SetSkippedTools(ctx, queries, id, catalog.Skipped); skipErr != nil {
				err = errors.Join(err, skipErr)
			}
		}
	}
	if diagErr := SetDiagnostics(ctx, queries, id, err); diagErr != nil {
		return errors.Join(err, diagErr)
	}
	return err
}

// errStaging marks a failure to read a server's listing: the connection
// is at fault (a dropped session, a restarted or unreachable server), not
// the catalog generation or the database.
var errStaging = errors.New("mcp listing unavailable")

// discover is one discovery pass: connect, then publish. A cached session
// the remote no longer knows is replaced by one freshly validated
// connection and published: a restarted server must recover on the next
// refresh rather than explain itself forever.
//
// The caller's row snapshot may predate this pass's publication lock:
// the row is re-read under the lock, and a snapshot that no longer
// describes the same connection is refused before any dial — a replaced
// command is never spawned with the freshly unsealed secrets.
func discover(ctx context.Context, sqlDB *sql.DB, queries *db.Queries, manager *mcp.Manager, vaultStore *vault.Store, server db.McpServer, grants GrantResolver) ([]mcp.ListedTool, error) {
	cfg, err := Config(ctx, server, vaultStore, grants)
	if err != nil {
		return nil, err
	}
	fresh, err := queries.GetMcpServer(ctx, server.ID)
	if err != nil {
		return nil, fmt.Errorf("re-read mcp server %q: %w", server.ID, err)
	}
	if !sameAuthority(fresh, cfg) {
		return nil, errStaleGeneration{serverID: server.ID, reason: "the row changed before the dial"}
	}
	client, err := manager.Connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	listed, err := Publish(ctx, sqlDB, vaultStore, server, client)
	if err == nil {
		return listed, nil
	}
	// A rejected generation is not a connection fault: the remote answered
	// with a listing the catalog refuses, so reconnecting would only list
	// the same rejection again. The healthy client stays installed and its
	// previous generation keeps serving inspection.
	var catalogErr *mcp.CatalogError
	if errors.As(err, &catalogErr) {
		return nil, err
	}
	if !errors.Is(err, errStaging) || ctx.Err() != nil {
		return nil, err
	}
	replacement, dialErr := mcp.BoundedDial(ctx, cfg)
	if dialErr != nil {
		return nil, errors.Join(err, fmt.Errorf("reconnect mcp server %s: %w", server.ID, dialErr))
	}
	// The catalog write commits before the replacement is installed —
	// the same order PublishVerified holds: a failed re-publish keeps
	// the previous client answering from its committed generation (dead
	// session, live cache) instead of stranding an empty replacement.
	// Discover holds this server's pubLock across the whole pass, so
	// the publish and the Replace below are serialized as one critical
	// section exactly like PublishVerified's.
	listed, pubErr := Publish(ctx, sqlDB, vaultStore, server, replacement)
	if pubErr != nil {
		_ = replacement.Close()
		return nil, pubErr
	}
	// Replace retires the dead client without aborting its dispatched
	// work (Adopt would keep it: the config is equivalent).
	manager.Replace(cfg, replacement)
	return listed, nil
}

// Publish writes one already-connected client's listing into the catalog
// as a coherent generation: the definition, the implementation and
// the authority are accepted together. A staged listing from verification
// is reused rather than listed twice; its skipped tools travel with it.
// The client's live cache only advances after the catalog write succeeds,
// so a failed or overlapping publication never exposes a replacement
// implementation under an older approved definition. The client's config
// is the authority the write fence re-checks, values included (vaultStore
// unseals the stored set).
func Publish(ctx context.Context, sqlDB *sql.DB, vaultStore *vault.Store, server db.McpServer, client *mcp.Client) ([]mcp.ListedTool, error) {
	return publishStaged(ctx, sqlDB, vaultStore, server.ID, client, false, listingCommit{})
}

// publishStaged stages the client's listing when it carries none, commits
// the catalog generation, and only then makes it live. A rejected
// generation discards the staging and leaves the previous one serving:
// nothing is live that the catalog did not accept. The client's own
// config is the single authority the fence validates; commit carries
// the row write and credential cutover that share the transaction.
func publishStaged(ctx context.Context, sqlDB *sql.DB, vaultStore *vault.Store, serverID string, client *mcp.Client, enableNewTools bool, commit listingCommit) ([]mcp.ListedTool, error) {
	listed, staged := client.StagedListing()
	if !staged {
		var err error
		listed, err = client.SyncStaged(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errStaging, err)
		}
	}
	skipped, _ := client.StagedSkipped()
	if err := upsertListing(ctx, sqlDB, vaultStore, serverID, client.Config(), listed, client.Instructions(), skipped, enableNewTools, commit); err != nil {
		// Nothing was committed: the live generation keeps serving.
		client.Discard()
		return nil, err
	}
	client.Commit()
	return listed, nil
}

// pubLocks serializes catalog publication per server id: staging, the
// catalog transaction, and the manager install advance as one critical
// section, so the published definition and the live implementation
// never come from different generations. Entries persist for the
// process lifetime, bounded by distinct server ids (same trade as
// api.Throttle's key map).
var pubLocks = keyedMutex{keys: map[string]*sync.Mutex{}}

// keyedMutex hands out one mutex per key.
type keyedMutex struct {
	mu   sync.Mutex
	keys map[string]*sync.Mutex
}

// Lock acquires key's mutex and returns its release.
func (k *keyedMutex) Lock(key string) func() {
	k.mu.Lock()
	lock, ok := k.keys[key]
	if !ok {
		lock = &sync.Mutex{}
		k.keys[key] = lock
	}
	k.mu.Unlock()
	lock.Lock()
	return lock.Unlock
}

// PublishVerified publishes the listing a verification client staged and
// installs that client as one critical section: the catalog generation
// the database accepts and the client the manager keeps come from the
// same pass, and the pass lists the catalog exactly once. The catalog
// write commits first: a rejected publication leaves the manager
// untouched — the previous generation keeps serving — and ownership of
// the client stays with the caller, who must close it. Only a committed
// generation transfers ownership, and Replace then retires the previous
// client by draining it, so work already on the wire finishes.
// Only initial installation passes enableNewTools; later additions start
// globally disabled without changing any existing switch or agent state.
func PublishVerified(ctx context.Context, sqlDB *sql.DB, vaultStore *vault.Store, manager *mcp.Manager, server db.McpServer, client *mcp.Client, enableNewTools bool) ([]mcp.ListedTool, error) {
	defer pubLocks.Lock(server.ID)()
	return PublishVerifiedHeld(ctx, sqlDB, vaultStore, manager, server.ID, client, enableNewTools)
}

// PublishVerifiedHeld is PublishVerified for a caller that already holds
// the server's publication lock (Lock): an edit's commit section.
func PublishVerifiedHeld(ctx context.Context, sqlDB *sql.DB, vaultStore *vault.Store, manager *mcp.Manager, serverID string, client *mcp.Client, enableNewTools bool) ([]mcp.ListedTool, error) {
	listed, err := publishStaged(ctx, sqlDB, vaultStore, serverID, client, enableNewTools, listingCommit{})
	if err != nil {
		// Nothing committed, nothing installed: the candidate's staged
		// generation is dropped and the live one keeps serving.
		return nil, err
	}
	manager.Replace(client.Config(), client)
	return listed, nil
}

// Catalog states.
const (
	CatalogActive = "active"
	CatalogPaused = "paused"
)

// UpsertListing publishes one server's listing: it revalidates the
// server's current configuration and authority inside the write
// transaction (the discovery fence), then upserts every tool with its
// definition, prunes what the server no longer reports, and marks the
// catalog active — one transaction, so readers (the catalog page, a
// run's tool resolution) never see a torn or half-published listing.
// instructions is the scrubbed initialize reply, stored beside the
// generation it was discovered with.
func UpsertListing(ctx context.Context, sqlDB *sql.DB, vaultStore *vault.Store, serverID string, cfg mcp.ServerConfig, listed []mcp.ListedTool, instructions string, skipped mcp.SkippedTools, enableNewTools bool) error {
	return upsertListing(ctx, sqlDB, vaultStore, serverID, cfg, listed, instructions, skipped, enableNewTools, listingCommit{})
}

// listingCommit is what a publication transaction does around the
// catalog write, before any fence reads the row.
type listingCommit struct {
	// before writes the row itself: the insert of a first installation
	// or an edit's whole-config replace. Nil leaves the row as stored.
	before func(ctx context.Context, queries *db.Queries) error
	// auth moves the row's credential owner; nil leaves it unchanged.
	auth *AuthCutover
}

// upsertListing is UpsertListing with the commit's row write and
// credential cutover inside the same transaction.
func upsertListing(ctx context.Context, sqlDB *sql.DB, vaultStore *vault.Store, serverID string, cfg mcp.ServerConfig, listed []mcp.ListedTool, instructions string, skipped mcp.SkippedTools, enableNewTools bool, commit listingCommit) error {
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin listing sync: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := upsertListingTx(ctx, tx, vaultStore, serverID, cfg, listed, instructions, skipped, enableNewTools, commit); err != nil {
		return err
	}
	return tx.Commit()
}

// upsertListingTx is the publication inside the caller's open
// transaction: the row write and the credential cutover land first, so
// the fence below reads exactly the state the client was verified
// against.
func upsertListingTx(ctx context.Context, tx *sql.Tx, vaultStore *vault.Store, serverID string, cfg mcp.ServerConfig, listed []mcp.ListedTool, instructions string, skipped mcp.SkippedTools, enableNewTools bool, commit listingCommit) error {
	queries := db.New(tx)
	if commit.before != nil {
		if err := commit.before(ctx, queries); err != nil {
			return err
		}
	}
	if commit.auth != nil {
		if err := commit.auth.apply(ctx, queries, serverID); err != nil {
			return err
		}
	}
	row, err := queries.GetMcpServer(ctx, serverID)
	if err != nil {
		return fmt.Errorf("re-read server %q for publish: %w", serverID, err)
	}
	if row.Enabled == 0 {
		return errStaleGeneration{serverID: serverID, reason: "disabled during discovery"}
	}
	if !sameAuthority(row, cfg) {
		return errStaleGeneration{serverID: serverID, reason: "configuration changed during discovery"}
	}
	// Credential values, not just key names: a rotation between
	// discovery and this write must reject the generation. The blob is
	// unsealed through this transaction — same connection, same
	// snapshot as the row read above.
	var storedHeaders, storedEnv map[string]string
	blob, _, err := vaultStore.GetThrough(ctx, queries, vault.NameRuntime, EntryName(serverID))
	switch {
	case errors.Is(err, vault.ErrNotFound):
	case err != nil:
		return fmt.Errorf("unseal stored credentials to fence %q: %w", serverID, err)
	default:
		var secrets Secrets
		if err := json.Unmarshal(blob, &secrets); err != nil {
			return fmt.Errorf("decode stored credentials to fence %q: %w", serverID, err)
		}
		storedHeaders = secrets.Headers
		storedEnv = secrets.Env
	}
	if !maps.Equal(storedHeaders, cfg.Headers) || !maps.Equal(storedEnv, cfg.Env) {
		return errStaleGeneration{serverID: serverID, reason: "credentials changed during discovery"}
	}

	// Chunked multi-row upsert: 1,024 single inserts cost ~50ms of
	// round-trips per refresh; 100-row statements (700 bind params,
	// under SQLite's 999 limit) cut that by an order of magnitude.
	// sqlc cannot express variable-arity VALUES, so the statement is
	// built here — every value is a bound parameter, never spliced.
	// Only the initial installation enables new rows. Rediscovery
	// additions start globally disabled; the conflict update preserves
	// every saved switch. New rows seed the review baseline with their
	// own digest, and a republish moves only definition_digest — the
	// reviewed baseline stays until the operator views it again.
	rowValues := "(?, ?, ?, 0, 'mcp', ?, ?, ?, ?)"
	if enableNewTools {
		rowValues = "(?, ?, ?, 1, 'mcp', ?, ?, ?, ?)"
	}
	kept := make([]string, 0, len(listed))
	const chunkRows = 100
	for start := 0; start < len(listed); start += chunkRows {
		end := min(start+chunkRows, len(listed))
		rows := listed[start:end]
		var stmt strings.Builder
		stmt.WriteString("INSERT INTO tools (id, name, description, enabled, kind, server_id, definition_json, definition_digest, reviewed_digest) VALUES ")
		args := make([]any, 0, len(rows)*9)
		for i, tool := range rows {
			if i > 0 {
				stmt.WriteByte(',')
			}
			stmt.WriteString(rowValues)
			id := mcp.CatalogID(serverID, tool.Remote)
			digest := canonicalDigest(tool.DefinitionJSON)
			args = append(args, id, tool.Remote, tool.Description, serverID,
				tool.DefinitionJSON, digest, digest)
			kept = append(kept, id)
		}
		stmt.WriteString(" ON CONFLICT(id) DO UPDATE SET name = excluded.name, description = excluded.description, definition_json = excluded.definition_json, definition_digest = excluded.definition_digest")
		if _, err := tx.ExecContext(ctx, stmt.String(), args...); err != nil {
			return fmt.Errorf("upsert tools %d..%d for %q: %w", start, end-1, serverID, err)
		}
	}
	keptJSON, err := json.Marshal(kept)
	if err != nil {
		return fmt.Errorf("encode kept ids: %w", err)
	}
	if _, err := queries.DeleteVanishedMcpTools(ctx, db.DeleteVanishedMcpToolsParams{
		ServerID: sql.NullString{String: serverID, Valid: true},
		KeptIds:  string(keptJSON),
	}); err != nil {
		return fmt.Errorf("prune vanished tools: %w", err)
	}
	if _, err := queries.SetMcpServerState(ctx, db.SetMcpServerStateParams{
		CatalogState: CatalogActive, ID: serverID,
	}); err != nil {
		return fmt.Errorf("activate catalog %q: %w", serverID, err)
	}
	if err := queries.SetMcpServerInstructions(ctx, db.SetMcpServerInstructionsParams{
		Instructions: instructions, ID: serverID,
	}); err != nil {
		return fmt.Errorf("store instructions for %q: %w", serverID, err)
	}
	if err := SetSkippedTools(ctx, queries, serverID, skipped); err != nil {
		return err
	}
	return nil
}

// ErrStaleGeneration is the fence's rejection: the row moved under the
// pass that staged a client, so nothing is published.
var ErrStaleGeneration = errors.New("stale discovery generation")

// errStaleGeneration explains which fence arm rejected the publish.
type errStaleGeneration struct {
	serverID string
	reason   string
}

// Error explains which fence arm rejected the publish.
func (e errStaleGeneration) Error() string {
	return "mcp server " + e.serverID + ": stale discovery generation (" + e.reason + ")"
}

// Unwrap makes every stale generation answer to ErrStaleGeneration.
func (e errStaleGeneration) Unwrap() error { return ErrStaleGeneration }

// sameAuthority reports whether the row still describes the connection the
// discovery pass actually talked to: transport, endpoint or process shape,
// approvals, environment inheritance, effective timeout and the
// credential owner with its generation. Credential values are fenced
// separately, inside the write transaction, against the unsealed
// stored set.
//
// The auth binding is the OAuth generation fence: a client staged for
// one credential generation cannot publish once the row carries another.
func sameAuthority(row db.McpServer, cfg mcp.ServerConfig) bool {
	if (row.AuthMode == mcp.AuthModeOAuth) != (cfg.AuthMode == mcp.AuthModeOAuth) ||
		row.OauthGeneration != cfg.OAuthGeneration {
		return false
	}
	if row.Transport != cfg.Transport {
		return false
	}
	if row.Url.String != cfg.URL || row.Url.Valid != (cfg.URL != "") {
		return false
	}
	if row.Command.String != cfg.Command || row.Command.Valid != (cfg.Command != "") {
		return false
	}
	args, err := DecodeStrings(row.Args)
	if err != nil || !slices.Equal(args, cfg.Args) {
		return false
	}
	if (row.InheritEnv != 0) != cfg.InheritEnv {
		return false
	}
	if (row.AllowPrivateNetwork != 0) != cfg.AllowPrivateNetwork {
		return false
	}
	if (row.AllowPlaintext != 0) != cfg.AllowPlaintext {
		return false
	}
	var timeout time.Duration
	if row.TimeoutMs.Valid && row.TimeoutMs.Int64 > 0 {
		timeout = time.Duration(row.TimeoutMs.Int64) * time.Millisecond
	}
	return timeout == cfg.Timeout
}

// HeaderKeys renders a secrets map's key names the way the row stores
// them: canonically sorted. EnvKeys is the same rendering for a stdio
// server's sealed environment.
func HeaderKeys(headers map[string]string) string { return keysJSON(headers) }

// EnvKeys is HeaderKeys for the sealed environment.
func EnvKeys(env map[string]string) string { return keysJSON(env) }

// keysJSON encodes a secrets map's key names, sorted and always an array.
func keysJSON(values map[string]string) string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return EncodeStrings(keys)
}

// DecodeStrings parses a JSON string-array column into a non-nil slice:
// the one decoder for args, env_keys and header_keys.
func DecodeStrings(raw string) ([]string, error) {
	if raw == "" {
		return []string{}, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// canonicalDigest hashes a definition's canonical JSON form, so key
// order and formatting never read as a change. Text that is not JSON
// hashes as-is: a malformed definition still tracks its changes.
func canonicalDigest(definitionJSON string) string {
	raw := []byte(definitionJSON)
	dec := json.NewDecoder(strings.NewReader(definitionJSON))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	// One definition is exactly one JSON value: a trailing second
	// value or garbage hashes as raw text, so it never aliases a
	// different definition's canonical form.
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	return fmt.Sprintf("%x", sha256.Sum256(canonical))
}

// EncodeStrings is DecodeStrings' inverse: the column form of a string
// list, always a JSON array (nil encodes as "[]").
func EncodeStrings(values []string) string {
	if values == nil {
		values = []string{}
	}
	encoded, _ := json.Marshal(values)
	return string(encoded)
}

// SetCatalogState writes the catalog admission state alone.
func SetCatalogState(ctx context.Context, queries *db.Queries, id, state string) error {
	if _, err := queries.SetMcpServerState(ctx, db.SetMcpServerStateParams{
		CatalogState: state, ID: id,
	}); err != nil {
		return fmt.Errorf("set catalog state %q for %q: %w", state, id, err)
	}
	return nil
}

// EncodeSkippedTools is the column form of a skipped list: always an
// object with an array, never null.
func EncodeSkippedTools(list mcp.SkippedTools) string {
	if list.Tools == nil {
		list.Tools = []mcp.SkippedTool{}
	}
	encoded, _ := json.Marshal(list)
	return string(encoded)
}

// DecodeSkippedTools parses the skipped_tools column. Corrupt text is
// an error, like every other JSON column: a server fault, not an
// empty list.
func DecodeSkippedTools(raw string) (mcp.SkippedTools, error) {
	var out mcp.SkippedTools
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return out, err
	}
	if out.Tools == nil {
		out.Tools = []mcp.SkippedTool{}
	}
	return out, nil
}

// SetSkippedTools writes the tools the last listing left out.
func SetSkippedTools(ctx context.Context, queries *db.Queries, id string, list mcp.SkippedTools) error {
	if err := queries.SetMcpServerSkippedTools(ctx, db.SetMcpServerSkippedToolsParams{
		SkippedTools: EncodeSkippedTools(list), ID: id,
	}); err != nil {
		return fmt.Errorf("store skipped tools for %q: %w", id, err)
	}
	return nil
}

// Config resolves one server row into a connection config, unsealing
// the secrets blob. A missing blob is an honestly empty config, not an
// error: servers without secrets never seal one. An oauth row also
// resolves its managed grant, so every path that connects — boot,
// verification, discovery, invocation — uses the same credentials.
func Config(ctx context.Context, server db.McpServer, vaultStore *vault.Store, grants GrantResolver) (mcp.ServerConfig, error) {
	return config(ctx, server, vaultStore, grants, false)
}

// ConfigStatic resolves a row without its managed grant, for callers
// that deliberately need the static credentials alone: a cutover edit's
// verification, or a sign-in's base snapshot. An oauth row's grant is
// never attached, and the manual configuration is what comes back.
func ConfigStatic(ctx context.Context, server db.McpServer, vaultStore *vault.Store) (mcp.ServerConfig, error) {
	return config(ctx, server, vaultStore, nil, true)
}

func config(ctx context.Context, server db.McpServer, vaultStore *vault.Store, grants GrantResolver, static bool) (mcp.ServerConfig, error) {
	cfg := mcp.ServerConfig{
		ID:                  server.ID,
		Transport:           server.Transport,
		InheritEnv:          server.InheritEnv != 0,
		AllowPrivateNetwork: server.AllowPrivateNetwork != 0,
		AllowPlaintext:      server.AllowPlaintext != 0,
	}
	if server.Command.Valid {
		cfg.Command = server.Command.String
	}
	args, err := DecodeStrings(server.Args)
	if err != nil {
		return mcp.ServerConfig{}, fmt.Errorf("decode args: %w", err)
	}
	cfg.Args = args
	if server.Url.Valid {
		cfg.URL = server.Url.String
	}
	if server.TimeoutMs.Valid && server.TimeoutMs.Int64 > 0 {
		cfg.Timeout = time.Duration(server.TimeoutMs.Int64) * time.Millisecond
	}

	blob, _, err := vaultStore.Get(ctx, vault.NameRuntime, EntryName(server.ID))
	if errors.Is(err, vault.ErrNotFound) {
		return attachGrant(ctx, cfg, server, grants, static)
	}
	if err != nil {
		return mcp.ServerConfig{}, fmt.Errorf("unseal secrets: %w", err)
	}
	var secrets Secrets
	if err := json.Unmarshal(blob, &secrets); err != nil {
		return mcp.ServerConfig{}, fmt.Errorf("decode secrets: %w", err)
	}
	cfg.Headers = secrets.Headers
	cfg.Env = secrets.Env
	return attachGrant(ctx, cfg, server, grants, static)
}

// attachGrant resolves the managed OAuth grant of an oauth row onto the
// config. A resolution error is returned, never skipped: a row that
// claims a grant it cannot produce must not connect as manual. Only
// ConfigStatic may skip the grant, and only explicitly.
func attachGrant(ctx context.Context, cfg mcp.ServerConfig, server db.McpServer, grants GrantResolver, static bool) (mcp.ServerConfig, error) {
	if server.AuthMode != mcp.AuthModeOAuth || static {
		return cfg, nil
	}
	if grants == nil {
		return mcp.ServerConfig{}, errors.New("managed oauth grant resolver is not wired")
	}
	source, live, err := grants.Resolve(ctx, server)
	if err != nil {
		return mcp.ServerConfig{}, fmt.Errorf("resolve oauth grant: %w", err)
	}
	cfg.AuthMode, cfg.OAuthGeneration = mcp.AuthModeOAuth, server.OauthGeneration
	cfg.Tokens, cfg.TokenSecrets = source, live
	return cfg, nil
}

// maxDiagnosticDetail bounds the sanitized human-readable detail stored
// beside a reason code: enough to act on, never a payload.
const maxDiagnosticDetail = 1 << 10

// SetDiagnostics records the post-discovery state: a static reason code
// plus a sanitized, bounded detail (NULL = healthy). The message never
// carries a raw error body or a secret.
func SetDiagnostics(ctx context.Context, queries *db.Queries, id string, lastErr error) error {
	params := db.SetMcpServerDiagnosticsParams{ID: id}
	if lastErr != nil {
		params.LastError = sql.NullString{String: diagnosticMessage(lastErr), Valid: true}
	}
	return queries.SetMcpServerDiagnostics(ctx, params)
}

// diagnosticMessage renders "code:detail" for one failure: the code is a
// static class, the detail is scrubbed and truncated.
func diagnosticMessage(err error) string {
	code, detail := Classify(err)
	detail, _ = security.NewPatternScrubber().ScrubString(detail)
	detail = security.TruncateUTF8(detail, maxDiagnosticDetail)
	if detail == "" {
		return code
	}
	return code + ": " + detail
}

// Classify maps a discovery or connect failure to its static reason code
// and the underlying detail text.
func Classify(err error) (code, detail string) {
	var catalog *mcp.CatalogError
	var stale errStaleGeneration
	switch {
	case errors.As(err, &catalog):
		return catalog.Code, err.Error()
	case errors.As(err, &stale):
		return mcp.CodeTransient, err.Error()
	case errors.Is(err, mcp.ErrInsecureCredentials):
		return mcp.CodeInsecureCredentials, err.Error()
	case errors.Is(err, mcp.ErrResponseTooLarge):
		return mcp.CodeResponseTooLarge, err.Error()
	case errors.Is(err, security.ErrLinkLocalDenied),
		errors.Is(err, security.ErrReservedDenied),
		errors.Is(err, security.ErrUnspecifiedDenied),
		errors.Is(err, security.ErrPrivateDenied),
		errors.Is(err, security.ErrUnresolved):
		return mcp.CodeDestinationDenied, err.Error()
	default:
		return mcp.CodeTransient, err.Error()
	}
}
