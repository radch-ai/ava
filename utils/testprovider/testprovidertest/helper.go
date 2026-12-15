// Package testprovidertest serves a provider fixture session on its own
// loopback listener and hands tests a handle to it. Imported only by tests.
package testprovidertest

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/radch-ai/ava/utils/testprovider"
)

// mountPrefix is where each session answers on its listener: a non-root
// base path, so provider URL normalization runs with a prefix too.
const mountPrefix = "/fixture"

// StartSession serves a fake provider on its own loopback listener with the
// config's protocol, listing and initial script, and keeps its request
// recording. The session and listener end with the test.
func StartSession(t testing.TB, cfg testprovider.SessionConfig) *Provider {
	t.Helper()
	cfg.RecordRequests = true
	sess, err := testprovider.NewSession(cfg)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	mux := http.NewServeMux()
	sess.Mount(mux, mountPrefix)
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		sess.Close()
		ts.Close()
	})
	return &Provider{Session: sess, url: ts.URL + mountPrefix}
}

// Session is the OpenAI shorthand: one test-model session with an 8192
// context window, no required key.
func Session(t testing.TB, replies ...testprovider.Reply) *Provider {
	t.Helper()
	return StartSession(t, testprovider.SessionConfig{
		Protocol: testprovider.ProtocolOpenAI,
		Models:   []testprovider.ModelSpec{{ID: "test-model", Context: 8192}},
		Replies:  replies,
	})
}

// Provider is one fake provider: its session and the base URL the SDKs
// talk to.
type Provider struct {
	*testprovider.Session
	url string
}

// URL is the session's base URL. The SDK appends the protocol's
// operation path to it.
func (s *Provider) URL() string { return s.url }

// SaveProvider saves a provider through the API's provider-save route —
// POST /providers on a mount-relative backend handler, the route the UI
// calls under /api — and returns the minted id. A rejected save fails the
// test with the response body.
func SaveProvider(t testing.TB, api http.Handler, baseURL, protocol, name, apiKey string) string {
	t.Helper()
	id, status, body := saveProvider(api, baseURL, protocol, name, apiKey)
	if status != http.StatusCreated || id == "" {
		t.Fatalf("save provider %q: %d %s", name, status, body)
	}
	return id
}

// saveProvider posts the save body and reports the reply, so the helper's
// own test can check a rejection without failing the test.
func saveProvider(api http.Handler, baseURL, protocol, name, apiKey string) (id string, status int, body string) {
	// Four strings cannot fail to marshal.
	payload, _ := json.Marshal(struct {
		Name     string `json:"name"`
		BaseURL  string `json:"baseUrl"`
		Protocol string `json:"protocol"`
		APIKey   string `json:"apiKey"`
	}{name, baseURL, protocol, apiKey})
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/providers", bytes.NewReader(payload)))
	body = strings.TrimSpace(rec.Body.String())
	if rec.Code == http.StatusCreated {
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(body), &created); err == nil {
			id = created.ID
		}
	}
	return id, rec.Code, body
}
