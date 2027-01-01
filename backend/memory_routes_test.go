package backend_test

// Memory plugin routes: the saved snapshot is served from the real
// store, and a draft connection test is a result, not an HTTP failure.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func memoryRouter(t *testing.T) http.Handler {
	t.Helper()
	handler, _, turns, err := backend.New(testdb.Open(t, true), zerolog.Nop(),
		testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		turns.CloseMemory(ctx)
		turns.CloseTools()
	})
	return handler
}

func TestMemorySnapshotStartsOff(t *testing.T) {
	router := memoryRouter(t)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/memory", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	var out apitypes.GetMemoryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Config.Mode != apitypes.MemoryModeOff {
		t.Errorf("mode = %q, want off", out.Config.Mode)
	}
	if out.Config.External.APIKeySet || out.Config.Local.AvaProvisioned {
		t.Errorf("config = %+v, want no credential and no owned runtime", out.Config)
	}
	if !out.LocalSupported {
		t.Error("localSupported = false on Linux")
	}
}

func TestMemorySaveOffWithoutConnection(t *testing.T) {
	router := memoryRouter(t)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/memory",
		strings.NewReader(`{"mode":"off"}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
}

func TestMemoryTestDraftFailureIsAResult(t *testing.T) {
	router := memoryRouter(t)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/memory/test",
		strings.NewReader(`{"mode":"external","external":{"baseUrl":"not-a-url"}}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	var out apitypes.MemoryTestResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.OK || out.Message == "" {
		t.Errorf("result = %+v, want a failed result with a message", out)
	}
}

func TestMemoryUpdateCheckRefusesNonOwnedRuntime(t *testing.T) {
	router := memoryRouter(t)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/memory/updates/check", nil))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
	}
}
