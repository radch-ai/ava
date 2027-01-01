package memoryapi

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/memory"
	"github.com/radch-ai/ava/backend/internal/supervisor"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// newManagerService builds the real manager behind the handlers: a
// migrated in-memory database, a real vault, a private data directory.
func newManagerService(t *testing.T) (*memory.Manager, *vault.Store, *sql.DB) {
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
	sup := supervisor.New("memoryapi-test", zerolog.Nop())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = sup.Close(ctx)
	})
	m := memory.New(sqlDB, db.New(sqlDB), store, t.TempDir(), zerolog.Nop(),
		func(context.Context, *apitypes.ModelEntry) (memory.ModelConfig, error) {
			return memory.ModelConfig{}, nil
		}, sup)
	t.Cleanup(func() { m.Close(context.Background()) })
	return m, store, sqlDB
}

// fakeHindsight serves the two calls the manager's real probe makes
// (GetVersion, ListBanks in probe.go) and accepts only the given bearer
// key. The caller closes it.
func fakeHindsight(t *testing.T, key string) *httptest.Server {
	t.Helper()
	serve := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+key {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, body)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/version", serve(`{"api_version":"1.3.0","features":{"observations":true,"mcp":false,"worker":true,"bank_config_api":true,"bank_llm_health":true,"file_upload_api":true,"document_export_api":true,"document_import_api":true,"audit_log":false,"llm_trace":false,"store_document_text":true}}`))
	mux.HandleFunc("/v1/default/banks", serve(`{"banks":[],"total":0,"limit":0,"offset":0}`))
	return httptest.NewServer(mux)
}

// A vault write that fails inside the manager's enabled Save is an
// internal failure: 500 with the fixed text, the cause only in the
// returned error, and nothing of the saved setup touched.
func TestPutEnabledSaveVaultFailureIsASafe500(t *testing.T) {
	m, store, sqlDB := newManagerService(t)
	first := fakeHindsight(t, "old-secret")
	defer first.Close()
	ctx := context.Background()

	rec := serve(Put(m), http.MethodPut, `{"mode":"external","external":{"baseUrl":"`+first.URL+`","apiKey":"old-secret"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("first save status = %d, want 200: %s", rec.Code, rec.Body)
	}

	// The failure lands on the vault insert inside Save's transaction,
	// after the connection probe succeeded.
	if _, err := sqlDB.Exec(`CREATE TRIGGER inject_vault_write_failure
BEFORE INSERT ON vault_entries
WHEN NEW.vault = 'runtime' AND NEW.name = 'memory_hindsight_api_key'
BEGIN SELECT RAISE(ABORT, 'injected vault write failure'); END`); err != nil {
		t.Fatalf("arm trigger: %v", err)
	}
	second := fakeHindsight(t, "new-secret")
	defer second.Close()

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/memory", strings.NewReader(
		`{"mode":"external","external":{"baseUrl":"`+second.URL+`","apiKey":"new-secret"}}`))
	err := Put(m)(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Failed to save memory configuration"}` {
		t.Errorf("body = %s, want the fixed client message only", got)
	}
	if err == nil || !strings.Contains(err.Error(), "injected vault write failure") {
		t.Fatalf("returned error = %v, want the injected cause for the server log", err)
	}
	if memory.IsStateError(err) {
		t.Errorf("internal failure classified as a refusal: %v", err)
	}

	snap, err := m.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Config.Mode != apitypes.MemoryModeExternal || snap.Config.External.BaseURL != first.URL || !snap.Config.External.APIKeySet {
		t.Errorf("saved configuration = %+v, want the previous setup", snap.Config)
	}
	stored, _, err := store.Get(ctx, vault.NameRuntime, memory.APIKeyEntry)
	if err != nil {
		t.Fatalf("read sealed key: %v", err)
	}
	if string(stored) != "old-secret" {
		t.Errorf("stored key = %q, want the previous secret", stored)
	}
}

// Deletion contacts nothing, so a stored key goes away with its server
// down and every other saved field stays.
func TestDeleteAPIKeyWorksWhileTheServerIsUnreachable(t *testing.T) {
	m, store, sqlDB := newManagerService(t)
	srv := fakeHindsight(t, "secret")
	ctx := context.Background()

	rec := serve(Put(m), http.MethodPut, `{"mode":"external","external":{"baseUrl":"`+srv.URL+`","apiKey":"secret"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save status = %d, want 200: %s", rec.Code, rec.Body)
	}

	// An external save leaves model, runtime path and install flag
	// empty; seed them so "unchanged" is a real check of the row.
	if _, err := sqlDB.Exec(`INSERT INTO providers (id, name, base_url) VALUES ('p1','P1','https://p1.example/v1')`); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	if err := db.New(sqlDB).UpdateMemoryConfig(ctx, db.UpdateMemoryConfigParams{
		Mode:             string(apitypes.MemoryModeExternal),
		BaseUrl:          srv.URL,
		RuntimePath:      t.TempDir(),
		InstallIfMissing: 1,
		Model:            sql.NullString{String: "glm-4.7", Valid: true},
		ProviderID:       sql.NullString{String: "p1", Valid: true},
	}); err != nil {
		t.Fatalf("seed settings row: %v", err)
	}
	before, err := m.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	srv.Close() // the saved endpoint is unreachable from here on

	rec = serve(DeleteAPIKey(m), http.MethodDelete, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", rec.Code, rec.Body)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body = %s, want empty", rec.Body)
	}

	after, err := m.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if after.Config.External.APIKeySet {
		t.Error("apiKeySet stayed true")
	}
	want := before.Config
	want.External.APIKeySet = false
	if !reflect.DeepEqual(after.Config, want) {
		t.Errorf("configuration = %+v, want %+v", after.Config, want)
	}
	if has, err := store.Has(ctx, vault.NameRuntime, memory.APIKeyEntry); err != nil || has {
		t.Errorf("vault entry survived (has=%v, err=%v)", has, err)
	}

	rec = serve(DeleteAPIKey(m), http.MethodDelete, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("second delete status = %d, want 204: %s", rec.Code, rec.Body)
	}
}
