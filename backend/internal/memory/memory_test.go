//go:build linux

package memory

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/supervisor"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

func newTestManager(t *testing.T, dataDir string) (*Manager, *vault.Store) {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	master, err := vault.NewMasterAEAD(bytes.Repeat([]byte{0x51}, 32))
	if err != nil {
		t.Fatalf("master aead: %v", err)
	}
	store, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatalf("vault store: %v", err)
	}
	sup := supervisor.New("memory-test", zerolog.Nop())
	// Registered before the manager's cleanup, so LIFO runs it after
	// m.Close has stopped every unit.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = sup.Close(ctx)
	})
	m := New(sqlDB, db.New(sqlDB), store, dataDir, zerolog.Nop(),
		func(context.Context, *apitypes.ModelEntry) (ModelConfig, error) {
			return ModelConfig{BaseURL: "https://llm.example/v1", APIKey: "sk-llm", Model: "glm-4.7", Protocol: apitypes.ProviderProtocolOpenAIResponses}, nil
		}, sup)
	// Registered after testdb.Open registered its close, so LIFO runs
	// it before the database closes: a t.Fatal mid-test must not leak
	// an owned child against a closing database. Close is idempotent,
	// so tests that assert shutdown keep their explicit calls.
	t.Cleanup(func() { m.Close(context.Background()) })
	return m, store
}

// An inactive object must not reach the row or the vault.
func TestSaveIgnoresTheInactiveModeObject(t *testing.T) {
	m, store := newTestManager(t, t.TempDir())
	out, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode: apitypes.MemoryModeOff,
		External: apitypes.PutMemoryExternal{
			BaseURL: "not a url",
			APIKey:  "secret",
		},
		Local: apitypes.PutMemoryLocal{
			RuntimePath:      "/nonexistent",
			InstallIfMissing: true,
			Model:            &apitypes.ModelEntry{ID: "m", ProviderID: "p"},
		},
	})
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if out.Config.External.BaseURL != "" || out.Config.External.APIKeySet {
		t.Errorf("external = %+v, want empty", out.Config.External)
	}
	if out.Config.Local.RuntimePath != "" || out.Config.Local.InstallIfMissing ||
		out.Config.Local.AvaProvisioned || out.Config.Local.Model != nil {
		t.Errorf("local = %+v, want empty", out.Config.Local)
	}
	if has, err := store.Has(context.Background(), vault.NameRuntime, APIKeyEntry); err != nil || has {
		t.Errorf("vault entry survived an off save (has=%v, err=%v)", has, err)
	}
}

func TestSaveExternalPersistsAndSealsKey(t *testing.T) {
	m, store := newTestManager(t, t.TempDir())
	m.probe = func(_ context.Context, _, key string) (string, error) {
		if key != "secret" {
			return "", errors.New("bad key")
		}
		return "1.3.0", nil
	}

	out, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode: apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{
			BaseURL: "https://hindsight.example.com/base",
			APIKey:  "secret",
		},
	})
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if out.Config.Mode != apitypes.MemoryModeExternal ||
		out.Config.External.BaseURL != "https://hindsight.example.com/base" ||
		!out.Config.External.APIKeySet {
		t.Fatalf("saved config = %+v", out.Config)
	}

	stored, _, err := store.Get(context.Background(), vault.NameRuntime, APIKeyEntry)
	if err != nil {
		t.Fatalf("read sealed key: %v", err)
	}
	if string(stored) != "secret" {
		t.Errorf("sealed key = %q, want secret", stored)
	}
}

func TestSaveBlankKeyKeepsStored(t *testing.T) {
	m, store := newTestManager(t, t.TempDir())
	var probed []string
	m.probe = func(_ context.Context, _ string, key string) (string, error) {
		probed = append(probed, key)
		return "1.3.0", nil
	}

	if _, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://one.example", APIKey: "secret"},
	}); err != nil {
		t.Fatalf("first save: %v", err)
	}
	// Same server, blank field: the stored key is reused; a trailing
	// slash alone does not make a different server.
	out, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://one.example/"},
	})
	if err != nil {
		t.Fatalf("second save: %v", err)
	}
	if out.Config.External.BaseURL != "https://one.example/" || !out.Config.External.APIKeySet {
		t.Errorf("config = %+v, want saved URL and retained key", out.Config)
	}
	if got := probed[len(probed)-1]; got != "secret" {
		t.Errorf("probe key = %q, want the stored secret", got)
	}

	// A changed server with a blank field gets no key: the probe runs
	// unauthenticated, and the obsolete credential is dropped with the
	// old endpoint.
	out, err = m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://two.example"},
	})
	if err != nil {
		t.Fatalf("changed-URL blank-key save: %v", err)
	}
	if got := probed[len(probed)-1]; got != "" {
		t.Errorf("probe key = %q, want none for the new server", got)
	}
	if out.Config.External.BaseURL != "https://two.example" || out.Config.External.APIKeySet {
		t.Errorf("config = %+v, want the new endpoint without a key", out.Config)
	}
	if has, err := store.Has(context.Background(), vault.NameRuntime, APIKeyEntry); err != nil || has {
		t.Errorf("obsolete key survived the endpoint switch (has=%v, err=%v)", has, err)
	}
}

func TestSaveFailureLeavesPreviousConfiguration(t *testing.T) {
	m, store := newTestManager(t, t.TempDir())
	m.probe = func(context.Context, string, string) (string, error) { return "1.3.0", nil }

	if _, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://good.example", APIKey: "secret"},
	}); err != nil {
		t.Fatalf("first save: %v", err)
	}

	m.probe = func(context.Context, string, string) (string, error) {
		return "", errors.New("connection refused")
	}
	if _, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://bad.example", APIKey: "replacement"},
	}); err == nil {
		t.Fatal("save succeeded with a failing probe")
	}

	snapshot, err := m.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snapshot.Config.External.BaseURL != "https://good.example" {
		t.Errorf("base URL = %q, want the previous value", snapshot.Config.External.BaseURL)
	}
	stored, _, err := store.Get(context.Background(), vault.NameRuntime, APIKeyEntry)
	if err != nil {
		t.Fatalf("read sealed key: %v", err)
	}
	if string(stored) != "secret" {
		t.Errorf("stored key = %q, want the previous secret", stored)
	}
}

func TestOffSaveClearsConnectionSetup(t *testing.T) {
	m, store := newTestManager(t, t.TempDir())
	m.probe = func(context.Context, string, string) (string, error) { return "1.3.0", nil }

	if _, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://kept.example", APIKey: "secret"},
	}); err != nil {
		t.Fatalf("external save: %v", err)
	}
	out, err := m.Save(context.Background(), apitypes.PutMemoryRequest{Mode: apitypes.MemoryModeOff})
	if err != nil {
		t.Fatalf("off save: %v", err)
	}
	if out.Config.Mode != apitypes.MemoryModeOff {
		t.Errorf("mode = %q, want off", out.Config.Mode)
	}
	if out.Config.External.BaseURL != "" || out.Config.External.APIKeySet {
		t.Errorf("connection setup survived the off save: %+v", out.Config)
	}
	if has, err := store.Has(context.Background(), vault.NameRuntime, APIKeyEntry); err != nil || has {
		t.Errorf("vaulted key survived the off save (has=%v, err=%v)", has, err)
	}
}

func TestTestDoesNotPersistOrEnable(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.probe = func(context.Context, string, string) (string, error) { return "1.3.0", nil }

	result := m.Test(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://draft.example"},
	})
	if !result.OK {
		t.Fatalf("test failed: %s", result.Message)
	}
	snapshot, err := m.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snapshot.Config.Mode != apitypes.MemoryModeOff || snapshot.Config.External.BaseURL != "" {
		t.Errorf("draft leaked into saved config: %+v", snapshot.Config)
	}
}

func TestExternalBaseURLValidation(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	for _, raw := range []string{
		"",
		"hindsight.example.com",
		"ftp://hindsight.example.com",
		"https://user:pass@hindsight.example.com",
		"https://hindsight.example.com/?token=x",
	} {
		if _, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
			Mode:     apitypes.MemoryModeExternal,
			External: apitypes.PutMemoryExternal{BaseURL: raw},
		}); err == nil {
			t.Errorf("base URL %q accepted, want rejection", raw)
		}
	}
}

func TestSnapshotDefaultsToOff(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	snapshot, err := m.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snapshot.Config.Mode != apitypes.MemoryModeOff {
		t.Errorf("mode = %q, want off", snapshot.Config.Mode)
	}
	if snapshot.DefaultRuntimePath == "" {
		t.Error("default runtime path is empty")
	}
}

func TestClipNeverSplitsARune(t *testing.T) {
	// "…" is 3 bytes; cut inside it must back off to a valid prefix.
	got := clip(strings.Repeat("a", 3)+"€€", 4)
	if !utf8.ValidString(got) {
		t.Fatalf("clip returned invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "…") || len(got) > 3+1+3 {
		t.Errorf("clip = %q", got)
	}
	if clip("short", 10) != "short" {
		t.Errorf("short string was clipped")
	}
}

func TestVersionLess(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"1.2.0", "1.3.0", true},
		{"1.3.0", "1.3.0", false},
		{"1.10.0", "1.9.0", false},
		{"0.4.12", "0.4.13", true},
	}
	for _, c := range cases {
		if got := versionLess(c.a, c.b); got != c.want {
			t.Errorf("versionLess(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestSaveClassifiesUserFacingRefusals(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.probe = func(context.Context, string, string) (string, error) {
		return "", errors.New("connection refused")
	}

	_, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://h.example", APIKey: "k"},
	})
	if err == nil {
		t.Fatal("failing probe save succeeded")
	}
	if !IsStateError(err) {
		t.Errorf("probe failure classified as internal: %v", err)
	}

	_, err = m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "not a url"},
	})
	if !IsStateError(err) {
		t.Errorf("invalid draft classified as internal: %v", err)
	}
}

func TestSaveCancellationIsNotARefusal(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.probe = func(c context.Context, _, _ string) (string, error) {
		return "", c.Err()
	}

	_, err := m.Save(ctx, apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://h.example", APIKey: "k"},
	})
	if err == nil {
		t.Fatal("cancelled save succeeded")
	}
	if IsStateError(err) {
		t.Errorf("cancellation classified as a user refusal: %v", err)
	}
}

// An unrelated runtime directory is a user refusal, not an internal
// fault. (A changed endpoint with an omitted key is not a refusal: the
// new setup gets no key and the obsolete credential is dropped.)
func TestPathRefusalIsAStateError(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.probe = func(context.Context, string, string) (string, error) { return "1.3.0", nil }

	unrelated := t.TempDir()
	if err := os.WriteFile(filepath.Join(unrelated, "keep.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed unrelated dir: %v", err)
	}
	_, err := m.resolveEntrypoint(context.Background(), unrelated, false)
	if !IsStateError(err) {
		t.Errorf("unrelated-path refusal classified as internal: %v", err)
	}
}

func TestDeleteAPIKey(t *testing.T) {
	m, store := newTestManager(t, t.TempDir())
	m.probe = func(context.Context, string, string) (string, error) { return "1.3.0", nil }

	if _, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://h.example", APIKey: "secret"},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := store.Put(context.Background(), vault.NameRuntime, "sibling", "kind", []byte("untouched"), nil); err != nil {
		t.Fatalf("seed sibling entry: %v", err)
	}

	if err := m.DeleteAPIKey(context.Background()); err != nil {
		t.Fatalf("delete: %v", err)
	}
	has, err := store.Has(context.Background(), vault.NameRuntime, APIKeyEntry)
	if err != nil {
		t.Fatalf("has key: %v", err)
	}
	if has {
		t.Error("external key still stored after delete")
	}
	sibling, err := store.Has(context.Background(), vault.NameRuntime, "sibling")
	if err != nil || !sibling {
		t.Errorf("sibling vault entry did not survive: %v", err)
	}
	snap, err := m.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Config.Mode != apitypes.MemoryModeExternal || snap.Config.External.BaseURL != "https://h.example" {
		t.Errorf("delete changed the saved configuration: %+v", snap.Config)
	}

	// An absent key deletes as a no-op success.
	if err := m.DeleteAPIKey(context.Background()); err != nil {
		t.Fatalf("delete absent key: %v", err)
	}
}

func TestDeleteAPIKeyInternalFailure(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	if err := m.sqlDB.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if err := m.DeleteAPIKey(context.Background()); err == nil {
		t.Fatal("delete on a closed store succeeded")
	}
}

func TestOperationBudgetExpiresForwardWork(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.operationBudget = 50 * time.Millisecond
	m.probe = func(ctx context.Context, _, _ string) (string, error) {
		select {
		case <-time.After(300 * time.Millisecond):
			return "1.3.0", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	// Recovery evidence predating the operation must outlive it: a
	// budget that runs out is a failed transition, never a cleanup.
	stateDir := m.stateDirPath()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	seedPending(t, stateDir, pendingUpdateRecord{
		Phase:            phaseSnapshotComplete,
		PrevReceipt:      receipt{Version: "1.2.3"},
		CandidateVersion: "1.3.0",
		RuntimePath:      "/elsewhere",
		PrevStateExisted: true,
	})
	if err := writeProcessRecord(stateDir, runtimeProcessRecord{LaunchID: "prior", BootID: bootIdentity()}); err != nil {
		t.Fatalf("seed launch record: %v", err)
	}
	pendingBefore, _ := os.ReadFile(m.pendingUpdateFile())
	launchBefore, _ := os.ReadFile(processRecordFile(stateDir))

	_, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://h.example", APIKey: "k"},
	})
	if err == nil {
		t.Fatal("work past the operation budget succeeded")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("budget expiry reported as %v", err)
	}
	if after, err := os.ReadFile(m.pendingUpdateFile()); err != nil || !bytes.Equal(after, pendingBefore) {
		t.Errorf("pending record changed or vanished (err=%v)", err)
	}
	if after, err := os.ReadFile(processRecordFile(stateDir)); err != nil || !bytes.Equal(after, launchBefore) {
		t.Errorf("launch record changed or vanished (err=%v)", err)
	}
}

func TestCancelledWaiterDoesNotExecute(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	probed := false
	m.probe = func(context.Context, string, string) (string, error) {
		probed = true
		return "1.3.0", nil
	}

	m.mu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.Save(ctx, apitypes.PutMemoryRequest{
			Mode:     apitypes.MemoryModeExternal,
			External: apitypes.PutMemoryExternal{BaseURL: "https://h.example", APIKey: "k"},
		})
		done <- err
	}()
	// Let the waiter block on the transition lock, then release it.
	time.Sleep(50 * time.Millisecond)
	m.mu.Unlock()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled save succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled save did not return")
	}
	if probed {
		t.Error("cancelled waiter executed its probe")
	}
}

// TestSaveBudgetExpiryIsNotARefusal drives the real probe: an expired
// operation budget must stay an internal failure, not a configuration
// refusal.
func TestSaveBudgetExpiryIsNotARefusal(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.operationBudget = 200 * time.Millisecond

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)

	_, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: slow.URL, APIKey: "k"},
	})
	if err == nil {
		t.Fatal("slow save succeeded")
	}
	if IsStateError(err) {
		t.Fatalf("budget expiry classified as a refusal: %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("budget expiry lost its identity: %v", err)
	}
}

// TestOperationBudgetIncludesSerializationWait: a request queued past
// its budget must not execute once it acquires the lock.
func TestOperationBudgetIncludesSerializationWait(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.operationBudget = 100 * time.Millisecond
	probed := false
	m.probe = func(context.Context, string, string) (string, error) {
		probed = true
		return "1.3.0", nil
	}

	m.mu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := m.Save(context.Background(), apitypes.PutMemoryRequest{
			Mode:     apitypes.MemoryModeExternal,
			External: apitypes.PutMemoryExternal{BaseURL: "https://h.example", APIKey: "k"},
		})
		done <- err
	}()
	// The budget expires while the request waits for the lock.
	time.Sleep(250 * time.Millisecond)
	m.mu.Unlock()

	err := <-done
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued save error = %v", err)
	}
	if probed {
		t.Error("queued save executed after its budget expired")
	}
}

// TestCloseHonorsShutdownDeadline: an in-flight transition must not
// extend shutdown past the context.
func TestCloseHonorsShutdownDeadline(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.mu.Lock()
	release := make(chan struct{})
	go func() {
		<-release
		m.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	m.Close(ctx)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Close waited %v for an in-flight transition, want a bounded return", elapsed)
	}
	close(release)
}

// providerRow seeds the provider a local memory model points at.
func providerRow(t *testing.T, m *Manager) {
	t.Helper()
	if _, err := m.sqlDB.Exec(
		`INSERT INTO providers (id, name, base_url) VALUES ('p1','Provider','https://llm.example')`); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
}

// Mode switches replace the setup instead of keeping the dormant half:
// leaving External drops its URL and key, leaving Local drops its
// runtime settings — installed files stay.
func TestSaveSwitchingModesClearsLeavingSetup(t *testing.T) {
	m, store := newTestManager(t, t.TempDir())
	m.probe = func(context.Context, string, string) (string, error) { return "1.3.0", nil }
	ctx := context.Background()

	if _, err := m.Save(ctx, apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://hindsight.example.com", APIKey: "secret"},
	}); err != nil {
		t.Fatalf("save external: %v", err)
	}
	root := t.TempDir()
	writeOwnedHelperRuntime(t, m, root, PinnedHindsightVersion)
	providerRow(t, m)
	if _, err := m.Save(ctx, apitypes.PutMemoryRequest{
		Mode: apitypes.MemoryModeLocal,
		Local: apitypes.PutMemoryLocal{
			RuntimePath: root,
			Model:       &apitypes.ModelEntry{ID: "glm-4.7", ProviderID: "p1"},
		},
	}); err != nil {
		t.Fatalf("save local: %v", err)
	}
	row, err := m.q.GetMemoryConfig(ctx)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if row.Mode != "local" || row.BaseUrl != "" {
		t.Fatalf("after local save = %+v, want local with no base URL", row)
	}
	if has, err := store.Has(ctx, vault.NameRuntime, APIKeyEntry); err != nil || has {
		t.Fatalf("external key survived the switch (has=%v, err=%v)", has, err)
	}

	// Local → External: the runtime settings are replaced, and the
	// installed runtime stays on disk.
	if _, err := m.Save(ctx, apitypes.PutMemoryRequest{
		Mode:     apitypes.MemoryModeExternal,
		External: apitypes.PutMemoryExternal{BaseURL: "https://hindsight.example.com", APIKey: "next"},
	}); err != nil {
		t.Fatalf("save external again: %v", err)
	}
	row, err = m.q.GetMemoryConfig(ctx)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if row.Mode != "external" || row.BaseUrl != "https://hindsight.example.com" ||
		row.RuntimePath != "" || row.InstallIfMissing != 0 ||
		row.Model.Valid || row.ProviderID.Valid {
		t.Fatalf("after external save = %+v, want only the external setup", row)
	}
	if _, err := os.Stat(filepath.Join(root, "bin", "hindsight-api")); err != nil {
		t.Fatalf("installed runtime removed by the switch: %v", err)
	}
}
