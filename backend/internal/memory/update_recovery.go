package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/radch-ai/ava/backend/apitypes"
)

// pendingUpdateRecord is the durable progress marker of an explicit
// update. Every phase is recorded only after the filesystem fact it
// names, so an interruption at any point is recognizable and
// resumable. It holds no credentials and no database contents.
type pendingUpdateRecord struct {
	Phase            string  `json:"phase"`
	PrevReceipt      receipt `json:"prevReceipt"`
	CandidateVersion string  `json:"candidateVersion"`
	RuntimePath      string  `json:"runtimePath"`
	// PrevStateExisted distinguishes an update that began with no
	// database at all (rollback restores that absence) from one whose
	// snapshot has gone missing (rollback must refuse).
	PrevStateExisted bool `json:"prevStateExisted"`
}

const (
	phaseSnapshotComplete = "snapshotComplete"
	phaseCandidateStarted = "candidateStarted"
	phaseRestoring        = "restoring"
	phaseCommitted        = "committed"
	pendingUpdateName     = "pending-update.json"
)

func (m *Manager) pendingUpdateFile() string {
	if m.dataDir == "" {
		return ""
	}
	return filepath.Join(m.dataDir, "memory", "hindsight", pendingUpdateName)
}

func (m *Manager) writePendingUpdate(rec pendingUpdateRecord) error {
	path := m.pendingUpdateFile()
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("prepare pending update dir: %w", err)
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode pending update: %w", err)
	}
	return writeFileAtomic(path, b, 0o600)
}

// readPendingUpdate returns the record and whether one exists. A
// corrupt record is an actionable error, never a silent "nothing".
func (m *Manager) readPendingUpdate() (pendingUpdateRecord, bool, error) {
	path := m.pendingUpdateFile()
	if path == "" {
		return pendingUpdateRecord{}, false, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return pendingUpdateRecord{}, false, nil
	}
	if err != nil {
		return pendingUpdateRecord{}, true, fmt.Errorf("read pending update: %w", err)
	}
	var rec pendingUpdateRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return pendingUpdateRecord{}, true, pendingRefusal("the pending-update record is corrupt")
	}
	if !isDottedVersion(rec.CandidateVersion) ||
		(rec.PrevReceipt.Version != "" && !isDottedVersion(rec.PrevReceipt.Version)) {
		return pendingUpdateRecord{}, true, pendingRefusal("the pending-update record names an unrecognized version")
	}
	return rec, true, nil
}

func (m *Manager) removePendingUpdate() error {
	path := m.pendingUpdateFile()
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove pending update: %w", err)
	}
	return nil
}

func pendingRefusal(why string) error {
	return StateError(fmt.Sprintf(
		"%s — resolve the interrupted update under the memory state directory (verify the runtime's version and data, then remove %s)",
		why, pendingUpdateName))
}

func (m *Manager) pg0DoomedDir() string {
	return filepath.Join(m.dataDir, "memory", "hindsight", "pg0-doomed")
}

// rollbackToPrevious restores the recorded previous runtime receipt
// and its matching database state, then validates only the previous
// runtime — the failed candidate is never restarted. The caller holds
// m.mu and the state-directory lock; the pending record and the usable
// restored data stay in place until this succeeds.
func (m *Manager) rollbackToPrevious(ctx context.Context, st state, rec pendingUpdateRecord) error {
	// Shared database state must not be touched while processes live.
	p := m.proc
	m.proc = nil
	if p != nil {
		if err := stopProcess(p, context.Background()); err != nil {
			m.proc = p
			return fmt.Errorf("the running runtime did not stop: %w", err)
		}
	}
	// "Stopped" must cover leftovers this ava did not spawn in this
	// lifetime: settle them before the shared database is touched.
	if err := m.reconcilePreviousLaunch(m.stateDirPath()); err != nil {
		return fmt.Errorf("the previous launch could not be settled: %w", err)
	}
	if err := m.writeReceipt(rec.PrevReceipt); err != nil {
		return fmt.Errorf("restore the previous receipt: %w", err)
	}
	if !rec.PrevStateExisted {
		// The update began with no database at all: restoring means
		// restoring that absence, not keeping whatever the candidate
		// created under the previous version's name.
		if err := os.RemoveAll(m.pg0Home()); err != nil {
			return fmt.Errorf("restore the empty database state: %w", err)
		}
	} else if err := restoreDir(m.pg0Home(), m.pg0BackupDir(), m.pg0DoomedDir()); err != nil {
		return fmt.Errorf("restore the previous database state: %w", err)
	}
	if st.mode != apitypes.MemoryModeLocal {
		// Off/External: on-disk restoration is all that is safe to do
		// without starting a runtime; validation stays pending with
		// the record retained.
		return nil
	}
	p2, base, err := m.prepareLocalInner(ctx, st, false)
	if err == nil {
		_, err = m.probe(ctx, base, p2.token)
	}
	if err != nil {
		m.stopLocked(context.Background())
		return fmt.Errorf("the previous runtime did not validate: %w", err)
	}
	return nil
}

// reconcilePendingUpdate settles an interrupted update before normal
// operation continues. The caller holds m.mu. A committed update gets
// its cleanup retried; anything uncommitted is rolled back to the
// recorded previous runtime. Failure retains every recovery artifact
// and returns an actionable error — never a guessed cleanup.
func (m *Manager) reconcilePendingUpdate(ctx context.Context) error {
	rec, exists, err := m.readPendingUpdate()
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}

	// Recovery must not inherit a caller that already disconnected,
	// but it stays inside the original allowance: the remaining
	// deadline carries over, never resets.
	rctx, cancelRecovery := m.recoveryContext(ctx)
	defer cancelRecovery()

	// Whatever the phase, the record is honoured only for the runtime
	// root it names: cleanup joins that root with a version directory,
	// so an unbound record must never reach it.
	st, err := m.load(rctx)
	if err != nil {
		return fmt.Errorf("read memory configuration: %w", err)
	}
	root := canonical(st.runtimePath)
	if root == "" {
		root = canonical(m.DefaultRuntimePath())
	}
	if root != rec.RuntimePath {
		return pendingRefusal("the pending update belongs to a different runtime root")
	}

	if rec.Phase == phaseCommitted {
		// The commit decision is durable: cleanup only, never a
		// rollback of a working runtime. A failed cleanup keeps the
		// record for the next transition instead of claiming success.
		if cerr := m.cleanupCommitted(rec); cerr != nil {
			m.log.Warn().Str("error", cerr.Error()).
				Msg("memory: committed update cleanup left debris; will retry at the next start")
		}
		return nil
	}

	if err := m.checkSnapshotIntact(rec); err != nil {
		return err
	}
	if err := m.rollbackToPrevious(rctx, st, rec); err != nil {
		m.log.Error().Str("error", scrubSecrets(err.Error())).
			Msg("memory: interrupted update could not be restored")
		return pendingRefusal("the previous runtime could not be restored: " + clip(err.Error(), 200))
	}
	if st.mode != apitypes.MemoryModeLocal {
		// Restored on disk; validation happens at the next local start.
		m.log.Warn().Msg("memory: interrupted update restored on disk; validation pending a local start")
		return nil
	}
	_ = os.RemoveAll(m.pg0DoomedDir())
	if err := m.removePendingUpdate(); err != nil {
		return err
	}
	m.log.Warn().Msg("memory: recovered an interrupted update back to the previous runtime")
	return nil
}

// cleanupCommitted removes a committed update's recovery debris. It
// reports failure so the caller can keep the record and retry at the
// next transition — a working runtime is never rolled back for it.
func (m *Manager) cleanupCommitted(rec pendingUpdateRecord) error {
	var cleanupErr error
	for _, dir := range []string{m.pg0BackupDir(), m.pg0DoomedDir()} {
		if err := os.RemoveAll(dir); err != nil && cleanupErr == nil {
			cleanupErr = err
		}
	}
	if rec.PrevReceipt.Version != "" && rec.PrevReceipt.Version != rec.CandidateVersion {
		if err := os.RemoveAll(filepath.Join(rec.RuntimePath, "versions", rec.PrevReceipt.Version)); err != nil && cleanupErr == nil {
			cleanupErr = err
		}
	}
	if cleanupErr != nil {
		return cleanupErr
	}
	return m.removePendingUpdate()
}

// checkSnapshotIntact refuses the one state no recovery can settle: a
// snapshot that existed before the update is gone while the receipt
// was not yet rewritten — rolling back would silently keep the
// candidate-mutated database under the previous version's name. An
// already-rewritten receipt marks a restore that consumed its backup.
func (m *Manager) checkSnapshotIntact(rec pendingUpdateRecord) error {
	if !rec.PrevStateExisted {
		return nil
	}
	current, err := m.readReceiptRecord(rec.RuntimePath)
	if err != nil {
		return err
	}
	if current != nil && *current == rec.PrevReceipt {
		return nil
	}
	if _, serr := os.Stat(m.pg0BackupDir()); serr == nil {
		return nil
	} else if !errors.Is(serr, os.ErrNotExist) {
		return serr
	}
	return pendingRefusal("the pre-update database snapshot is missing")
}
