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
	"strings"
	"sync"
	"time"

	"github.com/radch-ai/ava/backend/internal/security"

	"github.com/radch-ai/ava/backend/apitypes"
)

// runtimeSpec is the effective configuration of one owned process.
// Equality decides reuse: a changed model, key, protocol, endpoint, or
// executable is a restart, never a silent in-place edit.
type runtimeSpec struct {
	entrypoint    string
	modelURL      string
	modelID       string
	modelKey      string
	modelProtocol apitypes.ProviderProtocol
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
	// launchID is this launch's marker value, carried by every process
	// the runtime spawns; it is how a stop proves what is ava's.
	launchID string
	// pgDataDir is the embedded PostgreSQL data directory whose
	// postmaster.pid names any postmaster still running there.
	pgDataDir string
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

// prepareLocalInner resolves the model before the runtime, so a keyless
// model is refused before any install, stop, or launch happens; then it
// resolves the runtime, reuses a healthy child with the same effective
// configuration, or replaces it.
func (m *Manager) prepareLocalInner(ctx context.Context, st state, allowInstall bool) (*localProcess, string, error) {
	model, err := m.resolve(ctx, st.model)
	if err != nil {
		return nil, "", fmt.Errorf("resolve memory model: %w", err)
	}
	if model.APIKey == "" {
		return nil, "", errLocalNeedsKey
	}
	entrypoint, err := m.resolveEntrypoint(ctx, st.runtimePath, allowInstall)
	if err != nil {
		return nil, "", err
	}
	spec := runtimeSpec{
		entrypoint:    entrypoint,
		modelURL:      model.BaseURL,
		modelID:       model.Model,
		modelKey:      model.APIKey,
		modelProtocol: model.Protocol,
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

// hindsightLLMProvider maps the resolved model's protocol to the provider
// name Hindsight configures for it: Responses or Messages.
func hindsightLLMProvider(p apitypes.ProviderProtocol) string {
	if p == apitypes.ProviderProtocolAnthropic {
		return "anthropic"
	}
	return "openai-responses"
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
		"HINDSIGHT_API_LLM_PROVIDER="+hindsightLLMProvider(spec.modelProtocol),
		"HINDSIGHT_API_LLM_MODEL="+spec.modelID,
		"HINDSIGHT_API_LLM_API_KEY="+spec.modelKey,
		"HINDSIGHT_API_LLM_BASE_URL="+spec.modelURL,
	)
	setProcessGroup(cmd)
	// p.done closes only when cmd.Wait returns; a leftover holding the
	// output pipes would otherwise hide the crash behind a blocked Wait.
	cmd.WaitDelay = pipeWaitDelay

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
		launchID:   launchID,
		pgDataDir:  pgDataDir(stateDir),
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

// pgDataDir is embedded PostgreSQL's data directory under one state dir.
func pgDataDir(stateDir string) string {
	return filepath.Join(stateDir, "pg0", "instances", "ava", "data")
}

// errForeignPostmaster refuses to treat a postmaster ava did not start
// as a leftover of ava's own runtime.
var errForeignPostmaster = StateError("a PostgreSQL postmaster not started by ava is running on the state directory")

// errRuntimePresent reports a runtime that survived the forced sweep.
var errRuntimePresent = errors.New("the local runtime is still running after the forced sweep")

const (
	// settleRecheck is the pause between the two presence checks that
	// close a stop proof: a dying parent that forks after the scan is
	// caught by the second look.
	settleRecheck = 100 * time.Millisecond
	// pidStartTolerance absorbs the one-second floor of /proc stat
	// start times and postmaster.pid's integer start seconds.
	pidStartTolerance = 5 * time.Second
)

// settleTermWait and settleKillWait bound settle's two forced phases.
// Tests shorten them.
var (
	settleTermWait = 10 * time.Second
	settleKillWait = 5 * time.Second
)

// presence is what a stop proof can establish about one launch.
type presence int

const (
	absent presence = iota
	owned
	foreign
)

// runtimePresent reports whether anything of this launch is still
// alive: any marked process, else a live postmaster named by the data
// directory's pidfile (owned when it carries the marker, foreign when
// ava did not start it).
func runtimePresent(launchID, dataDir string) (presence, error) {
	pids, err := launchMarkerPids(launchID)
	if err != nil || len(pids) > 0 {
		return owned, err
	}
	pid, alive, err := postmasterAlive(dataDir)
	if err != nil || !alive {
		return absent, err
	}
	if pidHasLaunchMarker(pid, launchID) {
		return owned, nil
	}
	return foreign, nil // on our data directory, but not started by ava
}

// settle forces what survived the graceful stop and then proves the
// launch is gone: no process carries its marker and postmaster.pid
// names no live postmaster. Only marker-carrying processes are
// signalled; a postmaster without the marker is reported, never
// touched.
func settle(ctx context.Context, launchID, dataDir string) error {
	pids, err := launchMarkerPids(launchID)
	if err != nil {
		return fmt.Errorf("scan for the runtime: %w", err)
	}
	if len(pids) > 0 {
		termLeftovers(pids)
		if !waitPidsGone(pids, launchID, stopWait(ctx, settleTermWait)) {
			// Re-scan: a pid freed by the graceful phase may already
			// name someone else's process.
			if pids, err = launchMarkerPids(launchID); err != nil {
				return fmt.Errorf("scan for the runtime: %w", err)
			}
			killLeftovers(pids)
			waitPidsGone(pids, launchID, stopWait(ctx, settleKillWait))
		}
	}
	for i := range 2 {
		state, err := runtimePresent(launchID, dataDir)
		switch {
		case err != nil:
			return err
		case state == owned:
			return errRuntimePresent
		case state == foreign:
			return errForeignPostmaster
		}
		if i == 0 {
			time.Sleep(settleRecheck)
		}
	}
	return nil
}

// stopProcess terminates the owned tree and reports whether the
// termination was confirmed: no process carries the launch marker and
// postmaster.pid names no live postmaster. The launch record is removed
// only on a confirmed stop: an unconfirmed one stays for reconciliation.
// The state-directory lock is deliberately untouched: releasing it between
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
	select {
	case <-p.done:
		// The leader is gone. Children it left in the group may still
		// live; while any group member lives the kernel keeps the
		// leader's PID number allocated, so an existing group is the
		// one ava created.
	default:
		terminateProcess(p.cmd) // SIGTERM first: Hindsight runs pg0 stop cleanly
		select {
		case <-p.done:
		case <-time.After(stopWait(ctx, StopGrace)):
		case <-ctx.Done():
		}
	}
	_ = killGroup(p.cmd) // the API's children in the group; the setsid'd postmaster is settled by marker
	if err := settle(ctx, p.launchID, p.pgDataDir); err != nil {
		return err // unconfirmed: the record stays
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
