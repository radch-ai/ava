package agent

// Claude bridge pins: the wire the pinned Messages bridge emits through
// createModel — persona hoisting, the completion gate in both modes, the
// tool loop, the max_tokens request cap, the unset thinking mode, strict
// left to the provider, and keyless auth headers.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

func claudeSession(t *testing.T, replies ...testprovider.Reply) *testprovidertest.Provider {
	t.Helper()
	return testprovidertest.StartSession(t, testprovider.SessionConfig{
		Protocol: testprovider.ProtocolAnthropic,
		Models:   []testprovider.ModelSpec{{ID: "test-model", Context: 200000, Output: 64000}},
		Replies:  replies,
	})
}

func claudeBridge(t *testing.T, session *testprovidertest.Provider, apiKey string, maxOutput int) model.BaseModel[*schema.AgenticMessage] {
	t.Helper()
	bridge, err := createModel(context.Background(), backend.ResolvedModel{
		BaseURL: session.URL(), APIKey: apiKey, Model: "test-model",
		ProviderProtocol: apitypes.ProviderProtocolAnthropic,
		MaxOutputTokens:  maxOutput,
	})
	if err != nil {
		t.Fatalf("create claude model: %v", err)
	}
	return bridge
}

func onlyClaudeRequest(t *testing.T, s *testprovidertest.Provider) testprovider.Request {
	t.Helper()
	reqs := s.Requests()
	if len(reqs) != 1 {
		t.Fatalf("recorded %d requests, want 1", len(reqs))
	}
	return reqs[0]
}

func claudeRequestBody(t *testing.T, req testprovider.Request) map[string]any {
	t.Helper()
	if !strings.HasSuffix(req.Path, "/v1/messages") {
		t.Fatalf("path = %q, want the Messages route", req.Path)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(req.Body), &body); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return body
}

func concatClaudeStream(t *testing.T, bridge model.BaseModel[*schema.AgenticMessage],
	input []*schema.AgenticMessage) *schema.AgenticMessage {
	t.Helper()
	stream, err := bridge.Stream(context.Background(), input)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer stream.Close()
	var chunks []*schema.AgenticMessage
	for {
		chunk, err := stream.Recv()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("recv: %v", err)
			}
			break
		}
		chunks = append(chunks, chunk)
	}
	msg, err := schema.ConcatAgenticMessages(chunks)
	if err != nil {
		t.Fatalf("concat: %v", err)
	}
	return msg
}

// The persona rides the top-level system field exactly once; messages
// start at the first user turn with no in-band system entry.
func TestClaudePersonaHoistedToSystem(t *testing.T) {
	s := claudeSession(t, testprovider.ClaudeJSONReply("msg_1", "hi", "end_turn"))
	bridge := claudeBridge(t, s, "sk-test", 4096)

	out, err := bridge.Generate(context.Background(), []*schema.AgenticMessage{
		schema.SystemAgenticMessage("You are Ava."),
		schema.UserAgenticMessage("hi"),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if err := requireCompleted(out); err != nil {
		t.Fatalf("completion: %v", err)
	}

	req := onlyClaudeRequest(t, s)
	body := claudeRequestBody(t, req)
	if _, ok := body["system"]; !ok {
		t.Fatalf("body has no top-level system: %s", req.Body)
	}
	if got := strings.Count(req.Body, "You are Ava."); got != 1 {
		t.Fatalf("persona occurs %d times, want 1: %s", got, req.Body)
	}
	messages, _ := body["messages"].([]any)
	if len(messages) == 0 {
		t.Fatalf("messages = %v, want the user turn", body["messages"])
	}
	first, _ := messages[0].(map[string]any)
	if first["role"] != "user" {
		t.Fatalf("messages[0] = %v, want the first user turn", first)
	}
	if strings.Contains(req.Body, `"role":"system"`) {
		t.Fatalf("body carries an in-band system message: %s", req.Body)
	}
}

// Non-streamed completion: end_turn settles, max_tokens after partial
// text does not.
func TestClaudeCompletionGateNonStreamed(t *testing.T) {
	s := claudeSession(t,
		testprovider.ClaudeJSONReply("msg_ok", "done", "end_turn"),
		testprovider.ClaudeJSONReply("msg_cut", "partial", "max_tokens"),
	)
	bridge := claudeBridge(t, s, "sk-test", 4096)
	input := []*schema.AgenticMessage{schema.UserAgenticMessage("hi")}

	ok, err := bridge.Generate(context.Background(), input)
	if err != nil {
		t.Fatalf("completed generate: %v", err)
	}
	if err := requireCompleted(ok); err != nil {
		t.Fatalf("end_turn must complete: %v", err)
	}
	cut, err := bridge.Generate(context.Background(), input)
	if err != nil {
		t.Fatalf("truncated generate: %v", err)
	}
	if err := requireCompleted(cut); err == nil || !strings.Contains(err.Error(), "max_tokens") {
		t.Fatalf("max_tokens err = %v, want an incomplete reply naming the stop reason", err)
	}
}

// Streamed completion follows the same rule.
func TestClaudeCompletionGateStreamed(t *testing.T) {
	truncated := append([]testprovider.Event{testprovider.ClaudeMessageStart("msg_2")},
		testprovider.ClaudeTextBlock(0, "partial")...)
	truncated = append(truncated, testprovider.ClaudeStop("max_tokens")...)
	s := claudeSession(t,
		testprovider.ClaudeTextStream("msg_1", "done"),
		testprovider.ClaudeStream(truncated...),
	)
	bridge := claudeBridge(t, s, "sk-test", 4096)
	input := []*schema.AgenticMessage{schema.UserAgenticMessage("hi")}

	ok := concatClaudeStream(t, bridge, input)
	if err := requireCompleted(ok); err != nil {
		t.Fatalf("streamed end_turn must complete: %v", err)
	}
	cut := concatClaudeStream(t, bridge, input)
	if err := requireCompleted(cut); err == nil || !strings.Contains(err.Error(), "max_tokens") {
		t.Fatalf("streamed max_tokens err = %v, want an incomplete reply", err)
	}
}

// A streamed tool_use block becomes a FunctionToolCall and passes the
// completion gate: the tool loop owns the intermediate request.
func TestClaudeToolUseStream(t *testing.T) {
	s := claudeSession(t, testprovider.ClaudeToolUseStream("msg_1", "toolu_1", "fetch", `{"query":"otters"}`))
	bridge := claudeBridge(t, s, "sk-test", 0)

	out := concatClaudeStream(t, bridge, []*schema.AgenticMessage{schema.UserAgenticMessage("hi")})
	if err := requireCompleted(out); err != nil {
		t.Fatalf("tool_use must complete the model call: %v", err)
	}
	var call *schema.FunctionToolCall
	for _, block := range out.ContentBlocks {
		if block.FunctionToolCall != nil {
			call = block.FunctionToolCall
		}
	}
	if call == nil {
		t.Fatalf("blocks = %+v, want a function tool call", out.ContentBlocks)
	}
	if call.CallID != "toolu_1" || call.Name != "fetch" {
		t.Fatalf("call = %+v, want toolu_1/fetch", call)
	}
	if !strings.Contains(call.Arguments, "otters") {
		t.Fatalf("arguments = %q, want the streamed input", call.Arguments)
	}
}

// The request cap is the resolved output limit, or 32,000 when nothing
// resolved; thinking stays unset.
func TestClaudeRequestMaxTokensAndNoThinking(t *testing.T) {
	// The run cap rides the streamed calls it was specified for; a
	// non-streamed request may not exceed the provider's non-streaming
	// ceiling, which the SDK enforces before the wire.
	fallbackSession := claudeSession(t, testprovider.ClaudeTextStream("msg_1", "ok"))
	fallback := claudeBridge(t, fallbackSession, "sk-test", 0)
	concatClaudeStream(t, fallback, []*schema.AgenticMessage{schema.UserAgenticMessage("hi")})
	body := claudeRequestBody(t, onlyClaudeRequest(t, fallbackSession))
	if got := body["max_tokens"]; got != float64(32000) {
		t.Fatalf("max_tokens = %v, want 32000", got)
	}
	if _, ok := body["thinking"]; ok {
		t.Fatalf("body carries thinking, want it unset: %v", body["thinking"])
	}

	setSession := claudeSession(t, testprovider.ClaudeTextStream("msg_2", "ok"))
	set := claudeBridge(t, setSession, "sk-test", 64000)
	concatClaudeStream(t, set, []*schema.AgenticMessage{schema.UserAgenticMessage("hi")})
	body = claudeRequestBody(t, onlyClaudeRequest(t, setSession))
	if got := body["max_tokens"]; got != float64(64000) {
		t.Fatalf("max_tokens = %v, want the resolved 64000", got)
	}
}

// The wire check for strict: Ava sends the tool schema as-is. Nothing
// forces strict and the optional property never becomes required.
func TestClaudeToolSchemaLeavesStrictUnset(t *testing.T) {
	s := claudeSession(t, testprovider.ClaudeJSONReply("msg_1", "ok", "end_turn"))
	bridge := claudeBridge(t, s, "sk-test", 4096)
	tool := &schema.ToolInfo{
		Name: "search",
		Desc: "Search things",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"query":   {Type: schema.String, Desc: "what to search", Required: true},
			"verbose": {Type: schema.Boolean, Desc: "optional detail"},
		}),
	}
	if _, err := bridge.Generate(context.Background(),
		[]*schema.AgenticMessage{schema.UserAgenticMessage("hi")},
		model.WithTools([]*schema.ToolInfo{tool})); err != nil {
		t.Fatalf("generate: %v", err)
	}

	body := claudeRequestBody(t, onlyClaudeRequest(t, s))
	tools, _ := body["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v, want one entry", body["tools"])
	}
	entry, _ := tools[0].(map[string]any)
	if strict, ok := entry["strict"].(bool); ok && strict {
		t.Fatalf("tool forces strict: %v", entry)
	}
	inputSchema, _ := entry["input_schema"].(map[string]any)
	properties, _ := inputSchema["properties"].(map[string]any)
	if _, ok := properties["verbose"]; !ok {
		t.Fatalf("optional property dropped: %v", properties)
	}
	for _, required := range inputSchema["required"].([]any) {
		if required == "verbose" {
			t.Fatalf("optional property became required: %v", inputSchema["required"])
		}
	}
}

// A blank key sends no credential: no x-api-key, no bearer. The
// environment is cleared as test hygiene; Ava holds no env logic.
func TestClaudeKeylessRequiresSDKCredential(t *testing.T) {
	// A blank key with no SDK credential source is refused by the SDK
	// itself before any request is built: Ava passes "" and adds no
	// auth logic, so the SDK's meaning is the one users see.
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	s := claudeSession(t, testprovider.ClaudeJSONReply("msg_1", "hi", "end_turn"))
	bridge := claudeBridge(t, s, "", 4096)
	_, err := bridge.Generate(context.Background(), []*schema.AgenticMessage{schema.UserAgenticMessage("hi")})
	if err == nil {
		t.Fatalf("blank key with no credential source must fail")
	}
	if !strings.Contains(err.Error(), "no Anthropic credentials found") {
		t.Fatalf("error = %v, want the SDK's credential refusal", err)
	}
}

// The summarizer's non-streamed budget sits below every ceiling the
// Messages SDK enforces, so compaction works on every Anthropic model.
func TestClaudeNonStreamingCap(t *testing.T) {
	direct := nonStreamingCfg(backend.ResolvedModel{
		ProviderProtocol: apitypes.ProviderProtocolAnthropic,
		Model:            "claude-opus-4-20250514", // the name the old SDK table treated specially
		MaxOutputTokens:  64000,
	})
	if direct.MaxOutputTokens != compactSummaryMaxTokens {
		t.Fatalf("summary budget = %d, want %d", direct.MaxOutputTokens, compactSummaryMaxTokens)
	}

	// Through the installed SDK: the clamped request is accepted and
	// carries the summarizer budget on the wire.
	sess := testprovidertest.StartSession(t, testprovider.SessionConfig{
		Protocol: testprovider.ProtocolAnthropic,
		Models:   []testprovider.ModelSpec{{ID: "claude-opus-4-20250514", Context: 200000, Output: 64000}},
		Replies:  []testprovider.Reply{testprovider.ClaudeJSONReply("msg-opus", "a summary", "end_turn")},
	})
	cfg := nonStreamingCfg(backend.ResolvedModel{
		BaseURL: sess.URL(), APIKey: "sk-test", Model: "claude-opus-4-20250514",
		ProviderProtocol: apitypes.ProviderProtocolAnthropic, MaxOutputTokens: 64000,
	})
	bridge, err := createModel(context.Background(), cfg)
	if err != nil {
		t.Fatalf("create model: %v", err)
	}
	out, err := bridge.Generate(context.Background(), []*schema.AgenticMessage{schema.UserAgenticMessage("summarize")})
	if err != nil {
		t.Fatalf("non-streamed generate refused locally: %v", err)
	}
	if err := requireCompletedAnswer(out); err != nil {
		t.Fatalf("summary completion: %v", err)
	}
	body := claudeRequestBody(t, onlyClaudeRequest(t, sess))
	if got := body["max_tokens"]; got != float64(8192) {
		t.Fatalf("max_tokens = %v, want 8192", got)
	}
}
