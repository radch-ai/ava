//go:build linux

package memory

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
)

func saveRow(t *testing.T, m *Manager, mode apitypes.MemoryMode, path string) {
	t.Helper()
	if err := m.q.UpdateMemoryConfig(context.Background(), db.UpdateMemoryConfigParams{
		Mode:        string(mode),
		RuntimePath: path,
	}); err != nil {
		t.Fatalf("write memory row: %v", err)
	}
}

func writeOwnedRuntime(t *testing.T, m *Manager, root, version string) string {
	t.Helper()
	exe := filepath.Join(root, "bin", "hindsight-api")
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write entrypoint: %v", err)
	}
	if err := m.writeReceipt(receipt{
		Path: canonical(root), Entrypoint: exe, Version: version, Recipe: receiptRecipeVersion,
	}); err != nil {
		t.Fatalf("write receipt: %v", err)
	}
	return exe
}

func TestCheckUpdatesOffersOnlyApprovedNewerRelease(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedRuntime(t, m, root, "1.0.0")
	saveRow(t, m, apitypes.MemoryModeLocal, root)

	out, err := m.CheckUpdates(context.Background())
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if !out.UpdateAvailable || out.CurrentVersion != "1.0.0" || out.LatestVersion != PinnedHindsightVersion {
		t.Errorf("update check = %+v", out)
	}

	wantURL := "https://github.com/vectorize-io/hindsight/releases/tag/v" + PinnedHindsightVersion
	if out.ReleaseURL != wantURL {
		t.Errorf("release URL = %q, want the official page for %s", out.ReleaseURL, PinnedHindsightVersion)
	}

	// A current installation reports up to date without upgrading.
	writeOwnedRuntime(t, m, root, PinnedHindsightVersion)
	out, err = m.CheckUpdates(context.Background())
	if err != nil {
		t.Fatalf("check current: %v", err)
	}
	if out.UpdateAvailable {
		t.Errorf("current install offered an update: %+v", out)
	}
	if out.ReleaseURL != "" {
		t.Errorf("up-to-date check offered a release URL: %q", out.ReleaseURL)
	}
}

func TestCheckUpdatesRejectsUserManagedRuntime(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	saveRow(t, m, apitypes.MemoryModeLocal, root)

	if _, err := m.CheckUpdates(context.Background()); err == nil {
		t.Fatal("check accepted a runtime without an ava receipt")
	}
}

func TestCheckUpdatesRejectsNonLocalMode(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	saveRow(t, m, apitypes.MemoryModeExternal, "")

	if _, err := m.CheckUpdates(context.Background()); err == nil {
		t.Fatal("check accepted an external configuration")
	}
}

func TestStartupNeverInstallsAMissingRuntime(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	missing := filepath.Join(t.TempDir(), "hindsight")
	saveRow(t, m, apitypes.MemoryModeLocal, missing)

	p, err := m.beginAttempt(context.Background())
	if p != nil || !IsStateError(err) {
		t.Fatalf("beginAttempt = (%v, %v), want (nil, state error)", p, err)
	}

	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("startup created %s (err=%v), want no installation", missing, err)
	}
}

func TestRuntimeLockIsExclusive(t *testing.T) {
	dir := t.TempDir()
	first, err := acquireRuntimeLock(dir)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	defer func() { unlockFile(first); _ = first.Close() }()

	if _, err := acquireRuntimeLock(dir); err == nil {
		t.Fatal("second lock succeeded, want the cross-process conflict")
	}
}

// TestRuntimeLockConflictIsARefusal: another ava holding the runtime is
// something the user can act on, so Save must answer it with the text.
func TestRuntimeLockConflictIsARefusal(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	stateDir := m.stateDirPath()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	held, err := acquireRuntimeLock(stateDir)
	if err != nil {
		t.Fatalf("take lock: %v", err)
	}
	defer func() { unlockFile(held); _ = held.Close() }()

	err = m.acquireStateLock()
	if err == nil || !IsStateError(err) {
		t.Fatalf("lock conflict = %v, want an actionable refusal", err)
	}
}

func TestSnapshotAndRestoreRuntimeState(t *testing.T) {
	src := t.TempDir()
	original := filepath.Join(src, "instances", "ava", "data", "PG_VERSION")
	if err := os.MkdirAll(filepath.Dir(original), 0o700); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	if err := os.WriteFile(original, []byte("18"), 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
	backup := filepath.Join(t.TempDir(), "pg0-backup")
	if err := snapshotDir(src, backup); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	// The update migrated the database: the pre-update snapshot must be
	// able to replace the mutated tree.
	if err := os.WriteFile(original, []byte("19"), 0o600); err != nil {
		t.Fatalf("mutate state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(src, "migrated"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	if err := restoreDir(src, backup, src+"-doomed"); err != nil {
		t.Fatalf("restore: %v", err)
	}

	// A PostgreSQL data directory must keep its 0700 mode, and
	// symlinks must stay links: an embedded server refuses to start on
	// a copy that widened either.
	dirInfo, err := os.Stat(filepath.Dir(original))
	if err != nil {
		t.Fatalf("stat restored data dir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("restored data dir mode = %o, want 700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(original)
	if err != nil {
		t.Fatalf("stat restored file: %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Errorf("restored file mode = %o, want 600", fileInfo.Mode().Perm())
	}

	data, err := os.ReadFile(original)
	if err != nil {
		t.Fatalf("read restored state: %v", err)
	}
	if string(data) != "18" {
		t.Errorf("restored PG_VERSION = %q, want 18", data)
	}
	if _, err := os.Stat(filepath.Join(src, "migrated")); !os.IsNotExist(err) {
		t.Errorf("post-update file survived restore (err=%v)", err)
	}
}

func TestSnapshotWithoutStateIsANoop(t *testing.T) {
	backup := filepath.Join(t.TempDir(), "pg0-backup")
	if err := snapshotDir(filepath.Join(t.TempDir(), "missing"), backup); err != nil {
		t.Fatalf("snapshot missing: %v", err)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Errorf("backup created for missing state (err=%v)", err)
	}
}

func TestSnapshotPreservesSymlinks(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "instances", "ava"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink("data", filepath.Join(src, "instances", "ava", "current")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	backup := filepath.Join(t.TempDir(), "backup")
	if err := snapshotDir(src, backup); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	link, err := os.Readlink(filepath.Join(backup, "instances", "ava", "current"))
	if err != nil {
		t.Fatalf("restored path is not a symlink: %v", err)
	}
	if link != "data" {
		t.Errorf("symlink target = %q, want data", link)
	}
}
