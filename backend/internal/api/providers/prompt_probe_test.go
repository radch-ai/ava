package providers

// The save-time prompt probe: one minimal request to the provider's model
// endpoint per protocol, the pass rule (2xx and 429 pass), and the
// fixture that answers listings and probes behind one base URL.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/radch-ai/ava/backend/apitypes"
)

// probeServerOpts shapes probeServer: key "" means keyless (no credential
// expected; any credential sent is recorded as auth=yes); any other key
// means GET …/models answers 401 unless the request carries it;
// listingStatus is 200 or 404 (0 = 200); probe returns the status for a
// POST to the model endpoint per model (nil = 200). probeBody is the
// probe answer for any status; a non-2xx status without it gets a fixed
// error body. probeContentType overrides the probe answer's content
// type.
type probeServerOpts struct {
	key              string
	listingStatus    int
	listing          string
	probe            func(model string) int
	probeBody        string
	probeContentType string
}

// probeServer answers both listings (GET …/models, GET …/v1/models) and
// the probe (POST …/responses, POST …/v1/messages) behind one base URL.
// Every request is recorded — "GET /v1/models[?query] auth=yes|no" and
// "POST /v1/responses model=<id> auth=yes|no body=<json>" — never a key.
func probeServer(t *testing.T, o probeServerOpts) (base string, requests *[]string) {
	t.Helper()
	listingStatus := o.listingStatus
	if listingStatus == 0 {
		listingStatus = http.StatusOK
	}
	var mu sync.Mutex
	reqs := []string{}
	record := func(line string) {
		mu.Lock()
		reqs = append(reqs, line)
		mu.Unlock()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		auth := r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != ""
		if o.key != "" {
			auth = r.Header.Get("Authorization") == "Bearer "+o.key || r.Header.Get("x-api-key") == o.key
		}
		authLabel := "no"
		if auth {
			authLabel = "yes"
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && path == "/v1/models":
			target := path
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			record(fmt.Sprintf("GET %s auth=%s", target, authLabel))
			if listingStatus != http.StatusOK {
				w.WriteHeader(listingStatus)
				_, _ = w.Write([]byte(`{}`))
				return
			}
			if o.key != "" && !auth {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid key"}}`))
				return
			}
			_, _ = w.Write([]byte(o.listing))
		case r.Method == http.MethodPost && (path == "/v1/responses" || path == "/v1/messages"):
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &body)
			record(fmt.Sprintf("POST %s model=%s auth=%s body=%s", path, body.Model, authLabel, strings.TrimSpace(string(raw))))
			status := http.StatusOK
			if o.probe != nil {
				status = o.probe(body.Model)
			}
			if o.probeContentType != "" {
				w.Header().Set("Content-Type", o.probeContentType)
			}
			if status < 200 || status > 299 {
				w.WriteHeader(status)
				if o.probeBody != "" {
					_, _ = w.Write([]byte(o.probeBody))
					return
				}
				_, _ = w.Write([]byte(`{"error":{"message":"probe rejected"}}`))
				return
			}
			if status != http.StatusOK {
				w.WriteHeader(status)
			}
			if o.probeBody != "" {
				_, _ = w.Write([]byte(o.probeBody))
				return
			}
			if path == "/v1/responses" {
				_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":0,"model":"` +
					body.Model + `","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"` +
				body.Model + `","content":[],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`))
		default:
			record(fmt.Sprintf("%s %s", r.Method, path))
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		evictModelCacheForURL(srv.URL)
		srv.Close()
	})
	return srv.URL, &reqs
}

// evictModelCacheForURL drops every cached listing under one fixture's
// base URL. The cache is keyed by URL, and a later test's server can land
// on the same ephemeral port, so a leftover entry would answer for it.
func evictModelCacheForURL(baseURL string) {
	modelCacheMu.Lock()
	defer modelCacheMu.Unlock()
	for key := range modelCache {
		parts := strings.SplitN(key, "\x00", 3)
		if len(parts) == 3 && (parts[1] == baseURL || strings.HasPrefix(parts[1], baseURL+"/")) {
			delete(modelCache, key)
		}
	}
}

// posts filters recorded requests to the probe's POSTs.
func posts(requests []string) []string {
	var out []string
	for _, line := range requests {
		if strings.HasPrefix(line, "POST ") {
			out = append(out, line)
		}
	}
	return out
}

// bodyOf decodes the recorded JSON body of one POST line.
func bodyOf(t *testing.T, line string) map[string]any {
	t.Helper()
	at := strings.Index(line, " body=")
	if at < 0 {
		t.Fatalf("recorded line %q carries no body", line)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(line[at+len(" body="):]), &body); err != nil {
		t.Fatalf("decode recorded body from %q: %v", line, err)
	}
	return body
}

// listOnlyBase is a keyless OpenAI-protocol base URL whose server answers
// a one-model listing and a 200 probe — the fixture for tests that only
// need a provider to save.
func listOnlyBase(t *testing.T) string {
	t.Helper()
	base, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})
	return base + "/v1"
}

// probeFixture carries a base URL for API tests that only need the
// .URL() shape.
type probeFixture struct{ url string }

func (f probeFixture) URL() string { return f.url }

// keyedProbe is the keyed OpenAI-compatible fixture for API tests: key
// k-1, listing live-z and live-a (unsorted), probe 200.
func keyedProbe(t *testing.T) probeFixture {
	t.Helper()
	base, _ := probeServer(t, probeServerOpts{key: "k-1", listing: `{"data":[{"id":"live-z"},{"id":"live-a"}]}`})
	return probeFixture{url: base + "/v1"}
}

// keylessProbe is the no-auth OpenAI-compatible fixture for API tests:
// listing local-m2 and local-m1 (unsorted), probe 200.
func keylessProbe(t *testing.T) probeFixture {
	t.Helper()
	base, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"local-m2"},{"id":"local-m1"}]}`})
	return probeFixture{url: base + "/v1"}
}

// anthropicProbe is the no-auth Anthropic-compatible fixture for API
// tests: listing claude-m, probe 200. Its base is the server root (the
// SDK appends /v1/models and /v1/messages).
func anthropicProbe(t *testing.T) probeFixture {
	t.Helper()
	base, _ := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"claude-m"}]}`})
	return probeFixture{url: base}
}

// saveProvider saves a provider through the providers route table — POST
// /providers, the route the UI calls under /api — and returns the minted
// id. A rejected save fails the test with the status and body.
func saveProvider(t *testing.T, api http.Handler, baseURL, protocol, name, apiKey string) string {
	t.Helper()
	// Four strings cannot fail to marshal.
	payload, _ := json.Marshal(struct {
		Name     string `json:"name"`
		BaseURL  string `json:"baseUrl"`
		Protocol string `json:"protocol"`
		APIKey   string `json:"apiKey"`
	}{name, baseURL, protocol, apiKey})
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/providers", bytes.NewReader(payload)))
	body := strings.TrimSpace(rec.Body.String())
	var id string
	if rec.Code == http.StatusCreated {
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(body), &created); err == nil {
			id = created.ID
		}
	}
	if rec.Code != http.StatusCreated || id == "" {
		t.Fatalf("save provider %q: %d %s", name, rec.Code, body)
	}
	return id
}

func TestProbePromptOpenAIRequestShape(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{key: "k-1", listing: `{"data":[{"id":"m1"}]}`})

	if err := probePrompt(t.Context(), base+"/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, "m1"); err != nil {
		t.Fatalf("probePrompt: %v", err)
	}

	sent := posts(*requests)
	if len(sent) != 1 {
		t.Fatalf("probe POSTs = %d (%v), want one", len(sent), sent)
	}
	if !strings.HasPrefix(sent[0], "POST /v1/responses model=m1 auth=yes ") {
		t.Fatalf("probe line = %q, want POST /v1/responses model=m1 auth=yes", sent[0])
	}
	body := bodyOf(t, sent[0])
	if body["model"] != "m1" {
		t.Errorf("model = %v, want m1", body["model"])
	}
	if body["input"] != "ping" {
		t.Errorf("input = %v, want the string \"ping\"", body["input"])
	}
	if body["max_output_tokens"] != float64(16) {
		t.Errorf("max_output_tokens = %v, want 16", body["max_output_tokens"])
	}
	if _, ok := body["stream"]; ok {
		t.Errorf("body carries stream: %v", body)
	}
}

func TestProbePromptAnthropicRequestShape(t *testing.T) {
	// The Anthropic SDK appends its own /v1/messages to the base URL.
	base, requests := probeServer(t, probeServerOpts{key: "k-1", listing: `{"data":[{"id":"m1"}]}`})

	if err := probePrompt(t.Context(), base, "k-1", apitypes.ProviderProtocolAnthropic, "m1"); err != nil {
		t.Fatalf("probePrompt: %v", err)
	}

	sent := posts(*requests)
	if len(sent) != 1 {
		t.Fatalf("probe POSTs = %d (%v), want one", len(sent), sent)
	}
	if !strings.HasPrefix(sent[0], "POST /v1/messages model=m1 auth=yes ") {
		t.Fatalf("probe line = %q, want POST /v1/messages model=m1 auth=yes", sent[0])
	}
	body := bodyOf(t, sent[0])
	if body["model"] != "m1" {
		t.Errorf("model = %v, want m1", body["model"])
	}
	if body["max_tokens"] != float64(1) {
		t.Errorf("max_tokens = %v, want 1", body["max_tokens"])
	}
	messages, _ := body["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("messages = %v, want one", body["messages"])
	}
	message, _ := messages[0].(map[string]any)
	if message["role"] != "user" {
		t.Errorf("messages[0].role = %v, want user", message["role"])
	}
	content, _ := message["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("messages[0].content = %v, want one block", message["content"])
	}
	block, _ := content[0].(map[string]any)
	if block["text"] != "ping" {
		t.Errorf("messages[0].content[0].text = %v, want ping", block["text"])
	}
}

func TestProbePromptKeylessSendsNoCredential(t *testing.T) {
	// Ambient credentials must never ride a keyless probe.
	t.Setenv("OPENAI_API_KEY", "env-openai")
	t.Setenv("ANTHROPIC_API_KEY", "env-anthropic")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "env-anthropic-token")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
	base, requests := probeServer(t, probeServerOpts{listing: `{"data":[{"id":"m1"}]}`})

	if err := probePrompt(t.Context(), base+"/v1", "", apitypes.ProviderProtocolOpenAIResponses, "m1"); err != nil {
		t.Fatalf("openai keyless probePrompt: %v", err)
	}
	if err := probePrompt(t.Context(), base, "", apitypes.ProviderProtocolAnthropic, "m1"); err != nil {
		t.Fatalf("anthropic keyless probePrompt: %v", err)
	}

	for _, line := range posts(*requests) {
		if !strings.Contains(line, " auth=no ") {
			t.Errorf("line = %q, want auth=no (no credential on a keyless probe)", line)
		}
	}
}

func TestProbePromptPassesOn2xxAnd429(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusCreated, http.StatusTooManyRequests} {
		base, _ := probeServer(t, probeServerOpts{
			key:     "k-1",
			listing: `{"data":[{"id":"m1"}]}`,
			probe:   func(string) int { return status },
		})
		if err := probePrompt(t.Context(), base+"/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, "m1"); err != nil {
			t.Errorf("probe on HTTP %d = %v, want nil", status, err)
		}
	}
}

func TestProbePromptFailsWithProviderMessage(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
		base, _ := probeServer(t, probeServerOpts{
			key:     "k-1",
			listing: `{"data":[{"id":"m1"}]}`,
			probe:   func(string) int { return status },
		})
		err := probePrompt(t.Context(), base+"/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, "m1")
		if err == nil {
			t.Fatalf("probe on HTTP %d = nil, want failure", status)
		}
		var statusErr *probeStatusError
		if !errors.As(err, &statusErr) {
			t.Fatalf("probe on HTTP %d = %v (%T), want *probeStatusError", status, err, err)
		}
		if statusErr.status != status {
			t.Errorf("status = %d, want %d", statusErr.status, status)
		}
		for _, want := range []string{`model "m1"`, fmt.Sprintf("HTTP %d", status), "probe rejected"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want it to name %q", err, want)
			}
		}
	}
}

func TestProbePromptUnreachable(t *testing.T) {
	err := probePrompt(t.Context(), "http://127.0.0.1:1/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, "m1")
	if err == nil || !strings.Contains(err.Error(), "could not reach") {
		t.Fatalf("unreachable probe = %v, want could-not-reach failure", err)
	}
}

func TestProbePromptDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()

	err := probePrompt(t.Context(), srv.URL+"/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, "m1")
	if err == nil {
		t.Fatal("redirected probe = nil, want failure")
	}
	if !strings.Contains(err.Error(), `model "m1"`) {
		t.Errorf("redirected probe = %v, want it to name the model", err)
	}
	if hits.Load() != 0 {
		t.Errorf("redirect target hit %d times, want 0", hits.Load())
	}
}

// probeBase is the base URL a probe needs for protocol so both SDKs hit
// the fixture's POST routes: OpenAI appends /responses under /v1,
// Anthropic appends /v1/messages to the root.
func probeBase(t *testing.T, protocol apitypes.ProviderProtocol, o probeServerOpts) string {
	t.Helper()
	base, _ := probeServer(t, o)
	if protocol == apitypes.ProviderProtocolAnthropic {
		return base
	}
	return base + "/v1"
}

func TestProbePromptRejectsErrorBodyWithOKStatus(t *testing.T) {
	for _, protocol := range []apitypes.ProviderProtocol{apitypes.ProviderProtocolOpenAIResponses, apitypes.ProviderProtocolAnthropic} {
		base := probeBase(t, protocol, probeServerOpts{
			probeBody: `{"code":1001,"msg":"Authentication parameter not received in Header","success":false}`,
		})
		err := probePrompt(t.Context(), base, "", protocol, "m1")
		if err == nil {
			t.Fatalf("%s: probe on HTTP 200 with an error body = nil, want failure", protocol)
		}
		for _, want := range []string{`model "m1"`, "provider answered with an error instead of a response",
			"Authentication parameter not received in Header"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error = %q, want it to name %q", protocol, err, want)
			}
		}
	}
}

func TestProbePromptRejectsEmptyAnswer(t *testing.T) {
	for _, protocol := range []apitypes.ProviderProtocol{apitypes.ProviderProtocolOpenAIResponses, apitypes.ProviderProtocolAnthropic} {
		base := probeBase(t, protocol, probeServerOpts{probeBody: `{}`})
		err := probePrompt(t.Context(), base, "", protocol, "m1")
		if err == nil {
			t.Fatalf("%s: probe on HTTP 200 with an empty answer = nil, want failure", protocol)
		}
		for _, want := range []string{`model "m1"`, "provider answered HTTP 200 without a response"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error = %q, want it to name %q", protocol, err, want)
			}
		}
	}
}

func TestProbePromptAcceptsCappedAnswers(t *testing.T) {
	// A capped answer is cut short, not an error: it still counts as
	// received.
	openai := probeBase(t, apitypes.ProviderProtocolOpenAIResponses, probeServerOpts{
		probeBody: `{"id":"resp_1","object":"response","created_at":0,"model":"m1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[],"usage":{"input_tokens":1,"output_tokens":16,"total_tokens":17}}`,
	})
	if err := probePrompt(t.Context(), openai, "", apitypes.ProviderProtocolOpenAIResponses, "m1"); err != nil {
		t.Errorf("openai incomplete answer = %v, want nil", err)
	}
	anthropic := probeBase(t, apitypes.ProviderProtocolAnthropic, probeServerOpts{
		probeBody: `{"id":"msg_1","type":"message","role":"assistant","model":"m1","content":[],"stop_reason":"max_tokens","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`,
	})
	if err := probePrompt(t.Context(), anthropic, "", apitypes.ProviderProtocolAnthropic, "m1"); err != nil {
		t.Errorf("anthropic max_tokens answer = %v, want nil", err)
	}
}

// An echoing provider must not send the sealed key back through the
// error line: the key is replaced wherever upstream text appears —
// including before the 200-byte cut splits a long message.
func TestProbePromptOmitsKeyFromRejection(t *testing.T) {
	const key = "sekret-9"
	bodies := []struct {
		name, body string
		absent     string
		stars      bool // the replacement marker fits inside the 200-byte window
	}{
		{"echo", `{"error":{"message":"rejected key ` + key + `"}}`, key, true},
		// The key starts at byte 194 of the message: a cut before the scrub
		// would leave the fragment "sekret" behind.
		{"straddle", `{"error":{"message":"` + strings.Repeat("x", 193) + ` ` + key + ` tail"}}`, "sekret", false},
	}
	for _, protocol := range []apitypes.ProviderProtocol{apitypes.ProviderProtocolOpenAIResponses, apitypes.ProviderProtocolAnthropic} {
		for _, b := range bodies {
			for _, status := range []int{http.StatusUnauthorized, http.StatusOK} {
				base := probeBase(t, protocol, probeServerOpts{
					probe:     func(string) int { return status },
					probeBody: b.body,
				})
				err := probePrompt(t.Context(), base, key, protocol, "m1")
				if err == nil {
					t.Fatalf("%s %s on HTTP %d with an echoing body = nil, want failure", protocol, b.name, status)
				}
				if strings.Contains(err.Error(), b.absent) || (b.stars && !strings.Contains(err.Error(), "***")) {
					t.Errorf("%s %s on HTTP %d: error = %q, want the key replaced", protocol, b.name, status, err)
				}
			}
		}
	}
}

// The cause on the unreadable branch is upstream text (the content type
// it names): it is capped like every other upstream message.
func TestProbePromptUnreadableCauseIsCapped(t *testing.T) {
	for _, protocol := range []apitypes.ProviderProtocol{apitypes.ProviderProtocolOpenAIResponses, apitypes.ProviderProtocolAnthropic} {
		base := probeBase(t, protocol, probeServerOpts{
			probeContentType: "text/plain; " + strings.Repeat("x", 400),
		})
		err := probePrompt(t.Context(), base, "", protocol, "m1")
		if err == nil {
			t.Fatalf("%s: non-JSON probe answer = nil, want failure", protocol)
		}
		prefix := fmt.Sprintf("model %q: unreadable response from %s: ", "m1", redactedURL(base))
		if cause := strings.TrimPrefix(err.Error(), prefix); !strings.HasPrefix(err.Error(), prefix) || len(cause) > 200 {
			t.Errorf("%s: error = %q, want a cause capped at 200 bytes", protocol, err)
		}
	}
}

// The SDKs read anything under 400 as an answer, so a redirect they did
// not follow whose body looks like a response would verify a connection
// that is not usable: the status is checked before the body.
func TestProbePromptRejectsRedirectWithJSONBody(t *testing.T) {
	for _, protocol := range []apitypes.ProviderProtocol{apitypes.ProviderProtocolOpenAIResponses, apitypes.ProviderProtocolAnthropic} {
		for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
			http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			base := probeBase(t, protocol, probeServerOpts{
				probe:     func(string) int { return status },
				probeBody: `{"id":"x","status":"completed","stop_reason":"end_turn","output":[],"content":[]}`,
			})
			err := probePrompt(t.Context(), base, "", protocol, "m1")
			var statusErr *probeStatusError
			if !errors.As(err, &statusErr) || statusErr.status != status {
				t.Errorf("%s on HTTP %d = %v (%T), want *probeStatusError with that status", protocol, status, err, err)
			}
		}
	}
}

func TestProbePromptRejectsFailedResponse(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"message", `{"id":"resp_1","object":"response","created_at":0,"model":"m1","status":"failed","error":{"code":"server_error","message":"boom"},"output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`, "boom"},
		{"empty error", `{"id":"resp_1","object":"response","created_at":0,"model":"m1","status":"failed","error":{},"output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`, "status failed"},
	} {
		base := probeBase(t, apitypes.ProviderProtocolOpenAIResponses, probeServerOpts{probeBody: tc.body})
		err := probePrompt(t.Context(), base, "", apitypes.ProviderProtocolOpenAIResponses, "m1")
		if err == nil {
			t.Fatalf("%s: probe on a failed response = nil, want failure", tc.name)
		}
		for _, want := range []string{`model "m1"`, "provider answered with an error instead of a response", tc.want} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error = %q, want it to name %q", tc.name, err, want)
			}
		}
	}
}

// The typed Responses error is upstream text too: it is capped like the
// other messages.
func TestProbePromptFailedResponseMessageIsCapped(t *testing.T) {
	body := fmt.Sprintf(`{"id":"resp_1","object":"response","created_at":0,"model":"m1","status":"failed","error":{"code":"server_error","message":%q},"output":[]}`,
		strings.Repeat("x", 400))
	base := probeBase(t, apitypes.ProviderProtocolOpenAIResponses, probeServerOpts{probeBody: body})

	err := probePrompt(t.Context(), base, "", apitypes.ProviderProtocolOpenAIResponses, "m1")

	if err == nil {
		t.Fatalf("probe on a failed response = nil, want failure")
	}
	prefix := `model "m1": provider answered with an error instead of a response: `
	if cause := strings.TrimPrefix(err.Error(), prefix); !strings.HasPrefix(err.Error(), prefix) || len(cause) > 200 {
		t.Errorf("error = %q, want a cause capped at 200 bytes", err)
	}
}

// An empty answer on another 2xx status names that status, not 200.
func TestProbePromptEmptyAnswerNamesItsStatus(t *testing.T) {
	base := probeBase(t, apitypes.ProviderProtocolOpenAIResponses, probeServerOpts{
		probe:     func(string) int { return http.StatusCreated },
		probeBody: `{}`,
	})

	err := probePrompt(t.Context(), base, "", apitypes.ProviderProtocolOpenAIResponses, "m1")

	if err == nil {
		t.Fatalf("probe on HTTP 201 with an empty answer = nil, want failure")
	}
	if want := "provider answered HTTP 201 without a response"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to name %q", err, want)
	}
}
