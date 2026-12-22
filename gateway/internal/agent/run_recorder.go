package agent

// Run recording: Eino's own synchronous extension points carry the
// thread structure. The model handler records each complete native
// assistant call group before its tools can run; the tool wrapper
// (tool_capture.go) records each invocation's original outcome. Both
// writes are required — a failure returns into the graph and stops it,
// surfacing as a message-level run failure.
//
// The recorder is owner-independent: it writes through a runSink and
// knows nothing of the conversation's owner. The user lane and the
// child entry (subagent_child.go) supply their own sinks; the hook
// logic, validation, and registry here are the one implementation both
// run.
//
// All state here is run-local: the recorder is built per run and
// captured by that run's tool wrappers. Closing it at run end keeps
// an abandoned parallel invocation from writing a late row into the
// transcript, so no callback can touch a later run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/wstypes"
)

// requiredWriteError marks a transcript write that failed while the
// graph was running. The event loop classifies it as a message-level
// failure before any stop/cancel check, so a write racing a user stop
// still fails the message.
type requiredWriteError struct{ err error }

func (e *requiredWriteError) Error() string { return e.err.Error() }
func (e *requiredWriteError) Unwrap() error { return e.err }

// runSink is the durable half one recording run writes through. Both
// entrypoints supply an implementation — the user lane (run_sink.go)
// commits into the agent journal inside its publication boundary, the
// child entry into its private task — and the recorder knows nothing
// about the owner beyond this contract. committed, when set, runs after
// the rows are durable and before the write becomes observable to
// anyone else: the recorder updates its registry there, so no observer
// ever sees a write the registry does not yet name.
type runSink interface {
	AppendRunMessages(ctx context.Context, runID string, msgs []backend.ThreadMessageDraft, committed func()) error
	RecordToolStarted(ctx context.Context, runID, invocationID, callID, name, args string, committed func()) error
	RecordToolFinished(ctx context.Context, runID, invocationID, result string, errText *string, tasks []backend.SubagentTask, committed func()) error
}

// invState is one invocation of the active run as the prefix snapshot
// reports it: the recorded intent plus, once it finishes, its outcome.
// The map key is the invocation id, so the state need not repeat it.
type invState struct {
	callID    string
	name      string
	args      string
	result    string
	errText   string
	pending   bool
	committed bool // outcome row is durable; the sink carries it now
}

// runRecorder records one run's replay structure through the
// assistant-message hook and the tool wrapper's outcome capture, and
// keeps the run's invocation registry for the prefix snapshot.
type runRecorder struct {
	*adk.TypedBaseChatModelAgentMiddleware[*schema.AgenticMessage]

	runID string
	sink  runSink
	// emitCtx carries the required writes: it outlives the run's own
	// cancel, so a stopped run still records its last outcome.
	emitCtx context.Context
	// logger and agentID label the recorder's own log lines (tool panics,
	// failed calls); the recorder is owner-independent, so the entrypoint
	// that built it hands both in.
	logger  zerolog.Logger
	agentID string
	// scrub sanitizes the copies this recorder persists.
	scrub func(string) string
	// scrubArgs sanitizes a JSON argument copy through the structured
	// walk, which also decodes escaped spellings.
	scrubArgs func(string) string
	// hasSecret reports whether a marshaled message still carries a
	// high-confidence credential in a field that must stay unchanged.
	hasSecret func(string) bool
	// outcomeTasks, when set, names the ended child runs a wait
	// invocation collected; they ride the same outcome transaction.
	outcomeTasks func(invocationID string) []backend.SubagentTask
	// afterOutcome, when set, runs inside the outcome commit boundary
	// after an invocation's outcome row is durable; the wait tool's
	// completion hook hangs here.
	afterOutcome func(invocationID string)
	// protocol is the run's provider protocol: it decides how a
	// reasoning block's text is treated. A thread replays only to its
	// bound protocol, so the writer's protocol is the reader's.
	protocol apitypes.ProviderProtocol

	// writeMu serializes the closed-check and the sink across
	// persist/recordStart/recordOutcome and close: a late callback
	// either finishes its write before close lands or refuses after —
	// never a durable row after the run's window. It is a separate
	// mutex from mu on purpose: mu is never held across the sink, so
	// publication lock order (pubMu → snapMu → a.mu) cannot invert.
	// writeMu sits above that order — nothing below it acquires it —
	// and is held across the sink and the publication it triggers.
	writeMu sync.Mutex
	mu      sync.Mutex
	closed  bool
	last    *schema.AgenticMessage // the group's payload and, at the end, the terminal answer
	// invocations is the registry; order records first-start order so
	// the prefix snapshot is stable rather than map-ordered.
	invocations map[string]*invState
	order       []string
}

// newRunRecorder builds one run's recorder over a sink: runID names the
// run's rows for the sink, emitCtx carries the required writes, scrub
// sanitizes every persisted copy, scrubArgs the JSON arguments, and
// hasSecret guards opaque fields; protocol decides how signed reasoning
// text is treated; logger and agentID label the recorder's own log lines.
func newRunRecorder(sink runSink, runID string, emitCtx context.Context, scrub func(string) string,
	scrubArgs func(string) string, hasSecret func(string) bool, protocol apitypes.ProviderProtocol,
	logger zerolog.Logger, agentID string) *runRecorder {
	return &runRecorder{
		TypedBaseChatModelAgentMiddleware: &adk.TypedBaseChatModelAgentMiddleware[*schema.AgenticMessage]{},
		runID:                             runID,
		emitCtx:                           emitCtx,
		sink:                              sink,
		logger:                            logger,
		agentID:                           agentID,
		invocations:                       make(map[string]*invState),
		scrub:                             scrub,
		scrubArgs:                         scrubArgs,
		hasSecret:                         hasSecret,
		protocol:                          protocol,
	}
}

// AfterModelRewriteState runs inside the model node, after the native
// response is assembled and before the tools node dispatches: the
// complete assistant message, its text, call ids, names, arguments,
// and declared order are all present. An error here aborts the model
// call, so the group's tools never run.
func (r *runRecorder) AfterModelRewriteState(
	ctx context.Context,
	state *adk.TypedChatModelAgentState[*schema.AgenticMessage],
	_ *adk.TypedModelContext[*schema.AgenticMessage],
) (context.Context, *adk.TypedChatModelAgentState[*schema.AgenticMessage], error) {
	if state == nil || len(state.Messages) == 0 {
		return ctx, state, nil
	}
	msg := state.Messages[len(state.Messages)-1]
	if msg == nil || msg.Role != schema.AgenticRoleTypeAssistant {
		return ctx, state, nil
	}

	r.mu.Lock()
	r.last = msg
	r.mu.Unlock()

	// The one completion signal every provider fills. A stream cut
	// before its terminal event leaves the status in progress, so it is
	// refused here like any other unfinished answer.
	if err := requireCompleted(msg); err != nil {
		return ctx, state, err
	}

	calls := functionToolCalls(msg)
	if len(calls) == 0 {
		// The terminal answer; settlement owns its row so the payload is
		// persisted exactly once.
		return ctx, state, nil
	}

	seen := make(map[string]struct{}, len(calls))
	for _, c := range calls {
		if c.CallID == "" {
			return ctx, state, errors.New("assistant tool call has no id")
		}
		if c.Name == "" {
			return ctx, state, fmt.Errorf("assistant tool call %q has no name", c.CallID)
		}
		if _, dup := seen[c.CallID]; dup {
			return ctx, state, fmt.Errorf("assistant message repeats call id %q", c.CallID)
		}
		seen[c.CallID] = struct{}{}
	}
	payload, err := r.storedCopy(msg)
	if err != nil {
		return ctx, state, err
	}
	if err := r.persist([]backend.ThreadMessageDraft{{
		RunID:   r.runID,
		Message: payload,
	}}); err != nil {
		return ctx, state, err
	}
	return ctx, state, nil
}

// storedCopy builds the message to persist: a deep copy of the model's
// own message, scrubbed on the copy immediately before the write, so
// what rides the wire is the only thing kept. Marshalling and
// unmarshalling first means the stored bytes are exactly what a reload
// decodes. Ordinary text and tool arguments scrub; Claude's signed
// thinking — a reasoning block carrying a signature under the Anthropic
// protocol — must survive unchanged, so a secret the scrubber detects
// inside it fails the write rather than storing or altering the field.
func (r *runRecorder) storedCopy(msg *schema.AgenticMessage) (*schema.AgenticMessage, error) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal model message: %w", err)
	}
	var copy schema.AgenticMessage
	if err := json.Unmarshal(raw, &copy); err != nil {
		return nil, fmt.Errorf("reload model message: %w", err)
	}
	for _, b := range copy.ContentBlocks {
		if b == nil {
			continue
		}
		switch {
		case b.AssistantGenText != nil:
			b.AssistantGenText.Text = r.cleanCopy(b.AssistantGenText.Text)
		case b.FunctionToolCall != nil:
			// JSON-aware: valid arguments decode in the structured
			// walk, and the malformed fallback decodes escapes too.
			b.FunctionToolCall.Arguments = r.scrubArgs(b.FunctionToolCall.Arguments)
		case b.FunctionToolResult != nil:
			for _, c := range b.FunctionToolResult.Content {
				if c != nil && c.Text != nil {
					c.Text.Text = r.cleanCopy(c.Text.Text)
				}
			}
		case b.Reasoning != nil:
			// The two bridges put different things in the same fields:
			// OpenAI keeps an opaque encrypted payload in Signature and
			// a summary in Text (safe to scrub); Claude's thinking text
			// is signed over, so altering it invalidates the signature
			// and a detected secret must fail the write instead. The
			// protocol the run wrote through decides.
			if r.protocol == apitypes.ProviderProtocolAnthropic && b.Reasoning.Signature != "" {
				if r.hasSecret(b.Reasoning.Text) {
					return nil, fmt.Errorf("scrub would alter signed thinking text (signature %q…)", firstRunes(b.Reasoning.Signature))
				}
				continue
			}
			b.Reasoning.Text = r.cleanCopy(b.Reasoning.Text)
			if b.Reasoning.OpenAIExtension != nil {
				for _, c := range b.Reasoning.OpenAIExtension.Content {
					if c != nil {
						c.Text = r.cleanCopy(c.Text)
					}
				}
			}
		}
	}
	// Whatever a secret sits in now is a field the scrubber must not
	// touch — a signature, opaque provider metadata, a block Ava does
	// not rewrite. Storing it would leak; rewriting it would invalidate
	// the replay. The write fails through the recorder's error path.
	stored, err := json.Marshal(&copy)
	if err != nil {
		return nil, fmt.Errorf("marshal stored message: %w", err)
	}
	if r.hasSecret(string(stored)) {
		return nil, errors.New("stored message carries a secret in a field that must stay unchanged")
	}
	return &copy, nil
}

// firstRunes renders a short hint of a signature for a failure message:
// enough to name the block, never the opaque payload it protects.
func firstRunes(s string) string {
	runes := []rune(s)
	if len(runes) > 12 {
		return string(runes[:12])
	}
	return s
}

// cleanCopy sanitizes one persisted copy through the run's scrubber.
func (r *runRecorder) cleanCopy(content string) string {
	return r.scrub(content)
}

// persist writes one required batch through the sink. A closed recorder
// refuses: the run is over, and a late row would land after the next
// run's prompt.
func (r *runRecorder) persist(msgs []backend.ThreadMessageDraft) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.isClosed() {
		return nil
	}
	if err := r.sink.AppendRunMessages(r.emitCtx, r.runID, msgs, nil); err != nil {
		return &requiredWriteError{err: err}
	}
	return nil
}

// recordStart records one invocation's intent before it runs and
// registers the invocation for the prefix snapshot. A required-write
// error reaches the wrapper, which then never invokes the tool: intent
// the sink cannot record must not run.
func (r *runRecorder) recordStart(invocationID, callID, name, args string) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.isClosed() {
		return nil
	}
	err := r.sink.RecordToolStarted(r.emitCtx, r.runID, invocationID, callID, name, args, func() {
		// Registration rides the commit boundary: a prefix cut taken
		// after the write went out always names this call.
		r.mu.Lock()
		r.invocations[invocationID] = &invState{
			callID:  callID,
			name:    name,
			args:    args,
			pending: true,
		}
		r.order = append(r.order, invocationID)
		r.mu.Unlock()
	})
	if err != nil {
		return &requiredWriteError{err: err}
	}
	return nil
}

// recordOutcome commits the invocation's outcome row. It returns a
// required-write error when the write fails — the wrapper passes it out
// of the invocation so the run fails at message level.
func (r *runRecorder) recordOutcome(invocationID, result string, invocationErr error) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	errText := ""
	if invocationErr != nil {
		// One rendered cause, sanitized like every persisted copy, for
		// the row and the live bubble, so live and reloaded state never
		// disagree on wording.
		errText = r.cleanCopy(cleanToolError(invocationErr))
	}
	r.mu.Lock()
	closed := r.closed
	if !closed {
		if inv, ok := r.invocations[invocationID]; ok {
			inv.result = result
			inv.errText = errText
			inv.pending = false
		}
	}
	r.mu.Unlock()
	if closed {
		return nil
	}
	// The journal's error half is a nil-or-value pointer, so an empty
	// rendered cause stays absent from the stored envelope.
	var errRef *string
	if errText != "" {
		errRef = &errText
	}
	var tasks []backend.SubagentTask
	if r.outcomeTasks != nil {
		tasks = r.outcomeTasks(invocationID)
	}
	err := r.sink.RecordToolFinished(r.emitCtx, r.runID, invocationID, result, errRef, tasks, func() {
		// The committed outcome rides the sink as a tool row: mark the
		// invocation inside the commit boundary so a prefix cut racing
		// the write cannot still report it as snapshot state.
		r.mu.Lock()
		if inv, ok := r.invocations[invocationID]; ok {
			inv.committed = true
		}
		r.mu.Unlock()
		if r.afterOutcome != nil {
			r.afterOutcome(invocationID)
		}
	})
	if err != nil {
		return &requiredWriteError{err: err}
	}
	return nil
}

// snapshotInvocations renders the run's invocations for a prefix
// snapshot, pending ones included: a device that reconnects mid-call
// sees the call that began while it was away. Committed invocations
// ride the journal as tool rows; the snapshot carries only what is not
// yet durable.
func (r *runRecorder) snapshotInvocations() []wstypes.ToolInvocationState {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]wstypes.ToolInvocationState, 0, len(r.order))
	for _, id := range r.order {
		inv, ok := r.invocations[id]
		if !ok || inv.committed {
			continue
		}
		state := wstypes.ToolInvocationState{
			InvocationID: id,
			CallID:       inv.callID,
			Name:         inv.name,
			Args:         inv.args,
			Result:       inv.result,
			Error:        inv.errText,
			Pending:      inv.pending,
		}
		out = append(out, state)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// close ends the run's recording window. Late invocations may still
// report their wire event, but never write a durable row.
func (r *runRecorder) close() {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}

func (r *runRecorder) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// terminalDraft builds the terminal answer's row: the model's whole
// scrubbed message when the run completed a turn, or the accumulated
// streamed text alone — an Ava-written assistant message — for a
// stopped run. A stored copy that cannot be built is an error: a
// terminal row without one would replay as Ava-written text on the
// next run.
func (r *runRecorder) terminalDraft(fallback string) (backend.ThreadMessageDraft, error) {
	r.mu.Lock()
	last := r.last
	r.mu.Unlock()
	if last != nil && len(functionToolCalls(last)) == 0 {
		payload, err := r.storedCopy(last)
		if err != nil {
			return backend.ThreadMessageDraft{}, err
		}
		return backend.ThreadMessageDraft{
			RunID:   r.runID,
			Message: payload,
		}, nil
	}
	return backend.ThreadMessageDraft{
		RunID:   r.runID,
		Message: avaAssistantText(r.cleanCopy(fallback)),
	}, nil
}

// avaAssistantText builds the assistant text message Ava writes
// itself — a stopped run's partial answer: one text block, no
// response metadata, so replay sends it as an output message without
// item IDs or status.
func avaAssistantText(text string) *schema.AgenticMessage {
	return &schema.AgenticMessage{
		Role:          schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.AssistantGenText{Text: text})},
	}
}
