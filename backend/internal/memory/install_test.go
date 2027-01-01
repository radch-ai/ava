//go:build linux

package memory

// Offline installation tests: a fake uv runner and a pre-seeded
// toolchain binary stand in for the network, so provisioning, the
// interrupted-install marker, and update rollback run for real on disk
// without downloading anything.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
)

// fakeInstallRun replaces the installer's command execution: "venv"
// creates the environment layout, "pip" drops the runtime executable
// (the helper script when helper is true, a broken stub otherwise).
func fakeInstallRun(t *testing.T, m *Manager, helper bool) {
	t.Helper()
	helperScript := hindsightHelperScript(t)
	m.run = func(_ context.Context, _, _ string, args, _ []string) error {
		switch args[0] {
		case "venv":
			return os.MkdirAll(filepath.Join(args[3], "bin"), 0o700)
		case "pip":
			entry := filepath.Join(filepath.Dir(args[3]), "hindsight-api")
			content := []byte("#!/bin/sh\nexit 3\n")
			if helper {
				data, err := os.ReadFile(helperScript)
				if err != nil {
					return err
				}
				content = data
			}
			if err := os.WriteFile(entry, content, 0o755); err != nil {
				return err
			}
			return nil
		default:
			return errors.New("unexpected installer command")
		}
	}
}

// seedToolchain places a stand-in uv executable so ensureUV skips the
// network entirely.
func seedToolchain(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "toolchain"), 0o700); err != nil {
		t.Fatalf("seed toolchain: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "toolchain", "uv"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("seed uv: %v", err)
	}
}

// assertBackupAbsent pins the recovery-artifact disposition the update
// lifecycle promises on both outcomes.
func assertBackupAbsent(t *testing.T, m *Manager) {
	t.Helper()
	if _, err := os.Stat(m.pg0BackupDir()); !os.IsNotExist(err) {
		t.Errorf("pre-update backup was not removed (err=%v)", err)
	}
}

// writeOwnedHelperRuntime is writeOwnedRuntime with an entrypoint
// that actually serves: the HTTP helper script, not a stub.
func writeOwnedHelperRuntime(t *testing.T, m *Manager, root, version string) {
	t.Helper()
	exe := writeOwnedRuntime(t, m, root, version)
	data, err := os.ReadFile(hindsightHelperScript(t))
	if err != nil {
		t.Fatalf("read helper script: %v", err)
	}
	if err := os.WriteFile(exe, data, 0o755); err != nil {
		t.Fatalf("install helper entrypoint: %v", err)
	}
}

func TestInterruptedInstallIsResumable(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()

	// Debris from an install that died before its receipt: a partial
	// version directory and the toolchain, no marker, no entrypoint.
	seedToolchain(t, root)
	if err := os.MkdirAll(filepath.Join(root, "versions", PinnedHindsightVersion), 0o700); err != nil {
		t.Fatalf("seed debris: %v", err)
	}

	// Unmarked debris is refused outright, permission or not: it is
	// not provably ava's own incomplete work.
	_, err := m.resolveEntrypoint(context.Background(), root, false)
	if err == nil || !strings.Contains(err.Error(), "is not an ava-managed") {
		t.Fatalf("no-marker error = %v, want the unrelated-directory refusal", err)
	}

	// With the marker but without permission, the refusal names the
	// missing runtime — rebuilding is one checkbox away, not a wedged
	// path.
	if err := m.writeMarker(root); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	if _, err := m.resolveEntrypoint(context.Background(), root, false); err == nil ||
		!strings.Contains(err.Error(), "is not installed at") {
		t.Fatalf("no-permission error = %v, want the not-installed refusal", err)
	}

	// With permission and a marker, the same root is rebuilt rather
	// than refused.
	if err := m.writeMarker(root); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	fakeInstallRun(t, m, true)
	entry, err := m.resolveEntrypoint(context.Background(), root, true)
	if err != nil {
		t.Fatalf("resume interrupted install: %v", err)
	}
	want := filepath.Join(root, "versions", PinnedHindsightVersion, "venv", "bin", "hindsight-api")
	if entry != want {
		t.Errorf("entrypoint = %q, want %q", entry, want)
	}
	if !m.owned(root) {
		t.Error("resumed install did not record ownership")
	}
	if hasMarker(root) {
		t.Error("marker survived a completed install")
	}
}

func TestUnrelatedDebrisIsStillRefused(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "unrelated.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed debris: %v", err)
	}

	_, err := m.resolveEntrypoint(context.Background(), root, true)
	if err == nil || !strings.Contains(err.Error(), "is not an ava-managed") {
		t.Fatalf("error = %v, want the unrelated-directory refusal", err)
	}
}

func TestApplyUpdateSucceedsAndPrunesOldVersion(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	fakeInstallRun(t, m, true)

	// The superseded environment is removed once the update succeeds.
	oldDir := filepath.Join(root, "versions", "1.2.3")

	out, err := m.ApplyUpdate(context.Background())
	m.Close(context.Background())
	if err != nil {
		t.Fatalf("apply update: %v", err)
	}
	if !out.Result.OK || out.Version != "1.3.0" {
		t.Fatalf("update result = %+v, want success at 1.3.0", out.Result)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Errorf("superseded version dir survived (err=%v)", err)
	}
	assertBackupAbsent(t, m)
	check, err := m.CheckUpdates(context.Background())
	if err != nil {
		t.Fatalf("post-update check: %v", err)
	}
	if check.UpdateAvailable || check.CurrentVersion != "1.3.0" {
		t.Errorf("post-update check = %+v", check)
	}
}

func TestApplyUpdateFailureRestoresPreviousVersion(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	// The new version's entrypoint exits immediately: the update
	// installs but cannot start.
	fakeInstallRun(t, m, false)

	out, err := m.ApplyUpdate(context.Background())
	if err != nil {
		m.Close(context.Background())
		t.Fatalf("apply update: %v", err)
	}
	if out.Result.OK {
		m.Close(context.Background())
		t.Fatal("broken update reported success")
	}
	if out.Version != "1.2.3" {
		t.Errorf("reported version = %q, want the restored 1.2.3", out.Version)
	}
	assertBackupAbsent(t, m)

	check, err := m.CheckUpdates(context.Background())
	if err != nil {
		m.Close(context.Background())
		t.Fatalf("rollback check: %v", err)
	}
	if !check.UpdateAvailable || check.CurrentVersion != "1.2.3" {
		t.Errorf("receipt after rollback = %+v, want 1.2.3 with an update offered", check)
	}

	// The restored runtime is running again, not just recorded.
	m.mu.Lock()
	running := m.proc != nil && m.proc.alive()
	m.mu.Unlock()
	m.Close(context.Background())
	if !running {
		t.Error("previous runtime was not restored after the failed update")
	}
}

func TestLocalDraftTransitions(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	if _, err := m.sqlDB.Exec(
		`INSERT INTO providers (id, name, base_url) VALUES ('p1', 'P1', 'https://p1.example/v1')`,
	); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.3.0")
	saved := apitypes.PutMemoryRequest{
		Mode: apitypes.MemoryModeLocal,
		Local: apitypes.PutMemoryLocal{
			RuntimePath: root,
			Model:       &apitypes.ModelEntry{ID: "glm-4.7", ProviderID: "p1"},
		},
	}
	if _, err := m.Save(context.Background(), saved); err != nil {
		t.Fatalf("save local: %v", err)
	}

	// Repeated tests of the saved configuration reuse the running
	// child instead of stacking processes: the same tracked process
	// survives both calls.
	m.mu.Lock()
	first := m.proc
	m.mu.Unlock()
	for i := range 2 {
		result := m.Test(context.Background(), saved)
		if !result.OK {
			m.Close(context.Background())
			t.Fatalf("test %d: %s", i, result.Message)
		}
		if !strings.Contains(result.Message, "Connected — Hindsight API 1.3.0.") {
			m.Close(context.Background())
			t.Fatalf("test %d: success text lost the runtime version: %q", i, result.Message)
		}
		m.mu.Lock()
		same := m.proc == first
		m.mu.Unlock()
		if !same {
			m.Close(context.Background())
			t.Fatalf("test %d replaced the tracked runtime instead of reusing it", i)
		}
	}
	if first == nil || !first.alive() {
		m.Close(context.Background())
		t.Fatal("saved runtime is not running")
	}

	// A differing draft is tested, then the saved runtime comes back
	// and nothing persists.
	draft := saved
	draft.Local.Model = &apitypes.ModelEntry{ID: "other-model", ProviderID: "p1"}
	if result := m.Test(context.Background(), draft); !result.OK {
		m.Close(context.Background())
		t.Fatalf("draft test: %s", result.Message)
	}
	snapshot, err := m.Snapshot(context.Background())
	if err != nil {
		m.Close(context.Background())
		t.Fatalf("snapshot: %v", err)
	}
	if snapshot.Config.Local.Model == nil || snapshot.Config.Local.Model.ID != "glm-4.7" {
		m.Close(context.Background())
		t.Errorf("draft leaked into saved config: %+v", snapshot.Config.Local.Model)
	}
	m.mu.Lock()
	restored := m.proc
	m.mu.Unlock()
	if restored == nil || !restored.alive() {
		m.Close(context.Background())
		t.Fatal("saved runtime was not restored after a draft test")
	}

	// A save whose post-startup probe fails leaves the saved
	// configuration and its runtime in place.
	var probes int32
	m.probe = func(ctx context.Context, base, key string) (string, error) {
		// The saved child is reused (the test resolver returns one
		// runtime spec regardless of the entry), so the first probe is
		// Save's post-startup check. Restoration's readiness probe follows
		// and must succeed.
		if atomic.AddInt32(&probes, 1) == 1 {
			return "", errors.New("post-startup probe failed")
		}
		return probeHindsight(ctx, base, key)
	}
	if _, err := m.Save(context.Background(), draft); err == nil {
		m.Close(context.Background())
		t.Fatal("save succeeded with a failing post-startup probe")
	}
	after, err := m.Snapshot(context.Background())
	if err != nil {
		m.Close(context.Background())
		t.Fatalf("snapshot after failed save: %v", err)
	}
	if after.Config.Local.Model == nil || after.Config.Local.Model.ID != "glm-4.7" {
		m.Close(context.Background())
		t.Errorf("failed save changed the configuration: %+v", after.Config.Local.Model)
	}
	m.mu.Lock()
	final := m.proc
	running := final != nil && final.alive()
	m.mu.Unlock()
	m.Close(context.Background())
	if !running {
		t.Fatal("saved runtime was not running after a failed save")
	}
}

// TestSaveCancellationKeepsMatchingRuntime: a caller that disconnects
// mid-probe must not take the matching saved runtime with it, and a
// draft's teardown must still bring the saved runtime back.
func TestSaveCancellationKeepsMatchingRuntime(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.3.0")
	saved := apitypes.PutMemoryRequest{
		Mode:  apitypes.MemoryModeLocal,
		Local: apitypes.PutMemoryLocal{RuntimePath: root},
	}
	if _, err := m.Save(context.Background(), saved); err != nil {
		t.Fatalf("save local: %v", err)
	}
	m.mu.Lock()
	first := m.proc
	m.mu.Unlock()
	if first == nil || !first.alive() {
		t.Fatal("saved runtime is not running")
	}

	// The saved configuration itself: cancellation is not evidence
	// against the runtime that already serves it.
	ctx, cancel := context.WithCancel(context.Background())
	m.probe = func(c context.Context, _, _ string) (string, error) {
		cancel()
		return "", c.Err()
	}
	_, err := m.Save(ctx, saved)
	if err == nil || IsStateError(err) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled save err = %v", err)
	}
	m.mu.Lock()
	kept := m.proc
	m.mu.Unlock()
	if kept != first || !kept.alive() {
		t.Fatal("cancelled save replaced or stopped the matching runtime")
	}

	// A differing draft: its runtime is dropped, and the saved one is
	// restored even though the caller is gone.
	var probes int32
	ctx2, cancel2 := context.WithCancel(context.Background())
	m.probe = func(c context.Context, base, key string) (string, error) {
		if atomic.AddInt32(&probes, 1) == 1 {
			cancel2()
			return "", c.Err()
		}
		return probeHindsight(c, base, key)
	}
	draft := saved
	draft.Local.Model = &apitypes.ModelEntry{ID: "other-model", ProviderID: "p1"}
	_, err = m.Save(ctx2, draft)
	if err == nil || IsStateError(err) {
		t.Fatalf("cancelled draft save err = %v", err)
	}
	m.mu.Lock()
	restored := m.proc
	m.mu.Unlock()
	if restored == nil || !restored.alive() {
		t.Fatal("saved runtime was not restored after the cancelled draft")
	}
}

// A keyless model is refused before resolveEntrypoint: an installIfMissing
// draft never creates its runtime path, the saved settings stay, and the
// running saved child is neither stopped nor replaced.
func TestKeylessModelIsRefusedBeforeTouchingTheRuntime(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	if _, err := m.sqlDB.Exec(
		`INSERT INTO providers (id, name, base_url, protocol) VALUES ('p1', 'P', 'https://llm.example/v1', 'openai-responses')`); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.3.0")
	saved := apitypes.PutMemoryRequest{
		Mode: apitypes.MemoryModeLocal,
		Local: apitypes.PutMemoryLocal{
			RuntimePath: root,
			Model:       &apitypes.ModelEntry{ID: "keyed", ProviderID: "p1"},
		},
	}
	if _, err := m.Save(context.Background(), saved); err != nil {
		t.Fatalf("save keyed: %v", err)
	}
	m.mu.Lock()
	first := m.proc
	m.mu.Unlock()

	keyed := m.resolve
	m.resolve = func(_ context.Context, e *apitypes.ModelEntry) (ModelConfig, error) {
		if e != nil && e.ID == "keyless" {
			return ModelConfig{BaseURL: "https://llm.example/v1", APIKey: "", Model: "keyless",
				Protocol: apitypes.ProviderProtocolOpenAIResponses}, nil
		}
		return keyed(context.Background(), e)
	}
	draft := saved
	draft.Local.RuntimePath = filepath.Join(t.TempDir(), "fresh-runtime")
	draft.Local.InstallIfMissing = true
	draft.Local.Model = &apitypes.ModelEntry{ID: "keyless", ProviderID: "p1"}

	const want = "Local Memory requires an API key on the selected model's provider."
	result := m.Test(context.Background(), draft)
	if result.OK || result.Message != want {
		t.Fatalf("test result = %+v, want ok=false with %q", result, want)
	}
	_, err := m.Save(context.Background(), draft)
	if !IsStateError(err) || err.Error() != want {
		t.Fatalf("save err = %v, want StateError %q", err, want)
	}
	// The provisioning marker's directory is the first thing an install
	// writes (Manager.writeMarker), before any download: a refused draft
	// must not have left it behind.
	if _, err := os.Stat(draft.Local.RuntimePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused draft touched its runtime path: stat err = %v, want %v", err, os.ErrNotExist)
	}
	snap, err := m.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Config.Local.Model == nil || snap.Config.Local.Model.ID != "keyed" {
		t.Fatalf("saved model = %+v, want keyed", snap.Config.Local.Model)
	}
	m.mu.Lock()
	same := m.proc == first
	m.mu.Unlock()
	if !same || !first.alive() {
		t.Fatal("the saved runtime was stopped or replaced by a refused draft")
	}
}

// A local draft with default routing checks the default model's key too,
// before the runtime path is examined.
func TestKeylessDefaultModelIsRefused(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.resolve = func(context.Context, *apitypes.ModelEntry) (ModelConfig, error) {
		return ModelConfig{BaseURL: "https://llm.example/v1", APIKey: "", Model: "d",
			Protocol: apitypes.ProviderProtocolOpenAIResponses}, nil
	}
	draft := apitypes.PutMemoryRequest{
		Mode:  apitypes.MemoryModeLocal,
		Local: apitypes.PutMemoryLocal{RuntimePath: t.TempDir()},
	}
	const want = "Local Memory requires an API key on the selected model's provider."
	if result := m.Test(context.Background(), draft); result.OK || result.Message != want {
		t.Fatalf("test result = %+v, want refusal %q", result, want)
	}
	if _, err := m.Save(context.Background(), draft); !IsStateError(err) || err.Error() != want {
		t.Fatalf("save err = %v, want StateError %q", err, want)
	}
}

// The resolved model's protocol reaches the launched child through the
// preparation path itself, not only through startLocal: a Memory model
// that speaks Anthropic Messages starts Hindsight on that provider.
func TestLocalRuntimeCarriesTheResolvedModelProtocol(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	if _, err := m.sqlDB.Exec(
		`INSERT INTO providers (id, name, base_url, protocol) VALUES ('p1', 'P', 'https://llm.example', 'anthropic')`); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, PinnedHindsightVersion)
	m.resolve = func(context.Context, *apitypes.ModelEntry) (ModelConfig, error) {
		return ModelConfig{BaseURL: "https://llm.example", APIKey: "sk-x", Model: "claude",
			Protocol: apitypes.ProviderProtocolAnthropic}, nil
	}
	if _, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode: apitypes.MemoryModeLocal,
		Local: apitypes.PutMemoryLocal{
			RuntimePath: root,
			Model:       &apitypes.ModelEntry{ID: "claude", ProviderID: "p1"},
		},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	m.mu.Lock()
	p := m.proc
	m.mu.Unlock()
	if p == nil || !p.alive() {
		t.Fatal("no running local runtime after save")
	}
	if got := childEnv(t, p.cmd.Process.Pid)["HINDSIGHT_API_LLM_PROVIDER"]; got != "anthropic" {
		t.Fatalf("HINDSIGHT_API_LLM_PROVIDER = %q, want anthropic", got)
	}
}

// TestApplyUpdateCommitMarkerFailureRollsBack: an update whose commit
// marker cannot be written is not committed; the previous pair returns
// and the backup is never deleted behind a missing marker.
func TestApplyUpdateCommitMarkerFailureRollsBack(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	fakeInstallRun(t, m, true)

	real := m.writePending
	var calls int32
	m.writePending = func(rec pendingUpdateRecord) error {
		// snapshotComplete, candidateStarted, committed.
		if atomic.AddInt32(&calls, 1) >= 3 {
			return errors.New("disk full")
		}
		return real(rec)
	}

	out, err := m.ApplyUpdate(context.Background())
	if err != nil {
		m.Close(context.Background())
		t.Fatalf("apply update: %v", err)
	}
	m.mu.Lock()
	running := m.proc != nil && m.proc.alive()
	m.mu.Unlock()
	m.Close(context.Background())

	if out.Result.OK || !strings.Contains(out.Result.Message, "could not record its commit") {
		t.Fatalf("response = %+v, want the commit-marker refusal", out.Result)
	}
	if out.Version != "1.2.3" {
		t.Errorf("reported version = %q, want the restored 1.2.3", out.Version)
	}
	got, err := m.readReceipt(root)
	if err != nil {
		t.Fatalf("receipt: %v", err)
	}
	if got == nil || got.Version != "1.2.3" {
		t.Fatalf("receipt = %+v, want 1.2.3", got)
	}
	if _, err := os.Stat(m.pg0BackupDir()); !os.IsNotExist(err) {
		t.Errorf("backup survived the rollback (err=%v)", err)
	}
	if _, exists := readPending(t, m.stateDirPath()); exists {
		t.Error("pending record survived the rollback")
	}
	if !running {
		t.Error("previous runtime was not restarted")
	}
}

// TestApplyUpdateEarlyRecordFailureLeavesNoBackup: a failure before any
// mutation must not leave an undocumented full copy on disk.
func TestApplyUpdateEarlyRecordFailureLeavesNoBackup(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	fakeInstallRun(t, m, true)
	m.writePending = func(pendingUpdateRecord) error { return errors.New("disk full") }

	out, err := m.ApplyUpdate(context.Background())
	if err != nil {
		m.Close(context.Background())
		t.Fatalf("apply update: %v", err)
	}
	m.mu.Lock()
	running := m.proc != nil && m.proc.alive()
	m.mu.Unlock()
	m.Close(context.Background())

	if out.Result.OK || !strings.Contains(out.Result.Message, "could not record its progress") {
		t.Fatalf("response = %+v, want the progress-record refusal", out.Result)
	}
	if _, err := os.Stat(m.pg0BackupDir()); !os.IsNotExist(err) {
		t.Errorf("early failure left a full backup behind (err=%v)", err)
	}
	if _, exists := readPending(t, m.stateDirPath()); exists {
		t.Error("early failure left a pending record")
	}
	got, err := m.readReceipt(root)
	if err != nil || got == nil || got.Version != "1.2.3" {
		t.Fatalf("receipt after early failure = %+v (err=%v), want 1.2.3", got, err)
	}
	if !running {
		t.Error("previous runtime was not running after the early failure")
	}
}

// seedStateTree writes the two-marker database tree whose partial copy
// (a.txt only) must never replace it.
func seedStateTree(t *testing.T, m *Manager) {
	t.Helper()
	if err := os.MkdirAll(m.pg0Home(), 0o700); err != nil {
		t.Fatalf("seed pg0: %v", err)
	}
	for name, body := range map[string]string{"a.txt": "old", "b.txt": "second"} {
		if err := os.WriteFile(filepath.Join(m.pg0Home(), name), []byte(body), 0o600); err != nil {
			t.Fatalf("seed pg0/%s: %v", name, err)
		}
	}
}

func assertStateTree(t *testing.T, m *Manager) {
	t.Helper()
	for name, want := range map[string]string{"a.txt": "old", "b.txt": "second"} {
		got, err := os.ReadFile(filepath.Join(m.pg0Home(), name))
		if err != nil || string(got) != want {
			t.Errorf("pg0/%s = %q err=%v, want %q", name, got, err, want)
		}
	}
}

// interruptedCopy copies one of the two state files and then fails: a
// copy that stops midway, leaving real debris on disk.
func interruptedCopy(src, dst string) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(src, "a.txt"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dst, "a.txt"), data, 0o600); err != nil {
		return err
	}
	return errors.New("injected copy failure")
}

// A copy that fails midway claims nothing: no record, no debris, the
// previous runtime back — and the next attempt goes through.
func TestApplyUpdateInterruptedSnapshotLeavesNoRecoveryClaim(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	seedToolchain(t, root)
	fakeInstallRun(t, m, true)
	seedStateTree(t, m)
	m.snapshotState = interruptedCopy

	out, err := m.ApplyUpdate(context.Background())
	if err != nil {
		t.Fatalf("apply update: %v", err)
	}
	if out.Result.OK || !strings.Contains(out.Result.Message, "could not preserve local state") {
		t.Fatalf("response = %+v, want the state-preservation refusal", out.Result)
	}
	if out.Version != "1.2.3" {
		t.Errorf("reported version = %q, want the previous 1.2.3", out.Version)
	}
	if _, exists := readPending(t, m.stateDirPath()); exists {
		t.Error("interrupted copy left a recovery record")
	}
	if _, err := os.Stat(m.pg0BackupDir()); !os.IsNotExist(err) {
		t.Errorf("partial copy survived (err=%v)", err)
	}
	assertStateTree(t, m)
	got, err := m.readReceipt(root)
	if err != nil || got == nil || got.Version != "1.2.3" {
		t.Fatalf("receipt = %+v err=%v, want 1.2.3", got, err)
	}
	m.mu.Lock()
	running := m.proc != nil && m.proc.alive()
	m.mu.Unlock()
	if !running {
		t.Error("previous runtime was not restored")
	}

	m.snapshotState = snapshotDir
	out, err = m.ApplyUpdate(context.Background())
	m.Close(context.Background())
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !out.Result.OK || out.Version != "1.3.0" {
		t.Fatalf("retry result = %+v, want success at 1.3.0", out.Result)
	}
	assertBackupAbsent(t, m)
	assertStateTree(t, m)
	if _, exists := readPending(t, m.stateDirPath()); exists {
		t.Error("completed retry left a recovery record")
	}
}

// The process dies inside the copy: the partial copy stays on disk and
// nothing after it runs. A restart must claim nothing, and the next
// update must replace the debris instead of restoring from it — a
// restore would drop b.txt.
func TestInterruptedSnapshotIsNeverUsedAsRecovery(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	m, _ := newTestManager(t, dataDir)
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	seedToolchain(t, root)
	seedStateTree(t, m)

	// ApplyUpdate's error branch deletes the partial copy, which a
	// crashed process never reaches; running the copy step alone leaves
	// the crash state.
	m.snapshotState = interruptedCopy
	if err := m.snapshotState(m.pg0Home(), m.pg0BackupDir()); err == nil {
		t.Fatal("fault-injected copy reported success")
	}
	m.Close(context.Background())

	m2, _ := newTestManager(t, dataDir)
	saveRow(t, m2, apitypes.MemoryModeLocal, root)
	fakeInstallRun(t, m2, true)
	if err := m2.reconcilePendingUpdate(context.Background()); err != nil {
		t.Fatalf("reconcile after an interrupted copy: %v", err)
	}
	if _, exists := readPending(t, m2.stateDirPath()); exists {
		t.Error("reconcile created a recovery record for an interrupted copy")
	}
	assertStateTree(t, m2)
	got, err := m2.readReceipt(root)
	if err != nil || got == nil || got.Version != "1.2.3" {
		t.Fatalf("receipt = %+v err=%v, want 1.2.3", got, err)
	}

	out, err := m2.ApplyUpdate(context.Background())
	m2.Close(context.Background())
	if err != nil {
		t.Fatalf("apply update after an interrupted copy: %v", err)
	}
	if !out.Result.OK || out.Version != "1.3.0" {
		t.Fatalf("result = %+v, want a completed update", out.Result)
	}
	assertStateTree(t, m2)
	assertBackupAbsent(t, m2)
	if _, exists := readPending(t, m2.stateDirPath()); exists {
		t.Error("completed update left a recovery record")
	}
}

// TestRunCommandKillsGroupAndReturnsWithinWaitDelay: a child that
// ignores TERM and leaves a pipe-holding grandchild must not hold the
// installer past its context; WaitDelay ends the wait, and the group
// kill reaps the grandchild.
func TestRunCommandKillsGroupAndReturnsWithinWaitDelay(t *testing.T) {
	prev := pipeWaitDelay
	pipeWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { pipeWaitDelay = prev })

	dir := t.TempDir()
	pidPath := filepath.Join(t.TempDir(), "child.pid")
	script := filepath.Join(dir, "blocker")
	body := "#!/bin/sh\ntrap '' TERM; sleep 300 & echo $! > " + pidPath + "; wait\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidPath); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- runCommand(ctx, dir, script, nil, baseEnv()) }()
	var err error
	select {
	case err = <-errCh:
	case <-time.After(3 * time.Second):
		t.Fatal("runCommand blocked past 3s after its context expired")
	}
	if err == nil {
		t.Fatal("runCommand succeeded after its context expired")
	}
	child := waitPidFile(t, pidPath)
	if !waitNotAlive(child, 3*time.Second) {
		t.Fatal("the pipe-holding grandchild survived runCommand")
	}
}
