// Package memory owns the memory plugin's saved configuration, its
// connection probe, and the ava-supervised local Hindsight runtime.
//
// This package can test a deployment and start a runtime, but it does
// not create banks, retain or recall memory, or import history.
package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/vault"
)

const (
	// APIKeyEntry is the runtime-vault name holding the external
	// deployment's bearer secret. The value never reaches a response.
	APIKeyEntry = "memory_hindsight_api_key"
	apiKeyKind  = "api_key"

	// ProbeTimeout bounds one connection probe; local readiness retries
	// it within StartupTimeout.
	ProbeTimeout = 15 * time.Second
	// StartupTimeout bounds waiting for a local runtime to answer. The
	// first start after installation initializes embedded PostgreSQL and
	// loads the packaged model weights, so it gets a budget comparable
	// to an interactive local operation rather than a plain probe.
	StartupTimeout = 10 * time.Minute
	// StopGrace is the graceful-shutdown window before the owned process
	// group is killed. The whole stop chain (grace, group waits, and the
	// forced sweep) stays under the binary's 85-second shutdown budget,
	// and every wait yields to a shutdown deadline that ends sooner.
	StopGrace = 45 * time.Second
	// InstallBudget bounds one whole package operation (interpreter,
	// wheels, entrypoint): a stalled mirror must not hold the
	// transition lock — and thereby shutdown — indefinitely.
	InstallBudget = 20 * time.Minute
	// OperationBudget bounds one whole memory transition — including
	// serialization wait, install, startup, and any rollback — as a
	// policy ceiling. Per-phase budgets are maxima inside it, not
	// fresh allowances each.
	OperationBudget = 45 * time.Minute
)

// ModelConfig is the resolved LLM a local runtime is configured with.
// It is in-process only: the key never crosses a wire.
type ModelConfig struct {
	BaseURL string
	APIKey  string
	Model   string
}

// Manager is the plugin's one state machine. It serializes Test, Save,
// and update transitions; GET reads a snapshot without taking the
// transition lock.
type Manager struct {
	sqlDB   *sql.DB
	q       *db.Queries
	vault   *vault.Store
	dataDir string
	log     zerolog.Logger
	resolve func(context.Context, *apitypes.ModelEntry) (ModelConfig, error)

	probe func(context.Context, string, string) (string, error)
	run   commandRunner

	// writePending publishes the pending-update record. Tests inject
	// failures to exercise interrupted transitions.
	writePending func(pendingUpdateRecord) error
	// snapshotState copies the pre-update database state. Tests inject
	// failures to exercise an interrupted copy.
	snapshotState func(src, dst string) error

	mu       sync.Mutex
	proc     *localProcess
	bootMu   sync.Mutex
	bootStop context.CancelFunc
	// stateLock is the state directory's exclusive runtime lock. It is
	// held across a whole transition — recovery, stop, snapshot, and
	// the replacement start — and released only when no owned runtime
	// remains. Guarded by mu.
	stateLock *os.File

	// operationBudget is the per-transition ceiling; tests shorten it.
	operationBudget time.Duration
}

// New builds the manager. dataDir is the binary's writable data root
// (AVA_DATA_DIR); an empty value disables local-runtime path defaults
// and ownership receipts. resolve maps a saved selection to its
// endpoint, following the same default-routing rule as chat.
func New(sqlDB *sql.DB, q *db.Queries, vaultStore *vault.Store, dataDir string,
	log zerolog.Logger, resolve func(context.Context, *apitypes.ModelEntry) (ModelConfig, error)) *Manager {
	m := &Manager{
		sqlDB:           sqlDB,
		q:               q,
		vault:           vaultStore,
		dataDir:         dataDir,
		log:             log,
		resolve:         resolve,
		probe:           probeHindsight,
		run:             runCommand,
		operationBudget: OperationBudget,
	}
	m.writePending = m.writePendingUpdate
	m.snapshotState = snapshotDir
	return m
}

// state is the stored configuration, with the model pair already
// normalized to "both halves or nil".
type state struct {
	mode             apitypes.MemoryMode
	baseURL          string
	runtimePath      string
	installIfMissing bool
	model            *apitypes.ModelEntry
}

// DefaultRuntimePath is the local runtime root the page prefills.
// Computing it touches no disk and starts nothing.
func (m *Manager) DefaultRuntimePath() string {
	if m.dataDir == "" {
		return ""
	}
	return defaultRuntimePath(m.dataDir)
}

// ErrRuntimeUnavailable reports a saved local mode whose owned runtime
// is not running: the mode still wants memory, but no live destination
// exists until the process starts. It is not Off.
var ErrRuntimeUnavailable = errors.New("local memory runtime is not running")

// Connection returns the destination the conversation-memory client
// talks to for the selected mode: the mode itself, plus the local
// runtime's URL and tenant token, or the external base URL and vaulted
// API key (empty when the server needs none). It reads only — no
// probe, no start, no fallback between modes — and a stopped local
// runtime is unavailable, not redirected.
func (m *Manager) Connection(ctx context.Context) (baseURL, apiKey string, mode apitypes.MemoryMode, err error) {
	// The configuration row and its credential are one snapshot: a
	// settings write commits both together, so reading them separately
	// could pair the old endpoint with the newly stored key.
	tx, err := m.sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", "", "", fmt.Errorf("begin memory configuration read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := m.q.WithTx(tx)
	st, err := m.loadThrough(ctx, qtx)
	if err != nil {
		return "", "", "", err
	}
	switch st.mode {
	case apitypes.MemoryModeOff:
		return "", "", st.mode, nil
	case apitypes.MemoryModeLocal:
		// A Settings transition or the boot start owns the manager for
		// its whole body (up to the operation budget). The turn path
		// must not wait for it: report the runtime unavailable and let
		// chat continue without memory.
		if !m.mu.TryLock() {
			return "", "", st.mode, ErrRuntimeUnavailable
		}
		p := m.proc
		alive := p != nil && p.alive()
		if alive {
			baseURL, apiKey = p.baseURL, p.token
		}
		m.mu.Unlock()
		if !alive {
			return "", "", st.mode, ErrRuntimeUnavailable
		}
		return baseURL, apiKey, st.mode, nil
	case apitypes.MemoryModeExternal:
		key, err := m.effectiveKeyThrough(ctx, qtx, st, "", st.baseURL)
		if err != nil {
			return "", "", st.mode, err
		}
		return st.baseURL, key, st.mode, nil
	}
	return "", "", st.mode, fmt.Errorf("unsupported memory mode %q", clip(string(st.mode), 64))
}

// Snapshot returns the saved configuration and the default runtime
// path. It never probes, installs, or starts.
func (m *Manager) Snapshot(ctx context.Context) (apitypes.GetMemoryResponse, error) {
	// The configuration row and its key state are one snapshot: a save
	// commits both together, so reading them separately could pair a
	// mode with the key state of the one just left.
	tx, err := m.sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return apitypes.GetMemoryResponse{}, fmt.Errorf("begin memory configuration read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := m.q.WithTx(tx)
	st, err := m.loadThrough(ctx, qtx)
	if err != nil {
		return apitypes.GetMemoryResponse{}, err
	}
	keySet, err := m.vault.HasThrough(ctx, qtx, vault.NameRuntime, APIKeyEntry)
	if err != nil {
		return apitypes.GetMemoryResponse{}, fmt.Errorf("read memory API key state: %w", err)
	}
	return m.snapshot(st, keySet), nil
}

func (m *Manager) snapshot(st state, keySet bool) apitypes.GetMemoryResponse {
	return apitypes.GetMemoryResponse{
		Config: apitypes.MemoryConfig{
			Mode:             st.mode,
			BaseURL:          st.baseURL,
			APIKeySet:        keySet,
			RuntimePath:      st.runtimePath,
			InstallIfMissing: st.installIfMissing,
			AvaProvisioned:   m.owned(st.runtimePath),
			Model:            st.model,
		},
		DefaultRuntimePath: m.DefaultRuntimePath(),
	}
}

// Test probes a draft without persisting or enabling it. Expected
// failures are results, not Go errors: the page renders them.
func (m *Manager) Test(ctx context.Context, req apitypes.PutMemoryRequest) apitypes.MemoryTestResult {
	// The budget covers the serialization wait too: a queued request
	// must not get a fresh allowance once it acquires the lock.
	ctx, cancel := m.operationContext(ctx)
	defer cancel()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return m.failed(fmt.Errorf("operation cancelled: %w", err))
	}
	// A transition that ends with no runtime running gives up the
	// state directory; the next local operation re-acquires it.
	defer func() {
		if m.proc == nil {
			m.releaseStateLock()
		}
	}()
	draft, err := m.normalize(req)
	if err != nil {
		return m.failed(err)
	}
	switch draft.mode {
	case apitypes.MemoryModeOff:
		return apitypes.MemoryTestResult{OK: true, Message: "Memory is off."}
	case apitypes.MemoryModeExternal:
		saved, err := m.load(ctx)
		if err != nil {
			return m.failed(err)
		}
		key, err := m.effectiveKey(ctx, saved, req.APIKey, draft.baseURL)
		if err != nil {
			return m.failed(err)
		}
		return m.probeResult(m.probe(ctx, draft.baseURL, key))
	case apitypes.MemoryModeLocal:
		saved, err := m.load(ctx)
		if err != nil {
			return m.failed(err)
		}
		p, base, err := m.prepareLocal(ctx, draft, draft.installIfMissing)
		if err != nil {
			m.restoreSaved(ctx, saved)
			return m.failed(err)
		}
		result := func() apitypes.MemoryTestResult {
			version, perr := m.probe(ctx, base, p.token)
			if perr != nil && ctx.Err() != nil {
				perr = fmt.Errorf("operation cancelled: %w", ctx.Err())
			}
			return m.probeResult(version, perr)
		}()
		// A draft that differs from the saved configuration must not
		// stay running: the saved runtime comes back either way.
		if !sameLocal(draft, saved) {
			m.stopLocked(context.Background())
			m.restoreSaved(ctx, saved)
		}
		return result
	}
	return m.failed(errors.New("unsupported memory mode"))
}

// Save persists a draft. Enabled modes are connection-tested again
// here — an earlier successful Test never bypasses the check. Each
// branch writes the new mode's setup from zero: a successful save
// replaces the setup of the mode it is leaving, and an endpoint switch
// drops the obsolete credential with it. A failed save leaves the
// previous setup intact. Installed runtime files, Hindsight data, chat,
// and queued work are never touched.
func (m *Manager) Save(ctx context.Context, req apitypes.PutMemoryRequest) (apitypes.GetMemoryResponse, error) {
	// The budget covers the serialization wait too: a queued request
	// must not get a fresh allowance once it acquires the lock.
	ctx, cancel := m.operationContext(ctx)
	defer cancel()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return apitypes.GetMemoryResponse{}, fmt.Errorf("operation cancelled: %w", err)
	}
	// A transition that ends with no runtime running gives up the
	// state directory; the next local operation re-acquires it.
	defer func() {
		if m.proc == nil {
			m.releaseStateLock()
		}
	}()
	draft, err := m.normalize(req)
	if err != nil {
		return apitypes.GetMemoryResponse{}, err
	}
	saved, err := m.load(ctx)
	if err != nil {
		return apitypes.GetMemoryResponse{}, err
	}

	switch draft.mode {
	case apitypes.MemoryModeOff:
		// Off keeps no connection setup: the leaving mode's URL,
		// credential, and runtime settings all go with it.
		if err := m.persist(ctx, state{mode: apitypes.MemoryModeOff}, keyClear, ""); err != nil {
			return apitypes.GetMemoryResponse{}, err
		}
		m.stopLocked(context.Background())
	case apitypes.MemoryModeExternal:
		key, err := m.effectiveKey(ctx, saved, req.APIKey, draft.baseURL)
		if err != nil {
			return apitypes.GetMemoryResponse{}, err
		}
		if _, err := m.probe(ctx, draft.baseURL, key); err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return apitypes.GetMemoryResponse{}, fmt.Errorf("operation cancelled: %w", cerr)
			}
			return apitypes.GetMemoryResponse{}, userFacing(err)
		}
		next := state{mode: apitypes.MemoryModeExternal, baseURL: draft.baseURL}
		op := keyClear
		switch {
		case req.APIKey != "":
			op = keySet
		case saved.mode == apitypes.MemoryModeExternal && sameServer(saved.baseURL, draft.baseURL):
			// Same endpoint, omitted key: the stored credential still
			// belongs to this setup.
			op = keyKeep
		}
		if err := m.persist(ctx, next, op, req.APIKey); err != nil {
			return apitypes.GetMemoryResponse{}, err
		}
		m.stopLocked(context.Background())
	case apitypes.MemoryModeLocal:
		p, base, err := m.prepareLocal(ctx, draft, draft.installIfMissing)
		if err != nil {
			m.restoreSaved(ctx, saved)
			return apitypes.GetMemoryResponse{}, err
		}
		if _, err := m.probe(ctx, base, p.token); err != nil {
			cancelled := ctx.Err()
			if cancelled == nil || !sameLocal(draft, saved) {
				// A draft runtime must not stay; the saved one comes back.
				m.stopLocked(context.Background())
				m.restoreSaved(ctx, saved)
			}
			if cancelled != nil {
				// A cancelled or expired caller proves nothing against a
				// runtime that already matches the saved configuration.
				return apitypes.GetMemoryResponse{}, fmt.Errorf("operation cancelled: %w", cancelled)
			}
			return apitypes.GetMemoryResponse{}, userFacing(err)
		}
		next := state{
			mode:             apitypes.MemoryModeLocal,
			runtimePath:      draft.runtimePath,
			installIfMissing: draft.installIfMissing,
			model:            draft.model,
		}
		if err := m.persist(ctx, next, keyClear, ""); err != nil {
			m.stopLocked(context.Background())
			m.restoreSaved(ctx, saved)
			return apitypes.GetMemoryResponse{}, err
		}
	default:
		return apitypes.GetMemoryResponse{}, StateError(fmt.Sprintf("unsupported memory mode %q", draft.mode))
	}

	st, err := m.load(ctx)
	if err != nil {
		return apitypes.GetMemoryResponse{}, err
	}
	keySet, err := m.vault.Has(ctx, vault.NameRuntime, APIKeyEntry)
	if err != nil {
		return apitypes.GetMemoryResponse{}, fmt.Errorf("read memory API key state: %w", err)
	}
	return m.snapshot(st, keySet), nil
}

// DeleteAPIKey removes the stored external key immediately:
// an explicit credential-removal action, not part of Save. It needs
// no connection and touches no other vault entry.
func (m *Manager) DeleteAPIKey(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("operation cancelled: %w", err)
	}

	if err := m.vault.Delete(ctx, vault.NameRuntime, APIKeyEntry); err != nil && !errors.Is(err, vault.ErrNotFound) {
		return fmt.Errorf("delete memory API key: %w", err)
	}
	return nil
}

// Start brings up the saved local runtime, if any, in the background:
// ordinary chat and API traffic must not wait on memory readiness.
// Startup never installs or upgrades — only an explicit Test/Save may.
func (m *Manager) Start(ctx context.Context) {
	// bootStop has its own mutex: Close must cancel the boot context
	// without waiting for the transition lock the boot goroutine holds.
	m.bootMu.Lock()
	if m.bootStop != nil {
		m.bootMu.Unlock()
		return
	}
	bootCtx, stop := context.WithCancel(ctx)
	m.bootStop = stop
	m.bootMu.Unlock()

	go func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		// Boot is one transition under the same operation budget:
		// recovery it triggers is bounded, and shutdown's cancel still
		// applies — the pending record survives either way.
		ctx, cancel := context.WithTimeout(bootCtx, m.operationBudget)
		defer cancel()

		st, err := m.load(ctx)
		if err != nil {
			m.log.Warn().Err(err).Msg("memory: read saved configuration failed")
			return
		}
		if st.mode != apitypes.MemoryModeLocal {
			return
		}
		if _, _, err := m.prepareLocal(ctx, st, false); err != nil {
			m.log.Warn().Err(err).Msg("memory: local runtime unavailable at startup")
		}
		if m.proc == nil {
			m.releaseStateLock()
		}
	}()
}

// Close stops accepting new transitions and terminates the owned
// process tree. It is safe to call twice and never outlives ctx: the
// transition lock is awaited only until ctx expires (a boot-time recovery
// sheds the caller's cancellation by design), and the stop chain caps
// every wait at the remaining deadline, signalling the tree but keeping
// its launch record when the budget runs out. The durable records let
// the next start finish the transition.
func (m *Manager) Close(ctx context.Context) {
	m.bootMu.Lock()
	stop := m.bootStop
	m.bootStop = nil
	m.bootMu.Unlock()
	if stop != nil {
		stop()
	}
	if !m.lockWithin(ctx) {
		m.log.Warn().Msg("memory: shutdown left an in-flight memory transition; the next start reconciles it")
		return
	}
	m.stopLocked(ctx)
	m.releaseStateLock()
	m.mu.Unlock()
}

// lockWithin acquires the transition lock, giving up when ctx expires.
// The boot goroutine holds it for its whole body, so acquiring it also
// waits out a boot transition — bounded, unlike a plain Lock.
func (m *Manager) lockWithin(ctx context.Context) bool {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if m.mu.TryLock() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

func (m *Manager) load(ctx context.Context) (state, error) {
	return m.loadThrough(ctx, m.q)
}

// loadThrough reads the saved configuration through the caller's
// queries — an open transaction when the row and its credential must
// come from one snapshot.
func (m *Manager) loadThrough(ctx context.Context, q *db.Queries) (state, error) {
	row, err := q.GetMemoryConfig(ctx)
	if err != nil {
		return state{}, fmt.Errorf("read memory configuration: %w", err)
	}
	st := state{
		mode:             apitypes.MemoryMode(row.Mode),
		baseURL:          row.BaseUrl,
		runtimePath:      row.RuntimePath,
		installIfMissing: row.InstallIfMissing != 0,
	}
	if row.Model.Valid && row.ProviderID.Valid && row.Model.String != "" && row.ProviderID.String != "" {
		st.model = &apitypes.ModelEntry{ID: row.Model.String, ProviderID: row.ProviderID.String}
	}
	return st, nil
}

// normalize validates a request and fills mode-specific defaults. It
// never touches the database or the network.
func (m *Manager) normalize(req apitypes.PutMemoryRequest) (state, error) {
	mode := req.Mode
	if mode == "" {
		mode = apitypes.MemoryModeOff
	}
	st := state{mode: mode, installIfMissing: req.InstallIfMissing}
	switch mode {
	case apitypes.MemoryModeOff:
		return st, nil
	case apitypes.MemoryModeExternal:
		st.baseURL = strings.TrimSpace(req.BaseURL)
		if err := validateBaseURL(st.baseURL); err != nil {
			return state{}, StateError(err.Error())
		}
		return st, nil
	case apitypes.MemoryModeLocal:
		st.runtimePath = strings.TrimSpace(req.RuntimePath)
		if st.runtimePath == "" {
			st.runtimePath = m.DefaultRuntimePath()
		}
		if st.runtimePath == "" {
			return state{}, StateError("runtime path is required")
		}
		if req.Model != nil {
			if req.Model.ID == "" || req.Model.ProviderID == "" {
				return state{}, StateError("memory model needs both a model id and a provider")
			}
			entry := *req.Model
			st.model = &entry
		}
		return st, nil
	default:
		return state{}, StateError(fmt.Sprintf("unknown memory mode %q", clip(string(mode), 64)))
	}
}

// validateBaseURL accepts HTTP(S) roots with an optional base path.
// Credentials in the URL are rejected: the key belongs in the vault.
func validateBaseURL(raw string) error {
	if raw == "" {
		return errors.New("base URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("base URL is not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("base URL must start with http:// or https://")
	}
	if u.Host == "" {
		return errors.New("base URL needs a host")
	}
	if u.User != nil {
		return errors.New("base URL must not embed credentials — use the API key field")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("base URL must not contain a query or fragment")
	}
	return nil
}

// sameServer reports whether two base URLs address the same server:
// scheme and host compare case-insensitively, a trailing path slash is
// ignored.
func sameServer(a, b string) bool {
	ua, err := url.Parse(a)
	if err != nil {
		return false
	}
	ub, err := url.Parse(b)
	if err != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) &&
		strings.EqualFold(ua.Host, ub.Host) &&
		strings.TrimRight(ua.Path, "/") == strings.TrimRight(ub.Path, "/")
}

// effectiveKey is the key a draft probes with: the write-only request
// value when supplied, otherwise the stored one — but only for the
// same External server it was saved for. A new endpoint gets only the
// key supplied with this request, or none.
func (m *Manager) effectiveKey(ctx context.Context, saved state, supplied, baseURL string) (string, error) {
	return m.effectiveKeyThrough(ctx, m.q, saved, supplied, baseURL)
}

// effectiveKeyThrough is effectiveKey through the caller's queries.
func (m *Manager) effectiveKeyThrough(ctx context.Context, q *db.Queries, saved state, supplied, baseURL string) (string, error) {
	if supplied != "" {
		return supplied, nil
	}
	plaintext, _, err := m.vault.GetThrough(ctx, q, vault.NameRuntime, APIKeyEntry)
	if errors.Is(err, vault.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read memory API key: %w", err)
	}
	if saved.mode != apitypes.MemoryModeExternal || !sameServer(saved.baseURL, baseURL) {
		return "", nil
	}
	return string(plaintext), nil
}

// keyUpdate is the vault operation a settings write carries, so the
// configuration row and its credential commit together.
type keyUpdate int

const (
	keyKeep  keyUpdate = iota // same External endpoint: keep the stored key
	keySet                    // a supplied key replaces the stored one
	keyClear                  // the leaving setup's key goes with it
)

// persist writes the settings row and applies the key operation in one
// transaction. A key is sealed before any write, so a sealing failure
// changes nothing.
func (m *Manager) persist(ctx context.Context, st state, keyOp keyUpdate, newKey string) error {
	tx, err := m.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin memory configuration write: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := m.q.WithTx(tx)
	switch keyOp {
	case keySet:
		if err := m.vault.PutThrough(ctx, qtx, vault.NameRuntime, APIKeyEntry, apiKeyKind, []byte(newKey), nil); err != nil {
			return fmt.Errorf("store memory API key: %w", err)
		}
	case keyClear:
		if err := m.vault.DeleteThrough(ctx, qtx, vault.NameRuntime, APIKeyEntry); err != nil &&
			!errors.Is(err, vault.ErrNotFound) {
			return fmt.Errorf("delete memory API key: %w", err)
		}
	}
	model, provider := modelColumns(st.model)
	if err := qtx.UpdateMemoryConfig(ctx, db.UpdateMemoryConfigParams{
		Mode:             string(st.mode),
		BaseUrl:          st.baseURL,
		RuntimePath:      st.runtimePath,
		InstallIfMissing: boolInt(st.installIfMissing),
		Model:            model,
		ProviderID:       provider,
	}); err != nil {
		return fmt.Errorf("write memory configuration: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit memory configuration: %w", err)
	}
	return nil
}

func modelColumns(entry *apitypes.ModelEntry) (sql.NullString, sql.NullString) {
	if entry == nil || entry.ID == "" || entry.ProviderID == "" {
		return sql.NullString{}, sql.NullString{}
	}
	return sql.NullString{String: entry.ID, Valid: true},
		sql.NullString{String: entry.ProviderID, Valid: true}
}

func boolInt(v bool) int64 {
	if v {
		return 1
	}
	return 0
}

func sameLocal(a, b state) bool {
	if a.mode != apitypes.MemoryModeLocal || b.mode != apitypes.MemoryModeLocal {
		return false
	}
	if canonical(a.runtimePath) != canonical(b.runtimePath) {
		return false
	}
	if (a.model == nil) != (b.model == nil) {
		return false
	}
	if a.model != nil && *a.model != *b.model {
		return false
	}
	return true
}

func (m *Manager) probeResult(version string, err error) apitypes.MemoryTestResult {
	if err != nil {
		return m.failed(err)
	}
	return apitypes.MemoryTestResult{
		OK:      true,
		Message: "Connected — Hindsight API " + version + ".",
	}
}

func (m *Manager) failed(err error) apitypes.MemoryTestResult {
	// The response stays short; the log keeps the whole diagnosis
	// (traceback head included) for support and acceptance runs.
	m.log.Warn().Str("error", scrubSecrets(err.Error())).Msg("memory: connection test failed")
	return apitypes.MemoryTestResult{OK: false, Message: clipMiddle(err.Error(), 240, 160)}
}

// clipMiddle bounds a message from both ends: runtime-failure text
// leads with its headline and ends with the actual traceback, so a
// head-only cut would keep the noise and drop the diagnosis.
func clipMiddle(s string, head, tail int) string {
	s = strings.TrimSpace(s)
	if len(s) <= head+tail {
		return s
	}
	lead, rest := s[:head], s[len(s)-tail:]
	for len(lead) > 0 && !utf8.ValidString(lead+"a") {
		lead = lead[:len(lead)-1]
	}
	for len(rest) > 0 && !utf8.ValidString("a"+rest) {
		rest = rest[1:]
	}
	return lead + " … " + rest
}

// userFacing marks a connection failure the caller can act on. A
// cancelled or expired context is not their doing and stays internal.
func userFacing(err error) error {
	if err == nil || IsStateError(err) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return StateError(err.Error())
}

// operationContext bounds one transition by the operation budget. The
// parent's own cancellation still applies: whichever ends first wins.
func (m *Manager) operationContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, m.operationBudget)
}

// recoveryContext detaches required recovery from the caller's
// cancellation while keeping it inside the original operation
// allowance: the parent's remaining deadline is inherited, or the
// full budget when the trigger carried none. Starting recovery never
// resets the clock.
func (m *Manager) recoveryContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx := context.WithoutCancel(parent)
	if deadline, ok := parent.Deadline(); ok {
		return context.WithDeadline(ctx, deadline)
	}
	return context.WithTimeout(ctx, m.operationBudget)
}

func clip(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	cut := s[:max]
	// Back off the split rune's leading bytes (at most utf8.UTFMax-1),
	// so a message never ships invalid UTF-8 to the JSON encoder.
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}
