//go:build linux

package memory

// Connection is the read-only seam the conversation-memory service
// builds its client from: the saved destination and its key, or the
// fact that memory is off. It must never probe or start anything.

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
)

// poolReadCounter counts reads that go to the connection pool instead of
// a transaction.
type poolReadCounter struct {
	db.DBTX
	reads *atomic.Int32
}

func (p poolReadCounter) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	p.reads.Add(1)
	return p.DBTX.QueryContext(ctx, query, args...)
}

func (p poolReadCounter) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	p.reads.Add(1)
	return p.DBTX.QueryRowContext(ctx, query, args...)
}

// Snapshot reads the configuration and the key state inside one
// transaction: no read may go to the pool while the transaction is open.
func TestSnapshotReadsTheConfigurationInsideATransaction(t *testing.T) {
	m, _ := newTestManager(t, "")
	var reads atomic.Int32
	m.q = db.New(poolReadCounter{DBTX: m.sqlDB, reads: &reads})

	if _, err := m.Snapshot(context.Background()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if got := reads.Load(); got != 0 {
		t.Fatalf("reads outside a transaction = %d, want 0", got)
	}
}

func TestConnectionOffIsEmpty(t *testing.T) {
	m, _ := newTestManager(t, "")

	baseURL, key, mode, err := m.Connection(context.Background())
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	if baseURL != "" || key != "" || mode != apitypes.MemoryModeOff {
		t.Fatalf("connection = (%q, %q, %q), want empty/empty/off", baseURL, key, mode)
	}
}

func TestConnectionExternalCarriesDestinationAndKey(t *testing.T) {
	m, _ := newTestManager(t, "")
	m.probe = func(context.Context, string, string) (string, error) { return "1.3.0", nil }
	if _, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode: apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{
			BaseURL: "https://hindsight.example.com",
			APIKey:  "secret",
		},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	baseURL, key, mode, err := m.Connection(context.Background())
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	if baseURL != "https://hindsight.example.com" || key != "secret" || mode != apitypes.MemoryModeExternal {
		t.Fatalf("connection = (%q, %q, %q)", baseURL, key, mode)
	}
}

// A saved local mode resolves to the owned process's endpoint, and a
// stopped process is unavailable — never the external URL, never Off.
func TestConnectionLocalUsesOwnedRuntime(t *testing.T) {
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
	t.Cleanup(func() { _ = stopProcess(p, context.Background()) })
	m.mu.Lock()
	m.proc = p
	m.mu.Unlock()
	if err := m.persist(context.Background(),
		state{mode: apitypes.MemoryModeLocal, runtimePath: "/owned"}, keyKeep, ""); err != nil {
		t.Fatalf("persist local mode: %v", err)
	}

	baseURL, key, mode, err := m.Connection(context.Background())
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	if baseURL != p.baseURL || key != p.token || mode != apitypes.MemoryModeLocal {
		t.Fatalf("connection = (%q, %q, %q), want the process endpoint", baseURL, key, mode)
	}

	// Stopped: the saved mode stays local, but there is no destination.
	_ = stopProcess(p, context.Background())
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime was not reaped")
	}
	_, _, mode, err = m.Connection(context.Background())
	if !errors.Is(err, ErrRuntimeUnavailable) || mode != apitypes.MemoryModeLocal {
		t.Fatalf("stopped connection = (%q, %v), want ErrRuntimeUnavailable/local", mode, err)
	}
}

// A live lookup must not block behind a Settings transition or the boot
// runtime start: while the transition lock is held, Connection reports
// the local runtime unavailable instead of waiting for minutes.
func TestConnectionDoesNotBlockOnTransitionLock(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	if err := m.persist(context.Background(),
		state{mode: apitypes.MemoryModeLocal, runtimePath: "/owned"}, keyKeep, ""); err != nil {
		t.Fatalf("persist local mode: %v", err)
	}

	m.mu.Lock()
	type result struct {
		mode apitypes.MemoryMode
		err  error
	}
	done := make(chan result, 1)
	go func() {
		_, _, mode, err := m.Connection(context.Background())
		done <- result{mode: mode, err: err}
	}()
	select {
	case got := <-done:
		m.mu.Unlock()
		if got.mode != apitypes.MemoryModeLocal {
			t.Fatalf("mode = %q, want local", got.mode)
		}
		if !errors.Is(got.err, ErrRuntimeUnavailable) {
			t.Fatalf("connection err = %v, want ErrRuntimeUnavailable", got.err)
		}
	case <-time.After(time.Second):
		m.mu.Unlock()
		t.Fatal("Connection blocked behind the transition lock")
	}
}
