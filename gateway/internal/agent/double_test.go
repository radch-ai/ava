package agent_test

// The offline fixture harness: each provider is an in-process
// modeldouble.Model the lane's ModelFactory serves, plus the listing and
// save-time probe endpoint the provider row is registered against. No
// wire traffic carries a run.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
)

// double is one fixture provider: the in-process model its runs call and
// the listing+probe endpoint its provider row points at.
type double struct {
	*modeldouble.Model
	t   *testing.T
	url string
}

// modelInputText is one message's wire-relevant text in declaration
// order: visible text, reasoning and signature, tool call names and
// arguments, and tool result name and text.
func modelInputText(m *schema.AgenticMessage) string {
	if m == nil {
		return ""
	}
	var out strings.Builder
	for _, b := range m.ContentBlocks {
		if b == nil {
			continue
		}
		switch {
		case b.UserInputText != nil:
			out.WriteString(b.UserInputText.Text)
		case b.AssistantGenText != nil:
			out.WriteString(b.AssistantGenText.Text)
		case b.Reasoning != nil:
			out.WriteString(b.Reasoning.Text)
			out.WriteString(b.Reasoning.Signature)
		case b.FunctionToolCall != nil:
			out.WriteString(b.FunctionToolCall.Name)
			out.WriteString(b.FunctionToolCall.Arguments)
		case b.FunctionToolResult != nil:
			out.WriteString(b.FunctionToolResult.Name)
			for _, c := range b.FunctionToolResult.Content {
				if c != nil && c.Text != nil {
					out.WriteString(c.Text.Text)
				}
			}
		}
	}
	return out.String()
}

// inputs renders each recorded call's input as one searchable string, in
// message order: "role:text" per message joined with newlines.
func (d *double) inputs() []string {
	calls := d.Calls()
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		var b strings.Builder
		for i, m := range c.Input {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString(string(m.Role))
			b.WriteString(":")
			b.WriteString(modelInputText(m))
		}
		out = append(out, b.String())
	}
	return out
}

// listingModel is one model the fixture's listing reports. Context is
// OpenAI context_length or Anthropic max_input_tokens; Output is
// Anthropic max_tokens.
type listingModel struct {
	ID      string
	Context int
	Output  int
}

// listingEndpoint serves only what a provider registration needs — the
// protocol's listing and its save-time probe — on its own loopback
// listener under a unique /fixture/<n> prefix.
func listingEndpoint(t *testing.T, protocol apitypes.ProviderProtocol, models ...listingModel) string {
	t.Helper()
	prefix := agent.FixturePrefix()
	listing := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		if protocol == apitypes.ProviderProtocolAnthropic {
			data := make([]map[string]any, 0, len(models))
			for _, m := range models {
				entry := map[string]any{"id": m.ID, "type": "model", "display_name": m.ID, "max_input_tokens": nil, "max_tokens": nil}
				if m.Context > 0 {
					entry["max_input_tokens"] = m.Context
				}
				if m.Output > 0 {
					entry["max_tokens"] = m.Output
				}
				data = append(data, entry)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "has_more": false})
			return
		}
		data := make([]map[string]any, 0, len(models))
		for _, m := range models {
			entry := map[string]any{"id": m.ID, "object": "model"}
			if m.Context > 0 {
				entry["context_length"] = m.Context
			}
			data = append(data, entry)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	}
	probe := func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/v1/messages") {
			_, _ = fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant","model":%q,"content":[],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`, body.Model)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":"resp_1","object":"response","created_at":0,"model":%q,"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`, body.Model)
	}

	mux := http.NewServeMux()
	if protocol == apitypes.ProviderProtocolAnthropic {
		mux.HandleFunc("GET "+prefix+"/v1/models", func(w http.ResponseWriter, _ *http.Request) { listing(w) })
		mux.HandleFunc("POST "+prefix+"/v1/messages", probe)
	} else {
		mux.HandleFunc("GET "+prefix+"/models", func(w http.ResponseWriter, _ *http.Request) { listing(w) })
		mux.HandleFunc("POST "+prefix+"/responses", probe)
	}
	mux.HandleFunc(prefix+"/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + prefix
}

// stackLLM starts one OpenAI-protocol fixture listing test-model with an
// 8192 context window and the given replies.
func stackLLM(t *testing.T, replies ...modeldouble.Reply) *double {
	t.Helper()
	return newDouble(t, apitypes.ProviderProtocolOpenAIResponses, []listingModel{{ID: "test-model", Context: 8192}}, replies...)
}

// windowedLLM is stackLLM with an explicit context window.
func windowedLLM(t *testing.T, window int, replies ...modeldouble.Reply) *double {
	t.Helper()
	return newDouble(t, apitypes.ProviderProtocolOpenAIResponses, []listingModel{{ID: "test-model", Context: window}}, replies...)
}

// anthropicLLM starts one Messages-protocol fixture listing test-model
// with an 8192 input limit and a 4096 output limit.
func anthropicLLM(t *testing.T, replies ...modeldouble.Reply) *double {
	t.Helper()
	return newDouble(t, apitypes.ProviderProtocolAnthropic, []listingModel{{ID: "test-model", Context: 8192, Output: 4096}}, replies...)
}

func newDouble(t *testing.T, protocol apitypes.ProviderProtocol, models []listingModel, replies ...modeldouble.Reply) *double {
	t.Helper()
	return &double{
		Model: modeldouble.New(replies...),
		t:     t,
		url:   listingEndpoint(t, protocol, models...),
	}
}

// saveProvider saves a provider through the API's provider-save route —
// POST /providers on a mount-relative backend handler, the route the UI
// calls under /api — and returns the minted id. A rejected save fails
// the test with the response body.
func saveProvider(t *testing.T, api http.Handler, baseURL, protocol, name, apiKey string) string {
	t.Helper()
	payload, _ := json.Marshal(struct {
		Name     string `json:"name"`
		BaseURL  string `json:"baseUrl"`
		Protocol string `json:"protocol"`
		APIKey   string `json:"apiKey"`
	}{name, baseURL, protocol, apiKey})
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/providers", bytes.NewReader(payload)))
	body := strings.TrimSpace(rec.Body.String())
	if rec.Code != http.StatusCreated {
		t.Fatalf("save provider %q: %d %s", name, rec.Code, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &created))
	return created.ID
}

// registerLLM registers d's endpoint through the real POST /providers
// and returns the selection a prompt submits.
func registerLLM(t *testing.T, b *stackBackend, d *double, protocol apitypes.ProviderProtocol, key string) apitypes.ModelEntry {
	t.Helper()
	return registerAt(t, b, d.url, protocol, key)
}

// registerAt registers an explicit base URL — the full operation URL a
// user may paste — under the name stack-<protocol>.
func registerAt(t *testing.T, b *stackBackend, baseURL string, protocol apitypes.ProviderProtocol, key string) apitypes.ModelEntry {
	t.Helper()
	id := saveProvider(t, b.api, baseURL, string(protocol), fmt.Sprintf("stack-%s", protocol), key)
	return apitypes.ModelEntry{ProviderID: id, ID: "test-model"}
}

// withLLM returns opts with d's ModelFactory bound; nil opts is a fresh
// options value. The caller's options are not mutated.
func withLLM(opts *agent.UserAgentManagerOptions, d *double) *agent.UserAgentManagerOptions {
	out := &agent.UserAgentManagerOptions{}
	if opts != nil {
		*out = *opts
	}
	out.ModelFactory = d.Factory()
	return out
}

// llmManager wires one lane over the real backend with d as its model
// factory: stackManager's defaults plus opts.
func llmManager(t *testing.T, b *stackBackend, d *double, opts *agent.UserAgentManagerOptions) *agent.UserAgentManager {
	t.Helper()
	return stackManager(t, b, withLLM(opts, d))
}

// llmLaneManager wires one lane over the real backend with d serving the
// runs: a caller-owned resolver, the backend's thread seams and the
// lazy-seeding journal.
func llmLaneManager(t *testing.T, b *stackBackend, d *double, resolve agent.ModelResolver) *agent.UserAgentManager {
	t.Helper()
	return hookedManager(t, withLLM(&agent.UserAgentManagerOptions{
		ResolveModel:   resolve,
		GetAgentThread: b.runs.GetAgentThread,
		ActiveThreadID: b.runs.ActiveThreadID,
	}, d), &journalHook{LifecycleJournal: &lazyJournal{RunService: b.runs, sqlDB: b.sqlDB, seen: make(map[string]struct{})}})
}

// waitCalls blocks until d has recorded n model calls.
func waitCalls(t *testing.T, d *double, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for d.CallCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("the model recorded %d calls, want %d", d.CallCount(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// callSystemText is the text of the call's leading system message, or "".
func callSystemText(c modeldouble.Call) string {
	if len(c.Input) == 0 || c.Input[0].Role != schema.AgenticRoleTypeSystem {
		return ""
	}
	return modelInputText(c.Input[0])
}

// callToolNames lists the names of the tools bound to the call.
func callToolNames(c modeldouble.Call) []string {
	out := make([]string, 0, len(c.Tools))
	for _, t := range c.Tools {
		out = append(out, t.Name)
	}
	return out
}

// callToolOutputs lists the tool result texts the call carries, in
// input order.
func callToolOutputs(c modeldouble.Call) []string {
	var out []string
	for _, m := range c.Input {
		for _, b := range m.ContentBlocks {
			if b != nil && b.FunctionToolResult != nil {
				out = append(out, toolResultText(b.FunctionToolResult))
			}
		}
	}
	return out
}

// toolResultText is one tool result's model-facing text.
func toolResultText(r *schema.FunctionToolResult) string {
	var out strings.Builder
	for _, c := range r.Content {
		if c != nil && c.Text != nil {
			out.WriteString(c.Text.Text)
		}
	}
	return out.String()
}

// The lane builds its run bridge through the manager's ModelFactory:
// the double serves the run and records the resolved endpoint.
func TestLaneBuildsModelThroughFactory(t *testing.T) {
	d := stackLLM(t, modeldouble.Say("through the seam"))
	b := newStackBackend(t)
	entry := registerLLM(t, b, d, apitypes.ProviderProtocolOpenAIResponses, "sk-seam")
	mgr := llmManager(t, b, d, nil)
	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-seam", "conn-1", sc, "hello", &entry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "through the seam", p.Content)
	calls := d.Calls()
	require.Len(t, calls, 1)
	require.Equal(t, "test-model", calls[0].Model.Model)
	require.Equal(t, "sk-seam", calls[0].Model.APIKey)
	require.Equal(t, apitypes.ProviderProtocolOpenAIResponses, calls[0].Model.ProviderProtocol)
}
