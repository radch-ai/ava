package memory

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// stubHindsight serves the two calls a probe makes.
func stubHindsight(t *testing.T, key, apiVersion string, bankStatus int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"api_version":%q,"features":{"observations":true,"mcp":false,"worker":true,"bank_config_api":true,"bank_llm_health":true,"file_upload_api":true,"document_export_api":true,"document_import_api":true,"audit_log":false,"llm_trace":false,"store_document_text":true}}`, apiVersion)
	})
	mux.HandleFunc("/v1/default/banks", func(w http.ResponseWriter, r *http.Request) {
		if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if bankStatus != http.StatusOK {
			w.WriteHeader(bankStatus)
			_, _ = w.Write([]byte("boom"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"banks":[],"total":0,"limit":0,"offset":0}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestProbeAcceptsCompatibleAuthenticatedServer(t *testing.T) {
	srv := stubHindsight(t, "secret", "1.3.0", http.StatusOK)

	version, err := probeHindsight(context.Background(), srv.URL, "secret")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if version != "1.3.0" {
		t.Errorf("version = %q, want 1.3.0", version)
	}
}

func TestProbeRejectsWrongKey(t *testing.T) {
	srv := stubHindsight(t, "secret", "1.3.0", http.StatusOK)

	_, err := probeHindsight(context.Background(), srv.URL, "wrong")
	if err == nil || !strings.Contains(err.Error(), "rejected the API key") {
		t.Fatalf("probe error = %v, want key rejection", err)
	}
}

func TestProbeRejectsIncompatibleAPI(t *testing.T) {
	srv := stubHindsight(t, "", "2.0.0", http.StatusOK)

	_, err := probeHindsight(context.Background(), srv.URL, "")
	if err == nil || !strings.Contains(err.Error(), "not compatible") {
		t.Fatalf("probe error = %v, want incompatibility", err)
	}
}

func TestProbeRejectsUnreadyDatabase(t *testing.T) {
	srv := stubHindsight(t, "", "1.3.0", http.StatusServiceUnavailable)

	_, err := probeHindsight(context.Background(), srv.URL, "")
	if err == nil {
		t.Fatal("probe succeeded against an unready service")
	}
}

// TestProbeDoesNotMisclassifyStatusLookalikes pins the exact-match
// classification: a body that merely contains "403"/"401" inside an
// unrelated upstream error must stay a generic connection failure,
// not report the API key as rejected.
func TestProbeDoesNotMisclassifyStatusLookalikes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`upstream pool :4031 drained after 40155 ms`))
	}))
	t.Cleanup(srv.Close)

	_, err := probeHindsight(context.Background(), srv.URL, "secret")
	if err == nil {
		t.Fatal("probe succeeded against a failing service")
	}
	if strings.Contains(err.Error(), "rejected the API key") {
		t.Fatalf("probe error = %v, misclassified a status lookalike", err)
	}
}

func TestCheckAPIVersion(t *testing.T) {
	for _, version := range []string{"1.0.0", "1.3.0", "v1.9.2"} {
		if err := checkAPIVersion(version); err != nil {
			t.Errorf("checkAPIVersion(%q) = %v, want nil", version, err)
		}
	}
	for _, version := range []string{"0.9.0", "2.0.0", "garbage", ""} {
		if err := checkAPIVersion(version); err == nil {
			t.Errorf("checkAPIVersion(%q) = nil, want incompatibility", version)
		}
	}
}

// TestProbeOmitsAuthorizationWithoutKey covers the genuinely keyless
// deployment: with no effective key the probe must omit the
// Authorization header entirely, not send an empty or placeholder
// bearer credential a trusted keyless server would still accept.
func TestProbeOmitsAuthorizationWithoutKey(t *testing.T) {
	serve := func(body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			if _, present := r.Header["Authorization"]; present {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/version", serve(`{"api_version":"1.3.0","features":{"observations":true,"mcp":false,"worker":true,"bank_config_api":true,"bank_llm_health":true,"file_upload_api":true,"document_export_api":true,"document_import_api":true,"audit_log":false,"llm_trace":false,"store_document_text":true}}`))
	mux.HandleFunc("/v1/default/banks", serve(`{"banks":[],"total":0,"limit":0,"offset":0}`))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	version, err := probeHindsight(context.Background(), srv.URL, "")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if version != "1.3.0" {
		t.Errorf("version = %q, want 1.3.0", version)
	}
}

// TestProbeTimeoutIsConnectionFailure: the probe client's own deadline
// is a connection failure, classified without matching message text.
func TestProbeTimeoutIsConnectionFailure(t *testing.T) {
	prev := probeHTTPClient
	probeHTTPClient = &http.Client{Timeout: 100 * time.Millisecond}
	t.Cleanup(func() { probeHTTPClient = prev })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	_, err := probeHindsight(context.Background(), srv.URL, "k")
	if err == nil || !strings.Contains(err.Error(), "did not answer before the connection deadline") {
		t.Fatalf("timeout error = %v, want the connection-deadline message", err)
	}
}

// TestProbeScrubsCredentialBeforeClipping: a key that straddles the
// message cut must not survive as a prefix.
func TestProbeScrubsCredentialBeforeClipping(t *testing.T) {
	key := "sk-live-" + strings.Repeat("a", 32)
	body := strings.Repeat("x", 230) + key + strings.Repeat("y", 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	_, err := probeHindsight(context.Background(), srv.URL, key)
	if err == nil {
		t.Fatal("echoing server accepted")
	}
	if msg := err.Error(); strings.Contains(msg, key) || strings.Contains(msg, key[:12]) {
		t.Fatalf("credential survived clipping: %q", msg)
	}
}
