package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// runtimeProcessRecord identifies the runtime launch ava placed on one
// state directory: process ownership, distinct from the installation
// receipt (which proves ava built the files, not that anything is
// running). It never holds a secret.
type runtimeProcessRecord struct {
	LaunchID  string `json:"launchId"`
	BootID    string `json:"bootId"`
	PID       int    `json:"pid,omitempty"`
	StartTime string `json:"startTime,omitempty"`
	PGID      int    `json:"pgid,omitempty"`
}

const processRecordName = "runtime-process.json"

// leftoverGrace bounds each wait on a reaped leftover's process tree.
// Tests shorten it.
var leftoverGrace = 15 * time.Second

func processRecordFile(stateDir string) string {
	return filepath.Join(stateDir, processRecordName)
}

// writeFileAtomic publishes bytes atomically: a private temp file,
// fsync, rename, then a best-effort directory fsync. A crash never
// observes the file half-written; power-loss durability additionally
// needs the directory fsync, which some platforms (and directory
// handles on Windows) refuse — that miss is not surfaced, because
// refusing it would break publishing where atomicity still holds.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	f, err := os.Open(tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("sync %s: %v / %v", filepath.Base(path), syncErr, closeErr)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("publish %s: %w", filepath.Base(path), err)
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil // the rename already landed; only the dir fsync was missed
	}
	defer func() { _ = dir.Close() }()
	_ = dir.Sync()
	return nil
}

// writeProcessRecord publishes the launch record atomically.
func writeProcessRecord(stateDir string, rec runtimeProcessRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode launch record: %w", err)
	}
	return writeFileAtomic(processRecordFile(stateDir), b, 0o600)
}

// readProcessRecord returns the record and whether one exists. A
// corrupt record is an actionable error, never a silent "nothing".
func readProcessRecord(stateDir string) (runtimeProcessRecord, bool, error) {
	b, err := os.ReadFile(processRecordFile(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return runtimeProcessRecord{}, false, nil
	}
	if err != nil {
		return runtimeProcessRecord{}, true, fmt.Errorf("read launch record: %w", err)
	}
	var rec runtimeProcessRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return runtimeProcessRecord{}, true, launchRefusal(stateDir, "the launch record is corrupt")
	}
	return rec, true, nil
}

func removeProcessRecord(stateDir string) error {
	if err := os.Remove(processRecordFile(stateDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove launch record: %w", err)
	}
	return nil
}

// launchRefusal builds the actionable error for states only a human
// can settle: what to verify, and what to remove once verified.
func launchRefusal(stateDir, why string) error {
	return StateError(fmt.Sprintf(
		"%s — verify no Hindsight processes still use %s, then remove its %s to allow a fresh start",
		why, stateDir, processRecordName))
}

// reconcilePreviousLaunch settles whatever a previous ava (or an
// interrupted launch) left on this state directory. The caller holds
// the runtime lock: a live owner would never release it, so a
// verified leftover is provably orphaned. An incomplete record is
// not permission to spawn again — its specific launch is recovered
// only when ownership can be established.
func (m *Manager) reconcilePreviousLaunch(stateDir string) error {
	// Our own healthy runtime needs no reconciliation, and must never
	// be signalled through this path.
	if m.proc != nil && m.proc.alive() {
		return nil
	}
	rec, exists, err := readProcessRecord(stateDir)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}

	if !launchVerificationSupported() {
		return launchRefusal(stateDir, "this platform cannot verify leftover runtime processes")
	}
	boot := bootIdentity()
	if boot == "" || rec.BootID == "" {
		// Without a boot identity on both sides, "same boot" is
		// unprovable: the PIDs cannot be trusted as this boot's, and
		// the record cannot be dismissed as another boot's.
		return launchRefusal(stateDir, "the kernel boot identity cannot be established")
	}
	if rec.BootID != boot {
		// A different kernel boot: recorded PIDs are meaningless.
		return removeProcessRecord(stateDir)
	}
	if rec.LaunchID == "" {
		// A record that names no launch proves ownership of nothing:
		// the marker comparison would otherwise match every process
		// that carries no marker.
		return launchRefusal(stateDir, "the launch record names no launch id")
	}
	if rec.PID != 0 {
		if st, ok := procStartTime(rec.PID); ok && st != rec.StartTime {
			// The PID now belongs to someone else (reuse): ownership
			// is unprovable and must not be guessed.
			return launchRefusal(stateDir, "the recorded runtime PID no longer matches its start time")
		}
	}

	pids, err := launchMarkerPids(rec.LaunchID)
	if err != nil {
		return launchRefusal(stateDir, "scanning for the previous runtime failed")
	}
	if len(pids) == 0 {
		return removeProcessRecord(stateDir)
	}

	// Verified leftovers: graceful first (the embedded PostgreSQL
	// checkpoints), forced only for what survives.
	termLeftovers(pids)
	if !waitPidsGone(pids, rec.LaunchID, leftoverGrace) {
		// Re-verify before forcing: a pid freed by the graceful phase
		// may already name someone else's process.
		if pids, err = launchMarkerPids(rec.LaunchID); err != nil {
			return launchRefusal(stateDir, "scanning for the previous runtime failed")
		}
		killLeftovers(pids)
	}
	if !waitPidsGone(pids, rec.LaunchID, leftoverGrace) {
		return launchRefusal(stateDir, "the previous local runtime did not stop")
	}
	// A leader can fork after the scan that built the TERM list, and its
	// exit leaves that child behind. Only a fresh, empty scan proves the
	// tree is gone: sweep whatever a dying member spawned, within one
	// more grace.
	reaped := pids
	deadline := time.Now().Add(leftoverGrace)
	for {
		if pids, err = launchMarkerPids(rec.LaunchID); err != nil {
			return launchRefusal(stateDir, "scanning for the previous runtime failed")
		}
		if len(pids) == 0 {
			break
		}
		if time.Now().After(deadline) {
			return launchRefusal(stateDir, "the previous local runtime did not stop")
		}
		reaped = append(reaped, pids...)
		killLeftovers(pids)
		waitPidsGone(pids, rec.LaunchID, min(time.Until(deadline), leftoverGrace))
	}
	m.log.Warn().Ints("pids", reaped).Str("stateDir", stateDir).
		Msg("memory: reaped an orphaned local runtime from a previous ava launch")
	return removeProcessRecord(stateDir)
}
