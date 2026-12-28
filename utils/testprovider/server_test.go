package testprovider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// startSession mounts one recording session under /fixture on its own
// loopback listener.
func startSession(t *testing.T, cfg SessionConfig) (*Session, *httptest.Server) {
	t.Helper()
	cfg.RecordRequests = true
	sess, err := NewSession(cfg)
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	mux := http.NewServeMux()
	sess.Mount(mux, "/fixture")
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		sess.Close()
		ts.Close()
	})
	return sess, ts
}

func do(t *testing.T, ts *httptest.Server, method, path, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return res
}

func readBody(t *testing.T, res *http.Response) string {
	t.Helper()
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(raw)
}

type postResult struct {
	status int
	body   string
	err    error
}

// postAsync sends one POST from a worker that never touches t.
func postAsync(ts *httptest.Server, path, body string) <-chan postResult {
	done := make(chan postResult, 1)
	go func() {
		res, err := ts.Client().Post(ts.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			done <- postResult{err: err}
			return
		}
		defer func() { _ = res.Body.Close() }()
		raw, err := io.ReadAll(res.Body)
		done <- postResult{status: res.StatusCode, body: string(raw), err: err}
	}()
	return done
}

func TestSessionServesRepliesInOrder(t *testing.T) {
	_, ts := startSession(t, SessionConfig{Replies: []Reply{
		TextStream("resp_1", "final_answer", "Hel"),
		TextStream("resp_2", "final_answer", "Second"),
	}})

	first := readBody(t, do(t, ts, http.MethodPost, "/fixture/responses", `{"model":"m"}`, nil))
	if !strings.Contains(first, `"delta":"Hel"`) {
		t.Fatalf("first reply = %s, want the first scripted text", first)
	}
	second := readBody(t, do(t, ts, http.MethodPost, "/fixture/responses", `{"model":"m"}`, nil))
	if !strings.Contains(second, `"delta":"Second"`) {
		t.Fatalf("second reply = %s, want the second scripted text", second)
	}
}

func TestExhaustedScriptAnswers404AndIsRecorded(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{Replies: []Reply{
		TextStream("resp_1", "final_answer", "Hel"),
	}})

	readBody(t, do(t, ts, http.MethodPost, "/fixture/responses", `{"model":"m"}`, nil))
	res := do(t, ts, http.MethodPost, "/fixture/responses", `{"model":"m"}`, nil)
	body := readBody(t, res)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("exhausted reply = %d %s, want 404", res.StatusCode, body)
	}
	if got := len(sess.Requests()); got != 2 {
		t.Fatalf("recorded %d requests, want 2", got)
	}
}

// A save-time probe — one "ping" prompt with the smallest output cap,
// not streamed — is answered without consuming the scripted replies.
func TestProbeRequestAnsweredWithoutConsumingScript(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{Replies: []Reply{
		TextStream("resp_1", "final_answer", "Hel"),
	}})

	probe := `{"model":"m","input":"ping","max_output_tokens":16,"stream":false}`
	res := do(t, ts, http.MethodPost, "/fixture/responses", probe, nil)
	body := readBody(t, res)
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `"status":"completed"`) {
		t.Fatalf("probe reply = %d %s, want a completed 200", res.StatusCode, body)
	}

	run := readBody(t, do(t, ts, http.MethodPost, "/fixture/responses",
		`{"model":"m","input":"hi","stream":true}`, nil))
	if !strings.Contains(run, `"delta":"Hel"`) {
		t.Fatalf("next run reply = %s, want the first scripted reply", run)
	}
	if got := len(sess.Requests()); got != 1 {
		t.Errorf("recorded %d requests, want 1 (the probe is not recorded)", got)
	}
}

// The Anthropic probe shape (one "ping" message, max_tokens 1) is
// answered the same way, without consuming the script.
func TestAnthropicProbeRequestAnsweredWithoutConsumingScript(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{Protocol: ProtocolAnthropic, Replies: []Reply{
		ClaudeTextStream("msg_1", "Hi"),
	}})

	probe := `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":"ping"}]}]}`
	res := do(t, ts, http.MethodPost, "/fixture/v1/messages", probe, nil)
	body := readBody(t, res)
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `"type":"message"`) {
		t.Fatalf("probe reply = %d %s, want a message 200", res.StatusCode, body)
	}

	run := readBody(t, do(t, ts, http.MethodPost, "/fixture/v1/messages",
		`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil))
	if !strings.Contains(run, `"text":"Hi"`) {
		t.Fatalf("next run reply = %s, want the first scripted reply", run)
	}
	if got := len(sess.Requests()); got != 1 {
		t.Errorf("recorded %d requests, want 1 (the probe is not recorded)", got)
	}
}

func TestRecordingHoldsMethodPathHeaderBody(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{Replies: []Reply{
		TextStream("resp_1", "final_answer", "Hel"),
	}})

	readBody(t, do(t, ts, http.MethodPost, "/fixture/responses", `{"model":"m"}`,
		map[string]string{"Authorization": "Bearer sk-test"}))

	got := sess.Requests()
	if len(got) != 1 {
		t.Fatalf("recorded %d requests, want 1", len(got))
	}
	req := got[0]
	if req.Method != http.MethodPost {
		t.Errorf("method = %q, want POST", req.Method)
	}
	if want := "/fixture/responses"; req.Path != want {
		t.Errorf("path = %q, want %q", req.Path, want)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer sk-test" {
		t.Errorf("authorization = %q, want the sent header", got)
	}
	if req.Body != `{"model":"m"}` {
		t.Errorf("body = %q, want the sent body", req.Body)
	}
}

func TestSessionsAreIsolated(t *testing.T) {
	firstSess, firstTS := startSession(t, SessionConfig{Replies: []Reply{
		TextStream("resp_1", "final_answer", "First"),
	}})
	secondSess, secondTS := startSession(t, SessionConfig{Replies: []Reply{
		TextStream("resp_2", "final_answer", "Second"),
	}})

	body := readBody(t, do(t, firstTS, http.MethodPost, "/fixture/responses", "{}", nil))
	if !strings.Contains(body, `"delta":"First"`) {
		t.Fatalf("first session replied %s", body)
	}
	if got := len(secondSess.Requests()); got != 0 {
		t.Fatalf("second session recorded %d requests, want 0", got)
	}
	if got := readBody(t, do(t, secondTS, http.MethodPost, "/fixture/responses", "{}", nil)); !strings.Contains(got, `"delta":"Second"`) {
		t.Fatalf("second session replied %s", got)
	}
	if got := len(firstSess.Requests()); got != 1 {
		t.Fatalf("first session recorded %d requests, want 1", got)
	}
}

func TestJSONReplyReturnsStatusAndBody(t *testing.T) {
	_, ts := startSession(t, SessionConfig{Replies: []Reply{
		JSONReply(400, `{"error":{"code":"context_length_exceeded"}}`),
	}})

	res := do(t, ts, http.MethodPost, "/fixture/responses", "{}", nil)
	body := readBody(t, res)
	if res.StatusCode != 400 {
		t.Fatalf("status = %d, want 400", res.StatusCode)
	}
	if body != `{"error":{"code":"context_length_exceeded"}}` {
		t.Fatalf("body = %q, want the scripted body", body)
	}
}

func TestUnknownSubpathAnswers404AndIsRecorded(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{})

	res := do(t, ts, http.MethodGet, "/fixture/other", "", nil)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown subpath = %d, want 404", res.StatusCode)
	}
	readBody(t, res)
	if got := len(sess.Requests()); got != 1 {
		t.Fatalf("recorded %d requests, want 1", got)
	}
}

func TestClosedSessionAnswers404(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{Replies: []Reply{
		TextStream("resp_1", "final_answer", "Hel"),
	}})
	sess.Close()
	sess.Close() // idempotent

	res := do(t, ts, http.MethodPost, "/fixture/responses", "{}", nil)
	body := readBody(t, res)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("reply after close = %d, want 404", res.StatusCode)
	}
	if strings.Contains(body, "Hel") {
		t.Fatalf("closed session served a reply: %s", body)
	}
}

func TestGateHoldsTheResponseUntilOpened(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{Replies: []Reply{
		Gate("hold"), TextStream("resp_1", "final_answer", "Hel"),
	}})

	done := postAsync(ts, "/fixture/responses", `{"model":"m"}`)
	select {
	case res := <-done:
		t.Fatalf("response completed before the gate opened: %+v", res)
	case <-time.After(150 * time.Millisecond):
	}
	sess.OpenGate("hold")
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("held reply: %v", res.err)
		}
		if res.status != http.StatusOK || !strings.Contains(res.body, `"delta":"Hel"`) {
			t.Fatalf("held reply = %d %s, want the next scripted text", res.status, res.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held response did not resume after the gate opened")
	}
	if got := len(sess.Requests()); got != 1 {
		t.Fatalf("recorded %d requests, want 1", got)
	}
}

// TestEventHoldPausesMidStream: a held event stops the stream at that frame.
// The frames before it are already on the wire; the rest follows once the
// gate opens.
func TestEventHoldPausesMidStream(t *testing.T) {
	events := MessageItemEvents(0, "msg_1", "final_answer", "par ", "tial")
	events[3].Hold = "mid" // the second delta
	stream := append(append([]Event{CreatedEvent("resp_1")}, events...),
		CompletedEvent("resp_1", Usage{Input: 12, Output: 3}))
	sess, ts := startSession(t, SessionConfig{Replies: []Reply{Stream(stream...)}})

	res := do(t, ts, http.MethodPost, "/fixture/responses", `{"model":"m"}`, nil)
	defer func() { _ = res.Body.Close() }()

	var seen strings.Builder
	buf := make([]byte, 4096)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(seen.String(), `"delta":"par "`) {
		if time.Now().After(deadline) {
			t.Fatal("the prefix never arrived")
		}
		n, err := res.Body.Read(buf)
		seen.Write(buf[:n])
		if err != nil {
			t.Fatalf("read prefix: %v", err)
		}
	}

	// The held delta and everything after it wait for the gate. One
	// reader parks on the body, so nothing past the hold can slip by.
	more := make(chan string, 1)
	go func() {
		n, _ := res.Body.Read(buf)
		more <- string(buf[:n])
	}()
	select {
	case chunk := <-more:
		t.Fatalf("a frame arrived before the gate opened: %s", chunk)
	case <-time.After(150 * time.Millisecond):
	}

	sess.OpenGate("mid")
	var first string
	select {
	case first = <-more:
	case <-time.After(5 * time.Second):
		t.Fatal("the held event did not resume after the gate opened")
	}
	rest, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read rest: %v", err)
	}
	all := first + string(rest)
	if !strings.Contains(all, `"delta":"tial"`) || !strings.Contains(all, "response.completed") {
		t.Fatalf("the rest of the stream after the gate = %s", all)
	}
}

func TestOpenedGatePassesImmediately(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{Replies: []Reply{
		Gate("early"), TextStream("resp_1", "final_answer", "Hel"),
	}})
	sess.OpenGate("early")

	body := readBody(t, do(t, ts, http.MethodPost, "/fixture/responses", `{"model":"m"}`, nil))
	if !strings.Contains(body, `"delta":"Hel"`) {
		t.Fatalf("reply = %s, want the scripted text", body)
	}
}

func TestGateEndsOnClientDisconnect(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{Replies: []Reply{
		Gate("never"), TextStream("resp_1", "final_answer", "Hel"),
	}})

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/fixture/responses", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		if res, err := ts.Client().Do(req); err == nil {
			_ = res.Body.Close()
		}
	}()
	// Recorded before it parks, so the handler is provably holding.
	deadline := time.Now().Add(2 * time.Second)
	for len(sess.Requests()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("request never reached the mock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not exit after the client went away")
	}
	sess.OpenGate("never")
	sess.OpenGate("never") // idempotent
}

// An Anthropic session serves its Messages routes and rejects the
// OpenAI ones; every rejection is recorded, so a test can prove what
// was never served.
func TestAnthropicSessionServesOnlyMessagesRoutes(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{
		Protocol: ProtocolAnthropic,
		Models:   []ModelSpec{{ID: "claude-1", Context: 200000, Output: 64000}},
		Replies:  []Reply{ClaudeTextStream("msg_1", "Hello")},
	})

	listing := readBody(t, do(t, ts, http.MethodGet, "/fixture/v1/models", "", nil))
	if !strings.Contains(listing, `"max_input_tokens":200000`) ||
		!strings.Contains(listing, `"max_tokens":64000`) {
		t.Fatalf("anthropic listing = %s, want both limits on the same model", listing)
	}

	res := do(t, ts, http.MethodPost, "/fixture/responses", "{}", nil)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("openai route on an anthropic session = %d, want 404", res.StatusCode)
	}
	readBody(t, res)

	res = do(t, ts, http.MethodPost, "/fixture/v1/messages", "{}", nil)
	body := readBody(t, res)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("messages route = %d, want 200", res.StatusCode)
	}
	// The Messages stream names every event on the SSE line; the SDK
	// reads the type from there.
	if !strings.Contains(body, "event: message_start") ||
		!strings.Contains(body, `data: {"type":"message_start"`) {
		t.Fatalf("anthropic stream = %s, want named event frames", body)
	}
	if got := len(sess.Requests()); got != 3 {
		t.Fatalf("recorded %d requests, want 3 (listing, rejected, served)", got)
	}
}

// An OpenAI session serves models/responses and rejects the Messages
// routes, recorded like any other unserved request.
func TestOpenAISessionRejectsMessagesRoutes(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{
		Models:  []ModelSpec{{ID: "test-model", Context: 8192}},
		Replies: []Reply{TextStream("resp_1", "final_answer", "Hello")},
	})

	for _, target := range []string{"/fixture/v1/models", "/fixture/v1/messages"} {
		method := http.MethodGet
		if strings.HasSuffix(target, "messages") {
			method = http.MethodPost
		}
		res := do(t, ts, method, target, "{}", nil)
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404", target, res.StatusCode)
		}
		readBody(t, res)
	}
	if got := len(sess.Requests()); got != 2 {
		t.Fatalf("recorded %d rejected requests, want 2", got)
	}

	// And the OpenAI stream stays data-only: no event names.
	body := readBody(t, do(t, ts, http.MethodPost, "/fixture/responses", "{}", nil))
	if strings.Contains(body, "event:") {
		t.Fatalf("openai stream carries named frames: %s", body)
	}
}

// RequiredKey makes the session's listing and generation reject a
// missing or wrong credential, in either protocol's framing.
func TestSessionRequiredKeyRejectsKeyless(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{
		Protocol:    ProtocolAnthropic,
		Models:      []ModelSpec{{ID: "claude-1", Context: 200000}},
		RequiredKey: "sk-test",
		Replies:     []Reply{ClaudeTextStream("msg_1", "Hello")},
	})

	res := do(t, ts, http.MethodGet, "/fixture/v1/models", "", nil)
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("keyless listing = %d, want 401", res.StatusCode)
	}
	readBody(t, res)
	res = do(t, ts, http.MethodGet, "/fixture/v1/models", "", map[string]string{"X-Api-Key": "wrong"})
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong-key listing = %d, want 401", res.StatusCode)
	}
	readBody(t, res)
	res = do(t, ts, http.MethodGet, "/fixture/v1/models", "", map[string]string{"X-Api-Key": "sk-test"})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("keyed listing = %d, want 200", res.StatusCode)
	}
	readBody(t, res)

	// Generation enforces the same key.
	res = do(t, ts, http.MethodPost, "/fixture/v1/messages", "{}", nil)
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("keyless generation = %d, want 401", res.StatusCode)
	}
	readBody(t, res)
	res = do(t, ts, http.MethodPost, "/fixture/v1/messages", "{}", map[string]string{"X-Api-Key": "sk-test"})
	body := readBody(t, res)
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "event: message_start") {
		t.Fatalf("keyed generation = %d %s, want the scripted stream", res.StatusCode, body)
	}
	if got := len(sess.Requests()); got != 5 {
		t.Fatalf("recorded %d requests, want 5", got)
	}
}

// Mixed-protocol sessions run side by side on one mux, each at its own
// prefix, and never serve each other's traffic.
func TestMixedProtocolSessionsAreIsolated(t *testing.T) {
	openaiSess, err := NewSession(SessionConfig{
		Protocol:       ProtocolOpenAI,
		Models:         []ModelSpec{{ID: "test-model", Context: 8192}},
		Replies:        []Reply{TextStream("resp_1", "final_answer", "From OpenAI")},
		RecordRequests: true,
	})
	if err != nil {
		t.Fatalf("new openai session: %v", err)
	}
	anthropicSess, err := NewSession(SessionConfig{
		Protocol:       ProtocolAnthropic,
		Models:         []ModelSpec{{ID: "claude-1", Context: 200000, Output: 64000}},
		Replies:        []Reply{ClaudeTextStream("msg_1", "From Claude")},
		RecordRequests: true,
	})
	if err != nil {
		t.Fatalf("new anthropic session: %v", err)
	}
	mux := http.NewServeMux()
	openaiSess.Mount(mux, "/openai")
	anthropicSess.Mount(mux, "/anthropic")
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		openaiSess.Close()
		anthropicSess.Close()
		ts.Close()
	})

	openaiBody := readBody(t, do(t, ts, http.MethodPost, "/openai/responses", "{}", nil))
	if !strings.Contains(openaiBody, "From OpenAI") {
		t.Fatalf("openai reply = %s", openaiBody)
	}
	anthropicBody := readBody(t, do(t, ts, http.MethodPost, "/anthropic/v1/messages", "{}", nil))
	if !strings.Contains(anthropicBody, "From Claude") || !strings.Contains(anthropicBody, "event: message_stop") {
		t.Fatalf("anthropic reply = %s", anthropicBody)
	}
	if got := len(openaiSess.Requests()); got != 1 {
		t.Fatalf("openai session recorded %d requests, want 1", got)
	}
	if got := len(anthropicSess.Requests()); got != 1 {
		t.Fatalf("anthropic session recorded %d requests, want 1", got)
	}

	// The OpenAI mount does not serve Messages routes.
	rejected := do(t, ts, http.MethodPost, "/openai/v1/messages", "{}", nil)
	readBody(t, rejected)
	if rejected.StatusCode != http.StatusNotFound {
		t.Fatalf("messages route on the openai mount = %d, want 404", rejected.StatusCode)
	}
	if got := len(openaiSess.Requests()); got != 2 {
		t.Fatalf("openai session recorded %d requests, want 2 after the rejected call", got)
	}
	if got := len(anthropicSess.Requests()); got != 1 {
		t.Fatalf("anthropic session recorded %d requests, want 1", got)
	}
}

// Closing a session while a client is connected stops a hold at once: a
// reply held before its headers is never served (404), and a stream held
// mid-answer ends without the held event.
func TestCloseStopsHeldReply(t *testing.T) {
	heldEvent := func() Event {
		ev := CompletedEvent("resp-held", Usage{Input: 1, Output: 1})
		ev.Hold = "blocked"
		return ev
	}
	for _, tc := range []struct {
		name   string
		script []Reply
	}{
		{"before_headers", []Reply{Gate("blocked"), JSONReply(200, `{"unexpected":true}`)}},
		{"mid_stream", []Reply{Stream(CreatedEvent("resp-held"), heldEvent())}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, ts := startSession(t, SessionConfig{Replies: tc.script})

			type result struct {
				status int
				body   string
				err    error
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/fixture/responses", strings.NewReader(`{"model":"m"}`))
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			done := make(chan result, 1)
			go func() {
				res, err := ts.Client().Do(req)
				if err != nil {
					done <- result{err: err}
					return
				}
				defer func() { _ = res.Body.Close() }()
				raw, err := io.ReadAll(res.Body)
				done <- result{status: res.StatusCode, body: string(raw), err: err}
			}()

			deadline := time.Now().Add(2 * time.Second)
			for {
				sess.mu.Lock()
				held := sess.gates["blocked"] != nil
				sess.mu.Unlock()
				if held {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("request never reached the hold")
				}
				time.Sleep(5 * time.Millisecond)
			}

			sess.Close()

			var got result
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("held request did not return after the session closed")
			}
			if got.err != nil {
				t.Fatalf("held request: %v", got.err)
			}
			if tc.name == "before_headers" {
				if got.status != http.StatusNotFound {
					t.Fatalf("status = %d %q, want 404 (the scripted reply must not be served)", got.status, got.body)
				}
				if strings.Contains(got.body, "unexpected") {
					t.Fatalf("body = %q leaked the scripted reply", got.body)
				}
				return
			}
			if got.status != http.StatusOK {
				t.Fatalf("status = %d %q, want 200 stream", got.status, got.body)
			}
			if !strings.Contains(got.body, "response.created") {
				t.Fatalf("stream = %q, want the first event before the hold", got.body)
			}
			if strings.Contains(got.body, "response.completed") {
				t.Fatalf("stream = %q emitted the held event after close", got.body)
			}
		})
	}
}

// Direct Go calls do not hand out the caller's own slices: mutating the
// inputs after NewSession or Load, or the recording returned by Requests,
// never changes what the session serves or records.
func TestSessionSnapshots(t *testing.T) {
	models := []ModelSpec{{ID: "test-model", Context: 8192}}
	events := append([]Event{CreatedEvent("resp_1")},
		MessageItemEvents(0, "msg_1", "final_answer", "Hello")...)
	events = append(events, CompletedEvent("resp_1", Usage{Input: 12, Output: 3}))
	script := []Reply{Stream(events...)}
	sess, ts := startSession(t, SessionConfig{Models: models, Replies: script})

	models[0].ID = "mutated"
	script[0].Events[1] = Event{Type: "mutated", Data: json.RawMessage(`{"type":"mutated"}`)}

	listing := readBody(t, do(t, ts, http.MethodGet, "/fixture/models", "", nil))
	if !strings.Contains(listing, `"id":"test-model"`) || strings.Contains(listing, "mutated") {
		t.Fatalf("listing = %s, want the model as constructed", listing)
	}
	body := readBody(t, do(t, ts, http.MethodPost, "/fixture/responses", "{}",
		map[string]string{"X-Test": "one"}))
	if !strings.Contains(body, `"type":"response.output_item.added"`) || strings.Contains(body, "mutated") {
		t.Fatalf("first reply = %s, want the script as constructed", body)
	}

	next := []Reply{TextStream("resp_2", "final_answer", "First")}
	sess.Load(next...)
	next[0].Events[2] = Event{Type: "mutated", Data: json.RawMessage(`{"type":"mutated"}`)}
	second := readBody(t, do(t, ts, http.MethodPost, "/fixture/responses", "{}", nil))
	if !strings.Contains(second, `"delta":"First"`) || strings.Contains(second, "mutated") {
		t.Fatalf("loaded reply = %s, want the loaded script", second)
	}

	reqs := sess.Requests()
	if len(reqs) != 3 {
		t.Fatalf("recorded %d requests, want 3 (listing plus two replies)", len(reqs))
	}
	reqs[1].Header.Set("X-Test", "mutated")
	reqs[1].Body = "mutated"
	fresh := sess.Requests()
	if got := fresh[1].Header.Get("X-Test"); got != "one" {
		t.Fatalf("header snapshot changed with the caller's copy: %q", got)
	}
	if fresh[1].Body == "mutated" {
		t.Fatal("body snapshot changed with the caller's copy")
	}
}

// Recording is opt-in: a session with RecordRequests false keeps no
// requests or bodies, as the dev fixtures need.
func TestRecordingDisabledKeepsNothing(t *testing.T) {
	sess, err := NewSession(SessionConfig{Replies: []Reply{
		TextStream("resp_1", "final_answer", "Hello"),
	}})
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	mux := http.NewServeMux()
	sess.Mount(mux, "/fixture")
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		sess.Close()
		ts.Close()
	})

	readBody(t, do(t, ts, http.MethodGet, "/fixture/models", "", nil))
	readBody(t, do(t, ts, http.MethodPost, "/fixture/responses", "{}",
		map[string]string{"Authorization": "Bearer sk-test"}))

	if got := len(sess.Requests()); got != 0 {
		t.Fatalf("recorded %d requests with recording off, want 0", got)
	}
	if got := sess.ModelCallCount(); got != 0 {
		t.Fatalf("ModelCallCount = %d with recording off, want 0", got)
	}
}

// Model calls count POSTs to a generation route only: the registration
// listing probe is excluded, a rejected wrong-route POST still counts.
func TestModelCallsExcludeListings(t *testing.T) {
	sess, ts := startSession(t, SessionConfig{
		Models:  []ModelSpec{{ID: "test-model", Context: 8192}},
		Replies: []Reply{Gate("blocked"), TextStream("resp_1", "final_answer", "Hello")},
	})

	readBody(t, do(t, ts, http.MethodGet, "/fixture/models", "", nil))
	rejected := do(t, ts, http.MethodPost, "/fixture/v1/messages", "{}", nil)
	readBody(t, rejected)
	if rejected.StatusCode != http.StatusNotFound {
		t.Fatalf("wrong-protocol route = %d, want 404", rejected.StatusCode)
	}

	done := postAsync(ts, "/fixture/responses", "{}")
	sess.OpenGate("blocked")
	var got postResult
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("opened gate did not release the model call")
	}
	if got.err != nil || got.status != http.StatusOK || !strings.Contains(got.body, "Hello") {
		t.Fatalf("model call = %d %q %v, want the scripted stream", got.status, got.body, got.err)
	}

	if n := sess.ModelCallCount(); n != 2 {
		t.Fatalf("ModelCallCount = %d, want 2 (wrong-route and served POST; listing excluded)", n)
	}
	calls := sess.ModelCalls()
	if len(calls) != 2 {
		t.Fatalf("ModelCalls = %d, want 2", len(calls))
	}
	for _, c := range calls {
		if c.Method != http.MethodPost {
			t.Fatalf("ModelCalls included %s %s, want POST only", c.Method, c.Path)
		}
	}
	if got := len(sess.Requests()); got != 3 {
		t.Fatalf("recorded %d requests, want 3 (listing, rejected POST, served POST)", got)
	}
}

func TestNewSessionRejectsUnknownProtocol(t *testing.T) {
	if _, err := NewSession(SessionConfig{Protocol: "gemini"}); err == nil {
		t.Fatal("NewSession accepted an unsupported protocol")
	}
}
