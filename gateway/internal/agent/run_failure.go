package agent

// Run failure rendering and reporting: how a failed run reaches
// the wire and the thread.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/wstypes"
)

// runError renders a run failure for the wire: a run that used up its
// model calls gets one sentence naming the limit; anything else keeps
// its own text. Rendering is unscrubbed — failRun scrubs exactly once
// at its entry.
func runError(err error) string {
	// The limit arrives inside eino's node frame. The frame stays in the
	// log, which records the raw error; a row never carries it.
	if errors.Is(err, adk.ErrExceedMaxIterations) {
		return fmt.Sprintf("This run stopped at the limit of %d model calls. The work so far is kept in the thread.", maxTurnsPerRun)
	}
	return err.Error()
}

// invokeHarnessFrame prefixes every error eino's tool adapter wraps
// around a LocalFunc's failure (components/tool/utils/invokable_func.go).
const invokeHarnessFrame = "[LocalFunc] "

// cleanToolError renders a tool failure's cause: the invoke harness's
// frame peels off, so the text shows why the tool failed rather than
// how it was invoked. Any other wrapping keeps its context — a tool's
// own "fetch customer record: ..." survives. The rendering is
// unscrubbed; its sinks scrub — the recorder's outcome row and the
// wrapper's result text both apply cleanCopy.
func cleanToolError(err error) string {
	if inner := errors.Unwrap(err); inner != nil && strings.HasPrefix(err.Error(), invokeHarnessFrame) {
		return inner.Error()
	}
	return err.Error()
}

// fanOutScrubber applies the shared pattern battery to text on its way to
// a consumer: the gateway is the final fan-out boundary, so
// a credential shape that survived the admission chain still cannot reach
// the wire, the transcript row or a log. The package rule that keeps the
// last claim true: every error-log site scrubs through UserAgent.scrubCopy
// — no site logs a raw err.Error().
func fanOutScrubber(text string) string {
	scrubbed, _ := backend.NewPatternScrubber().ScrubString(text)
	return scrubbed
}

// failRun ends a failed run and settles its item, reporting whether
// a terminal outcome committed. The item always reaches a terminal
// outcome — otherwise a restart would misreport it as interrupted.
// The failure carries one persisted error row, committed with the
// outcome, so live and reloaded state converge on the same row: the
// row rides the lifecycle event and no transient notice repeats it.
// When the durable write itself fails, the client gets the transient
// notice and the caller knows the outcome is unrecorded.
func (a *UserAgent) failRun(ctx context.Context, msgID, message string) bool {
	// The sink is the one scrub boundary: whether the text lands in a
	// durable error row or a transient broadcast, it must not carry a
	// credential the admission chain scrubbed everywhere else.
	message = a.scrubCopy(message)
	if a.journal != nil {
		drafts := []backend.ThreadMessageDraft{{
			ID:        uuid.NewString(),
			RunID:     msgID,
			ErrorText: message,
		}}
		_, err := a.state.commitAndPublish(func() (*backend.JournalBatch, error) {
			batch, err := a.journal.FinishItem(ctx, a.state.agentID, msgID, apitypes.ItemFailed, "", drafts)
			if err == nil {
				a.state.markFailureBoundaryLocked()
			}
			return batch, err
		})
		if err == nil {
			a.clearRunPrefix()
			return true
		}
		a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).Msg("persist item outcome")
	}
	a.emitError(ctx, message, msgID)
	return false
}

// emitError reports a transient failure to the lane's connections. The
// replay prefix retires first: nothing replays after the run is over.
// Durable failures arrive as lifecycle events instead. Callers hand over
// already-scrubbed text — the boundary rule is one scrubbing pass at the
// failing sink's caller, exactly as failRun does.
func (a *UserAgent) emitError(ctx context.Context, message, runID string) {
	a.clearRunPrefix()
	_ = a.state.conns.WriteJSON(ctx, wstypes.Event{
		Type:    wstypes.EventTypeError,
		AgentID: a.state.agentID,
		Data:    wstypes.ErrorEvent{RunID: runID, Message: message},
	})
}
