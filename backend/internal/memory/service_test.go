//go:build linux

package memory

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/supervisor"
)

// logBuffer is a concurrency-safe sink for supervisor and manager logs.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// instrumentSupervisor routes supervisor events into the returned
// buffer.
func instrumentSupervisor(t *testing.T, m *Manager) *logBuffer {
	t.Helper()
	buf := &logBuffer{}
	sup := supervisor.New("t", zerolog.New(buf))
	m.sup = sup
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = sup.Close(ctx)
	})
	return buf
}

func lockAndGetProc(m *Manager) *localProcess {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.proc
}

// waitProc polls m.proc under m.mu until cond accepts it.
func waitProc(t *testing.T, m *Manager, timeout time.Duration, what string, cond func(*localProcess) bool) *localProcess {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		p := m.proc
		ok := cond(p)
		m.mu.Unlock()
		if ok {
			return p
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, what)
	return nil
}

func TestStartRestartsCrashedRuntime(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, PinnedHindsightVersion)
	saveRow(t, m, apitypes.MemoryModeLocal, root)

	m.Start(context.Background())
	first := waitProc(t, m, 10*time.Second, "the first runtime", func(p *localProcess) bool {
		return p != nil && p.alive()
	})
	if err := syscall.Kill(first.cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill runtime: %v", err)
	}
	second := waitProc(t, m, 15*time.Second, "a restarted runtime", func(p *localProcess) bool {
		return p != nil && p != first && p.alive()
	})
	if got := launchMarkerPidsForTest(t, first.launchID); len(got) != 0 {
		t.Errorf("old launch still has live processes: %v", got)
	}
	rec, exists, err := readProcessRecord(m.stateDirPath())
	if err != nil || !exists {
		t.Fatalf("launch record = (%+v, %v), want a live launch", rec, err)
	}
	if rec.LaunchID != second.launchID || rec.LaunchID == first.launchID {
		t.Errorf("launch record names %q, want the restarted launch %q", rec.LaunchID, second.launchID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	m.Close(ctx)
	if p := lockAndGetProc(m); p != nil {
		t.Errorf("proc = %v after Close, want nil", p)
	}
	if _, err := os.Stat(processRecordFile(m.stateDirPath())); !os.IsNotExist(err) {
		t.Errorf("launch record survived Close (err=%v)", err)
	}
}

func TestCloseDuringTransitionLeavesNoWatcher(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, PinnedHindsightVersion)
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	m.Start(context.Background())
	waitProc(t, m, 10*time.Second, "runtime up", func(p *localProcess) bool { return p != nil && p.alive() })

	// A transition is in flight (it holds m.mu) when Close removes the unit.
	m.mu.Lock()
	closed := make(chan struct{})
	go func() {
		m.Close(context.Background())
		close(closed)
	}()
	time.Sleep(300 * time.Millisecond)
	m.finishTransition() // the transition ends, leaving the runtime running
	m.mu.Unlock()
	<-closed
	if p := lockAndGetProc(m); p != nil {
		t.Fatalf("proc = %v right after Close, want nil", p)
	}
	time.Sleep(1500 * time.Millisecond)
	if p := lockAndGetProc(m); p != nil && p.alive() {
		t.Fatalf("runtime restarted after Close (pid %d)", p.cmd.Process.Pid)
	}
}

func TestStartRetriesFailedConfigRead(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	buf := instrumentSupervisor(t, m)
	if err := m.sqlDB.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	m.Start(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Count(buf.String(), "supervisor: unit failed") >= 2 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("supervisor did not retry the failed read:\n%s", buf.String())
}

func TestSaveOffStopsSupervisionWithoutRestart(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	buf := instrumentSupervisor(t, m)
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, PinnedHindsightVersion)
	saveRow(t, m, apitypes.MemoryModeLocal, root)

	m.Start(context.Background())
	waitProc(t, m, 10*time.Second, "runtime up", func(p *localProcess) bool {
		return p != nil && p.alive()
	})

	if _, err := m.Save(context.Background(), apitypes.PutMemoryRequest{Mode: apitypes.MemoryModeOff}); err != nil {
		t.Fatalf("Save(off): %v", err)
	}
	if p := lockAndGetProc(m); p != nil {
		t.Fatalf("proc = %v after Save(off), want nil", p)
	}
	time.Sleep(1500 * time.Millisecond)
	if p := lockAndGetProc(m); p != nil {
		t.Fatalf("runtime restarted after Save(off): %v", p)
	}
	text := buf.String()
	if strings.Contains(text, "unit failed") || strings.Contains(text, "stopped permanently") {
		t.Fatalf("deliberate stop logged a failure:\n%s", text)
	}
}

func TestLocalDraftTestKeepsRuntimeSupervised(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	second := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, PinnedHindsightVersion)
	writeOwnedHelperRuntime(t, m, second, PinnedHindsightVersion)
	saveRow(t, m, apitypes.MemoryModeLocal, root)

	if _, err := m.beginAttempt(context.Background()); err != nil {
		t.Fatalf("beginAttempt: %v", err)
	}
	first := waitProc(t, m, 10*time.Second, "runtime started by beginAttempt", func(p *localProcess) bool {
		return p != nil && p.alive()
	})
	res := m.Test(context.Background(), apitypes.PutMemoryRequest{
		Mode:  apitypes.MemoryModeLocal,
		Local: apitypes.PutMemoryLocal{RuntimePath: second},
	})
	if !res.OK {
		t.Fatalf("Test(draft) = %+v", res)
	}
	waitProc(t, m, 5*time.Second, "restored saved runtime", func(p *localProcess) bool {
		return p != nil && p.alive() && p != first
	})
	cur := lockAndGetProc(m)
	if err := syscall.Kill(cur.cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill runtime: %v", err)
	}
	waitProc(t, m, 15*time.Second, "restarted runtime", func(p *localProcess) bool {
		return p != nil && p != cur && p.alive()
	})
}

func TestApplyUpdateKeepsRuntimeSupervised(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, "1.2.3")
	saveRow(t, m, apitypes.MemoryModeLocal, root)
	fakeInstallRun(t, m, true)

	if _, err := m.beginAttempt(context.Background()); err != nil {
		t.Fatalf("beginAttempt: %v", err)
	}
	waitProc(t, m, 10*time.Second, "runtime started by beginAttempt", func(p *localProcess) bool {
		return p != nil && p.alive()
	})
	out, err := m.ApplyUpdate(context.Background())
	if err != nil {
		t.Fatalf("apply update: %v", err)
	}
	if !out.Result.OK || out.Version != PinnedHindsightVersion {
		t.Fatalf("update result = %+v, want success at %s", out.Result, PinnedHindsightVersion)
	}
	cur := waitProc(t, m, 10*time.Second, "updated runtime", func(p *localProcess) bool {
		return p != nil && p.alive()
	})
	if err := syscall.Kill(cur.cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill updated runtime: %v", err)
	}
	waitProc(t, m, 15*time.Second, "restarted updated runtime", func(p *localProcess) bool {
		return p != nil && p != cur && p.alive()
	})
}
