package backend_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radch-ai/ava/backend/apitypes"
)

// Contract fixture only; the opt-in browser suite proves real Hindsight compatibility.
func memoryAuthServer(t *testing.T, key string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key == "" && r.Header.Get("Authorization") != "" {
			t.Error("keyless request carried Authorization")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			_, _ = w.Write([]byte(`{"api_version":"1.3.0","features":{"observations":true,"mcp":false,"worker":true,"bank_config_api":true,"bank_llm_health":true,"file_upload_api":true,"document_export_api":true,"document_import_api":true,"audit_log":false,"llm_trace":false,"store_document_text":true}}`))
		case "/v1/default/banks":
			_, _ = w.Write([]byte(`{"banks":[],"total":0,"limit":0,"offset":0}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestMemoryHTTPKeylessAndProtectedPersistence(t *testing.T) {
	router := memoryRouter(t)
	keyless := memoryAuthServer(t, "")
	const key = "acceptance-secret-not-returned"
	protected := memoryAuthServer(t, key)
	request := func(method, path string, draft apitypes.PutMemoryRequest) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(draft)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		var req *http.Request
		if method == http.MethodGet {
			req = httptest.NewRequest(method, path, nil)
		} else {
			req = httptest.NewRequest(method, path, bytes.NewReader(body))
		}
		router.ServeHTTP(rec, req)
		if bytes.Contains(rec.Body.Bytes(), []byte(key)) {
			t.Fatal("memory response exposed supplied credential")
		}
		return rec
	}
	snapshot := func() apitypes.MemoryConfig {
		t.Helper()
		rec := request(http.MethodGet, "/memory", apitypes.PutMemoryRequest{})
		var out apitypes.GetMemoryResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatal("cannot read saved memory configuration")
		}
		return out.Config
	}
	draft := apitypes.PutMemoryRequest{Mode: apitypes.MemoryModeExternal, External: apitypes.PutMemoryExternal{BaseURL: keyless.URL}}
	if rec := request(http.MethodPost, "/memory/test", draft); rec.Code != http.StatusOK {
		t.Fatalf("keyless test status = %d", rec.Code)
	} else {
		var result apitypes.MemoryTestResult
		if json.Unmarshal(rec.Body.Bytes(), &result) != nil || !result.OK {
			t.Fatalf("keyless test rejected an unauthenticated server: %s", result.Message)
		}
	}
	if snapshot().Mode != apitypes.MemoryModeOff {
		t.Fatal("draft test persisted configuration")
	}
	if request(http.MethodPut, "/memory", draft).Code != http.StatusOK {
		t.Fatal("keyless save failed")
	}
	if got := snapshot(); got.External.APIKeySet || got.External.BaseURL != keyless.URL {
		t.Fatal("keyless save invented a credential or lost its URL")
	}
	draft.External.BaseURL = protected.URL
	for _, supplied := range []string{"", "wrong-key"} {
		draft.External.APIKey = supplied
		rec := request(http.MethodPost, "/memory/test", draft)
		var result apitypes.MemoryTestResult
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.OK {
			t.Fatal("protected test accepted absent/wrong credentials or returned session 401")
		}
		if request(http.MethodPut, "/memory", draft).Code != http.StatusBadRequest {
			t.Fatal("protected save accepted absent/wrong credentials")
		}
		if got := snapshot(); got.External.APIKeySet || got.External.BaseURL != keyless.URL {
			t.Fatal("failed protected save replaced the previous configuration")
		}
	}
	draft.External.APIKey = key
	if request(http.MethodPut, "/memory", draft).Code != http.StatusOK {
		t.Fatal("protected save rejected correct credentials")
	}
	draft.External.APIKey = ""
	if request(http.MethodPut, "/memory", draft).Code != http.StatusOK {
		t.Fatal("blank-key save did not reuse the stored credential")
	}
	if got := snapshot(); !got.External.APIKeySet || got.External.BaseURL != protected.URL {
		t.Fatal("stored-key configuration did not survive reload")
	}
}
