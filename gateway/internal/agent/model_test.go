package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

func TestResponsesModelSendsResponsesAPIOnly(t *testing.T) {
	s := testprovidertest.Session(t, testprovider.TextStream("resp_1", "final_answer", "Hello"))
	model, err := createModel(context.Background(), backend.ResolvedModel{
		BaseURL: s.URL(), APIKey: "sk-test", Model: "test-model",
	})
	if err != nil {
		t.Fatalf("create model: %v", err)
	}

	stream, err := model.Stream(context.Background(), []*schema.AgenticMessage{
		schema.SystemAgenticMessage("sys"),
		schema.UserAgenticMessage("hi"),
	})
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
	if len(msg.ContentBlocks) != 1 || msg.ContentBlocks[0].AssistantGenText == nil {
		t.Fatalf("blocks = %+v, want one assistant text block", msg.ContentBlocks)
	}
	if got := msg.ContentBlocks[0].AssistantGenText.Text; got != "Hello" {
		t.Fatalf("text = %q, want Hello", got)
	}

	reqs := s.Requests()
	if len(reqs) != 1 {
		t.Fatalf("recorded %d requests, want 1", len(reqs))
	}
	req := reqs[0]
	if req.Method != "POST" {
		t.Errorf("method = %q, want POST", req.Method)
	}
	if !strings.HasSuffix(req.Path, "/responses") {
		t.Errorf("path = %q, want it to end in /responses", req.Path)
	}
	if strings.Contains(req.Path, "chat/completions") {
		t.Errorf("path = %q, want no request to the chat completions endpoint", req.Path)
	}

	var body map[string]any
	if err := json.Unmarshal([]byte(req.Body), &body); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	if body["model"] != "test-model" {
		t.Errorf("model = %v, want test-model", body["model"])
	}
	if body["stream"] != true {
		t.Errorf("stream = %v, want true", body["stream"])
	}
	if body["store"] != false {
		t.Errorf("store = %v, want false", body["store"])
	}
	for _, key := range []string{"previous_response_id", "instructions", "include", "strict"} {
		if _, ok := body[key]; ok {
			t.Errorf("body carries %q, want it absent", key)
		}
	}
	input, ok := body["input"].([]any)
	if !ok || len(input) != 2 {
		t.Fatalf("input = %v, want two messages", body["input"])
	}
	first, _ := input[0].(map[string]any)
	if first["role"] != "system" || first["content"] != "sys" {
		t.Errorf("input[0] = %v, want the system message with plain string content", first)
	}
	second, _ := input[1].(map[string]any)
	if second["role"] != "user" || second["content"] != "hi" {
		t.Errorf("input[1] = %v, want the user message with plain string content", second)
	}
}

func TestCreateModelRejectsEmptyEndpoints(t *testing.T) {
	cases := []struct {
		name string
		cfg  backend.ResolvedModel
		want string
	}{
		{"base url", backend.ResolvedModel{APIKey: "k", Model: "m"}, "base URL cannot be empty"},
		{"model", backend.ResolvedModel{BaseURL: "http://example.test", APIKey: "k"}, "model cannot be empty"},
	}
	for _, protocol := range []apitypes.ProviderProtocol{
		apitypes.ProviderProtocolOpenAI,
		apitypes.ProviderProtocolAnthropic,
	} {
		for _, tc := range cases {
			t.Run(string(protocol)+"/"+tc.name, func(t *testing.T) {
				tc.cfg.ProviderProtocol = protocol
				bridge, err := createModel(context.Background(), tc.cfg)
				if err == nil || err.Error() != tc.want {
					t.Fatalf("error = %v, want %q", err, tc.want)
				}
				if bridge != nil {
					t.Fatalf("bridge = %v, want nil", bridge)
				}
			})
		}
	}
}

// The Responses wire check for strict: Ava sends the tool schema as-is.
// Nothing forces strict and the optional property never becomes
// required.
func TestOpenAIToolSchemaLeavesStrictUnset(t *testing.T) {
	s := testprovidertest.Session(t, testprovider.TextStream("resp_1", "final_answer", "ok"))
	bridge, err := createModel(context.Background(), backend.ResolvedModel{
		BaseURL: s.URL(), APIKey: "sk-test", Model: "test-model",
	})
	if err != nil {
		t.Fatalf("create model: %v", err)
	}
	tool := &schema.ToolInfo{
		Name: "search",
		Desc: "Search things",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"query":   {Type: schema.String, Desc: "what to search", Required: true},
			"verbose": {Type: schema.Boolean, Desc: "optional detail"},
		}),
	}
	stream, err := bridge.Stream(context.Background(),
		[]*schema.AgenticMessage{schema.UserAgenticMessage("hi")},
		model.WithTools([]*schema.ToolInfo{tool}))
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer stream.Close()
	for {
		if _, err := stream.Recv(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("recv: %v", err)
			}
			break
		}
	}

	reqs := s.Requests()
	if len(reqs) != 1 {
		t.Fatalf("recorded %d requests, want 1", len(reqs))
	}
	var body struct {
		Tools []struct {
			Strict     *bool `json:"strict"`
			Parameters struct {
				Properties map[string]any `json:"properties"`
				Required   []string       `json:"required"`
			} `json:"parameters"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(reqs[0].Body), &body); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	if len(body.Tools) != 1 {
		t.Fatalf("tools = %+v, want one entry", body.Tools)
	}
	if body.Tools[0].Strict != nil && *body.Tools[0].Strict {
		t.Fatalf("tool forces strict: %s", reqs[0].Body)
	}
	if _, ok := body.Tools[0].Parameters.Properties["verbose"]; !ok {
		t.Fatalf("optional property dropped: %s", reqs[0].Body)
	}
	for _, required := range body.Tools[0].Parameters.Required {
		if required == "verbose" {
			t.Fatalf("optional property became required: %s", reqs[0].Body)
		}
	}
}

type redirectRespBody struct {
	read   bool
	closed bool
}

func (b *redirectRespBody) Read([]byte) (int, error) {
	b.read = true
	return 0, io.EOF
}

func (b *redirectRespBody) Close() error {
	b.closed = true
	return nil
}

type roundTripStub func(*http.Request) (*http.Response, error)

func (f roundTripStub) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// A refused redirect returns immediately: its body is closed, never
// drained, so a stalled 3xx body cannot delay the error.
func TestRefuseRedirectsClosesBodyWithoutDraining(t *testing.T) {
	body := &redirectRespBody{}
	rt := refuseRedirects{base: roundTripStub(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Status:     "307 Temporary Redirect",
			Body:       body,
		}, nil
	})}
	resp, err := rt.RoundTrip(httptest.NewRequest(http.MethodPost, "https://provider.example/v1/responses", nil))
	if err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("redirect error = %v, want the 307 status named", err)
	}
	if resp != nil {
		t.Fatalf("redirect response = %+v, want nil", resp)
	}
	if !body.closed {
		t.Fatal("redirect body was not closed")
	}
	if body.read {
		t.Fatal("redirect body was drained; want close only")
	}
}

// Neither bridge follows a redirect: a redirected request would carry
// the provider key to whatever host the answer names.
func TestBridgeRefusesRedirects(t *testing.T) {
	for _, protocol := range []apitypes.ProviderProtocol{
		apitypes.ProviderProtocolOpenAI, apitypes.ProviderProtocolAnthropic,
	} {
		t.Run(string(protocol), func(t *testing.T) {
			var steals atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				steals.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			defer target.Close()
			redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
			}))
			defer redirector.Close()

			m, err := createModel(context.Background(), backend.ResolvedModel{
				BaseURL: redirector.URL, APIKey: "sk-test", Model: "test-model",
				ProviderProtocol: protocol,
			})
			if err != nil {
				t.Fatalf("create model: %v", err)
			}
			stream, err := m.Stream(context.Background(), []*schema.AgenticMessage{schema.UserAgenticMessage("hi")})
			if err == nil {
				_, err = stream.Recv()
				stream.Close()
			}
			if err == nil || errors.Is(err, io.EOF) {
				t.Fatalf("a redirected model call returned %v, want a redirect error", err)
			}
			if !strings.Contains(err.Error(), "307") {
				t.Fatalf("redirect error = %q, want the status named", err)
			}
			if n := steals.Load(); n != 0 {
				t.Fatalf("the redirect target received %d requests, want 0", n)
			}
		})
	}
}
