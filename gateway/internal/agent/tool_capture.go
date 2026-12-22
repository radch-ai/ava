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
// the invocation and fails the run at message level. The wrapper is
// owner-independent: the user lane and the child entry wrap their tools
// through the same function, each over its own recorder and scrubber.
//
// A tool's error is the call's result: the wrapper records the failed
// outcome, then hands the scrubbed cause to the model and the run goes
// on. Only a call without an id, a failed journal write, or a Stop
// still returns an error out of the invocation.

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend"
)

// wrapTools rides every resolved implementation on the capture wrapper,
// once per run — the fetch already applied permissions and global
// switches, and resolved the metadata beside them: no Info re-reads
// here. A selected tool that cannot describe itself fails the run: a
// tool the model was promised must never vanish silently.
func wrapTools(rec *runRecorder, impls []tool.InvokableTool, infos []*schema.ToolInfo,
	scrub func(string) string, scrubArgs func(string) string) ([]tool.BaseTool, error) {
	if len(impls) == 0 {
		return nil, nil
	}
	if len(infos) != len(impls) {
		// backend.RunTools crosses the module boundary as two parallel
		// slices; a mismatched pair would panic mid-run below.
		return nil, errors.New("tool resolution: impl/info length mismatch")
	}
	wrapped := make([]tool.BaseTool, 0, len(impls))
	for i, impl := range impls {
		info := infos[i]
		if info == nil || info.Name == "" {
			return nil, errors.New("tool metadata: missing name")
		}
		wrapped = append(wrapped, &capturingTool{
			inner: impl, info: info, rec: rec, scrub: scrub, scrubArgs: scrubArgs,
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
	// text — with the owner's known secrets.
	scrub func(string) string
	// scrubArgs sanitizes the JSON argument copy through the
	// structured walk, which also decodes escaped spellings.
	scrubArgs func(string) string
}

func (t *capturingTool) Info(context.Context) (*schema.ToolInfo, error) {
	return t.info, nil
}

func (t *capturingTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	ctx, invocationID, err := t.start(ctx, args)
	if err != nil {
		return "", err
	}
	result, invocationErr := t.invoke(ctx, args, opts...)
	return t.settle(ctx, invocationID, result, invocationErr)
}

// start records the call before it runs and returns the invocation's
// context and server-assigned identity. The model's own call id is
// metadata: repeated tool turns may reuse it. A missing call id is a
// malformed response; a journal that cannot hold the intent stops the
// invocation before the tool runs.
func (t *capturingTool) start(ctx context.Context, args string) (context.Context, string, error) {
	callID := compose.GetToolCallID(ctx)
	if callID == "" {
		return ctx, "", errors.New("tool call has no id")
	}
	// The admission chain keys its audit rows on this id; work started
	// inside the invocation links to the invocation identity.
	invocationID := uuid.NewString()
	ctx = backend.WithToolCallID(ctx, callID)
	ctx = backend.WithToolInvocationID(ctx, invocationID)
	// Every consumer sees a scrubbed copy of the arguments and the result;
	// the dispatched arguments stay byte-identical.
	displayArgs := t.scrubArgs(args)
	// Recorded intent precedes the external effect: a journal that cannot
	// hold it stops the invocation before the tool runs.
	if err := t.rec.recordStart(invocationID, callID, t.info.Name, displayArgs); err != nil {
		return ctx, "", err
	}
	return ctx, invocationID, nil
}

// panicPrefix opens the one-line cause a recovered panic becomes.
const panicPrefix = "tool panicked: "

// invoke runs the implementation. A panic inside it becomes the
// invocation's error — the model reads one line, bounded at the
// delivered ceiling, and the stack goes to the log — instead of
// unwinding the run.
func (t *capturingTool) invoke(ctx context.Context, args string, opts ...tool.Option) (result string, err error) {
	defer func() {
		if v := recover(); v != nil {
			// Scrub first, then clip, so a cut never splits a secret.
			line, _, _ := strings.Cut(t.cleanCopy(fmt.Sprint(v)), "\n")
			cause := backend.DeliveredOutcome(panicPrefix + strings.TrimRight(line, "\r"))
			result, err = "", errors.New(cause)
			t.rec.logger.Error().
				Str("tool", t.info.Name).
				Str("panic", cause).
				Str("stack", t.cleanCopy(string(debug.Stack()))).
				Str("agent_id", t.rec.agentID).
				Msg("tool panicked")
		}
	}()
	return t.inner.InvokableRun(ctx, args, opts...)
}

// settle records the invocation's outcome and returns what the tool
// node sees. The required outcome write wins over the invocation's own
// error: its failure returns out of the invocation and the run fails at
// message level. A tool error is then the call's result — the same
// scrubbed rendering the outcome row stores — unless the run is being
// stopped: a canceled context returns the error, and the run settles as
// stopped.
func (t *capturingTool) settle(ctx context.Context, invocationID, result string, invocationErr error) (string, error) {
	if perr := t.rec.recordOutcome(invocationID, t.cleanCopy(result), invocationErr); perr != nil {
		return result, perr
	}
	if invocationErr == nil {
		return result, nil
	}
	if ctx.Err() != nil {
		return result, invocationErr
	}
	cause := t.rec.cleanCopy(cleanToolError(invocationErr))
	t.rec.logger.Warn().
		Str("tool", t.info.Name).
		Str("error", cause).
		Str("agent_id", t.rec.agentID).
		Msg("tool call failed")
	return cause, nil
}

// cleanCopy sanitizes one observable copy through the run's scrubber.
func (t *capturingTool) cleanCopy(content string) string {
	return t.scrub(content)
}

// unknownToolHandler answers the tool node's calls to a tool the run
// does not offer. The call is recorded as a failed invocation under
// the name the model used, and the cause is its result, like any tool
// error: nothing is dispatched.
func unknownToolHandler(rec *runRecorder) func(ctx context.Context, name, input string) (string, error) {
	return func(ctx context.Context, name, args string) (string, error) {
		// The model-authored name is scrubbed before it reaches the row, the
		// log and the cause.
		name = rec.scrub(name)
		t := &capturingTool{
			info: &schema.ToolInfo{Name: name}, rec: rec, scrub: rec.scrub, scrubArgs: rec.scrubArgs,
		}
		ctx, invocationID, err := t.start(ctx, args)
		if err != nil {
			return "", err
		}
		cause := backend.DeliveredOutcome(fmt.Sprintf("unknown tool %q", name))
		return t.settle(ctx, invocationID, "", errors.New(cause))
	}
}
