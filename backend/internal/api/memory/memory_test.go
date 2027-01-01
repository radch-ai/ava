package memoryapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/memory"
)

type fakeService struct {
	snapshot    apitypes.GetMemoryResponse
	snapshotErr error
	testResult  apitypes.MemoryTestResult
	testDelay   time.Duration
	saved       *apitypes.PutMemoryRequest
	saveErr     error
	checkErr    error
	updateErr   error
	deleteErr   error
}

func (f *fakeService) Snapshot(context.Context) (apitypes.GetMemoryResponse, error) {
	return f.snapshot, f.snapshotErr
}

func (f *fakeService) Test(_ context.Context, _ apitypes.PutMemoryRequest) apitypes.MemoryTestResult {
	time.Sleep(f.testDelay)
	return f.testResult
}

func (f *fakeService) Save(_ context.Context, req apitypes.PutMemoryRequest) (apitypes.GetMemoryResponse, error) {
	f.saved = &req
	return f.snapshot, f.saveErr
}

func (f *fakeService) CheckUpdates(context.Context) (apitypes.MemoryUpdateCheckResponse, error) {
	return apitypes.MemoryUpdateCheckResponse{}, f.checkErr
}

func (f *fakeService) DeleteAPIKey(context.Context) error {
	return f.deleteErr
}

func (f *fakeService) ApplyUpdate(context.Context) (apitypes.MemoryUpdateResponse, error) {
	return apitypes.MemoryUpdateResponse{}, f.updateErr
}
func serve(h api.Handler, method, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/memory", strings.NewReader(body))
	rec := httptest.NewRecorder()
	_ = h(rec, req)
	return rec
}

func TestPutDecodesAndReturnsSnapshot(t *testing.T) {
	f := &fakeService{snapshot: apitypes.GetMemoryResponse{
		Config: apitypes.MemoryConfig{Mode: apitypes.MemoryModeOff},
	}}
	rec := serve(Put(f), http.MethodPut, `{"mode":"external","external":{"baseUrl":"https://h.example","apiKey":"secret"}}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	if f.saved == nil || f.saved.External.BaseURL != "https://h.example" || f.saved.External.APIKey != "secret" {
		t.Fatalf("handler passed %+v", f.saved)
	}
	if !strings.Contains(rec.Body.String(), `"mode":"off"`) {
		t.Errorf("body = %s", rec.Body)
	}
}

func TestPutStateRefusalIsA400(t *testing.T) {
	f := &fakeService{saveErr: memory.StateError("Hindsight rejected the API key")}
	rec := serve(Put(f), http.MethodPut, `{"mode":"external","external":{"baseUrl":"https://h.example"}}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"message":"Hindsight rejected the API key"`) {
		t.Errorf("body = %s", rec.Body)
	}
}

// The keyless Local Memory refusal crosses both routes unchanged: Save is
// a 400 carrying the message, Test is a 200 with ok false.
func TestKeylessRefusalCarriesTheMessage(t *testing.T) {
	const msg = "Local Memory requires an API key on the selected model's provider."
	f := &fakeService{saveErr: memory.StateError(msg)}
	rec := serve(Put(f), http.MethodPut, `{"mode":"local"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("put status = %d, want 400", rec.Code)
	}
	if got, want := strings.TrimSpace(rec.Body.String()), `{"message":"`+msg+`"}`; got != want {
		t.Errorf("put body = %s, want %s", got, want)
	}

	f = &fakeService{testResult: apitypes.MemoryTestResult{OK: false, Message: msg}}
	rec = serve(Test(f), http.MethodPost, `{"mode":"local"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("test status = %d, want 200", rec.Code)
	}
	if got, want := strings.TrimSpace(rec.Body.String()), `{"ok":false,"message":"`+msg+`"}`; got != want {
		t.Errorf("test body = %s, want %s", got, want)
	}
}

func TestPutInternalFailureIsAGeneric500(t *testing.T) {
	f := &fakeService{saveErr: errors.New("write memory configuration: pq: connection refused")}
	rec := serve(Put(f), http.MethodPut, `{"mode":"external","external":{"baseUrl":"https://h.example"}}`)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "pq:") {
		t.Errorf("body leaked internal detail: %s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "Failed to save memory configuration") {
		t.Errorf("body = %s", rec.Body)
	}
}

func TestDeleteAPIKeyIs204(t *testing.T) {
	f := &fakeService{}
	rec := serve(DeleteAPIKey(f), http.MethodDelete, "")

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body = %s, want empty", rec.Body)
	}
}

func TestDeleteAPIKeyInternalFailureIsAGeneric500(t *testing.T) {
	f := &fakeService{deleteErr: errors.New("delete vault entry runtime/api-key: disk I/O")}
	rec := serve(DeleteAPIKey(f), http.MethodDelete, "")

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "disk I/O") {
		t.Errorf("body leaked internal detail: %s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "Failed to remove the stored API key") {
		t.Errorf("body = %s", rec.Body)
	}
}

func TestTestConnectionFailureIsAResultNotAnHTTPError(t *testing.T) {
	f := &fakeService{testResult: apitypes.MemoryTestResult{OK: false, Message: "unreachable"}}
	rec := serve(Test(f), http.MethodPost, `{"mode":"external","external":{"baseUrl":"https://h.example"}}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Errorf("body = %s", rec.Body)
	}
}

func TestRejectsOversizedBody(t *testing.T) {
	f := &fakeService{}
	big := `{"mode":"off","external":{"apiKey":"` + strings.Repeat("x", maxBody) + `"}}`
	rec := serve(Put(f), http.MethodPut, big)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if f.saved != nil {
		t.Error("oversized request reached the service")
	}
}

func TestRejectsTrailingDocument(t *testing.T) {
	f := &fakeService{}
	rec := serve(Put(f), http.MethodPut, `{"mode":"off"}{"mode":"external"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if f.saved != nil {
		t.Error("trailing document request reached the service")
	}
}

func TestUpdateInternalFailureIsAGeneric500(t *testing.T) {
	f := &fakeService{checkErr: errors.New("read memory configuration: disk I/O error")}
	rec := serve(CheckUpdates(f), http.MethodPost, "")

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "disk I/O error") {
		t.Errorf("internal detail leaked to the client: %s", rec.Body)
	}
}

func TestUpdateStateRefusalIsA400(t *testing.T) {
	f := &fakeService{updateErr: memory.StateError("this runtime was not installed by ava — updates are not offered")}
	rec := serve(ApplyUpdate(f), http.MethodPost, "")

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "not installed by ava") {
		t.Errorf("body = %s", rec.Body)
	}
}

func TestLongOperationOutlivesServerWriteTimeout(t *testing.T) {
	f := &fakeService{testResult: apitypes.MemoryTestResult{OK: true, Message: "Connected."}}
	f.testDelay = 300 * time.Millisecond

	// The production server allows 15s per response by default. A
	// 100ms ceiling proves the handler's per-request extension: without
	// it the client sees an empty/aborted response.
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.WriteTimeout = 100 * time.Millisecond
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = Test(f)(w, r)
	})
	srv.Start()
	t.Cleanup(srv.Close)

	resp, err := http.Post(srv.URL+"/memory/test", "application/json", strings.NewReader(`{"mode":"off"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 past the server write timeout", resp.StatusCode)
	}
}

func TestGetReportsInternalFailure(t *testing.T) {
	f := &fakeService{snapshotErr: errors.New("db down")}
	rec := serve(Get(f), http.MethodGet, "")

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}
