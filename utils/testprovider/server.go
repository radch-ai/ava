// Package testprovider is a test double for the OpenAI Responses and
// Anthropic Messages APIs. It answers what a test scripted and nothing
// else: no model, no matching on input. A session speaks one protocol at
// the prefix its caller mounts it under.
package testprovider

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// The wire protocols a session can speak. The session's protocol decides
// which routes it serves; the other protocol's routes are recorded and
// 404.
const (
	ProtocolOpenAI    = "openai"
	ProtocolAnthropic = "anthropic"
)

// ModelSpec is one model a session's listing reports. Context and
// Output are the limits the listing states; zero omits that limit.
type ModelSpec struct {
	ID      string
	Context int
	Output  int
}

// SessionConfig describes one fake provider session. Protocol defaults to
// openai and an empty Models list lists nothing; Replies is the initial
// script; RecordRequests keeps every received request for assertions.
type SessionConfig struct {
	Protocol       string
	Models         []ModelSpec
	RequiredKey    string
	Replies        []Reply
	RecordRequests bool
}

// Request is one request a session received, recorded for assertions.
type Request struct {
	Method   string
	Path     string
	RawQuery string
	Header   http.Header
	Body     string
}

// Session is one fake provider: its protocol, listing, script, recording
// and holds. Its methods are safe for concurrent use.
type Session struct {
	protocol    string
	models      []ModelSpec
	requiredKey string
	recording   bool

	mu        sync.Mutex
	script    []Reply
	next      int
	requests  []Request
	gates     map[string]*gate
	done      chan struct{}
	closeOnce sync.Once
}

// NewSession builds a session carrying cfg's protocol, listing and initial
// script. An unsupported protocol is an error.
func NewSession(cfg SessionConfig) (*Session, error) {
	protocol := cfg.Protocol
	if protocol == "" {
		protocol = ProtocolOpenAI
	}
	if protocol != ProtocolOpenAI && protocol != ProtocolAnthropic {
		return nil, fmt.Errorf("protocol must be openai or anthropic, got %q", cfg.Protocol)
	}
	return &Session{
		protocol:    protocol,
		models:      append([]ModelSpec(nil), cfg.Models...),
		requiredKey: cfg.RequiredKey,
		recording:   cfg.RecordRequests,
		script:      snapshotReplies(cfg.Replies),
		gates:       map[string]*gate{},
		done:        make(chan struct{}),
	}, nil
}

// snapshotReplies copies a script so callers may reuse their slices and
// event payloads after handing them over.
func snapshotReplies(replies []Reply) []Reply {
	out := make([]Reply, len(replies))
	for i, r := range replies {
		out[i] = r
		if r.Events == nil {
			continue
		}
		events := make([]Event, len(r.Events))
		for j, ev := range r.Events {
			if ev.Data != nil {
				ev.Data = append(json.RawMessage(nil), ev.Data...)
			}
			events[j] = ev
		}
		out[i].Events = events
	}
	return out
}

// Mount registers the session's HTTP routes under prefix on mux: the
// listing and generation routes its protocol owns, and a fallback that
// records and answers 404 to every other path under the prefix. prefix
// must be non-empty and have no trailing slash.
func (s *Session) Mount(mux *http.ServeMux, prefix string) {
	if prefix == "" || strings.HasSuffix(prefix, "/") {
		panic("testprovider: mount prefix must be non-empty and have no trailing slash")
	}
	if s.protocol == ProtocolAnthropic {
		mux.HandleFunc("GET "+prefix+"/v1/models", s.listModels)
		mux.HandleFunc("POST "+prefix+"/v1/messages", s.reply)
	} else {
		mux.HandleFunc("GET "+prefix+"/models", s.listModels)
		mux.HandleFunc("POST "+prefix+"/responses", s.reply)
	}
	mux.HandleFunc(prefix+"/", s.unknownPath)
}

// Load replaces the script and restarts it at its first reply. The
// recording and the holds stay.
func (s *Session) Load(replies ...Reply) {
	script := snapshotReplies(replies)
	s.mu.Lock()
	s.script = script
	s.next = 0
	s.mu.Unlock()
}

// Requests returns every request the session has recorded, in arrival
// order, as detached copies.
func (s *Session) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Request, len(s.requests))
	for i, r := range s.requests {
		out[i] = cloneRequest(r)
	}
	return out
}

// ModelCalls returns the recorded model calls: POST requests to a
// generation route, including rejected attempts. A listing probe is not a
// model call.
func (s *Session) ModelCalls() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Request, 0, len(s.requests))
	for _, r := range s.requests {
		if isModelCall(r) {
			out = append(out, cloneRequest(r))
		}
	}
	return out
}

// ModelCallCount returns how many model calls the session has recorded.
func (s *Session) ModelCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.requests {
		if isModelCall(r) {
			n++
		}
	}
	return n
}

func isModelCall(r Request) bool {
	return r.Method == http.MethodPost &&
		(strings.HasSuffix(r.Path, "/responses") || strings.HasSuffix(r.Path, "/v1/messages"))
}

func cloneRequest(r Request) Request {
	return Request{
		Method: r.Method, Path: r.Path, RawQuery: r.RawQuery,
		Header: r.Header.Clone(), Body: r.Body,
	}
}

// OpenGate releases the named gate now and for every later hold of the
// name.
func (s *Session) OpenGate(name string) {
	s.gateFor(name).open()
}

// Close ends the session: parked requests return at once and no further
// reply or event is written. Close is idempotent.
func (s *Session) Close() {
	s.closeOnce.Do(func() { close(s.done) })
}

func (s *Session) isDone() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// gate is one named hold. open closes the channel exactly once; a later
// hold finds it closed and passes immediately.
type gate struct {
	ch   chan struct{}
	once sync.Once
}

func (g *gate) open() {
	g.once.Do(func() { close(g.ch) })
}

func (g *gate) opened() bool {
	select {
	case <-g.ch:
		return true
	default:
		return false
	}
}

// authorized applies the session's RequiredKey: absent or different
// credentials are rejected before any reply is served.
func (s *Session) authorized(r *http.Request) bool {
	if s.requiredKey == "" {
		return true
	}
	return presentedKey(r) == s.requiredKey
}

// probeReply answers a save-time prompt probe — one "ping" prompt with
// the smallest output cap, not streamed — without consuming the scripted
// replies. A scripted request is a stream or carries its own shape, so a
// script is never mistaken for a probe.
func (s *Session) probeReply(body []byte) (Reply, bool) {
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
		return Reply{}, false
	}
	if s.protocol == ProtocolAnthropic {
		if req.MaxTokens == nil || *req.MaxTokens != 1 || len(req.Messages) != 1 ||
			req.Messages[0].Role != "user" || len(req.Messages[0].Content) != 1 ||
			req.Messages[0].Content[0].Text != "ping" {
			return Reply{}, false
		}
		return ClaudeJSONReply("msg_probe", "ok", "end_turn"), true
	}
	if req.MaxOutputTokens == nil || *req.MaxOutputTokens != 16 ||
		strings.TrimSpace(string(req.Input)) != `"ping"` {
		return Reply{}, false
	}
	return CompletedResponse("resp_probe", "ok"), true
}

// presentedKey is the credential a request presents, in either
// protocol's framing: bearer token or x-api-key.
func presentedKey(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimPrefix(auth, "Bearer ")
	}
	return r.Header.Get("X-Api-Key")
}

// listModels answers the session's model listing in its protocol's
// shape: OpenAI-compatible entries carry context_length, Anthropic
// entries carry max_input_tokens and max_tokens on the same model.
func (s *Session) listModels(w http.ResponseWriter, r *http.Request) {
	if s.isDone() {
		http.NotFound(w, r)
		return
	}
	s.record(r, nil)
	if !s.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if s.protocol == ProtocolAnthropic {
		writeAnthropicListing(w, s.models)
		return
	}
	writeOpenAIListing(w, s.models)
}

func writeOpenAIListing(w http.ResponseWriter, models []ModelSpec) {
	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		entry := map[string]any{"id": m.ID, "object": "model"}
		if m.Context > 0 {
			entry["context_length"] = m.Context
		}
		data = append(data, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func writeAnthropicListing(w http.ResponseWriter, models []ModelSpec) {
	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		entry := map[string]any{
			"id": m.ID, "type": "model", "display_name": m.ID,
			"max_input_tokens": nil, "max_tokens": nil,
		}
		if m.Context > 0 {
			entry["max_input_tokens"] = m.Context
		}
		if m.Output > 0 {
			entry["max_tokens"] = m.Output
		}
		data = append(data, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "has_more": false})
}

func (s *Session) reply(w http.ResponseWriter, r *http.Request) {
	if s.isDone() {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	// A save-time probe is answered from the session itself: it never
	// consumes a scripted reply and stays out of the recording, which
	// tests assert the run's own requests against.
	probe, isProbe := s.probeReply(body)
	if !isProbe {
		s.record(r, body)
	}
	if !s.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if isProbe {
		s.serve(w, r, probe)
		return
	}

	// Gates annotate the following reply: a held request consumes gates
	// until it reaches a reply to serve (or the session closes, or the
	// client goes away).
	for {
		s.mu.Lock()
		if s.isDone() {
			s.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		if s.next >= len(s.script) {
			s.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		reply := s.script[s.next]
		s.next++
		s.mu.Unlock()
		if reply.Kind != ReplyGate {
			if s.isDone() {
				http.NotFound(w, r)
				return
			}
			s.serve(w, r, reply)
			return
		}
		if !s.waitGate(r, reply.Gate) {
			if r.Context().Err() == nil {
				// The session closed while the request was held.
				http.NotFound(w, r)
			}
			return
		}
	}
}

// gateFor returns the session's named gate, creating it if needed.
func (s *Session) gateFor(name string) *gate {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.gates[name]
	if g == nil {
		g = &gate{ch: make(chan struct{})}
		s.gates[name] = g
	}
	return g
}

// waitGate blocks until the named gate opens. It reports false when the
// session closes or the client goes away first. A closed session never
// lets a held reply through.
func (s *Session) waitGate(r *http.Request, name string) bool {
	if s.isDone() {
		return false
	}
	g := s.gateFor(name)
	if g.opened() {
		return r.Context().Err() == nil && !s.isDone()
	}
	select {
	case <-r.Context().Done():
		return false
	default:
	}
	select {
	case <-g.ch:
		// The client may have gone away while the gate held it: the
		// abandoned request must not consume the next scripted reply. A
		// closed session stops the hold too.
		return r.Context().Err() == nil && !s.isDone()
	case <-s.done:
		return false
	case <-r.Context().Done():
		return false
	}
}

func (s *Session) serve(w http.ResponseWriter, r *http.Request, reply Reply) {
	switch reply.Kind {
	case ReplyStream:
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for _, ev := range reply.Events {
			if ev.Hold != "" && !s.waitGate(r, ev.Hold) {
				return
			}
			if s.isDone() {
				return
			}
			if s.protocol == ProtocolAnthropic {
				// The Messages stream names every event; the SDK reads
				// the type from the event line and the data body.
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, ev.Data)
			} else {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", ev.Data)
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	case ReplyJSON:
		status := reply.Status
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply.Body)
	default:
		http.Error(w, "unknown reply kind", http.StatusInternalServerError)
	}
}

// record appends one request to the session's recording when recording is
// enabled; no header map or body is kept otherwise.
func (s *Session) record(r *http.Request, body []byte) {
	if !s.recording {
		return
	}
	req := Request{
		Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery,
		Header: r.Header.Clone(), Body: string(body),
	}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
}

// unknownPath answers and records any other request under the session's
// prefix, so a test can prove what was and was not sent.
func (s *Session) unknownPath(w http.ResponseWriter, r *http.Request) {
	if s.isDone() {
		http.NotFound(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	s.record(r, body)
	http.NotFound(w, r)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
