package agent_test

// The provider integration stack: providers register through
// the real API, runs resolve through the real backend, and the gateway
// drives the same lane production drives — only the remote provider is
// the in-process mock. No seeded provider rows.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/sqlstore"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// stackBackend is one booted backend: its store, its HTTP API and its
// run service — the control plane registrations go through and runs
// resolve against.
type stackBackend struct {
	sqlDB *sql.DB
	api   http.Handler
	runs  *backend.RunService
}

// newStackBackend opens a migrated in-memory store and builds the real
// backend over it, keeping the API handler a registration posts to.
func newStackBackend(t *testing.T) *stackBackend {
	t.Helper()
	sqlDB, err := sqlstore.OpenSQLite(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	api, _, runs, err := backend.New(sqlDB, zerolog.Nop(), testKey,
		backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	require.NoError(t, err)
	return &stackBackend{sqlDB: sqlDB, api: api, runs: runs}
}

// registerProvider adds one fixture session through the real
// POST /providers — the API the UI calls — and returns the selection a
// prompt submits. The probe runs before anything is saved.
func registerProvider(t *testing.T, b *stackBackend, sess *testprovidertest.Provider,
	protocol apitypes.ProviderProtocol, key string) apitypes.ModelEntry {
	t.Helper()
	return registerProviderAt(t, b, sess.URL(), protocol, key)
}

// registerProviderAt is registerProvider over an explicit base URL —
// the full operation URL a user may paste.
func registerProviderAt(t *testing.T, b *stackBackend, baseURL string,
	protocol apitypes.ProviderProtocol, key string) apitypes.ModelEntry {
	t.Helper()
	id := testprovidertest.SaveProvider(t, b.api, baseURL, string(protocol),
		fmt.Sprintf("stack-%s", protocol), key)
	return apitypes.ModelEntry{ProviderID: id, ID: "test-model"}
}

// stackManager wires one lane over the real backend: the resolver, the
// thread seams and the journal are the run service's own methods, with
// the lazy agent seeding every lane test uses. A caller-supplied
// resolver (a counting or failure-injecting wrapper over the real one)
// keeps the production path underneath.
func stackManager(t *testing.T, b *stackBackend, opts *agent.UserAgentManagerOptions) *agent.UserAgentManager {
	t.Helper()
	if opts == nil {
		opts = &agent.UserAgentManagerOptions{}
	}
	if opts.ResolveModel == nil {
		opts.ResolveModel = b.runs.ResolveModel
	}
	if opts.ActiveThreadID == nil {
		opts.ActiveThreadID = b.runs.ActiveThreadID
	}
	if opts.GetAgentThread == nil {
		opts.GetAgentThread = b.runs.GetAgentThread
	}
	opts.Journal = &lazyJournal{RunService: b.runs, sqlDB: b.sqlDB, seen: make(map[string]struct{})}
	return agent.NewUserAgentManager(zerolog.Nop(), opts)
}

// anthropicSession starts one Messages-protocol fixture with the
// standard test model and the given replies.
func anthropicSession(t *testing.T, replies ...testprovider.Reply) *testprovidertest.Provider {
	t.Helper()
	return testprovidertest.StartSession(t, testprovider.SessionConfig{
		Protocol: string(apitypes.ProviderProtocolAnthropic),
		Models:   []testprovider.ModelSpec{{ID: "test-model", Context: 8192, Output: 4096}},
		Replies:  replies,
	})
}

// stackRequests filters one session's recording by method and path
// suffix — the generation and listing routes a protocol owns.
func stackRequests(t *testing.T, sess *testprovidertest.Provider, method, suffix string) []testprovider.Request {
	t.Helper()
	var out []testprovider.Request
	for _, r := range sess.Requests() {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			out = append(out, r)
		}
	}
	return out
}

// claudeRequest is one Messages request body: the model, the hoisted
// system, and the ordered blocks each message carries.
type claudeRequest struct {
	Model string `json:"model"`
	// System is a string or an array of text blocks, depending on the
	// request shape the bridge emits.
	System   json.RawMessage `json:"system"`
	Messages []struct {
		Role    string        `json:"role"`
		Content []claudeBlock `json:"content"`
	} `json:"messages"`
}

type claudeBlock struct {
	Type string `json:"type"`
	// text
	Text string `json:"text,omitempty"`
	// thinking
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	// redacted_thinking
	Data string `json:"data,omitempty"`
	// tool_use
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	// tool_result
	ToolUseID string `json:"tool_use_id,omitempty"`
}

// stackClaudeRequests parses every Messages request the session
// received, in order.
func stackClaudeRequests(t *testing.T, sess *testprovidertest.Provider) []claudeRequest {
	t.Helper()
	raw := stackRequests(t, sess, http.MethodPost, "/v1/messages")
	out := make([]claudeRequest, 0, len(raw))
	for _, r := range raw {
		var req claudeRequest
		require.NoError(t, json.Unmarshal([]byte(r.Body), &req))
		out = append(out, req)
	}
	return out
}

// Two providers registered at distinct base
// URLs through the real API; each prompt reaches only the selected
// session, on its protocol's route, with its saved key and model; a
// cross-protocol prompt is rejected before anything leaves; /new
// starts an unbound thread the opposite protocol may bind.
func TestStackTwoProviderAcceptance(t *testing.T) {
	openaiSess := testprovidertest.Session(t,
		testprovider.TextStream("resp-1", "final_answer", "openai answer"))
	anthropicSess := anthropicSession(t,
		testprovider.ClaudeTextStream("resp-a1", "anthropic answer"))
	b := newStackBackend(t)
	openaiEntry := registerProvider(t, b, openaiSess, apitypes.ProviderProtocolOpenAI, "sk-openai")
	anthropicEntry := registerProvider(t, b, anthropicSess, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, nil)

	const agentID = "agent-stack-two"
	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, agentID, "conn-1", sc, "hello", &openaiEntry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "openai answer", p.Content)

	// Only the selected session ran the generation, with its saved key
	// and model id; the listing probes both registrations caused are
	// the only other traffic.
	posts := stackRequests(t, openaiSess, http.MethodPost, "/responses")
	require.Len(t, posts, 1, "the OpenAI session must have served exactly one generation")
	require.Equal(t, "Bearer sk-openai", posts[0].Header.Get("Authorization"))
	var body struct {
		Model string `json:"model"`
	}
	require.NoError(t, json.Unmarshal([]byte(posts[0].Body), &body))
	require.Equal(t, "test-model", body.Model)
	require.Empty(t, stackRequests(t, anthropicSess, http.MethodPost, "/v1/messages"),
		"the unselected session must not receive a generation request")
	require.Equal(t, "openai", protocolOf(t, b.sqlDB, agentID, activeThreadID(t, b.sqlDB, agentID)).String,
		"the first prompt binds its thread to the selected provider's protocol")

	// A cross-protocol prompt on the bound thread: rejected with the
	// pinned message, nothing sent, nothing written, binding kept.
	rowsBefore := storedRows(t, b.sqlDB, agentID)
	cross, err := admitItem(t, mgr, agentID, "conn-1", sc, "wrong protocol", &anthropicEntry, "")
	require.NoError(t, err)
	wantMsg := `this thread's history is bound to openai; model "test-model" uses anthropic — use /new or /compact to switch providers`
	failure := readRunError(t, c)
	require.Equal(t, cross, failure.RunID)
	require.Equal(t, wantMsg, failure.Message)
	require.Empty(t, stackRequests(t, anthropicSess, http.MethodPost, "/v1/messages"),
		"no generation request may leave the host on a mismatch")
	require.Equal(t, rowsBefore, storedRows(t, b.sqlDB, agentID),
		"the rejected prompt must not change the thread's history")
	require.Equal(t, "openai", protocolOf(t, b.sqlDB, agentID, activeThreadID(t, b.sqlDB, agentID)).String,
		"the mismatch must keep the binding")

	// /new starts an unbound thread; its first prompt binds the
	// opposite protocol and runs on the Messages route.
	_, err = admitItem(t, mgr, agentID, "conn-1", sc, "/new", nil, wstypes.QueueItemKindNewThread)
	require.NoError(t, err)
	readUntilCommandCompleted(t, c)
	fresh := activeThreadID(t, b.sqlDB, agentID)
	require.False(t, protocolOf(t, b.sqlDB, agentID, fresh).Valid,
		"the /new successor must start unbound")
	_, err = admitItem(t, mgr, agentID, "conn-1", sc, "claude hello", &anthropicEntry, "")
	require.NoError(t, err)
	_, p = readUntilMessage(t, c)
	require.Equal(t, "anthropic answer", p.Content)
	require.Equal(t, "anthropic", protocolOf(t, b.sqlDB, agentID, fresh).String)
	claudePosts := stackClaudeRequests(t, anthropicSess)
	require.Len(t, claudePosts, 1)
	require.Equal(t, "test-model", claudePosts[0].Model)
	require.Equal(t, "sk-anthropic",
		stackRequests(t, anthropicSess, http.MethodPost, "/v1/messages")[0].Header.Get("X-Api-Key"))
	require.Len(t, stackRequests(t, openaiSess, http.MethodPost, "/responses"), 1,
		"the switched prompt must not reach the old provider")
}

// /compact carries a ModelEntry like a
// prompt. A mismatched entry fails like any compact failure — nothing
// sent, nothing rotated. The matching entry summarizes on the old
// protocol; the successor is unbound, holds only the summary seed,
// and its first prompt binds the new protocol with the summary and the
// prompt as its whole history.
func TestStackManualCompactAcrossProtocols(t *testing.T) {
	openaiSess := testprovidertest.Session(t,
		testprovider.TextStream("resp-1", "final_answer", "first answer"),
		testprovider.CompletedResponse("resp-summary", "compaction summary"))
	anthropicSess := anthropicSession(t,
		testprovider.ClaudeTextStream("resp-a1", "after the switch"))
	b := newStackBackend(t)
	openaiEntry := registerProvider(t, b, openaiSess, apitypes.ProviderProtocolOpenAI, "sk-openai")
	anthropicEntry := registerProvider(t, b, anthropicSess, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, nil)

	const agentID = "agent-stack-compact"
	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, agentID, "conn-1", sc, "run one", &openaiEntry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "first answer", p.Content)
	oldThread := activeThreadID(t, b.sqlDB, agentID)

	// /compact carrying the Anthropic entry on an OpenAI-bound thread:
	// the one shared check fails it like any compact failure.
	compactID, err := admitItem(t, mgr, agentID, "conn-1", sc, "/compact", &anthropicEntry, wstypes.QueueItemKindCompact)
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, compactID)
	require.Equal(t, apitypes.ItemFailed, terminal.Outcome)
	require.Empty(t, stackRequests(t, anthropicSess, http.MethodPost, "/v1/messages"),
		"a mismatched compact must send nothing")
	require.Equal(t, oldThread, activeThreadID(t, b.sqlDB, agentID),
		"a rejected compact must not rotate the thread")
	found := false
	for _, row := range compactRows(t, b.sqlDB, agentID, oldThread) {
		if row[0] == "error" && row[1] == "Compaction failed" {
			found = true
		}
	}
	require.True(t, found, "the durable failure row must carry the one failure message")

	// /compact with the OpenAI entry: the summary request goes to the
	// bound protocol's session and carries no tools; the successor is
	// unbound and holds only the plain-text summary seed.
	compactID, err = admitItem(t, mgr, agentID, "conn-1", sc, "/compact", &openaiEntry, wstypes.QueueItemKindCompact)
	require.NoError(t, err)
	terminal, _ = drainToTerminal(t, c, compactID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	successor := activeThreadID(t, b.sqlDB, agentID)
	require.NotEqual(t, oldThread, successor)
	require.False(t, protocolOf(t, b.sqlDB, agentID, successor).Valid,
		"a manual compaction successor must start unbound")
	summaryRequests := stackRequests(t, openaiSess, http.MethodPost, "/responses")
	require.Len(t, summaryRequests, 2, "the prompt and the summary, nothing else")
	var summary struct {
		Tools []json.RawMessage `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(summaryRequests[1].Body), &summary))
	require.Empty(t, summary.Tools, "the summarization request carries no tools")
	var seeds []threadRow
	for _, row := range storedRows(t, b.sqlDB, agentID) {
		if row.ThreadID == successor {
			seeds = append(seeds, row)
		}
	}
	require.Len(t, seeds, 1, "the successor holds only the summary seed")
	require.True(t, seeds[0].IsSummary)
	require.Equal(t, "compaction summary", seeds[0].Content)

	// The successor's first prompt binds the new protocol; the Messages
	// request carries the summary and the prompt, and none of the old
	// provider's replay data.
	_, err = admitItem(t, mgr, agentID, "conn-1", sc, "after switch", &anthropicEntry, "")
	require.NoError(t, err)
	_, p = readUntilMessage(t, c)
	require.Equal(t, "after the switch", p.Content)
	require.Equal(t, "anthropic", protocolOf(t, b.sqlDB, agentID, successor).String,
		"the successor's first prompt binds the newly selected protocol")
	claudePosts := stackClaudeRequests(t, anthropicSess)
	require.Len(t, claudePosts, 1)
	require.Len(t, claudePosts[0].Messages, 2, "the summary and the prompt are the whole history")
	first, second := claudePosts[0].Messages[0], claudePosts[0].Messages[1]
	require.Equal(t, "user", first.Role)
	require.Len(t, first.Content, 1)
	require.Equal(t, "text", first.Content[0].Type)
	require.Equal(t, "compaction summary", first.Content[0].Text)
	require.Equal(t, "user", second.Role)
	require.Len(t, second.Content, 1)
	require.Equal(t, "text", second.Content[0].Type)
	require.Equal(t, "after switch", second.Content[0].Text)
	for _, msg := range claudePosts[0].Messages {
		for _, block := range msg.Content {
			require.NotEqual(t, "tool_use", block.Type,
				"the old provider's tool data must not cross the switch")
			require.NotEqual(t, "tool_result", block.Type)
			require.NotEqual(t, "thinking", block.Type,
				"the old provider's reasoning must not cross the switch")
		}
	}
}

// Keyless: an OpenAI-compatible connection
// saves keyless and its run carries no credential. Anthropic's SDK
// refuses to build a request with no credential source at all: Ava
// passes the blank key unchanged, so that refusal is the run's error —
// no auth logic of ours, and no request leaves the host.
func TestStackKeylessBehavior(t *testing.T) {
	// Test hygiene only: Ava never reads these.
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")

	openaiSess := testprovidertest.Session(t,
		testprovider.TextStream("resp-1", "final_answer", "keyless openai"))
	anthropicSess := anthropicSession(t,
		testprovider.ClaudeTextStream("resp-a1", "keyless anthropic"))
	b := newStackBackend(t)
	openaiEntry := registerProvider(t, b, openaiSess, apitypes.ProviderProtocolOpenAI, "")
	anthropicEntry := registerProvider(t, b, anthropicSess, apitypes.ProviderProtocolAnthropic, "")
	mgr := stackManager(t, b, nil)

	const agentID = "agent-stack-keyless"
	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, agentID, "conn-1", sc, "hello", &openaiEntry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "keyless openai", p.Content)
	for _, r := range openaiSess.Requests() {
		require.Empty(t, r.Header.Get("Authorization"),
			"a keyless run must carry no bearer credential: "+r.Path)
		require.Empty(t, r.Header.Get("X-Api-Key"),
			"a keyless run must carry no api key: "+r.Path)
	}

	_, err = admitItem(t, mgr, agentID, "conn-1", sc, "/new", nil, wstypes.QueueItemKindNewThread)
	require.NoError(t, err)
	readUntilCommandCompleted(t, c)
	_, err = admitItem(t, mgr, agentID, "conn-1", sc, "claude hello", &anthropicEntry, "")
	require.NoError(t, err)
	failure := readRunError(t, c)
	require.Contains(t, failure.Message, "no Anthropic credentials found",
		"the SDK's own credential refusal is the documented keyless-Anthropic behavior")
	require.Empty(t, stackRequests(t, anthropicSess, http.MethodPost, "/v1/messages"),
		"no request may leave the host when the SDK refuses the credential")
}

// A tool loop that began with signed thinking, redacted thinking and a
// tool call must return every block unchanged with the tool result. The
// stock agenticclaude v0.1.7 drops redacted_thinking before Ava sees it,
// so this test is skipped until the dependency preserves it — not a
// defect in Ava's code. The first reply rides the run loop's stream; the
// non-streamed path never carries a tool continuation to replay.
func TestClaudeRedactedThinkingRoundTrip(t *testing.T) {
	t.Skip("Claude release gate: agenticclaude v0.1.7 drops redacted_thinking — pin the fork fix (go.mod replace, as for agenticopenai) and remove this skip")

	events := []testprovider.Event{testprovider.ClaudeMessageStart("resp-r1")}
	events = append(events, testprovider.ClaudeThinkingBlock(0, "signed thinking", "sig-1")...)
	events = append(events, testprovider.ClaudeRedactedThinkingBlock(1, "opaque-data")...)
	events = append(events, testprovider.ClaudeToolUseBlock(2, "call-1", "echo_tool", `{"key":"value"}`)...)
	sess := anthropicSession(t,
		testprovider.ClaudeStream(append(events, testprovider.ClaudeStop("tool_use")...)...),
		testprovider.ClaudeTextStream("resp-r2", "done"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		Tools: fixedTools(&fakeTool{name: "echo_tool", result: "ok"}),
	})

	const agentID = "agent-stack-redacted"
	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, agentID, "conn-1", sc, "use the tool", &entry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "done", p.Content)

	// The continuation request: the tool result follows the assistant
	// message carrying both thinking blocks, in order, unchanged.
	reqs := stackClaudeRequests(t, sess)
	require.Len(t, reqs, 2, "the tool call and its continuation")
	assistant := reqs[1].Messages[len(reqs[1].Messages)-2]
	require.Equal(t, "assistant", assistant.Role)
	require.Len(t, assistant.Content, 3, "thinking, redacted thinking, tool use — in order")
	require.Equal(t, "thinking", assistant.Content[0].Type)
	require.Equal(t, "signed thinking", assistant.Content[0].Thinking)
	require.Equal(t, "sig-1", assistant.Content[0].Signature)
	require.Equal(t, "redacted_thinking", assistant.Content[1].Type)
	require.Equal(t, "opaque-data", assistant.Content[1].Data)
	require.Equal(t, "tool_use", assistant.Content[2].Type)
	require.Equal(t, "call-1", assistant.Content[2].ID)
	require.Equal(t, "echo_tool", assistant.Content[2].Name)
	result := reqs[1].Messages[len(reqs[1].Messages)-1]
	require.Equal(t, "user", result.Role)
	require.Len(t, result.Content, 1)
	require.Equal(t, "tool_result", result.Content[0].Type)
	require.Equal(t, "call-1", result.Content[0].ToolUseID)
}

// A credential the scrubber detects inside Claude's signed thinking
// fails the write: the block cannot be altered without invalidating its
// signature, and the secret must not reach storage. The run reports the
// failure; no row carries the secret or the answer that rode the call.
func TestClaudeSignedThinkingSecretFailsWrite(t *testing.T) {
	const secret = "sk_live_QX9SLYN1SZV7wxyz0"
	sess := anthropicSession(t,
		testprovider.ClaudeThinkingStream("resp-a1", "thinking about "+secret, "sig-1", "the answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, nil)

	const agentID = "agent-stack-signed-secret"
	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, agentID, "conn-1", sc, "hi", &entry, "")
	require.NoError(t, err)

	failure := readRunError(t, c)
	require.Contains(t, failure.Message, "scrub would alter signed thinking text")
	rows := storedRows(t, b.sqlDB, agentID)
	for _, row := range rows {
		require.NotContains(t, row.Payload, secret, "no stored row may carry the detected secret")
		require.NotEqual(t, apitypes.ThreadRoleAssistant, row.Role,
			"the failed write must not settle an assistant row")
	}
}
