package memory

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
)

// stateError marks a refusal the caller can act on — an invalid draft,
// an expected runtime or path refusal, a recovery state only a human
// can settle — so it reaches them as 400 text rather than an internal
// 500. Unclassified failures stay internal.
type stateError struct{ error }

// StateError builds one such refusal; IsStateError recognizes it.
func StateError(msg string) error { return stateError{errors.New(msg)} }

// IsStateError reports whether err is such a refusal.
func IsStateError(err error) bool {
	var se stateError
	return errors.As(err, &se)
}

// CheckUpdates compares the SAVED ava-provisioned installation with
// this build's approved release set. It never downloads, stops, or
// touches a user-managed runtime.
func (m *Manager) CheckUpdates(ctx context.Context) (apitypes.MemoryUpdateCheckResponse, error) {
	if !m.localSupported {
		return apitypes.MemoryUpdateCheckResponse{}, errLocalUnsupported
	}
	// Deliberately not under the transition lock: this is a read of the
	// saved row plus the receipt file, both atomically published, and a
	// mere check must not queue behind an install or a slow runtime
	// startup.
	_, r, err := m.ownedInstallation(ctx)
	if err != nil {
		return apitypes.MemoryUpdateCheckResponse{}, err
	}
	latest := latestSupportedVersion()
	if !versionLess(r.Version, latest) {
		return apitypes.MemoryUpdateCheckResponse{
			CurrentVersion: r.Version,
			LatestVersion:  latest,
			Message:        fmt.Sprintf("Up to date (%s).", r.Version),
		}, nil
	}
	return apitypes.MemoryUpdateCheckResponse{
		UpdateAvailable: true,
		CurrentVersion:  r.Version,
		LatestVersion:   latest,
		ReleaseURL:      hindsightReleaseURL(latest),
	}, nil
}

// ApplyUpdate installs the approved newer release into the same owned
// root, repoints the receipt only after the new runtime answers, and
// restores the previous version on failure — durably enough that a
// crash at any point is reconciled at the next local start. A
// user-managed runtime is refused before any work starts.
func (m *Manager) ApplyUpdate(ctx context.Context) (apitypes.MemoryUpdateResponse, error) {
	// The budget covers the serialization wait too.
	ctx, cancel := m.operationContext(ctx)
	defer cancel()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return apitypes.MemoryUpdateResponse{}, fmt.Errorf("operation cancelled: %w", err)
	}
	if !m.localSupported {
		return apitypes.MemoryUpdateResponse{}, errLocalUnsupported
	}
	// The state directory is held across reconciliation, the snapshot,
	// and the replacement start: ownership must not drop in between.
	if err := m.acquireStateLock(); err != nil {
		return apitypes.MemoryUpdateResponse{}, err
	}
	defer m.finishTransition()
	if err := m.reconcilePendingUpdate(ctx); err != nil {
		return apitypes.MemoryUpdateResponse{Result: apitypes.MemoryTestResult{OK: false, Message: clip(scrubSecrets(err.Error()), 300)}}, nil
	}

	st, prev, err := m.ownedInstallation(ctx)
	if err != nil {
		return apitypes.MemoryUpdateResponse{}, err
	}
	latest := latestSupportedVersion()
	if !versionLess(prev.Version, latest) {
		return apitypes.MemoryUpdateResponse{
			Result:  apitypes.MemoryTestResult{OK: true, Message: "Already up to date (" + prev.Version + ")."},
			Version: prev.Version,
		}, nil
	}
	root := canonical(st.runtimePath)

	// The package work is deadline-bounded like any install.
	instCtx, cancelInstall := context.WithTimeout(ctx, InstallBudget)
	defer cancelInstall()
	inst := &installer{root: root, http: &http.Client{Timeout: 15 * time.Minute}, run: m.run, log: m.log}
	next, err := inst.install(instCtx, latest)
	if err != nil {
		return apitypes.MemoryUpdateResponse{
			Result: apitypes.MemoryTestResult{OK: false, Message: clipMiddle(scrubSecrets(err.Error()), 240, 160)},
		}, nil
	}

	// Stop the old runtime — confirmed, because shared database state
	// is next — then keep a consistent pre-update copy: a Hindsight
	// update may run its own database migrations, so a binary-only
	// rollback is not enough.
	oldProc := m.proc
	m.proc = nil
	if oldProc != nil {
		if err := stopProcess(oldProc, context.Background()); err != nil {
			m.proc = oldProc
			return apitypes.MemoryUpdateResponse{
				Result:  apitypes.MemoryTestResult{OK: false, Message: "Update refused: " + clip(scrubSecrets(err.Error()), 240)},
				Version: prev.Version,
			}, nil
		}
	}
	// The tracked child is not the only possible process: a leftover
	// from a previous ava launch is settled before the database is
	// snapshotted, not merely before the replacement starts.
	if err := m.reconcilePreviousLaunch(m.stateDirPath()); err != nil {
		m.restoreSaved(ctx, st)
		return apitypes.MemoryUpdateResponse{
			Result:  apitypes.MemoryTestResult{OK: false, Message: "Update refused: " + clip(scrubSecrets(err.Error()), 240)},
			Version: prev.Version,
		}, nil
	}
	prevExisted := false
	if _, serr := os.Stat(m.pg0Home()); serr == nil {
		prevExisted = true
	} else if !errors.Is(serr, os.ErrNotExist) {
		m.restoreSaved(ctx, st)
		return apitypes.MemoryUpdateResponse{
			Result:  apitypes.MemoryTestResult{OK: false, Message: "Update could not inspect local state: " + clip(scrubSecrets(serr.Error()), 240)},
			Version: prev.Version,
		}, nil
	}
	backup := m.pg0BackupDir()
	if err := m.snapshotState(m.pg0Home(), backup); err != nil {
		// Nothing has been mutated yet: a partial copy is debris.
		_ = os.RemoveAll(backup)
		m.restoreSaved(ctx, st)
		return apitypes.MemoryUpdateResponse{
			Result:  apitypes.MemoryTestResult{OK: false, Message: "Update could not preserve local state: " + clip(scrubSecrets(err.Error()), 300)},
			Version: prev.Version,
		}, nil
	}
	rec := pendingUpdateRecord{
		Phase:            phaseSnapshotComplete,
		PrevReceipt:      *prev,
		CandidateVersion: latest,
		RuntimePath:      root,
		PrevStateExisted: prevExisted,
	}
	if err := m.writePending(rec); err != nil {
		// The candidate never started: the fresh copy is debris, and no
		// record will ever dispose of it.
		_ = os.RemoveAll(backup)
		m.restoreSaved(ctx, st)
		return apitypes.MemoryUpdateResponse{
			Result:  apitypes.MemoryTestResult{OK: false, Message: "Update could not record its progress: " + clip(scrubSecrets(err.Error()), 240)},
			Version: prev.Version,
		}, nil
	}

	failRestorePending := func(why string) apitypes.MemoryUpdateResponse {
		return apitypes.MemoryUpdateResponse{
			Result:  apitypes.MemoryTestResult{OK: false, Message: why},
			Version: prev.Version,
		}
	}
	rollback := func(headline string) apitypes.MemoryUpdateResponse {
		rec.Phase = phaseRestoring
		_ = m.writePending(rec) // a failed publish leaves the earlier phase: equally recoverable
		// Recovery sheds the caller's cancellation but not the
		// operation allowance: the remaining deadline carries over.
		rctx, cancelRecovery := m.recoveryContext(ctx)
		defer cancelRecovery()
		if rerr := m.rollbackToPrevious(rctx, st, rec); rerr != nil {
			m.log.Error().Str("error", scrubSecrets(rerr.Error())).
				Msg("memory: restoring the previous runtime failed")
			return failRestorePending(headline + " — restoring " + prev.Version + " failed and recovery is pending: " + clip(scrubSecrets(rerr.Error()), 200))
		}
		cleanupErr := os.RemoveAll(backup)
		if derr := os.RemoveAll(m.pg0DoomedDir()); derr != nil && cleanupErr == nil {
			cleanupErr = derr
		}
		if cleanupErr != nil {
			// The record stays: the next start retries the cleanup.
			m.log.Warn().Str("error", cleanupErr.Error()).
				Msg("memory: post-rollback cleanup left debris; will retry at the next start")
			return failRestorePending(headline + " — restored " + prev.Version + " and reconnected, but cleanup is pending: " + clip(scrubSecrets(cleanupErr.Error()), 160))
		}
		if rerr := m.removePendingUpdate(); rerr != nil {
			return failRestorePending(headline + " — restored " + prev.Version + ", but the recovery record remains: " + clip(scrubSecrets(rerr.Error()), 160))
		}
		return apitypes.MemoryUpdateResponse{
			Result:  apitypes.MemoryTestResult{OK: false, Message: headline + " — restored " + prev.Version + " and reconnected."},
			Version: prev.Version,
		}
	}

	if err := m.writeReceipt(next); err != nil {
		return rollback("Update could not be recorded: " + clip(scrubSecrets(err.Error()), 200)), nil
	}
	rec.Phase = phaseCandidateStarted
	if err := m.writePending(rec); err != nil {
		return rollback("Update progress could not be recorded: " + clip(scrubSecrets(err.Error()), 200)), nil
	}

	p, base, err := m.prepareLocalInner(ctx, st, false)
	if err == nil {
		_, err = m.probe(ctx, base, p.token)
	}
	if err != nil {
		// The full diagnostics (Python tracebacks included) go to the
		// log; the response carries only bounded, scrubbed text.
		m.log.Error().Str("error", scrubSecrets(err.Error())).
			Msg("memory: update candidate failed")
		return rollback("Update to " + latest + " failed: " + clipMiddle(scrubSecrets(err.Error()), 180, 120)), nil
	}

	// Committed: the new runtime answered. From here a crash means
	// cleanup, never rollback.
	rec.Phase = phaseCommitted
	if err := m.writePending(rec); err != nil {
		// Not durably committed is not committed: without the marker a
		// later crash would read "candidateStarted" over a deleted
		// backup and refuse to start.
		return rollback("Update could not record its commit: " + clip(scrubSecrets(err.Error()), 200)), nil
	}
	if cleanupErr := m.cleanupCommitted(rec); cleanupErr != nil {
		// The committed marker stays: the next start retries cleanup.
		m.log.Warn().Str("error", cleanupErr.Error()).
			Msg("memory: post-update cleanup left debris; will retry at next start")
		return apitypes.MemoryUpdateResponse{
			Result:  apitypes.MemoryTestResult{OK: true, Message: "Updated to Hindsight " + latest + " and connected — cleanup will finish on the next start."},
			Version: latest,
		}, nil
	}
	return apitypes.MemoryUpdateResponse{
		Result:  apitypes.MemoryTestResult{OK: true, Message: "Updated to Hindsight " + latest + " and connected."},
		Version: latest,
	}, nil
}

func (m *Manager) pg0Home() string {
	return filepath.Join(m.dataDir, "memory", "hindsight", "pg0")
}

func (m *Manager) pg0BackupDir() string {
	return filepath.Join(m.dataDir, "memory", "hindsight", "pg0-backup")
}

// snapshotDir copies a runtime state tree to a fresh directory. A
// missing source is a fresh install with nothing to preserve.
func snapshotDir(src, dst string) error {
	if src == "" || dst == "" {
		return errors.New("local runtime state directory is not configured")
	}
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	return copyTree(src, dst)
}

// restoreDir replaces a state tree with its snapshot using same-
// filesystem renames, so the live tree is never deleted-and-copied.
// Every interruption between the renames is resumable: a leftover
// doomed tree marks a move that already happened. A missing snapshot
// means there was no state to restore.
func restoreDir(src, backup, doomed string) error {
	if _, err := os.Stat(backup); errors.Is(err, os.ErrNotExist) {
		// Nothing to restore; drop a stale doomed tree if one remains.
		if _, derr := os.Stat(doomed); derr == nil {
			return os.RemoveAll(doomed)
		}
		return nil
	} else if err != nil {
		return err
	}
	if err := os.RemoveAll(doomed); err != nil {
		return err
	}
	if _, err := os.Stat(src); err == nil {
		if err := os.Rename(src, doomed); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(backup, src); err != nil {
		return err
	}
	return os.RemoveAll(doomed)
}

// copyTree copies a state tree preserving permission bits and symbolic
// links. os.CopyFS would widen both (0644/0755, links followed), and an
// embedded PostgreSQL refuses a data directory that lost 0700 — the
// restore would then never come back up.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		switch {
		case mode.IsDir():
			return os.MkdirAll(target, mode.Perm())
		case mode&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case mode.IsRegular():
			in, err := os.Open(path)
			if err != nil {
				return err
			}
			defer func() { _ = in.Close() }()
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, in); err != nil {
				_ = out.Close()
				return err
			}
			return out.Close()
		default:
			// Sockets and FIFOs are runtime handles, not state.
			return nil
		}
	})
}

// ownedInstallation is the read-only gate both update operations share:
// a saved local mode with a valid ava receipt at its path.
func (m *Manager) ownedInstallation(ctx context.Context) (state, *receipt, error) {
	st, err := m.load(ctx)
	if err != nil {
		return state{}, nil, err
	}
	if st.mode != apitypes.MemoryModeLocal {
		return state{}, nil, StateError("memory is not configured as a local runtime")
	}
	root := canonical(st.runtimePath)
	if root == "" {
		root = canonical(m.DefaultRuntimePath())
	}
	r, err := m.readReceipt(root)
	if err != nil {
		return state{}, nil, err
	}
	if r == nil {
		return state{}, nil, StateError("this runtime was not installed by ava — updates are not offered")
	}
	st.runtimePath = root
	return st, r, nil
}

// isDottedVersion accepts the release-version shape a receipt or a
// pending-update record may name. Path separators and traversal can
// never appear in a join that consumes it.
func isDottedVersion(v string) bool {
	return dottedVersion.MatchString(v)
}

var dottedVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// versionLess compares dotted numeric versions. Prerelease suffixes are
// not part of the approved set, so only the leading numbers matter.
func versionLess(a, b string) bool {
	as := strings.Split(strings.TrimPrefix(a, "v"), ".")
	bs := strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		var av, bv int
		if i < len(as) {
			av, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			bv, _ = strconv.Atoi(bs[i])
		}
		if av != bv {
			return av < bv
		}
	}
	return false
}

// hindsightReleaseURL is the official release page for a Hindsight
// version — the only release link an update offer ever carries. It is
// derived from the code-owned approved target and host, never from
// registry metadata or any user-supplied HTML.
func hindsightReleaseURL(version string) string {
	return "https://github.com/vectorize-io/hindsight/releases/tag/v" + version
}
