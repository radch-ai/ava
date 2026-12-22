//go:build linux

package memory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
)

// seedPending writes a pending-update record for an interrupted update.
func seedPending(t *testing.T, stateDir string, rec pendingUpdateRecord) {
	t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal pending record: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, pendingUpdateName), b, 0o600); err != nil {
		t.Fatalf("write pending record: %v", err)
	}
}

func readPending(t *testing.T, stateDir string) (pendingUpdateRecord, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stateDir, pendingUpdateName))
	if os.IsNotExist(err) {
		return pendingUpdateRecord{}, false
	}
	if err != nil {
		t.Fatalf("read pending record: %v", err)
	}
	var rec pendingUpdateRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("decode pending record: %v", err)
	}
	return rec, true
}

// TestReconcileRestoresBeforeReceiptPublication covers a crash after
// the snapshot but before the candidate receipt existed: nothing of
// the candidate may run, and the previous pair must come back.
func TestReconcileRestoresBeforeReceiptPublication(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)

	stateDir := filepath.Join(m.dataDir, "memory", "hindsight")
	if err := os.MkdirAll(filepath.Join(stateDir, "pg0"), 0o700); err != nil {
		t.Fatalf("seed pg0: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "pg0", "pre.txt"), []byte("old"), 0o600); err != nil {
		t.Fatalf("seed pg0 marker: %v", err)
	}
	if err := snapshotDir(m.pg0Home(), m.pg0BackupDir()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseSnapshotComplete,
		PrevReceipt:      receiptFor(t, m, root, "1.2.3"),
		CandidateVersion: "1.3.0",
		RuntimePath:      root,
		PrevStateExisted: true,
	})

	if err := m.reconcilePendingUpdate(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got, err := m.readReceipt(root)
	if err != nil || got == nil || got.Version != "1.2.3" {
		t.Fatalf("receipt after reconcile = %+v err=%v, want 1.2.3", got, err)
	}
	b, err := os.ReadFile(filepath.Join(m.pg0Home(), "pre.txt"))
	if err != nil || string(b) != "old" {
		t.Errorf("pg0 after reconcile: %q err=%v, want restored marker", b, err)
	}
	if _, exists := readPending(t, stateDir); exists {
		t.Error("pending record survived a completed recovery")
	}
	if _, err := os.Stat(m.pg0BackupDir()); !os.IsNotExist(err) {
		t.Errorf("backup survived a completed recovery (err=%v)", err)
	}
	if m.proc == nil || !m.proc.alive() {
		t.Error("previous runtime was not validated by recovery")
	}
}

// TestReconcileAfterCandidateMutation covers a crash after the
// candidate repointed the receipt and mutated the database: the
// failed candidate must never be restarted.
func TestReconcileAfterCandidateMutation(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	prev := receiptFor(t, m, root, "1.2.3")

	stateDir := filepath.Join(m.dataDir, "memory", "hindsight")
	if err := os.MkdirAll(filepath.Join(stateDir, "pg0"), 0o700); err != nil {
		t.Fatalf("seed pg0: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "pg0", "pre.txt"), []byte("old"), 0o600); err != nil {
		t.Fatalf("seed pg0 marker: %v", err)
	}
	if err := snapshotDir(m.pg0Home(), m.pg0BackupDir()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	// The candidate "ran": receipt points at it, database mutated.
	cand := prev
	cand.Version = "1.3.0"
	if err := m.writeReceipt(cand); err != nil {
		t.Fatalf("write candidate receipt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.pg0Home(), "pre.txt"), []byte("migrated"), 0o600); err != nil {
		t.Fatalf("mutate pg0: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseCandidateStarted,
		PrevReceipt:      prev,
		CandidateVersion: "1.3.0",
		RuntimePath:      root,
		PrevStateExisted: true,
	})

	if err := m.reconcilePendingUpdate(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got, _ := m.readReceipt(root)
	if got == nil || got.Version != "1.2.3" {
		t.Fatalf("receipt after reconcile = %+v, want restored 1.2.3", got)
	}
	b, _ := os.ReadFile(filepath.Join(m.pg0Home(), "pre.txt"))
	if string(b) != "old" {
		t.Errorf("pg0 after reconcile = %q, want the pre-update state", b)
	}
	if _, exists := readPending(t, stateDir); exists {
		t.Error("pending record survived a completed recovery")
	}
}

// TestReconcileCompletesInterruptedRename covers a crash between the
// restore's directory renames: the live tree is gone, the backup
// still holds the good state, and recovery must be resumable.
func TestReconcileCompletesInterruptedRename(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	prev := receiptFor(t, m, root, "1.2.3")

	stateDir := filepath.Join(m.dataDir, "memory", "hindsight")
	if err := os.MkdirAll(filepath.Join(stateDir, "pg0"), 0o700); err != nil {
		t.Fatalf("seed pg0: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "pg0", "pre.txt"), []byte("old"), 0o600); err != nil {
		t.Fatalf("seed pg0 marker: %v", err)
	}
	if err := snapshotDir(m.pg0Home(), m.pg0BackupDir()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	// Simulate the crash window: pg0 renamed away, backup not yet moved.
	if err := os.Rename(m.pg0Home(), m.pg0DoomedDir()); err != nil {
		t.Fatalf("stage doomed: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseRestoring,
		PrevReceipt:      prev,
		CandidateVersion: "1.3.0",
		RuntimePath:      root,
		PrevStateExisted: true,
	})

	if err := m.reconcilePendingUpdate(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	b, _ := os.ReadFile(filepath.Join(m.pg0Home(), "pre.txt"))
	if string(b) != "old" {
		t.Errorf("pg0 after resume = %q, want restored marker", b)
	}
	if _, err := os.Stat(m.pg0DoomedDir()); !os.IsNotExist(err) {
		t.Errorf("doomed tree survived recovery (err=%v)", err)
	}
	if _, exists := readPending(t, stateDir); exists {
		t.Error("pending record survived a completed recovery")
	}
}

// TestReconcileCommittedOnlyCleansUp: a durably committed update is
// never rolled back by a later crash; only its cleanup is retried.
func TestReconcileCommittedOnlyCleansUp(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.3.0")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	cur := receiptFor(t, m, root, "1.3.0")

	stateDir := filepath.Join(m.dataDir, "memory", "hindsight")
	if err := os.MkdirAll(m.pg0BackupDir(), 0o700); err != nil {
		t.Fatalf("seed backup: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseCommitted,
		PrevReceipt:      receipt{Version: "1.2.3"},
		CandidateVersion: "1.3.0",
		RuntimePath:      root,
		PrevStateExisted: true,
	})

	if err := m.reconcilePendingUpdate(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got, _ := m.readReceipt(root)
	if got == nil || got.Version != "1.3.0" || got.Entrypoint != cur.Entrypoint {
		t.Fatalf("committed update was rolled back: %+v", got)
	}
	if _, err := os.Stat(m.pg0BackupDir()); !os.IsNotExist(err) {
		t.Errorf("backup survived committed cleanup retry (err=%v)", err)
	}
	if _, exists := readPending(t, stateDir); exists {
		t.Error("pending record survived committed cleanup")
	}
}

// TestReconcileRetainsRecordWhenValidationFails: an unrestorable
// previous runtime keeps the recovery evidence instead of discarding
// it, and reports the failure.
func TestReconcileRetainsRecordWhenValidationFails(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	prev := receiptFor(t, m, root, "1.2.3")
	// Validation must fail fast: the recorded entrypoint cannot start,
	// so recovery cannot validate the previous runtime.
	prev.Entrypoint = filepath.Join(t.TempDir(), "missing-entrypoint")

	stateDir := filepath.Join(m.dataDir, "memory", "hindsight")
	if err := os.MkdirAll(filepath.Join(stateDir, "pg0"), 0o700); err != nil {
		t.Fatalf("seed pg0: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "pg0", "pre.txt"), []byte("old"), 0o600); err != nil {
		t.Fatalf("seed pg0 marker: %v", err)
	}
	if err := snapshotDir(m.pg0Home(), m.pg0BackupDir()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseSnapshotComplete,
		PrevReceipt:      prev,
		CandidateVersion: "1.3.0",
		RuntimePath:      root,
		PrevStateExisted: true,
	})

	if err := m.reconcilePendingUpdate(context.Background()); err == nil {
		t.Fatal("unvalidatable recovery reported success")
	}
	if _, exists := readPending(t, stateDir); !exists {
		t.Error("pending record was discarded despite failed validation")
	}
	b, _ := os.ReadFile(filepath.Join(m.pg0Home(), "pre.txt"))
	if string(b) != "old" {
		t.Errorf("restored database state was lost: %q", b)
	}
}

// receiptFor builds the receipt describing an owned helper runtime.
func receiptFor(t *testing.T, m *Manager, root, version string) receipt {
	t.Helper()
	r, err := m.readReceipt(root)
	if err != nil || r == nil {
		t.Fatalf("read receipt for %s: %v", version, err)
	}
	return *r
}

// TestRecoveryContextInheritsRemainingDeadline pins the recovery
// budget contract: cancellation is shed, the deadline is not.
func TestRecoveryContextInheritsRemainingDeadline(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.operationBudget = 45 * time.Minute

	deadline := time.Now().Add(10 * time.Minute)
	parent, cancelParent := context.WithDeadline(context.Background(), deadline)
	defer cancelParent()
	rctx, cancel := m.recoveryContext(parent)
	defer cancel()
	got, ok := rctx.Deadline()
	if !ok || !got.Equal(deadline) {
		t.Fatalf("child deadline = %v ok=%v, want the parent's remaining deadline %v", got, ok, deadline)
	}

	cancelParent()
	if err := parent.Err(); err == nil {
		t.Fatal("parent cancellation did not take effect")
	}
	select {
	case <-rctx.Done():
		t.Fatal("recovery context inherited the caller's cancellation")
	default:
	}

	bare, cancelBare := m.recoveryContext(context.Background())
	defer cancelBare()
	gotBare, ok := bare.Deadline()
	if !ok || time.Until(gotBare) > m.operationBudget {
		t.Fatalf("deadline-less parent produced %v ok=%v, want the full operation budget", gotBare, ok)
	}
}

// TestRecoveryCompletesUnderCancelledCaller: required recovery does
// not inherit the caller's cancellation — it finishes inside the
// operation allowance.
func TestRecoveryCompletesUnderCancelledCaller(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	prev := receiptFor(t, m, root, "1.2.3")

	stateDir := filepath.Join(m.dataDir, "memory", "hindsight")
	if err := os.MkdirAll(filepath.Join(stateDir, "pg0"), 0o700); err != nil {
		t.Fatalf("seed pg0: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "pg0", "pre.txt"), []byte("old"), 0o600); err != nil {
		t.Fatalf("seed pg0 marker: %v", err)
	}
	if err := snapshotDir(m.pg0Home(), m.pg0BackupDir()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	cand := prev
	cand.Version = "1.3.0"
	if err := m.writeReceipt(cand); err != nil {
		t.Fatalf("write candidate receipt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.pg0Home(), "pre.txt"), []byte("migrated"), 0o600); err != nil {
		t.Fatalf("mutate pg0: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseCandidateStarted,
		PrevReceipt:      prev,
		CandidateVersion: "1.3.0",
		RuntimePath:      root,
		PrevStateExisted: true,
	})

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.reconcilePendingUpdate(cancelled); err != nil {
		t.Fatalf("reconcile under a cancelled caller: %v", err)
	}
	got, _ := m.readReceipt(root)
	if got == nil || got.Version != "1.2.3" {
		t.Fatalf("receipt after reconcile = %+v, want restored 1.2.3", got)
	}
	b, _ := os.ReadFile(filepath.Join(m.pg0Home(), "pre.txt"))
	if string(b) != "old" {
		t.Errorf("pg0 after reconcile = %q, want the pre-update state", b)
	}
	if _, exists := readPending(t, stateDir); exists {
		t.Error("pending record survived a completed recovery")
	}
}

// TestReconcileRefusesLostSnapshot: a snapshot that existed before
// the update is gone and the receipt was not rewritten — rolling back
// would silently keep candidate-mutated state under the previous
// version's name. Recovery must refuse and keep its evidence.
func TestReconcileRefusesLostSnapshot(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	prev := receiptFor(t, m, root, "1.2.3")

	stateDir := filepath.Join(m.dataDir, "memory", "hindsight")
	if err := os.MkdirAll(filepath.Join(stateDir, "pg0"), 0o700); err != nil {
		t.Fatalf("seed pg0: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "pg0", "pre.txt"), []byte("migrated"), 0o600); err != nil {
		t.Fatalf("seed pg0 marker: %v", err)
	}
	cand := prev
	cand.Version = "1.3.0"
	if err := m.writeReceipt(cand); err != nil {
		t.Fatalf("write candidate receipt: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseCandidateStarted,
		PrevReceipt:      prev,
		CandidateVersion: "1.3.0",
		RuntimePath:      root,
		PrevStateExisted: true,
	})

	err := m.reconcilePendingUpdate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "snapshot is missing") {
		t.Fatalf("reconcile error = %v, want the lost-snapshot refusal", err)
	}
	if _, exists := readPending(t, stateDir); !exists {
		t.Error("refusal discarded the recovery record")
	}
	b, _ := os.ReadFile(filepath.Join(m.pg0Home(), "pre.txt"))
	if string(b) != "migrated" {
		t.Errorf("refusal mutated the database state: %q", b)
	}
	got, _ := m.readReceipt(root)
	if got == nil || got.Version != "1.3.0" {
		t.Fatalf("refusal rewrote the receipt: %+v", got)
	}
}

// TestReconcileRestoresOriginallyAbsentState: an update that began
// with no database rolls back to that absence — the candidate-created
// tree must not survive under the previous version's receipt.
func TestReconcileRestoresOriginallyAbsentState(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	// Off mode: on-disk restoration only, validation pending — the
	// record is deliberately retained.
	saveRow(t, m, apitypes.MemoryModeOff, root)
	prev := receiptFor(t, m, root, "1.2.3")

	stateDir := filepath.Join(m.dataDir, "memory", "hindsight")
	if err := os.MkdirAll(filepath.Join(stateDir, "pg0"), 0o700); err != nil {
		t.Fatalf("seed pg0: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "pg0", "candidate.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed candidate state: %v", err)
	}
	cand := prev
	cand.Version = "1.3.0"
	if err := m.writeReceipt(cand); err != nil {
		t.Fatalf("write candidate receipt: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseCandidateStarted,
		PrevReceipt:      prev,
		CandidateVersion: "1.3.0",
		RuntimePath:      root,
		PrevStateExisted: false,
	})

	if err := m.reconcilePendingUpdate(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if _, serr := os.Stat(m.pg0Home()); !os.IsNotExist(serr) {
		t.Errorf("candidate-created database survived an originally-absent rollback (err=%v)", serr)
	}
	got, _ := m.readReceipt(root)
	if got == nil || got.Version != "1.2.3" {
		t.Fatalf("receipt after reconcile = %+v, want restored 1.2.3", got)
	}
	if _, exists := readPending(t, stateDir); !exists {
		t.Error("non-local reconcile dropped the record before validation")
	}
}

// TestReconcileBudgetExpiryRetainsRecord: an exhausted recovery
// allowance leaves the pending record and reports failure — it never
// claims restoration.
func TestReconcileBudgetExpiryRetainsRecord(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.operationBudget = 150 * time.Millisecond
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	// The previous runtime must start but never answer, so recovery
	// runs into its budget instead of validating.
	entry, err := m.readReceipt(root)
	if err != nil || entry == nil {
		t.Fatalf("read receipt: %v", err)
	}
	if err := os.WriteFile(entry.Entrypoint, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatalf("break entrypoint: %v", err)
	}
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	prev := *entry

	stateDir := filepath.Join(m.dataDir, "memory", "hindsight")
	if err := os.MkdirAll(filepath.Join(stateDir, "pg0"), 0o700); err != nil {
		t.Fatalf("seed pg0: %v", err)
	}
	if err := snapshotDir(m.pg0Home(), m.pg0BackupDir()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	cand := prev
	cand.Version = "1.3.0"
	if err := m.writeReceipt(cand); err != nil {
		t.Fatalf("write candidate receipt: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseCandidateStarted,
		PrevReceipt:      prev,
		CandidateVersion: "1.3.0",
		RuntimePath:      root,
		PrevStateExisted: true,
	})

	if err := m.reconcilePendingUpdate(context.Background()); err == nil {
		t.Fatal("budget-expired recovery reported success")
	}
	if _, exists := readPending(t, stateDir); !exists {
		t.Error("budget expiry discarded the recovery record")
	}
}

// TestReconcileRefusesForeignRuntimeRootBeforeCleanup: cleanup joins
// the record's root with a version directory, so a record for another
// root must be refused before any removal — committed included.
func TestReconcileRefusesForeignRuntimeRootBeforeCleanup(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedRuntime(t, m, root, "1.3.0")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	stateDir := m.stateDirPath()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("seed state dir: %v", err)
	}

	foreign := t.TempDir()
	keep := filepath.Join(foreign, "versions", "1.2.3", "keep")
	if err := os.MkdirAll(filepath.Dir(keep), 0o700); err != nil {
		t.Fatalf("seed foreign version dir: %v", err)
	}
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatalf("seed foreign file: %v", err)
	}

	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseCommitted,
		PrevReceipt:      receipt{Version: "1.2.3"},
		CandidateVersion: "1.3.0",
		RuntimePath:      canonical(foreign),
		PrevStateExisted: true,
	})

	err := m.reconcilePendingUpdate(context.Background())
	if err == nil || !IsStateError(err) {
		t.Fatalf("foreign-root record accepted: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("cleanup removed a directory outside the bound root: %v", err)
	}
	if _, exists := readPending(t, stateDir); !exists {
		t.Error("refused record was removed")
	}
}

// TestPendingRecordRefusesPathVersions: a record that names a traversal
// version is actionable debris, never a path join.
func TestPendingRecordRefusesPathVersions(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	stateDir := m.stateDirPath()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("seed state dir: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseCommitted,
		PrevReceipt:      receipt{Version: "../../.."},
		CandidateVersion: "1.3.0",
		RuntimePath:      canonical(t.TempDir()),
		PrevStateExisted: true,
	})

	err := m.reconcilePendingUpdate(context.Background())
	if err == nil || !IsStateError(err) {
		t.Fatalf("path-shaped version accepted: %v", err)
	}
	if _, exists := readPending(t, stateDir); !exists {
		t.Error("refused record was removed")
	}
}

// TestReadReceiptRefusesPathVersion: the receipt version feeds the same
// version-directory join during a committed cleanup.
func TestReadReceiptRefusesPathVersion(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	path := m.receiptFile(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mk dir: %v", err)
	}
	b, err := json.Marshal(receipt{
		Path: canonical(root), Entrypoint: filepath.Join(root, "bin", "hindsight-api"),
		Version: "../..", Recipe: receiptRecipeVersion,
	})
	if err != nil {
		t.Fatalf("marshal receipt: %v", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("write receipt: %v", err)
	}

	if _, err := m.readReceiptRecord(root); err == nil || !strings.Contains(err.Error(), "unrecognized version") {
		t.Fatalf("path-shaped receipt version = %v", err)
	}
}

// TestReconcileCommittedCleanupFailureRetainsRecord: a committed
// update whose cleanup fails keeps its record for the next retry and
// never touches the working runtime's receipt.
func TestReconcileCommittedCleanupFailureRetainsRecord(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedRuntime(t, m, root, "1.3.0")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	stateDir := m.stateDirPath()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("seed state dir: %v", err)
	}
	if err := os.MkdirAll(m.pg0BackupDir(), 0o700); err != nil {
		t.Fatalf("seed backup: %v", err)
	}
	prevDir := filepath.Join(root, "versions", "1.2.3")
	if err := os.MkdirAll(prevDir, 0o700); err != nil {
		t.Fatalf("seed previous version dir: %v", err)
	}
	versionsDir := filepath.Join(root, "versions")
	if err := os.Chmod(versionsDir, 0o500); err != nil {
		t.Fatalf("make versions dir read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(versionsDir, 0o700) })

	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseCommitted,
		PrevReceipt:      receipt{Version: "1.2.3"},
		CandidateVersion: "1.3.0",
		RuntimePath:      root,
		PrevStateExisted: true,
	})

	if err := m.reconcilePendingUpdate(context.Background()); err != nil {
		t.Fatalf("cleanup failure surfaced as a transition error: %v", err)
	}
	if _, exists := readPending(t, stateDir); !exists {
		t.Error("cleanup failure discarded the retry record")
	}
	if _, err := os.Stat(m.pg0BackupDir()); !os.IsNotExist(err) {
		t.Errorf("backup not removed before the failing artifact (err=%v)", err)
	}
	if _, err := os.Stat(prevDir); err != nil {
		t.Errorf("previous version dir vanished: %v", err)
	}

	if err := os.Chmod(versionsDir, 0o700); err != nil {
		t.Fatalf("restore versions dir: %v", err)
	}
	if err := m.reconcilePendingUpdate(context.Background()); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if _, exists := readPending(t, stateDir); exists {
		t.Error("record survived a completed cleanup retry")
	}
	if _, err := os.Stat(prevDir); !os.IsNotExist(err) {
		t.Errorf("previous version dir survived the retry (err=%v)", err)
	}
}
