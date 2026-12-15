package agent

// Tool capture: every enabled tool rides a wrapper so the lane sees
// invocations as they happen. Eino ships callbacks and tool-call
// middleware, but its tool adapter drops the result when an invocation
// returns an error, so the wrapper is the one place where a call's
// arguments, its original result and its error are all in hand — the
// wire's call/result pair and the durable outcome row both hang off it.
//
// The run recorder (run_recorder.go) owns the assistant call group
// rows; this wrapper records only outcomes, pairing them by the model's
// own call id. Both writes are required: a failed write returns out of
// the invocation and fails the run at message level.

import (
	"context"
	"errors"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend"
)

// wrapTools rides every resolved implementation on the capture
// wrapper, once per run — the fetch already applied permissions and
// global switches, and resolved the metadata beside them: no Info
// re-reads here. A selected tool that cannot describe itself fails the
// run: a tool the model was promised must never vanish silently.
func (a *UserAgent) wrapTools(rec *runRecorder, resolved backend.RunTools) ([]tool.BaseTool, error) {
	if len(resolved.Impls) == 0 {
		return nil, nil
	}
	if len(resolved.Infos) != len(resolved.Impls) {
		// backend.RunTools crosses the module boundary as two parallel
		// slices; a mismatched pair would panic mid-run below.
		return nil, errors.New("tool resolution: impl/info length mismatch")
	}
	wrapped := make([]tool.BaseTool, 0, len(resolved.Impls))
	for i, impl := range resolved.Impls {
		info := resolved.Infos[i]
		if info == nil || info.Name == "" {
			return nil, errors.New("tool metadata: missing name")
		}
		wrapped = append(wrapped, &capturingTool{
			inner: impl, info: info, rec: rec, scrub: a.scrubCopy, scrubArgs: a.scrubArguments,
		})
	}
	return wrapped, nil
}

// capturingTool delegates to the wrapped implementation and reports
// each invocation through the run's recorder: the call before it runs,
// the outcome after. info is the run's snapshot, so the runner's
// schema and the wire's name agree without re-reading the
// implementation. Reports go out on the recorder's emit context, which
// outlives the run's cancel — a failed or stopped run still reports
// its last tool's outcome.
type capturingTool struct {
	inner tool.InvokableTool
	info  *schema.ToolInfo
	rec   *runRecorder
	// scrub sanitizes every observable copy — arguments, result, error
	// text — with the agent's known secrets.
	scrub func(string) string
	// scrubArgs sanitizes the JSON argument copy through the
	// structured walk, which also decodes escaped spellings.
	scrubArgs func(string) string
}

func (t *capturingTool) Info(context.Context) (*schema.ToolInfo, error) {
	return t.info, nil
}

func (t *capturingTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	// The model's own call id is metadata: repeated tool turns may reuse
	// it, so the invocation gets a server-assigned identity of its own.
	// A missing call id is still a malformed response.
	callID := compose.GetToolCallID(ctx)
	if callID == "" {
		return "", errors.New("tool call has no id")
	}
	// The admission chain keys its audit rows on this id.
	ctx = backend.WithToolCallID(ctx, callID)
	// Every consumer sees a scrubbed copy of the arguments and the result;
	// the dispatched arguments stay byte-identical.
	displayArgs := t.scrubArgs(args)
	invocationID := uuid.NewString()
	// Recorded intent precedes the external effect: a journal that cannot
	// hold it stops the invocation before the tool runs.
	if err := t.rec.recordStart(invocationID, callID, t.info.Name, displayArgs); err != nil {
		return "", err
	}
	result, err := t.inner.InvokableRun(ctx, args, opts...)
	invocationErr := err
	if err != nil {
		// Named on the way out so the run's error event can say
		// which tool failed without the runner's internal framing.
		err = &toolError{name: t.info.Name, err: err}
	}
	// The required outcome write wins over the invocation's own error:
	// the transcript must not lose the row. The returned error is not
	// tool-attributed, so the run fails at message level.
	if perr := t.rec.recordOutcome(invocationID, t.cleanCopy(result), invocationErr); perr != nil {
		return result, perr
	}
	return result, err
}

// cleanCopy sanitizes one observable copy through the lane's scrubber.
func (t *capturingTool) cleanCopy(content string) string {
	return t.scrub(content)
}

// toolError carries the name of a tool invocation failed in.
type toolError struct {
	name string
	err  error
}

func (e *toolError) Error() string { return e.err.Error() }
func (e *toolError) Unwrap() error { return e.err }
