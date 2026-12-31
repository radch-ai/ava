//go:build linux

package memory

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
)

// spawnLeftover starts a real process carrying one launch marker, in
// its own process group like the supervised runtime.
func spawnLeftover(t *testing.T, launchID, pg0Home, command string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sh", "-c", command)
	cmd.Env = []string{
		"AVA_MEMORY_LAUNCH_ID=" + launchID,
		"PG0_HOME=" + pg0Home,
	}
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn leftover: %v", err)
	}
	// Reap continuously: a killed leftover must not linger as a
	// zombie owned by the test process.
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	return cmd
}

func recordFor(t *testing.T, cmd *exec.Cmd, launchID string) runtimeProcessRecord {
	t.Helper()
	start, ok := procStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatalf("read starttime for %d", cmd.Process.Pid)
	}
	return runtimeProcessRecord{
		LaunchID:  launchID,
		BootID:    bootIdentity(),
		PID:       cmd.Process.Pid,
		StartTime: start,
		PGID:      cmd.Process.Pid,
	}
}

func alive(pid int) bool {
	return pidAlive(pid)
}

func waitNotAlive(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !alive(pid) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return !alive(pid)
}

func TestReconcileStopsVerifiedLeftoverAndClearsRecord(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	stateDir := t.TempDir()
	pg0 := filepath.Join(stateDir, "pg0")
	recFile := filepath.Join(stateDir, "runtime-process.json")

	cmd := spawnLeftover(t, "launch-one", pg0, "exec sleep 300")
	rec := recordFor(t, cmd, "launch-one")
	if b, err := json.Marshal(rec); err != nil {
		t.Fatalf("marshal record: %v", err)
	} else if err := os.WriteFile(recFile, b, 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}

	if err := m.reconcilePreviousLaunch(stateDir); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !waitNotAlive(cmd.Process.Pid, 5*time.Second) {
		t.Fatal("verified leftover survived reconcile")
	}
	if _, err := os.Stat(recFile); !os.IsNotExist(err) {
		t.Errorf("record survived a confirmed cleanup (err=%v)", err)
	}
}

func TestReconcileKillsLeaderAndDescendants(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	stateDir := t.TempDir()

	cmd := spawnLeftover(t, "launch-two", filepath.Join(stateDir, "pg0"), "sleep 300 & exec sleep 300")
	// The background child must exist before reconcile scans for markers:
	// under load its fork can land after the one scan settle builds its
	// signal list from.
	deadline := time.Now().Add(5 * time.Second)
	for len(launchMarkerPidsForTest(t, "launch-two")) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("background child never appeared in the marker scan")
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec := recordFor(t, cmd, "launch-two")
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(stateDir, "runtime-process.json"), b, 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}

	if err := m.reconcilePreviousLaunch(stateDir); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !waitNotAlive(cmd.Process.Pid, 5*time.Second) {
		t.Fatal("group leader survived reconcile")
	}
	// The whole group must be gone: pgrep by marker finds any survivor.
	for _, pid := range launchMarkerPidsForTest(t, "launch-two") {
		t.Errorf("descendant %d survived the group cleanup", pid)
	}
}

func TestReconcilePreservesForeignMarkers(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	stateDir := t.TempDir()

	foreign := spawnLeftover(t, "other-launch", filepath.Join(t.TempDir(), "pg0"), "exec sleep 300")
	// A record whose own launch has no live members: only the intent
	// remains, nothing to stop, and the foreign process is untouched.
	rec := runtimeProcessRecord{LaunchID: "launch-three", BootID: bootIdentity()}
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(stateDir, "runtime-process.json"), b, 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}

	if err := m.reconcilePreviousLaunch(stateDir); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !alive(foreign.Process.Pid) {
		t.Fatal("reconcile killed a process it does not own")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "runtime-process.json")); !os.IsNotExist(err) {
		t.Errorf("completed record not cleared (err=%v)", err)
	}
}

func TestReconcilePIDReuseIsUnverified(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	stateDir := t.TempDir()
	recFile := filepath.Join(stateDir, "runtime-process.json")

	// A live, unrelated process whose PID the stale record names, with
	// a mismatched start time: PID reuse. It must survive and the
	// record must stay for manual resolution.
	stranger := spawnLeftover(t, "", filepath.Join(t.TempDir(), "pg0"), "exec sleep 300")
	rec := runtimeProcessRecord{
		LaunchID:  "launch-four",
		BootID:    bootIdentity(),
		PID:       stranger.Process.Pid,
		StartTime: "1", // never matches a real starttime
	}
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(recFile, b, 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}

	err := m.reconcilePreviousLaunch(stateDir)
	if err == nil {
		t.Fatal("PID-reuse reconcile succeeded")
	}
	if !IsStateError(err) {
		t.Errorf("unverifiable ownership reported as internal: %v", err)
	}
	if !alive(stranger.Process.Pid) {
		t.Fatal("reconcile killed an unverified PID")
	}
	if _, err := os.Stat(recFile); err != nil {
		t.Errorf("unresolved record was removed: %v", err)
	}
}

func TestReconcileCorruptRecordRefuses(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	stateDir := t.TempDir()
	// An unrelated live process proves no signal is sent on refusal.
	stranger := spawnLeftover(t, "", filepath.Join(t.TempDir(), "pg0"), "exec sleep 300")
	if err := os.WriteFile(filepath.Join(stateDir, "runtime-process.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}

	err := m.reconcilePreviousLaunch(stateDir)
	if err == nil || !IsStateError(err) {
		t.Fatalf("corrupt record accepted: %v", err)
	}
	if !alive(stranger.Process.Pid) {
		t.Fatal("refusal signalled a process")
	}
}

func TestReconcileStaleBootRecordCleared(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	stateDir := t.TempDir()
	recFile := filepath.Join(stateDir, "runtime-process.json")
	rec := runtimeProcessRecord{LaunchID: "launch-old", BootID: "an-older-boot", PID: 99999}
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(recFile, b, 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}

	if err := m.reconcilePreviousLaunch(stateDir); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if _, err := os.Stat(recFile); !os.IsNotExist(err) {
		t.Errorf("record from another boot survived (err=%v)", err)
	}
}

func TestStartLocalPublishesAndClearsLaunchRecord(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	script := hindsightHelperScript(t)

	p, err := m.startLocal(context.Background(), runtimeSpec{
		entrypoint:    script,
		modelURL:      "https://llm.example/v1",
		modelID:       "glm-4.7",
		modelKey:      "sk-runtime-test",
		modelProtocol: apitypes.ProviderProtocolOpenAIResponses,
	})
	if err != nil {
		t.Fatalf("start local runtime: %v", err)
	}
	recFile := filepath.Join(m.dataDir, "memory", "hindsight", "runtime-process.json")
	b, err := os.ReadFile(recFile)
	if err != nil {
		t.Fatalf("read launch record: %v", err)
	}
	var rec runtimeProcessRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("decode launch record: %v", err)
	}
	if rec.PID != p.cmd.Process.Pid || rec.LaunchID == "" || rec.BootID == "" {
		t.Errorf("launch record = %+v", rec)
	}
	if !pidHasLaunchMarker(rec.PID, rec.LaunchID) {
		t.Error("running child does not carry the launch marker")
	}

	if err := stopProcess(p, context.Background()); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if _, err := os.Stat(recFile); !os.IsNotExist(err) {
		t.Errorf("launch record survived a confirmed stop (err=%v)", err)
	}
}

// launchMarkerPidsForTest exposes the marker scan for descendant
// assertions in this file only.
func launchMarkerPidsForTest(t *testing.T, launchID string) []int {
	t.Helper()
	pids, err := launchMarkerPids(launchID)
	if err != nil {
		t.Fatalf("scan markers: %v", err)
	}
	return pids
}

// TestReconcileEmptyLaunchIDRefuses: a record that names no launch
// must never match the processes that carry no marker.
func TestReconcileEmptyLaunchIDRefuses(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	stateDir := t.TempDir()
	recFile := filepath.Join(stateDir, "runtime-process.json")

	unmarked := spawnLeftover(t, "", filepath.Join(stateDir, "pg0"), "exec sleep 300")
	rec := runtimeProcessRecord{LaunchID: "", BootID: bootIdentity()}
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(recFile, b, 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}

	err := m.reconcilePreviousLaunch(stateDir)
	if err == nil || !IsStateError(err) {
		t.Fatalf("empty launch id accepted: %v", err)
	}
	if !alive(unmarked.Process.Pid) {
		t.Fatal("reconcile signalled a process without this launch's marker")
	}
	if _, err := os.Stat(recFile); err != nil {
		t.Errorf("unresolved record was removed: %v", err)
	}
}

// TestReconcileEmptyBootIDRefuses: "same boot" is unprovable when the
// record names no boot, so the record must not be dismissed as stale.
func TestReconcileEmptyBootIDRefuses(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	stateDir := t.TempDir()
	recFile := filepath.Join(stateDir, "runtime-process.json")

	leftover := spawnLeftover(t, "launch-noboot", filepath.Join(stateDir, "pg0"), "exec sleep 300")
	rec := runtimeProcessRecord{LaunchID: "launch-noboot", BootID: ""}
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(recFile, b, 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}

	err := m.reconcilePreviousLaunch(stateDir)
	if err == nil || !IsStateError(err) {
		t.Fatalf("record without a boot id accepted: %v", err)
	}
	if !alive(leftover.Process.Pid) {
		t.Fatal("unprovable record caused a signal")
	}
	if _, err := os.Stat(recFile); err != nil {
		t.Errorf("unresolved record was removed: %v", err)
	}
}

// TestReconcileForcesOnlyStillMarkedProcesses: the forced phase must
// re-scan instead of signalling pids from before the graceful wait.
func TestReconcileForcesOnlyStillMarkedProcesses(t *testing.T) {
	prev := settleTermWait
	settleTermWait = 200 * time.Millisecond
	t.Cleanup(func() { settleTermWait = prev })

	m, _ := newTestManager(t, t.TempDir())
	stateDir := t.TempDir()
	recFile := filepath.Join(stateDir, "runtime-process.json")

	// The leader ignores TERM, so the graceful phase times out and the
	// forced phase must clean it up.
	cmd := spawnLeftover(t, "launch-stubborn", filepath.Join(stateDir, "pg0"),
		`trap "" TERM; while :; do sleep 1; done`)
	rec := recordFor(t, cmd, "launch-stubborn")
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(recFile, b, 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}

	if err := m.reconcilePreviousLaunch(stateDir); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !waitNotAlive(cmd.Process.Pid, 5*time.Second) {
		t.Fatal("stubborn leftover survived the forced phase")
	}
	if _, err := os.Stat(recFile); !os.IsNotExist(err) {
		t.Errorf("record survived a confirmed cleanup (err=%v)", err)
	}
	for _, pid := range launchMarkerPidsForTest(t, "launch-stubborn") {
		t.Errorf("descendant %d survived the forced phase", pid)
	}
}

// TestUnconfirmedStopRetainsLaunchRecord: an unprovable stop must keep
// the launch record for reconciliation instead of claiming cleanup.
func TestUnconfirmedStopRetainsLaunchRecord(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	script := hindsightHelperScript(t)
	p, err := m.startLocal(context.Background(), runtimeSpec{
		entrypoint:    script,
		modelURL:      "https://llm.example/v1",
		modelID:       "glm-4.7",
		modelKey:      "sk-runtime-test",
		modelProtocol: apitypes.ProviderProtocolOpenAIResponses,
	})
	if err != nil {
		t.Fatalf("start local runtime: %v", err)
	}
	recFile := filepath.Join(m.stateDirPath(), "runtime-process.json")

	// Simulate PID reuse: the recorded start time no longer matches.
	p.startTime = "1"
	err = stopProcess(p, context.Background())
	if err == nil || !strings.Contains(err.Error(), "recycled") {
		t.Fatalf("unprovable stop = %v, want the recycle refusal", err)
	}
	if _, err := os.Stat(recFile); err != nil {
		t.Errorf("unconfirmed stop removed the launch record: %v", err)
	}

	// Restore the real identity and stop for cleanup.
	if st, ok := procStartTime(p.cmd.Process.Pid); ok {
		p.startTime = st
	}
	if err := stopProcess(p, context.Background()); err != nil {
		t.Fatalf("cleanup stop: %v", err)
	}
}

// TestCloseBoundsTheStopChainByItsDeadline: a shutdown budget that is
// already spent still signals the owned tree and returns at once; the
// stop is unconfirmed, so the launch record stays for reconciliation.
// The leader ignores TERM and is never reaped here, so "still a live
// member" is a fact, not a timing coincidence.
func TestCloseBoundsTheStopChainByItsDeadline(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	stateDir := m.stateDirPath()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	cmd := exec.Command("sh", "-c", "trap '' TERM; sleep 300 & wait")
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn runtime: %v", err)
	}
	t.Cleanup(func() { _, _ = cmd.Process.Wait() })
	start, ok := procStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatalf("read starttime for %d", cmd.Process.Pid)
	}
	if err := writeProcessRecord(stateDir, runtimeProcessRecord{
		LaunchID: "spent", BootID: bootIdentity(),
		PID: cmd.Process.Pid, StartTime: start, PGID: cmd.Process.Pid,
	}); err != nil {
		t.Fatalf("seed launch record: %v", err)
	}
	m.mu.Lock()
	m.proc = &localProcess{
		cmd:        cmd,
		done:       make(chan struct{}),
		startTime:  start,
		recordFile: processRecordFile(stateDir),
		launchID:   "spent",
		pgDataDir:  pgDataDir(stateDir),
	}
	m.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	begin := time.Now()
	m.Close(ctx)
	if elapsed := time.Since(begin); elapsed > 2*time.Second {
		t.Errorf("Close waited %v past a spent shutdown deadline", elapsed)
	}
	// A clean scan can confirm even with a spent deadline; if the record
	// remains, reconciliation clears it.
	if _, err := os.Stat(processRecordFile(stateDir)); err == nil {
		if rerr := m.reconcilePreviousLaunch(stateDir); rerr != nil {
			t.Errorf("reconcile after a bounded close: %v", rerr)
		}
		if _, err := os.Stat(processRecordFile(stateDir)); !os.IsNotExist(err) {
			t.Errorf("record survived reconciliation after a bounded close (err=%v)", err)
		}
	}
	if !waitNotAlive(cmd.Process.Pid, 10*time.Second) {
		t.Error("the owned tree was not signalled")
	}
}

// TestReconcileReplacesLeftoverWithOneChild: the verified leftover is
// stopped and exactly one new runtime takes its place.
func TestReconcileReplacesLeftoverWithOneChild(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.3.0")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	stateDir := m.stateDirPath()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("seed state dir: %v", err)
	}

	leftover := spawnLeftover(t, "old-launch", filepath.Join(stateDir, "pg0"), "exec sleep 300")
	if err := writeProcessRecord(stateDir, recordFor(t, leftover, "old-launch")); err != nil {
		t.Fatalf("write launch record: %v", err)
	}

	p, _, err := m.prepareLocal(context.Background(), state{
		mode:        apitypes.MemoryModeLocal,
		runtimePath: root,
	}, false)
	if err != nil {
		t.Fatalf("prepare local: %v", err)
	}
	if !waitNotAlive(leftover.Process.Pid, 5*time.Second) {
		t.Fatal("verified leftover survived the replacement")
	}
	if got := launchMarkerPidsForTest(t, "old-launch"); len(got) != 0 {
		t.Errorf("old launch still has live processes: %v", got)
	}
	rec, exists, err := readProcessRecord(stateDir)
	if err != nil || !exists {
		t.Fatalf("launch record = (%+v, %v), want the replacement's", rec, err)
	}
	if rec.LaunchID == "" || rec.LaunchID == "old-launch" {
		t.Fatalf("launch record names %q, want a fresh launch", rec.LaunchID)
	}
	if got := launchMarkerPidsForTest(t, rec.LaunchID); len(got) != 1 {
		t.Errorf("replacement launch has %d processes, want exactly one: %v", len(got), got)
	}
	if p == nil || !p.alive() {
		t.Error("replacement runtime is not running")
	}
}

// TestReconcileSettlesLeftoverBeforeRestore: an unprovable leftover
// must stop the restore before any database rename, not after it.
func TestReconcileSettlesLeftoverBeforeRestore(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	stateDir := m.stateDirPath()

	// Interrupted restore: the receipt already names the previous
	// version, the live tree carries the candidate's writes, and the
	// backup holds the previous database.
	prev := receiptFor(t, m, root, "1.2.3")
	if err := os.MkdirAll(m.pg0Home(), 0o700); err != nil {
		t.Fatalf("seed live tree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.pg0Home(), "candidate"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed candidate write: %v", err)
	}
	if err := os.MkdirAll(m.pg0BackupDir(), 0o700); err != nil {
		t.Fatalf("seed backup: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.pg0BackupDir(), "previous"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed previous write: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseCandidateStarted,
		PrevReceipt:      prev,
		CandidateVersion: "1.3.0",
		RuntimePath:      root,
		PrevStateExisted: true,
	})

	// A leftover this ava did not start, with a record that cannot
	// prove ownership (no boot id).
	leftover := spawnLeftover(t, "stale-launch", filepath.Join(stateDir, "pg0"), "exec sleep 300")
	if err := writeProcessRecord(stateDir, runtimeProcessRecord{LaunchID: "stale-launch", BootID: ""}); err != nil {
		t.Fatalf("write launch record: %v", err)
	}

	err := m.reconcilePendingUpdate(context.Background())
	if err == nil || !IsStateError(err) {
		t.Fatalf("unprovable leftover not refused: %v", err)
	}
	if !alive(leftover.Process.Pid) {
		t.Fatal("unprovable leftover was signalled")
	}
	// Nothing was renamed: the refusal came before the restore.
	if _, err := os.Stat(filepath.Join(m.pg0Home(), "candidate")); err != nil {
		t.Errorf("live tree was renamed before the leftover was settled: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.pg0BackupDir(), "previous")); err != nil {
		t.Errorf("backup was consumed before the leftover was settled: %v", err)
	}
	if _, err := os.Stat(m.pg0DoomedDir()); !os.IsNotExist(err) {
		t.Errorf("doomed tree appeared before the leftover was settled (err=%v)", err)
	}
	if _, ok := readPending(t, stateDir); !ok {
		t.Error("recovery record was removed")
	}
}

// TestApplyUpdateSettlesLeftoverBeforeSnapshot: an unprovable leftover
// refuses the update before a backup is created.
func TestApplyUpdateSettlesLeftoverBeforeSnapshot(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	fakeInstallRun(t, m, true)
	stateDir := m.stateDirPath()

	if err := os.MkdirAll(m.pg0Home(), 0o700); err != nil {
		t.Fatalf("seed live tree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.pg0Home(), "db"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed database marker: %v", err)
	}
	spawnLeftover(t, "stale-update", filepath.Join(stateDir, "pg0"), "exec sleep 300")
	if err := writeProcessRecord(stateDir, runtimeProcessRecord{LaunchID: "stale-update", BootID: ""}); err != nil {
		t.Fatalf("write launch record: %v", err)
	}

	out, err := m.ApplyUpdate(context.Background())
	m.Close(context.Background())
	if err != nil {
		t.Fatalf("apply update: %v", err)
	}
	if out.Result.OK || !strings.Contains(out.Result.Message, "Update refused") {
		t.Fatalf("response = %+v, want an update refusal", out.Result)
	}
	if _, err := os.Stat(m.pg0BackupDir()); !os.IsNotExist(err) {
		t.Errorf("backup was created before the leftover was settled (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(m.pg0Home(), "db")); err != nil {
		t.Errorf("live tree was touched before the leftover was settled: %v", err)
	}
}
