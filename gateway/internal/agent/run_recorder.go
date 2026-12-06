package agent

// Run recording: Eino's own synchronous extension points carry the
// thread structure. The model handler records each complete native
// assistant call group before its tools can run; the tool wrapper
// (tool_capture.go) records each invocation's original outcome. Both
// writes are required — a failure returns into the graph and stops it,
// surfacing as a message-level run failure.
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

// invState is one invocation of the active run as the prefix snapshot
// reports it: the recorded intent plus, once it finishes, its outcome.
// The map key is the invocation id, so the state need not repeat it.
type invState struct {
	name      string
	args      string
	result    string
	errText   string
	pending   bool
	committed bool // outcome row is durable; the journal carries it now
}

// runRecorder records one run's replay structure through the
// assistant-message hook and the tool wrapper's outcome capture, and
// keeps the run's invocation registry for the prefix snapshot.
type runRecorder struct {
	*adk.TypedBaseChatModelAgentMiddleware[*schema.Message]

	runID   string
	emitCtx context.Context
	lane    *UserAgent
	// scrub sanitizes the copies this recorder persists.
	scrub func(string) string

	// writeMu serializes the closed-check and the journal sink across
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
	last    *schema.Message // the group's text and, at the end, the terminal answer
	// invocations is the registry; order records first-start order so
	// the prefix snapshot is stable rather than map-ordered.
	invocations map[string]*invState
	order       []string
}

// newRunRecorder builds one run's recorder. The lane owns the agent
// identity and the journal the backend attributes rows through; the
// item's execution thread was resolved when the item started.
func newRunRecorder(lane *UserAgent, runID string, emitCtx context.Context) *runRecorder {
	return &runRecorder{
		TypedBaseChatModelAgentMiddleware: &adk.TypedBaseChatModelAgentMiddleware[*schema.Message]{},
		runID:                             runID,
		emitCtx:                           emitCtx,
		lane:                              lane,
		invocations:                       make(map[string]*invState),
		scrub:                             lane.scrubCopy,
	}
}

// AfterModelRewriteState runs inside the model node, after the native
// response is assembled and before the tools node dispatches: the
// complete assistant message, its text, call ids, names, arguments,
// and declared order are all present. An error here aborts the model
// call, so the group's tools never run.
func (r *runRecorder) AfterModelRewriteState(
	ctx context.Context,
	state *adk.TypedChatModelAgentState[*schema.Message],
	mc *adk.TypedModelContext[*schema.Message],
) (context.Context, *adk.TypedChatModelAgentState[*schema.Message], error) {
	if state == nil || len(state.Messages) == 0 {
		return ctx, state, nil
	}
	msg := state.Messages[len(state.Messages)-1]
	if msg == nil || msg.Role != schema.Assistant {
		return ctx, state, nil
	}

	r.mu.Lock()
	r.last = msg
	r.mu.Unlock()

	if len(msg.ToolCalls) == 0 {
		// The terminal answer; settlement owns its row so the text is
		// persisted exactly once.
		return ctx, state, nil
	}

	calls := make([]backend.AgentThreadCall, 0, len(msg.ToolCalls))
	seen := make(map[string]struct{}, len(msg.ToolCalls))
	for _, tc := range msg.ToolCalls {
		if tc.ID == "" {
			return ctx, state, errors.New("assistant tool call has no id")
		}
		if tc.Function.Name == "" {
			return ctx, state, fmt.Errorf("assistant tool call %q has no name", tc.ID)
		}
		if _, dup := seen[tc.ID]; dup {
			return ctx, state, fmt.Errorf("assistant message repeats call id %q", tc.ID)
		}
		seen[tc.ID] = struct{}{}
		// The dispatched arguments are the model's bytes, untouched; the
		// persisted copy is sanitized.
		calls = append(calls, backend.AgentThreadCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: r.cleanCopy(tc.Function.Arguments),
		})
	}
	group, err := json.Marshal(calls)
	if err != nil {
		return ctx, state, fmt.Errorf("marshal tool calls: %w", err)
	}
	if err := r.persist([]backend.ThreadMessageDraft{{
		Role:      apitypes.ThreadRoleAssistant,
		Content:   r.cleanCopy(msg.Content),
		RunID:     r.runID,
		ToolCalls: group,
	}}); err != nil {
		return ctx, state, err
	}
	return ctx, state, nil
}

// cleanCopy sanitizes one persisted copy through the lane's scrubber.
func (r *runRecorder) cleanCopy(content string) string {
	return r.scrub(content)
}

// persist writes one required batch and publishes the event that carries
// it. A closed recorder refuses: the run is over, and a late row would
// land after the next run's prompt.
func (r *runRecorder) persist(msgs []backend.ThreadMessageDraft) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.isClosed() {
		return nil
	}
	err := r.lane.state.commitAndPublish(func() (*backend.JournalBatch, error) {
		batch, err := r.lane.journal.AppendItemMessages(r.emitCtx, r.lane.state.agentID, r.runID, msgs)
		if err != nil {
			return nil, err
		}
		// The committed rows ride the journal from here: drop their
		// text from the replay prefix inside the same publication
		// boundary, so a mid-run snapshot never repeats what replay
		// already delivers.
		r.lane.dropCommittedPrefix()
		return batch, nil
	})
	if err != nil {
		return &requiredWriteError{err: err}
	}
	return nil
}

// recordStart records one invocation's intent before it runs, publishes
// the event that carries it, and registers the invocation for the prefix
// snapshot. A required-write error reaches the wrapper, which then never
// invokes the tool: intent the journal cannot record must not run.
func (r *runRecorder) recordStart(invocationID, callID, name, args string) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.isClosed() {
		return nil
	}
	err := r.lane.state.commitAndPublish(func() (*backend.JournalBatch, error) {
		batch, err := r.lane.journal.RecordToolStarted(r.emitCtx, r.lane.state.agentID, r.runID,
			invocationID, callID, name, args)
		if err != nil {
			return nil, err
		}
		// Registration rides the publication boundary: a prefix cut
		// taken after the frame went out always names this call.
		r.mu.Lock()
		r.invocations[invocationID] = &invState{
			name:    name,
			args:    args,
			pending: true,
		}
		r.order = append(r.order, invocationID)
		r.mu.Unlock()
		return batch, nil
	})
	if err != nil {
		return &requiredWriteError{err: err}
	}
	return nil
}

// recordOutcome commits the invocation's outcome row and publishes the
// event that carries it. It returns a required-write error when the
// write fails — the wrapper passes it out of the invocation so the run
// fails at message level.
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
	err := r.lane.state.commitAndPublish(func() (*backend.JournalBatch, error) {
		batch, err := r.lane.journal.RecordToolFinished(r.emitCtx, r.lane.state.agentID, r.runID,
			invocationID, result, errRef)
		if err != nil {
			return nil, err
		}
		// The committed outcome rides the journal as a tool row: mark
		// the invocation inside the publication boundary so a prefix
		// cut racing the publish cannot still report it as snapshot
		// state.
		r.mu.Lock()
		if inv, ok := r.invocations[invocationID]; ok {
			inv.committed = true
		}
		r.mu.Unlock()
		return batch, nil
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

// terminalContent returns the terminal assistant turn's text — the
// row settlement persists. A stopped run keeps the accumulated
// streamed text instead.
func (r *runRecorder) terminalContent(fallback string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.last != nil && len(r.last.ToolCalls) == 0 {
		return r.last.Content
	}
	return fallback
}
