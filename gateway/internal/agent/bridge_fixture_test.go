package agent

// Inline provider fixtures for the SDK bridge wire tests, shared with
// the external tests through export_test.go: createModel talks to a
// loopback handler serving scripted SSE or JSON bodies. The bodies are
// transcribed from the Responses and Messages wire shapes the pinned
// bridges decode.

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
)

// sseFixtureSeq hands each fixture a unique mount prefix: the backend's
// listing cache is keyed by protocol, base URL and key digest, and a
// closed httptest server's port can be reused.
var sseFixtureSeq atomic.Int64

func sseFixturePrefix() string { return fmt.Sprintf("/fixture/%d", sseFixtureSeq.Add(1)) }

// wireRequest is one request the inline provider received.
type wireRequest struct {
	Method string
	Path   string
	Header http.Header
	Body   string
}

// sseProvider answers POST …/responses and POST …/v1/messages from its
// body queue: a streaming request gets the next body as SSE frames, a
// non-streamed request gets it as a JSON body. A registration probe or
// listing request is answered from the endpoint itself without
// consuming a body. Anything else, or an empty queue, answers 404.
type sseProvider struct {
	baseURL  string
	mu       sync.Mutex
	bodies   []string
	failures []wireFailure
	requests []wireRequest
}

// wireFailure is one scripted error answer: fail the next generation
// request with status and body.
type wireFailure struct {
	status int
	body   string
}

// sseServer starts a loopback provider scripted with bodies, in order.
func sseServer(t *testing.T, bodies ...string) *sseProvider {
	t.Helper()
	p := &sseProvider{bodies: bodies}
	srv := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(srv.Close)
	p.baseURL = srv.URL + sseFixturePrefix()
	return p
}

// URL is the provider base URL: the protocol's operation path is
// appended by the SDK.
func (p *sseProvider) URL() string { return p.baseURL }

// FailNext answers the next n generation requests with status and
// body before the body queue resumes.
func (p *sseProvider) FailNext(n, status int, body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for range n {
		p.failures = append(p.failures, wireFailure{status: status, body: body})
	}
}

// Requests returns every recorded request, in arrival order.
func (p *sseProvider) Requests() []wireRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]wireRequest(nil), p.requests...)
}

func (p *sseProvider) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/v1/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"test-model","type":"model","display_name":"test-model","max_input_tokens":200000,"max_tokens":64000}],"has_more":false}`)
			return
		}
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"test-model","object":"model","context_length":200000}]}`)
		return
	}
	if r.Method != http.MethodPost ||
		(!strings.HasSuffix(r.URL.Path, "/responses") && !strings.HasSuffix(r.URL.Path, "/v1/messages")) {
		http.NotFound(w, r)
		return
	}
	anthropic := strings.HasSuffix(r.URL.Path, "/v1/messages")
	if reply, ok := probeBody(anthropic, body); ok {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
		return
	}
	p.mu.Lock()
	p.requests = append(p.requests, wireRequest{
		Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Body: string(body),
	})
	if len(p.failures) > 0 {
		failure := p.failures[0]
		p.failures = p.failures[1:]
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(failure.status)
		_, _ = io.WriteString(w, failure.body)
		return
	}
	if len(p.bodies) == 0 {
		p.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	next := p.bodies[0]
	p.bodies = p.bodies[1:]
	p.mu.Unlock()

	var shape struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &shape)
	if shape.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, next)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, next)
}

// probeBody answers the backend's save-time probe request: one "ping"
// prompt with the smallest output cap, not streamed. A scripted request
// is a stream or carries its own shape, so a script is never mistaken
// for a probe.
func probeBody(anthropic bool, body []byte) (string, bool) {
	var req struct {
		Input           json.RawMessage `json:"input"`
		MaxOutputTokens *int            `json:"max_output_tokens"`
		MaxTokens       *int            `json:"max_tokens"`
		Stream          bool            `json:"stream"`
		Messages        []struct {
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Stream {
		return "", false
	}
	if anthropic {
		if req.MaxTokens == nil || *req.MaxTokens != 1 || len(req.Messages) != 1 ||
			req.Messages[0].Role != "user" || len(req.Messages[0].Content) != 1 ||
			req.Messages[0].Content[0].Text != "ping" {
			return "", false
		}
		return claudeJSON("msg_probe", "ok", "end_turn"), true
	}
	if req.MaxOutputTokens == nil || *req.MaxOutputTokens != 16 ||
		strings.TrimSpace(string(req.Input)) != `"ping"` {
		return "", false
	}
	return openaiJSON("resp_probe", "ok"), true
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// --- OpenAI Responses SSE frames ------------------------------------

func openaiEvent(data string) string { return "data: " + data + "\n\n" }

func openaiCreatedFrame(respID string) string {
	return openaiEvent(fmt.Sprintf(
		`{"type":"response.created","sequence_number":0,"response":{"id":%s,"object":"response","created_at":0,"status":"in_progress","model":"test-model","output":[]}}`,
		jsonString(respID)))
}

func openaiMessageFrames(outputIndex int, itemID, phase string, deltas ...string) []string {
	frames := []string{
		openaiEvent(fmt.Sprintf(
			`{"type":"response.output_item.added","sequence_number":0,"output_index":%d,"item":{"id":%s,"type":"message","status":"in_progress","role":"assistant","phase":%s,"content":[]}}`,
			outputIndex, jsonString(itemID), jsonString(phase))),
		openaiEvent(fmt.Sprintf(
			`{"type":"response.content_part.added","sequence_number":0,"item_id":%s,"output_index":%d,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`,
			jsonString(itemID), outputIndex)),
	}
	var text string
	for _, delta := range deltas {
		text += delta
		frames = append(frames, openaiEvent(fmt.Sprintf(
			`{"type":"response.output_text.delta","sequence_number":0,"item_id":%s,"output_index":%d,"content_index":0,"delta":%s}`,
			jsonString(itemID), outputIndex, jsonString(delta))))
	}
	frames = append(frames,
		openaiEvent(fmt.Sprintf(
			`{"type":"response.content_part.done","sequence_number":0,"item_id":%s,"output_index":%d,"content_index":0,"part":{"type":"output_text","text":%s,"annotations":[]}}`,
			jsonString(itemID), outputIndex, jsonString(text))),
		openaiEvent(fmt.Sprintf(
			`{"type":"response.output_item.done","sequence_number":0,"output_index":%d,"item":{"id":%s,"type":"message","status":"completed","role":"assistant","phase":%s,"content":[{"type":"output_text","text":%s,"annotations":[]}]}}`,
			outputIndex, jsonString(itemID), jsonString(phase), jsonString(text))),
	)
	return frames
}

func openaiUsage(in, out int) string {
	return fmt.Sprintf(
		`{"input_tokens":%d,"input_tokens_details":{"cached_tokens":0},"output_tokens":%d,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":%d}`,
		in, out, in+out)
}

func openaiCompletedFrame(respID string, in, out int) string {
	return openaiEvent(fmt.Sprintf(
		`{"type":"response.completed","sequence_number":0,"response":{"id":%s,"object":"response","created_at":0,"status":"completed","model":"test-model","output":[],"usage":%s}}`,
		jsonString(respID), openaiUsage(in, out)))
}

// openaiTextStream scripts one streamed assistant text answer ending
// completed, with the given phase on the message item.
func openaiTextStream(respID, phase string, deltas ...string) string {
	frames := append([]string{openaiCreatedFrame(respID)}, openaiMessageFrames(0, "msg_1", phase, deltas...)...)
	frames = append(frames, openaiCompletedFrame(respID, 12, 3))
	return strings.Join(frames, "")
}

// openaiJSON scripts one non-streamed completed response carrying text.
func openaiJSON(respID, text string) string {
	return fmt.Sprintf(
		`{"id":%s,"object":"response","created_at":0,"status":"completed","model":"test-model","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":%s,"annotations":[]}]}],"usage":%s}`,
		jsonString(respID), jsonString(text), openaiUsage(40, 20))
}

// --- Anthropic Messages SSE frames ----------------------------------

func claudeEvent(typ, data string) string { return "event: " + typ + "\ndata: " + data + "\n\n" }

func claudeMessageStartFrame(respID string) string {
	return claudeEvent("message_start", fmt.Sprintf(
		`{"type":"message_start","message":{"id":%s,"type":"message","role":"assistant","model":"test-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}`,
		jsonString(respID)))
}

func claudeTextBlockFrames(index int, deltas ...string) []string {
	frames := []string{claudeEvent("content_block_start", fmt.Sprintf(
		`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, index))}
	for _, delta := range deltas {
		frames = append(frames, claudeEvent("content_block_delta", fmt.Sprintf(
			`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%s}}`,
			index, jsonString(delta))))
	}
	return append(frames, claudeEvent("content_block_stop", fmt.Sprintf(
		`{"type":"content_block_stop","index":%d}`, index)))
}

func claudeThinkingBlockFrames(index int, thinking, signature string) []string {
	return []string{
		claudeEvent("content_block_start", fmt.Sprintf(
			`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":""}}`, index)),
		claudeEvent("content_block_delta", fmt.Sprintf(
			`{"type":"content_block_delta","index":%d,"delta":{"type":"thinking_delta","thinking":%s}}`,
			index, jsonString(thinking))),
		claudeEvent("content_block_delta", fmt.Sprintf(
			`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":%s}}`,
			index, jsonString(signature))),
		claudeEvent("content_block_stop", fmt.Sprintf(
			`{"type":"content_block_stop","index":%d}`, index)),
	}
}

func claudeRedactedThinkingFrames(index int, data string) []string {
	return []string{
		claudeEvent("content_block_start", fmt.Sprintf(
			`{"type":"content_block_start","index":%d,"content_block":{"type":"redacted_thinking","data":%s}}`,
			index, jsonString(data))),
		claudeEvent("content_block_stop", fmt.Sprintf(
			`{"type":"content_block_stop","index":%d}`, index)),
	}
}

func claudeToolUseBlockFrames(index int, callID, name, args string) []string {
	return []string{
		claudeEvent("content_block_start", fmt.Sprintf(
			`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":%s,"name":%s,"input":{}}}`,
			index, jsonString(callID), jsonString(name))),
		claudeEvent("content_block_delta", fmt.Sprintf(
			`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`,
			index, jsonString(args))),
		claudeEvent("content_block_stop", fmt.Sprintf(
			`{"type":"content_block_stop","index":%d}`, index)),
	}
}

func claudeStopFrames(reason string) []string {
	return []string{
		claudeEvent("message_delta", fmt.Sprintf(
			`{"type":"message_delta","delta":{"stop_reason":%s,"stop_sequence":null},"usage":{"output_tokens":9}}`,
			jsonString(reason))),
		claudeEvent("message_stop", `{"type":"message_stop"}`),
	}
}

// claudeStream joins the given frames into one SSE body.
func claudeStream(frames ...string) string { return strings.Join(frames, "") }

// claudeTextStream scripts one streamed text answer ending end_turn.
func claudeTextStream(respID, text string) string {
	frames := append([]string{claudeMessageStartFrame(respID)}, claudeTextBlockFrames(0, text)...)
	return claudeStream(append(frames, claudeStopFrames("end_turn")...)...)
}

// claudeToolUseStream scripts one tool call ending tool_use.
func claudeToolUseStream(respID, callID, name, args string) string {
	frames := append([]string{claudeMessageStartFrame(respID)}, claudeToolUseBlockFrames(0, callID, name, args)...)
	return claudeStream(append(frames, claudeStopFrames("tool_use")...)...)
}

// claudeJSON scripts one non-streamed Messages response.
func claudeJSON(respID, text, stopReason string) string {
	return fmt.Sprintf(
		`{"id":%s,"type":"message","role":"assistant","model":"test-model","content":[{"type":"text","text":%s}],"stop_reason":%s,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":5}}`,
		jsonString(respID), jsonString(text), jsonString(stopReason))
}
