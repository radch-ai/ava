package supervisor

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/thejerf/suture/v4"
)

// syncBuffer is the log sink tests read while supervisor goroutines still log.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type fake struct {
	runs        atomic.Int32
	fail        int32         // fail this many times, then block until cancelled; set before Ensure
	stopAfter   time.Duration // sleep this long after cancel before returning
	stopTimeout time.Duration
	returned    chan struct{} // closed when Serve returns; nil = not watched
}

func (f *fake) Serve(ctx context.Context) error {
	if f.returned != nil {
		defer close(f.returned)
	}
	if n := f.runs.Add(1); n <= f.fail {
		return errors.New("boom")
	}
	if f.stopAfter > 0 {
		<-ctx.Done()
		time.Sleep(f.stopAfter)
		return nil
	}
	<-ctx.Done()
	return nil
}
func (f *fake) StopTimeout() time.Duration { return f.stopTimeout }
func (f *fake) String() string             { return "fake" }

type funcService func(context.Context) error

func (f funcService) Serve(ctx context.Context) error { return f(ctx) }

func newTestManager(t *testing.T) (*Manager, *syncBuffer) {
	t.Helper()
	buf := &syncBuffer{}
	m := New("test", zerolog.New(buf))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.Close(ctx)
	})
	return m, buf
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, what)
}

func TestEnsureIsIdempotentAndStopWaitsForExit(t *testing.T) {
	m, _ := newTestManager(t)
	f := &fake{returned: make(chan struct{})}
	m.Ensure("a", f)
	m.Ensure("a", f)
	waitFor(t, 2*time.Second, "first run", func() bool { return f.runs.Load() == 1 })
	time.Sleep(300 * time.Millisecond)
	if got := f.runs.Load(); got != 1 {
		t.Fatalf("runs = %d after duplicate Ensure, want 1", got)
	}
	if err := m.Stop("a", time.Second); err != nil {
		t.Fatalf("Stop = %v, want nil", err)
	}
	select {
	case <-f.returned:
	case <-time.After(time.Second):
		t.Fatal("Serve did not return before Stop returned")
	}
}

func TestBackoffIsPerUnit(t *testing.T) {
	m, buf := newTestManager(t)
	failing := &fake{fail: 99}
	m.Ensure("a", failing)
	waitFor(t, 5*time.Second, "four failed runs", func() bool { return failing.runs.Load() == 4 })
	steady := &fake{}
	m.Ensure("b", steady)
	waitFor(t, time.Second, "steady unit to run", func() bool { return steady.runs.Load() == 1 })
	time.Sleep(500 * time.Millisecond)
	if got := failing.runs.Load(); got != 4 {
		t.Fatalf("backing-off unit ran %d times, want 4", got)
	}
	text := buf.String()
	if !strings.Contains(text, "backing off") || !strings.Contains(text, `"unit":"a"`) {
		t.Fatalf("log lacks backoff for unit a:\n%s", text)
	}
}

func TestDoNotRestartRetiresTheUnit(t *testing.T) {
	m, buf := newTestManager(t)
	m.Ensure("a", funcService(func(context.Context) error { return suture.ErrDoNotRestart }))
	waitFor(t, 2*time.Second, "permanent stop log", func() bool {
		text := buf.String()
		return strings.Contains(text, "stopped permanently") && strings.Contains(text, `"unit":"a"`)
	})
	next := &fake{}
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.Ensure("a", next)
		if next.runs.Load() == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("re-Ensure of a retired key did not start the new unit")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEnsureReplacesUnitThatIsRetiring(t *testing.T) {
	m, buf := newTestManager(t)
	aboutToRetire := make(chan struct{})
	release := make(chan struct{})
	retiring := funcService(func(context.Context) error {
		close(aboutToRetire)
		<-release
		return suture.ErrDoNotRestart
	})
	next := &fake{returned: make(chan struct{})}
	m.Ensure("a", retiring)
	<-aboutToRetire
	m.Ensure("a", next) // re-arm while the old unit is on its way out
	waitFor(t, 2*time.Second, "the replacement unit", func() bool { return next.runs.Load() == 1 })
	close(release)
	time.Sleep(200 * time.Millisecond)
	if got := next.runs.Load(); got != 1 {
		t.Fatalf("replacement unit runs = %d after the old unit retired, want 1", got)
	}
	if text := buf.String(); strings.Contains(text, "stopped permanently") {
		t.Fatalf("replaced unit logged a permanent stop:\n%s", text)
	}
}

func TestEnsureDuringStopKeepsSuccessor(t *testing.T) {
	m, buf := newTestManager(t)
	sawCancel := make(chan struct{})
	release := make(chan struct{})
	slow := funcService(func(ctx context.Context) error {
		<-ctx.Done()
		close(sawCancel)
		<-release
		return nil
	})
	next := &fake{}
	m.Ensure("a", slow)
	stopDone := make(chan error, 1)
	go func() { stopDone <- m.Stop("a", 5*time.Second) }()
	<-sawCancel
	m.Ensure("a", next) // a successor registered while Stop waits
	close(release)
	if err := <-stopDone; err != nil {
		t.Fatalf("Stop = %v, want nil", err)
	}
	waitFor(t, 2*time.Second, "the successor unit", func() bool { return next.runs.Load() == 1 })
	time.Sleep(200 * time.Millisecond)
	// Re-registering the same successor must be a no-op: if the retired
	// unit removed it, Ensure would start it a second time.
	m.Ensure("a", next)
	time.Sleep(200 * time.Millisecond)
	if got := next.runs.Load(); got != 1 {
		t.Fatalf("successor runs = %d, want 1", got)
	}
	if text := buf.String(); strings.Contains(text, "stopped permanently") {
		t.Fatalf("stopped unit logged a permanent stop:\n%s", text)
	}
}

func TestNilWhileAliveRestarts(t *testing.T) {
	m, _ := newTestManager(t)
	var runs atomic.Int32
	m.Ensure("a", funcService(func(context.Context) error {
		runs.Add(1)
		return nil
	}))
	waitFor(t, 2*time.Second, "repeated runs", func() bool { return runs.Load() >= 2 })
}

func TestNilAfterCancelRetiresQuietly(t *testing.T) {
	m, buf := newTestManager(t)
	f := &fake{returned: make(chan struct{})}
	m.Ensure("a", f)
	waitFor(t, 2*time.Second, "first run", func() bool { return f.runs.Load() == 1 })
	if err := m.Stop("a", time.Second); err != nil {
		t.Fatalf("Stop = %v, want nil", err)
	}
	time.Sleep(100 * time.Millisecond)
	text := buf.String()
	if strings.Contains(text, "stopped permanently") || strings.Contains(text, "unit failed") {
		t.Fatalf("deliberate stop logged permanent failure:\n%s", text)
	}
}

func TestStopInsideUnitTimeoutReportsNoStopTimeout(t *testing.T) {
	m, buf := newTestManager(t)
	f := &fake{stopAfter: 200 * time.Millisecond, stopTimeout: 2 * time.Second}
	m.Ensure("a", f)
	waitFor(t, 2*time.Second, "first run", func() bool { return f.runs.Load() == 1 })
	if err := m.Stop("a", 5*time.Second); err != nil {
		t.Fatalf("Stop = %v, want nil", err)
	}
	if text := buf.String(); strings.Contains(text, "did not stop in time") {
		t.Fatalf("unexpected stop timeout:\n%s", text)
	}
}

func TestStopPastUnitTimeoutReportsStopTimeout(t *testing.T) {
	m, buf := newTestManager(t)
	f := &fake{stopAfter: 400 * time.Millisecond, stopTimeout: 100 * time.Millisecond}
	m.Ensure("a", f)
	waitFor(t, 2*time.Second, "first run", func() bool { return f.runs.Load() == 1 })
	if err := m.Stop("a", 5*time.Second); err != nil {
		t.Fatalf("Stop = %v, want nil", err)
	}
	if text := buf.String(); !strings.Contains(text, "did not stop in time") {
		t.Fatalf("missing stop timeout log:\n%s", text)
	}
}

func TestCloseIsIdempotentAndStopsUnits(t *testing.T) {
	m, _ := newTestManager(t)
	a := &fake{returned: make(chan struct{})}
	b := &fake{returned: make(chan struct{})}
	m.Ensure("a", a)
	m.Ensure("b", b)
	waitFor(t, 2*time.Second, "both units running", func() bool { return a.runs.Load() == 1 && b.runs.Load() == 1 })
	for i := range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := m.Close(ctx)
		cancel()
		if err != nil {
			t.Fatalf("Close #%d = %v, want nil", i+1, err)
		}
	}
	for name, ch := range map[string]chan struct{}{"a": a.returned, "b": b.returned} {
		select {
		case <-ch:
		default:
			t.Fatalf("unit %s did not return before Close did", name)
		}
	}
	time.Sleep(300 * time.Millisecond)
	if a.runs.Load() != 1 || b.runs.Load() != 1 {
		t.Fatalf("units restarted after Close: a=%d b=%d", a.runs.Load(), b.runs.Load())
	}
}

func TestCloseReturnsDeadlineWhenAUnitIgnoresCancel(t *testing.T) {
	m, _ := newTestManager(t)
	f := &fake{stopAfter: 2 * time.Second}
	m.Ensure("a", f)
	waitFor(t, 2*time.Second, "first run", func() bool { return f.runs.Load() == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := m.Close(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close = %v, want context.DeadlineExceeded", err)
	}
}

func TestEnsureAfterCloseIsANoOp(t *testing.T) {
	m, _ := newTestManager(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = m.Close(ctx)
	cancel()
	f := &fake{}
	m.Ensure("late", f)
	time.Sleep(300 * time.Millisecond)
	if got := f.runs.Load(); got != 0 {
		t.Fatalf("unit started after Close: runs = %d", got)
	}
}

func TestStopUnknownKeyReturnsAtOnce(t *testing.T) {
	m, _ := newTestManager(t)
	start := time.Now()
	if err := m.Stop("nope", 5*time.Second); err != nil {
		t.Fatalf("Stop(unknown) = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("Stop(unknown) took %v", elapsed)
	}
}
