package gateway_test

// Wire fixtures for the gateway package tests: a provider registration
// needs a listing and a save-time probe, and the bridge wire tests need
// an endpoint that answers generation requests with a chosen status and
// body. Runs served by modeldouble never touch these endpoints.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
)

// wireServer answers the protocol's listing and save-time probe under
// /fixture. Any other POST is recorded and answered with status and
// body; status 0 answers 404 instead.
func wireServer(t *testing.T, protocol apitypes.ProviderProtocol, status int, body string) (baseURL string, bodies *[]string) {
	t.Helper()
	prefix := fmt.Sprintf("/fixture/%d", wireFixtureSeq.Add(1))
	var (
		mu   sync.Mutex
		seen []string
	)
	record := func(b []byte) {
		mu.Lock()
		seen = append(seen, string(b))
		mu.Unlock()
	}
	listing := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		if protocol == apitypes.ProviderProtocolAnthropic {
			_, _ = io.WriteString(w, `{"data":[{"id":"test-model","type":"model","display_name":"test-model","max_input_tokens":8192,"max_tokens":4096}],"has_more":false}`)
			return
		}
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"test-model","object":"model","context_length":8192}]}`)
	}
	probe := func(w http.ResponseWriter, b []byte) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(b, &req)
		w.Header().Set("Content-Type", "application/json")
		if protocol == apitypes.ProviderProtocolAnthropic {
			_, _ = fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant","model":%q,"content":[],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`, req.Model)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":"resp_1","object":"response","created_at":0,"model":%q,"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`, req.Model)
	}
	generation := func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		record(b)
		if status == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	isProbe := func(b []byte) bool {
		if protocol == apitypes.ProviderProtocolAnthropic {
			var req struct {
				MaxTokens int `json:"max_tokens"`
				Messages  []struct {
					Role    string `json:"role"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"messages"`
			}
			if json.Unmarshal(b, &req) != nil || req.MaxTokens != 1 || len(req.Messages) != 1 ||
				req.Messages[0].Role != "user" || len(req.Messages[0].Content) != 1 ||
				req.Messages[0].Content[0].Text != "ping" {
				return false
			}
			return true
		}
		var req struct {
			Input           json.RawMessage `json:"input"`
			MaxOutputTokens *int            `json:"max_output_tokens"`
		}
		if json.Unmarshal(b, &req) != nil || req.MaxOutputTokens == nil || *req.MaxOutputTokens != 16 {
			return false
		}
		return strings.TrimSpace(string(req.Input)) == `"ping"`
	}

	post := func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if isProbe(b) {
			probe(w, b)
			return
		}
		generation(w, r)
	}
	mux := http.NewServeMux()
	if protocol == apitypes.ProviderProtocolAnthropic {
		mux.HandleFunc("GET "+prefix+"/v1/models", func(w http.ResponseWriter, _ *http.Request) { listing(w) })
		mux.HandleFunc("POST "+prefix+"/v1/messages", post)
	} else {
		mux.HandleFunc("GET "+prefix+"/models", func(w http.ResponseWriter, _ *http.Request) { listing(w) })
		mux.HandleFunc("POST "+prefix+"/responses", post)
	}
	mux.HandleFunc(prefix+"/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + prefix, &seen
}

// wireFixtureSeq hands each fixture a unique mount prefix: the backend's
// listing cache is keyed by protocol, base URL and key digest, and a
// closed httptest server's port can be reused.
var wireFixtureSeq atomic.Int64

// listingEndpoint serves only what a provider registration needs — the
// OpenAI listing and the save-time probe — for runs served by a model
// double.
func listingEndpoint(t *testing.T) string {
	t.Helper()
	base, _ := wireServer(t, apitypes.ProviderProtocolOpenAIResponses, 0, "")
	return base
}

// inputText renders one call's input for substring checks: roles, text,
// tool-call names and arguments, tool-result text.
func inputText(c modeldouble.Call) string {
	var b strings.Builder
	for i, m := range c.Input {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(string(m.Role))
		b.WriteString(":")
		for _, blk := range m.ContentBlocks {
			if blk == nil {
				continue
			}
			switch {
			case blk.UserInputText != nil:
				b.WriteString(blk.UserInputText.Text)
			case blk.AssistantGenText != nil:
				b.WriteString(blk.AssistantGenText.Text)
			case blk.Reasoning != nil:
				b.WriteString(blk.Reasoning.Text)
				b.WriteString(blk.Reasoning.Signature)
			case blk.FunctionToolCall != nil:
				b.WriteString(blk.FunctionToolCall.Name)
				b.WriteString(blk.FunctionToolCall.Arguments)
			case blk.FunctionToolResult != nil:
				b.WriteString(blk.FunctionToolResult.Name)
				for _, c := range blk.FunctionToolResult.Content {
					if c != nil && c.Text != nil {
						b.WriteString(c.Text.Text)
					}
				}
			}
		}
	}
	return b.String()
}

// scriptedModel is one fixture provider: its in-process model double and
// the endpoint its provider row registers against. A nil Model means the
// gateway uses the real bridges against the registered endpoint.
type scriptedModel struct {
	*modeldouble.Model
	url string
}

// URL is the endpoint the provider row registers against.
func (s scriptedModel) URL() string { return s.url }

// Factory is the lane model factory; nil selects the production bridges.
func (s scriptedModel) Factory() agent.ModelFactory {
	if s.Model == nil {
		return nil
	}
	return s.Model.Factory()
}

// bodies returns each recorded call's input as a searchable string.
func (s scriptedModel) bodies() []string {
	if s.Model == nil {
		return nil
	}
	calls := s.Calls()
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, inputText(c))
	}
	return out
}

// newScriptedModel starts a fixture endpoint and loads its script.
func newScriptedModel(t *testing.T, replies ...modeldouble.Reply) scriptedModel {
	t.Helper()
	return scriptedModel{Model: modeldouble.New(replies...), url: listingEndpoint(t)}
}

// scriptedLLM serves one scripted text answer per request, in order,
// holding the last answer for a few further calls.
func scriptedLLM(t *testing.T, answers ...string) scriptedModel {
	t.Helper()
	replies := make([]modeldouble.Reply, 0, len(answers)+3)
	for _, answer := range answers {
		replies = append(replies, modeldouble.Say(answer))
	}
	last := answers[len(answers)-1]
	for range 3 {
		replies = append(replies, modeldouble.Say(last))
	}
	return newScriptedModel(t, replies...)
}

// dialGatewayModel builds and serves one gateway over a pre-booted
// backend stack whose runs are served by m's model double (or, when m
// has no double, by the production bridges against m's endpoint).
func dialGatewayModel(t *testing.T, s *journalStack, cfg *gateway.Config, m scriptedModel) *journalGateway {
	t.Helper()
	if cfg == nil {
		cfg = &gateway.Config{}
	}
	if cfg.Journal == nil {
		cfg.Journal = s.runs
	}
	if cfg.ActiveThreadID == nil {
		cfg.ActiveThreadID = s.runs.ActiveThreadID
	}
	handler, err := gateway.NewWithModelFactory(cfg, zerolog.Nop(), m.Factory())
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &journalGateway{url: server.URL, sqlDB: s.sqlDB, runs: s.runs}
}
