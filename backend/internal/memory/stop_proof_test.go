//go:build linux

package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startFakeRuntime stands in for the supervised Hindsight API: a
// process in ava's group carrying one launch marker, with a reaper
// goroutine closing p.done like startLocal's.
func startFakeRuntime(t *testing.T, launchID, stateDir, script string) *localProcess {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{
		"AVA_MEMORY_LAUNCH_ID=" + launchID,
		"PATH=" + os.Getenv("PATH"),
	}
	setProcessGroup(cmd)
	p := &localProcess{
		cmd:        cmd,
		done:       make(chan struct{}),
		recordFile: processRecordFile(stateDir),
		launchID:   launchID,
		pgDataDir:  pgDataDir(stateDir),
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fake runtime: %v", err)
	}
	if st, ok := procStartTime(cmd.Process.Pid); ok {
		p.startTime = st
	}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		_ = killGroup(cmd)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	if err := writeProcessRecord(stateDir, runtimeProcessRecord{
		LaunchID: launchID, BootID: bootIdentity(),
		PID: cmd.Process.Pid, StartTime: p.startTime, PGID: cmd.Process.Pid,
	}); err != nil {
		t.Fatalf("write launch record: %v", err)
	}
	return p
}

// spawnDetached starts a process in its own session, as pg_ctl leaves
// the embedded PostgreSQL postmaster.
func spawnDetached(t *testing.T, launchID, command string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("setsid", "sh", "-c", command)
	cmd.Env = []string{
		"AVA_MEMORY_LAUNCH_ID=" + launchID,
		"PATH=" + os.Getenv("PATH"),
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn detached: %v", err)
	}
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	})
	return cmd
}

// writePidfile writes the three leading lines PostgreSQL's
// postmaster.pid carries: PID, data directory, start seconds.
func writePidfile(t *testing.T, dataDir string, pid int, started int64) {
	t.Helper()
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create pg data dir: %v", err)
	}
	body := fmt.Sprintf("%d\n%s\n%d\n", pid, dataDir, started)
	if err := os.WriteFile(filepath.Join(dataDir, "postmaster.pid"), []byte(body), 0o600); err != nil {
		t.Fatalf("write postmaster.pid: %v", err)
	}
}

// waitPidFile waits until a script has written its child's PID.
func waitPidFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pid file %s did not appear", path)
	return 0
}

// procGroup reads a process's group id from /proc/<pid>/stat.
func procGroup(t *testing.T, pid int) int {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatalf("read /proc/%d/stat: %v", pid, err)
	}
	closer := strings.LastIndexByte(string(data), ')')
	if closer < 0 {
		t.Fatalf("parse /proc/%d/stat", pid)
	}
	fields := strings.Fields(string(data)[closer+1:])
	if len(fields) < 3 {
		t.Fatalf("parse /proc/%d/stat", pid)
	}
	g, err := strconv.Atoi(fields[2])
	if err != nil {
		t.Fatalf("parse pgid of %d: %v", pid, err)
	}
	return g
}

func waitUntil(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, what)
}

func TestStopProcessSettlesDetachedPostmaster(t *testing.T) {
	newTestManager(t, t.TempDir())
	stateDir := t.TempDir()
	pidPath := filepath.Join(t.TempDir(), "detached.pid")

	p := startFakeRuntime(t, "launch-detached", stateDir,
		fmt.Sprintf("setsid sleep 300 & echo $! > %s; wait", pidPath))
	detached := waitPidFile(t, pidPath)
	t.Cleanup(func() { _ = syscall.Kill(detached, syscall.SIGKILL) })

	// Prove the model: the detached process leaves the leader's group
	// and leads its own, as pg_ctl's postmaster does. setsid() runs in
	// the child after dash forks it, so wait for the transition.
	waitUntil(t, 5*time.Second, "the detached postmaster's own group", func() bool {
		return procGroup(t, detached) != p.cmd.Process.Pid
	})
	if pg := procGroup(t, detached); pg != detached {
		t.Fatalf("detached pgid = %d, want its own group %d (leader %d)", pg, detached, p.cmd.Process.Pid)
	}
	started, ok := procStartSeconds(detached)
	if !ok {
		t.Fatalf("read start seconds of %d", detached)
	}
	writePidfile(t, pgDataDir(stateDir), detached, started)
	if got, err := runtimePresent("launch-detached", pgDataDir(stateDir)); err != nil || got != owned {
		t.Fatalf("runtimePresent = (%v, %v), want (owned, nil)", got, err)
	}

	if err := stopProcess(p, context.Background()); err != nil {
		t.Fatalf("stopProcess: %v", err)
	}
	if !waitNotAlive(detached, 5*time.Second) {
		t.Fatal("detached postmaster survived the stop")
	}
	if _, err := os.Stat(processRecordFile(stateDir)); !os.IsNotExist(err) {
		t.Errorf("launch record survived a confirmed stop (err=%v)", err)
	}
}

func TestStopProcessIgnoresMarkerlessBackend(t *testing.T) {
	newTestManager(t, t.TempDir())
	stateDir := t.TempDir()
	pidPath := filepath.Join(t.TempDir(), "backend.pid")

	p := startFakeRuntime(t, "launch-backend", stateDir,
		fmt.Sprintf("setsid sh -c 'AVA_MEMORY_LAUNCH_ID= sleep 300 & echo $! > %s; wait' & wait", pidPath))
	backend := waitPidFile(t, pidPath)
	t.Cleanup(func() { _ = syscall.Kill(backend, syscall.SIGKILL) })

	if err := stopProcess(p, context.Background()); err != nil {
		t.Fatalf("stopProcess: %v", err)
	}
	if !pidAlive(backend) {
		t.Fatal("a markerless process was signalled: only marker carriers may be")
	}
	if _, err := os.Stat(processRecordFile(stateDir)); !os.IsNotExist(err) {
		t.Errorf("launch record survived a confirmed stop (err=%v)", err)
	}
	if got, err := runtimePresent("launch-backend", pgDataDir(stateDir)); err != nil || got != absent {
		t.Fatalf("runtimePresent = (%v, %v), want (absent, nil)", got, err)
	}
}

func TestStopProcessReportsForeignPostmaster(t *testing.T) {
	newTestManager(t, t.TempDir())
	stateDir := t.TempDir()

	p := startFakeRuntime(t, "launch-foreign", stateDir, "exec sleep 300")
	started, ok := procStartSeconds(os.Getpid())
	if !ok {
		t.Fatal("read test process start seconds")
	}
	writePidfile(t, pgDataDir(stateDir), os.Getpid(), started)

	err := stopProcess(p, context.Background())
	if !errors.Is(err, errForeignPostmaster) {
		t.Fatalf("stopProcess = %v, want errForeignPostmaster", err)
	}
	if !IsStateError(err) {
		t.Errorf("foreign-postmaster refusal is not actionable: %v", err)
	}
	if _, serr := os.Stat(processRecordFile(stateDir)); serr != nil {
		t.Errorf("unconfirmed stop removed the launch record: %v", serr)
	}
}

func TestPostmasterAliveIgnoresRecycledPID(t *testing.T) {
	dataDir := t.TempDir()
	if _, alive, err := postmasterAlive(dataDir); alive || err != nil {
		t.Fatalf("no pidfile: alive=%v err=%v, want false, nil", alive, err)
	}
	now, ok := procStartSeconds(os.Getpid())
	if !ok {
		t.Fatal("read own start seconds")
	}

	writePidfile(t, dataDir, os.Getpid(), now)
	if pid, alive, err := postmasterAlive(dataDir); err != nil || !alive || pid != os.Getpid() {
		t.Fatalf("own pid: pid=%d alive=%v err=%v, want alive", pid, alive, err)
	}

	writePidfile(t, dataDir, os.Getpid(), now+3600)
	if _, alive, err := postmasterAlive(dataDir); err != nil || alive {
		t.Fatalf("future start time: alive=%v err=%v, want false, nil", alive, err)
	}
	writePidfile(t, dataDir, os.Getpid(), now-3600)
	if _, alive, err := postmasterAlive(dataDir); err != nil || alive {
		t.Fatalf("past start time: alive=%v err=%v, want false, nil", alive, err)
	}

	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run true: %v", err)
	}
	writePidfile(t, dataDir, cmd.Process.Pid, now)
	if _, alive, err := postmasterAlive(dataDir); err != nil || alive {
		t.Fatalf("dead pid: alive=%v err=%v, want false, nil", alive, err)
	}
}

func TestSettleForcesWhatIgnoresTerm(t *testing.T) {
	prev := settleTermWait
	settleTermWait = 200 * time.Millisecond
	t.Cleanup(func() { settleTermWait = prev })

	cmd := spawnDetached(t, "launch-stubborn", `trap "" TERM; while :; do sleep 1; done`)
	waitUntil(t, 2*time.Second, "the stubborn process marker", func() bool {
		return len(launchMarkerPidsForTest(t, "launch-stubborn")) > 0
	})
	if err := settle(context.Background(), "launch-stubborn", t.TempDir()); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if !waitNotAlive(cmd.Process.Pid, 5*time.Second) {
		t.Fatal("stubborn process survived settle")
	}
}

func TestStopChainFitsShutdownBudget(t *testing.T) {
	if StopGrace != 60*time.Second {
		t.Errorf("StopGrace = %v, want 60s", StopGrace)
	}
	chain := StopGrace + settleTermWait + settleKillWait + 2*settleRecheck
	if chain > 85*time.Second {
		t.Errorf("stop chain %v exceeds the 85s shutdown budget", chain)
	}
}
