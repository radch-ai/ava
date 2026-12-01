package memory

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/radch-ai/ava/backend/internal/security"

	"github.com/radch-ai/ava/backend/apitypes"
)

// runtimeSpec is the effective configuration of one owned process.
// Equality decides reuse: a changed model, key, endpoint, or executable
// is a restart, never a silent in-place edit.
type runtimeSpec struct {
	entrypoint string
	modelURL   string
	modelID    string
	modelKey   string
}

// localProcess is one child ava started and therefore owns. A process
// found by port or PID is never adopted. The state-directory lock lives
// on the Manager: ownership spans stopping the old runtime and starting
// its replacement.
type localProcess struct {
	cmd     *exec.Cmd
	spec    runtimeSpec
	baseURL string
	token   string
	done    chan struct{}
	stdout  *tailWriter
	stderr  *tailWriter
	// recordFile is the launch record behind this process; a confirmed
	// stop removes it, an unconfirmed one leaves it for reconciliation.
	recordFile string
	// startTime is the leader's /proc identity, captured right after
	// the spawn; a recycled PID no longer matches and is never swept.
	startTime string

	mu      sync.Mutex
	exitErr error
}

// pidIsOurs reports whether the leader PID still names the process we
// spawned. An unreadable or unknown identity (non-Linux, or the entry
// already gone from /proc) allows the sweep; a mismatch means the number
// was recycled and the group must not be touched.
func (p *localProcess) pidIsOurs() bool {
	if p.cmd == nil || p.cmd.Process == nil || p.startTime == "" {
		return true
	}
	current, ok := procStartTime(p.cmd.Process.Pid)
	return !ok || current == p.startTime
}

func (p *localProcess) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *localProcess) waitErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitErr
}

// prepareLocal reconciles any interrupted update first — an incomplete
// rollback must never be bypassed by an ordinary start — then resolves
// the runtime and model. The state directory is held before recovery
// and stays held through the replacement start: ownership must not
// drop between stopping the old runtime and starting its successor.
// m.mu is held.
func (m *Manager) prepareLocal(ctx context.Context, st state, allowInstall bool) (*localProcess, string, error) {
	if err := m.acquireStateLock(); err != nil {
		return nil, "", err
	}
	if err := m.reconcilePendingUpdate(ctx); err != nil {
		return nil, "", err
	}
	return m.prepareLocalInner(ctx, st, allowInstall)
}

// prepareLocalInner resolves the runtime and model, reuses a healthy
// child with the same effective configuration, or replaces it.
func (m *Manager) prepareLocalInner(ctx context.Context, st state, allowInstall bool) (*localProcess, string, error) {
	entrypoint, err := m.resolveEntrypoint(ctx, st.runtimePath, allowInstall)
	if err != nil {
		return nil, "", err
	}
	model, err := m.resolve(ctx, st.model)
	if err != nil {
		return nil, "", fmt.Errorf("resolve memory model: %w", err)
	}
	spec := runtimeSpec{
		entrypoint: entrypoint,
		modelURL:   model.BaseURL,
		modelID:    model.Model,
		modelKey:   model.APIKey,
	}
	if m.proc != nil && m.proc.spec == spec && m.proc.alive() {
		return m.proc, m.proc.baseURL, nil
	}
	m.stopLocked(context.Background())
	p, err := m.startLocal(ctx, spec)
	if err != nil {
		return nil, "", err
	}
	m.proc = p
	return p, p.baseURL, nil
}

// restoreSaved brings the saved local runtime back after a failed
// draft operation. Failure is logged, not returned: the original error
// is the one the user needs to see, and lying about restoration would
// be worse.
func (m *Manager) restoreSaved(ctx context.Context, saved state) {
	if saved.mode != apitypes.MemoryModeLocal {
		return
	}
	// The caller's cancellation must not cancel the restore it caused.
	rctx, cancel := m.recoveryContext(ctx)
	defer cancel()
	if _, _, err := m.prepareLocal(rctx, saved, false); err != nil {
		m.log.Warn().Str("error", scrubSecrets(err.Error())).Msg("memory: restoring the saved local runtime failed")
	}
}

func (m *Manager) stopLocked(ctx context.Context) {
	if m.proc == nil {
		return
	}
	p := m.proc
	m.proc = nil
	if err := stopProcess(p, ctx); err != nil {
		// The launch record is retained: the next start reconciles the
		// leftover instead of silently assuming a clean state.
		m.log.Warn().Str("error", err.Error()).Msg("memory: owned runtime stop was not confirmed")
	}
}

func (m *Manager) stateDirPath() string {
	return filepath.Join(m.dataDir, "memory", "hindsight")
}

func (m *Manager) startLocal(ctx context.Context, spec runtimeSpec) (*localProcess, error) {
	if m.dataDir == "" {
		return nil, errors.New("local memory runtime needs AVA_DATA_DIR")
	}
	stateDir := m.stateDirPath()
	home := filepath.Join(stateDir, "home")
	pg0Home := filepath.Join(stateDir, "pg0")
	pg0Install := filepath.Join(stateDir, "pg0-installation")
	for _, dir := range []string{stateDir, home, pg0Home, pg0Install} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create local runtime state: %w", err)
		}
	}

	port, err := freePort()
	if err != nil {
		return nil, fmt.Errorf("pick a local runtime port: %w", err)
	}
	token, err := randomToken()
	if err != nil {
		return nil, fmt.Errorf("mint local runtime token: %w", err)
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	// One ava process owns a state directory at a time: a second ava
	// pointed at the same runtime must report the conflict, never start
	// a second PostgreSQL instance over the same files. A transition
	// that already holds the lock passes straight through; only a
	// launch that acquired it here releases it on failure.
	acquired := false
	if m.stateLock == nil {
		if err := m.acquireStateLock(); err != nil {
			return nil, err
		}
		acquired = true
	}
	release := func() {
		if acquired {
			m.releaseStateLock()
		}
	}

	// The lock is ours: any launch still marked on this state
	// directory belongs to a dead ava and is settled before a new
	// runtime can exist alongside its database.
	if err := m.reconcilePreviousLaunch(stateDir); err != nil {
		release()
		return nil, err
	}
	launchID, err := randomToken()
	if err != nil {
		release()
		return nil, fmt.Errorf("mint launch id: %w", err)
	}
	// Intent first: a crash between spawn and the identity update is
	// recoverable precisely because the marker predates the child.
	if err := writeProcessRecord(stateDir, runtimeProcessRecord{LaunchID: launchID, BootID: bootIdentity()}); err != nil {
		release()
		return nil, fmt.Errorf("publish launch intent: %w", err)
	}
	cmd := exec.Command(spec.entrypoint)
	cmd.Dir = stateDir
	cmd.Env = append(baseEnv(),
		"HOME="+home,
		"TMPDIR="+os.TempDir(),
		"HINDSIGHT_API_HOST=127.0.0.1",
		fmt.Sprintf("HINDSIGHT_API_PORT=%d", port),
		"HINDSIGHT_API_WORKER_ID=ava-local",
		"AVA_MEMORY_LAUNCH_ID="+launchID,
		"HINDSIGHT_API_DATABASE_URL=pg0://ava",
		"PG0_HOME="+pg0Home,
		"PG0_INSTALLATION_DIR="+pg0Install,
		"HINDSIGHT_API_TENANT_EXTENSION=hindsight_api.extensions.builtin.tenant:ApiKeyTenantExtension",
		"HINDSIGHT_API_TENANT_API_KEY="+token,
		"HINDSIGHT_API_MCP_ENABLED=false",
		// Hindsight also supports independent embedding/reranker
		// overrides (HINDSIGHT_API_EMBEDDINGS_* / _RERANKER_*); ava
		// intentionally leaves them unset so the runtime keeps its
		// packaged local defaults.
		"HINDSIGHT_API_LLM_PROVIDER=openai",
		"HINDSIGHT_API_LLM_MODEL="+spec.modelID,
		"HINDSIGHT_API_LLM_API_KEY="+spec.modelKey,
		"HINDSIGHT_API_LLM_BASE_URL="+spec.modelURL,
	)
	setProcessGroup(cmd)

	p := &localProcess{
		cmd:     cmd,
		spec:    spec,
		baseURL: baseURL,
		token:   token,
		done:    make(chan struct{}),
		// A Python runtime's startup is chatty (progress bars,
		// migration logs); the diagnostic tail must be large enough
		// that the actual failure survives the noise.
		stdout:     &tailWriter{max: 32 << 10},
		stderr:     &tailWriter{max: 96 << 10},
		recordFile: processRecordFile(stateDir),
	}
	cmd.Stdout = p.stdout
	cmd.Stderr = p.stderr
	if err := cmd.Start(); err != nil {
		release()
		return nil, fmt.Errorf("start Hindsight runtime: %s", scrubSecrets(err.Error()))
	}
	if start, ok := procStartTime(cmd.Process.Pid); ok {
		p.startTime = start
	}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.exitErr = err
		p.mu.Unlock()
		close(p.done)
	}()

	// Every failure below must release the lock and reap the child —
	// including a failed identity publication.
	started := false
	defer func() {
		if !started {
			if err := stopProcess(p, context.Background()); err != nil {
				m.log.Warn().Err(err).Msg("memory: a runtime that failed to start did not fully stop")
			}
			release()
		}
	}()

	// Publish the real identity: PID, start time, group. Until this
	// lands the record is intent-only, and reconciliation finds the
	// child through its inherited marker instead.
	if err := writeProcessRecord(stateDir, runtimeProcessRecord{
		LaunchID:  launchID,
		BootID:    bootIdentity(),
		PID:       cmd.Process.Pid,
		StartTime: p.startTime,
		PGID:      cmd.Process.Pid,
	}); err != nil {
		return nil, fmt.Errorf("publish launch identity: %w", err)
	}

	deadline := time.Now().Add(StartupTimeout)
	for {
		select {
		case <-p.done:
			return nil, m.runtimeFailure(p, "the local Hindsight runtime exited during startup")
		default:
		}
		if time.Now().After(deadline) {
			return nil, errors.New("the local Hindsight runtime did not become ready in time")
		}
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, perr := m.probe(probeCtx, baseURL, token)
		cancel()
		if perr == nil {
			started = true
			return p, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.done:
			return nil, m.runtimeFailure(p, "the local Hindsight runtime exited during startup")
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (m *Manager) runtimeFailure(p *localProcess, headline string) error {
	details := strings.TrimSpace(p.stderr.String())
	if details == "" {
		details = strings.TrimSpace(p.stdout.String())
	}
	msg := headline
	if err := p.waitErr(); err != nil {
		msg += ": " + err.Error()
	}
	if details != "" {
		// Keep the TAIL: a Python runtime's last lines carry the
		// actual traceback after pages of progress-bar noise.
		if len(details) > 4000 {
			details = "…" + details[len(details)-4000:]
		}
		msg += "\n" + details
	}
	return errors.New(scrubRuntime(p, msg))
}

// stopProcess terminates the owned tree and reports whether the
// termination was confirmed. The launch record is removed only on a
// confirmed stop: an unconfirmed one stays for reconciliation. The
// state-directory lock is deliberately untouched: releasing it between
// stopping the old runtime and starting a replacement would drop
// exclusive ownership exactly where shared state is being rewritten.
// ctx bounds every wait in the chain. Shutdown passes its budget, so a
// spent deadline ends the chain with the record retained; an ordinary
// operation's cleanup passes context.Background() and keeps the full
// graceful chain, which the constants already bound.
func stopProcess(p *localProcess, ctx context.Context) error {
	if p == nil {
		return nil
	}
	if p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	if !p.pidIsOurs() {
		// The PID was recycled onto an unrelated process; signaling
		// its group would kill someone else's work. Ownership stays
		// unproven — and so does the stop.
		return errors.New("runtime PID was recycled; ownership cannot be proven")
	}
	confirmed := false
	select {
	case <-p.done:
		// The leader is gone, but its group may still hold the
		// embedded database: sweep the tree ava placed there, then
		// wait for it to actually disappear — a snapshot or restart
		// racing a dying PostgreSQL corrupts the state directory.
		// Identity cannot be re-checked after exit; a pid recycled
		// onto this group number before the sweep is the residual
		// risk this path accepts.
		_ = killGroup(p.cmd)
		confirmed = waitGroupGone(p.cmd, stopWait(ctx, 15*time.Second)) == nil
	default:
	}
	if !confirmed {
		terminateProcess(p.cmd)
		select {
		case <-p.done:
			confirmed = waitGroupGone(p.cmd, stopWait(ctx, 15*time.Second)) == nil
		case <-time.After(stopWait(ctx, StopGrace)):
		case <-ctx.Done():
		}
	}
	if !confirmed {
		if !p.pidIsOurs() {
			return errors.New("runtime PID was recycled; ownership cannot be proven")
		}
		_ = killGroup(p.cmd)
		select {
		case <-p.done:
		case <-time.After(stopWait(ctx, 5*time.Second)):
		case <-ctx.Done():
		}
		confirmed = waitGroupGone(p.cmd, stopWait(ctx, 15*time.Second)) == nil
	}
	if !confirmed {
		return errors.New("the local runtime process group did not fully stop")
	}
	if p.recordFile != "" {
		if err := os.Remove(p.recordFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove launch record: %w", err)
		}
	}
	return nil
}

// stopWait caps one stop-phase wait at the caller's remaining deadline.
// A spent deadline waits nothing: the signals still go out, the stop is
// reported unconfirmed, and the launch record stays for reconciliation.
func stopWait(ctx context.Context, limit time.Duration) time.Duration {
	if ctx.Err() != nil {
		return 0
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return limit
	}
	if remaining := time.Until(deadline); remaining < limit {
		return max(remaining, 0)
	}
	return limit
}

// acquireStateLock takes the state directory's exclusive lock for the
// Manager, idempotently: a transition already holding it (update
// recovery, a replacement start) passes through. m.mu is held.
func (m *Manager) acquireStateLock() error {
	if m.stateLock != nil {
		return nil
	}
	if m.dataDir == "" {
		return errors.New("local memory runtime needs AVA_DATA_DIR")
	}
	stateDir := m.stateDirPath()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("create local runtime state: %w", err)
	}
	f, err := acquireRuntimeLock(stateDir)
	if err != nil {
		return err
	}
	m.stateLock = f
	return nil
}

// releaseStateLock gives up the state directory once no owned runtime
// remains — the tail of a transition that ended without a replacement.
func (m *Manager) releaseStateLock() {
	if m.stateLock == nil {
		return
	}
	unlockFile(m.stateLock)
	_ = m.stateLock.Close()
	m.stateLock = nil
}

func acquireRuntimeLock(dir string) (*os.File, error) {
	path := filepath.Join(dir, "runtime.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open runtime lock: %w", err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, StateError("another ava process is already using this memory runtime — close it before retrying")
	}
	return f, nil
}

// scrubSecrets redacts known credential shapes and ava's own runtime
// keys from diagnostics before they reach a log or a response.
func scrubSecrets(msg string) string {
	scrubber := security.NewPatternScrubber()
	out, _ := scrubber.ScrubString(msg)
	return out
}

// scrubRuntime additionally redacts this process's own secrets: the
// local service token and the resolved model key.
func scrubRuntime(p *localProcess, msg string) string {
	scrubber := security.NewScrubber([]string{p.token, p.spec.modelKey})
	out, _ := scrubber.ScrubString(msg)
	return out
}

// baseEnv is the allowlist a child inherits. Ava's own secrets and
// unrelated HINDSIGHT_API_*/AVA_* overrides never cross this boundary.
func baseEnv() []string {
	keys := []string{
		"PATH", "TMPDIR", "TZ", "LANG", "LC_ALL",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "no_proxy",
	}
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok && value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func binDir() string {
	if runtime.GOOS == "windows" {
		return "Scripts"
	}
	return "bin"
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// tailWriter keeps the last max bytes written: a runtime's diagnostics
// remain bounded even when it is noisy.
type tailWriter struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if len(w.buf) > w.max {
		w.buf = append([]byte(nil), w.buf[len(w.buf)-w.max:]...)
	}
	return len(p), nil
}

func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.buf)
}

var _ io.Writer = (*tailWriter)(nil)
