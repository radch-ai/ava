package agent

// The parent's task tool: one entry for the whole team. A call starts
// a new task (= a new execution id, a private task thread, and a
// detached child turn) or continues an earlier one; it returns at once
// with the running envelope, and the report arrives later as a host
// message or through wait. A call naming a task whose child is still
// running joins that turn instead of starting a second one. The task
// row stays the saved record; the registry is the only source of
// liveness.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend"
)

// TaskStore is the child entry's durable half: one task's bookkeeping,
// its private conversation, the context rotation that keeps a long
// child run inside its model's window, the two-write finish and
// hand-over, and the bounded inspection read the parent's shared read
// tool serves. *backend.RunService satisfies it.
type TaskStore interface {
	StartSubagentTask(ctx context.Context, executionID string, parent backend.SubagentTaskParent, subagentID, request string) (*backend.SubagentTask, error)
	ContinueSubagentTask(ctx context.Context, executionID string, parent backend.SubagentTaskParent, subagentID, request string) (*backend.SubagentTask, error)
	StartNextSubagentTaskTurn(ctx context.Context, executionID string, parent backend.SubagentTaskParent, subagentID, request string, savedInvocations []string) (*backend.SubagentTask, error)
	JoinSubagentTaskRun(ctx context.Context, task backend.SubagentTask, parent backend.SubagentTaskParent, subagentID, request string) error
	AttachSavedJoinedRequest(ctx context.Context, task backend.SubagentTask, parent backend.SubagentTaskParent, subagentID string) error
	CheckSubagentTaskAccess(ctx context.Context, executionID, callingAgentID, subagentID string) error
	LookupSubagentTask(ctx context.Context, executionID, callingAgentID string) (backend.SubagentTaskStatus, error)
	GetSubagentTaskThread(ctx context.Context, executionID, callingAgentID, subagentID string) (backend.AgentThread, error)
	SubagentTaskRunByParentInvocation(ctx context.Context, executionID, callingAgentID, subagentID, invocationID string) (backend.SubagentTask, bool, error)
	LatestSubagentTaskRunNo(ctx context.Context, executionID, callingAgentID, subagentID string) (int64, error)
	AppendSubagentTaskMessages(ctx context.Context, task backend.SubagentTask, msgs []backend.ThreadMessageDraft) error
	RecordSubagentTaskToolStarted(ctx context.Context, task backend.SubagentTask, invocationID, callID, name, args string) error
	RecordSubagentTaskToolFinished(ctx context.Context, task backend.SubagentTask, invocationID, result string, errText *string) error
	EndSubagentTaskRun(ctx context.Context, task backend.SubagentTask, reason string, msgs []backend.ThreadMessageDraft) error
	StopSubagentTaskRun(ctx context.Context, task backend.SubagentTask, reason string) error
	// PendingSubagentTaskResults reads the runs whose work ended but
	// whose outcome was never handed over — the boot check's second
	// branch.
	PendingSubagentTaskResults(ctx context.Context) ([]backend.SubagentTaskResult, error)
	RotateSubagentTaskThread(ctx context.Context, task backend.SubagentTask, summary string, retain backend.MidRunRetainMode) error
	// The shared inspection read's two methods: the gateway binds the
	// run's enabled set, the backend enforces task ownership.
	backend.InspectSource
}

// taskEnvelope is the running envelope a task call returns at once.
type taskEnvelope struct {
	Subagent    string `json:"subagent"`
	ExecutionID string `json:"execution_id"`
	Status      string `json:"status"`
	Turn        string `json:"turn"`
}

// taskReport is the wait result envelope: a task's status and, when
// the wait took its report, the report or the failure reason.
type taskReport struct {
	Subagent    string `json:"subagent"`
	ExecutionID string `json:"execution_id"`
	Status      string `json:"status"`
	Response    string `json:"response,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// taskDescriptionHead and taskDescriptionTail frame the pinned task
// definition: the team list is one "- <Name>: <Description>" line per
// enabled subagent, in creation order, between them.
const taskDescriptionHead = "Run a subagent of this agent's team as a background task, or continue an earlier task.\n\nAvailable subagents:\n"
const taskDescriptionTail = "The call returns at once with status \"running\" and an execution_id; the report arrives later in the conversation. Call wait when you cannot continue without it, and read_subagent_execution to check a task without waiting. To continue a task, pass its execution_id with a new request; never re-send its history. If the task is still running, the request joins that turn before its next model call, and that turn's report answers both."

// taskInfo builds the task tool's definition from the turn-start
// snapshot: the pinned prose with one list line per enabled subagent,
// the subagent parameter's enum of display names, and the two other
// arguments.
func taskInfo(refs []backend.SubagentRef) *schema.ToolInfo {
	var desc strings.Builder
	desc.WriteString(taskDescriptionHead)
	names := make([]string, 0, len(refs))
	for _, ref := range refs {
		desc.WriteString("- " + ref.Name + ": " + ref.Description + "\n")
		names = append(names, ref.Name)
	}
	desc.WriteString("\n")
	desc.WriteString(taskDescriptionTail)
	return &schema.ToolInfo{
		Name: "task",
		Desc: desc.String(),
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"subagent": {
				Type: schema.String,
				Enum: names,
				Desc: "The subagent to run. Required to start a new task; not needed to continue one.",
			},
			"request": {
				Type:     schema.String,
				Required: true,
				Desc:     "The work for this call.",
			},
			"execution_id": {
				Type: schema.String,
				Desc: "Continue this task instead of starting a new one.",
			},
		}),
	}
}

// decodeTaskArguments requires a JSON object before decoding into the
// tool's argument struct: JSON null otherwise unmarshals into zero values
// and masquerades as a valid omitted-argument call.
func decodeTaskArguments(args string, dst any) error {
	var raw json.RawMessage
	if err := json.Unmarshal([]byte(args), &raw); err != nil {
		return err
	}
	if len(raw) == 0 || raw[0] != '{' {
		return errors.New("expected a JSON object")
	}
	return json.Unmarshal(raw, dst)
}

// taskTool is the parent run's one task entry.
type taskTool struct {
	set  *subagentToolset
	info *schema.ToolInfo
}

func (t *taskTool) Info(context.Context) (*schema.ToolInfo, error) { return t.info, nil }

// InvokableRun answers one task call. Every refusal is a returned
// error whose text starts with the tool name — the model reads it as
// the call's failed outcome and goes on. The decision between starting
// a new task, joining a live turn and starting a continuation is
// serialized through the registry's next-turn lock, shared with every
// other parent run and the child's detached next-turn start, so no two
// decisions commit two turns for the same execution id.
func (t *taskTool) InvokableRun(ctx context.Context, args string, _ ...tool.Option) (string, error) {
	var raw struct {
		Subagent    string  `json:"subagent"`
		ExecutionID string  `json:"execution_id"`
		Request     *string `json:"request"`
	}
	if err := decodeTaskArguments(args, &raw); err != nil {
		return "", fmt.Errorf("task: arguments must be a JSON object: %w", err)
	}
	if len(raw.ExecutionID) > maxExecutionIDBytes {
		return "", fmt.Errorf("task: execution_id exceeds %d bytes", maxExecutionIDBytes)
	}
	if raw.Subagent == "" && raw.ExecutionID == "" {
		return "", errors.New(`task: "subagent" or "execution_id" is required`)
	}
	if raw.Request == nil || strings.TrimSpace(*raw.Request) == "" {
		return "", errors.New("task: request is required")
	}
	parent, err := t.set.boundParent()
	if err != nil {
		return "", fmt.Errorf("task: %w", err)
	}
	// The parent's capture wrapper stamps its invocation id on the
	// context: the task links to the very call that made it.
	parent.InvocationID = backend.ToolInvocationID(ctx)
	// Writes outlive a parent Stop: a task that is starting still
	// commits its durable start, and the child then runs detached.
	writeCtx := context.WithoutCancel(ctx)

	request := *raw.Request
	var env taskEnvelope
	if raw.ExecutionID == "" {
		env, err = t.startNew(writeCtx, parent, raw.Subagent, request)
	} else {
		env, err = t.startOrJoin(ctx, writeCtx, parent, raw.ExecutionID, raw.Subagent, request)
	}
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("task: encode result: %w", err)
	}
	return string(encoded), nil
}

// startNew starts a new task: resolved setup, a fresh execution id, the
// durable start (header, run, thread, request row), and the detached
// child turn. The cap check and the unknown-name check precede setup,
// so a refused call resolves nothing; the cap is rechecked under the
// start lock so a concurrent start cannot commit a run past it.
func (t *taskTool) startNew(ctx context.Context, parent backend.SubagentTaskParent, name, request string) (taskEnvelope, error) {
	ref, ok := t.set.byName(name)
	if !ok {
		return taskEnvelope{}, fmt.Errorf("task: unknown subagent %q", name)
	}
	if t.set.reg.Draining() {
		return taskEnvelope{}, fmt.Errorf("task: %w", errRegistryDraining)
	}
	if t.set.reg.AtCap(parent.AgentID, "") {
		return taskEnvelope{}, fmt.Errorf("task: %w", errTaskCap{cap: t.set.reg.cap})
	}
	setup, err := t.set.cache.get(ctx, ref, t.set.inheritedLocked())
	if err != nil {
		return taskEnvelope{}, fmt.Errorf("task: subagent %q: %w", ref.ID, err)
	}
	executionID := uuid.NewString()
	unlock := t.set.reg.LockStart()
	defer unlock()
	if t.set.reg.Draining() {
		return taskEnvelope{}, fmt.Errorf("task: %w", errRegistryDraining)
	}
	if t.set.reg.AtCap(parent.AgentID, "") {
		return taskEnvelope{}, fmt.Errorf("task: %w", errTaskCap{cap: t.set.reg.cap})
	}
	task, err := t.set.tasks.StartSubagentTask(ctx, executionID, parent, ref.ID, setup.scrub(request))
	if err != nil {
		return taskEnvelope{}, fmt.Errorf("task: start subagent task: %w", err)
	}
	if _, err := startChild(ctx, t.set, setup, childInput{task: *task, request: request, appendRequest: true}); err != nil {
		return taskEnvelope{}, fmt.Errorf("task: %w", err)
	}
	return taskEnvelope{Subagent: ref.Name, ExecutionID: executionID, Status: "running", Turn: "new"}, nil
}

// startOrJoin answers a call naming an existing execution id. The
// owner-scoped lookup and the enabled-set check precede every setup: an
// unknown id, another agent's task and a disabled subagent's task are
// the same not-found and resolve nothing. A given name must match the
// task's recorded subagent. A live turn takes the request into its
// inbox (saved first, so a crash before the child reads it leaves it in
// the conversation); otherwise the next turn starts. The decision runs
// under the execution id's own turn lock; a wait for a stopping turn
// releases it and selects on the parent run's context, so Stop cancels
// the call without blocking any other task.
func (t *taskTool) startOrJoin(runCtx, writeCtx context.Context, parent backend.SubagentTaskParent, executionID, name, request string) (taskEnvelope, error) {
	subagentID, err := t.set.tasks.GetSubagentTaskOwner(writeCtx, executionID, parent.AgentID)
	if err != nil {
		if errors.Is(err, backend.ErrUnknownTask) {
			return taskEnvelope{}, fmt.Errorf("task: execution %q not found for this agent", executionID)
		}
		return taskEnvelope{}, fmt.Errorf("task: lookup execution %q: %w", executionID, err)
	}
	taskRef, ok := t.set.byID(subagentID)
	if !ok {
		return taskEnvelope{}, fmt.Errorf("task: execution %q not found for this agent", executionID)
	}
	checkAccess := func(ctx context.Context) error {
		if err := t.set.tasks.CheckSubagentTaskAccess(ctx, executionID, parent.AgentID, taskRef.ID); err != nil {
			if errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) {
				return fmt.Errorf("task: execution %q not found for this agent", executionID)
			}
			return fmt.Errorf("task: lookup execution %q: %w", executionID, err)
		}
		return nil
	}
	if name != "" {
		given, ok := t.set.byName(name)
		if !ok || given.ID != subagentID {
			if err := checkAccess(writeCtx); err != nil {
				return taskEnvelope{}, err
			}
			if !ok {
				return taskEnvelope{}, fmt.Errorf("task: unknown subagent %q", name)
			}
			return taskEnvelope{}, fmt.Errorf("task: execution %q belongs to %q, not %q", executionID, taskRef.Name, given.Name)
		}
	}
	resolveSetup := func(ctx context.Context) (*subagentSetup, error) {
		s, err := t.set.cache.get(ctx, taskRef, t.set.inheritedLocked())
		if err != nil {
			return nil, fmt.Errorf("resolve subagent %q: %w", taskRef.ID, err)
		}
		return s, nil
	}
	// savedJoin records that this call's join row was already committed
	// on a turn that settled without reading it: the next turn starts
	// from that saved row instead of committing the request again.
	// savedJoinRun is the run number that committed the row: any newer
	// run has already replayed it.
	savedJoin := false
	var savedJoinRun int64
	for {
		unlock := t.set.reg.LockExecution(executionID)
		if child := t.set.reg.Lookup(executionID); child != nil {
			scrubbed := request
			if child.scrub != nil {
				scrubbed = child.scrub(request)
			}
			joinTask := backend.SubagentTask{ExecutionID: executionID, RunNo: child.RunNo}
			var joinErr error
			if !savedJoin {
				// A saved join already has its request row from the
				// earlier turn; the child inbox attaches it when the
				// child reads it, after checking whether the row is
				// already visible in the child's prior.
				joinErr = t.set.tasks.JoinSubagentTaskRun(writeCtx, joinTask, parent, taskRef.ID, scrubbed)
				if joinErr == nil {
					savedJoinRun = child.RunNo
				}
			} else {
				// The deferred branch performs no join write, so its
				// admission still checks that this parent may reach the
				// successor's subagent.
				joinErr = t.set.tasks.CheckSubagentTaskAccess(writeCtx, executionID, parent.AgentID, taskRef.ID)
			}
			if joinErr == nil {
				if t.set.reg.Join(executionID, joinedRequest{
					request: request, invocationID: parent.InvocationID, itemID: parent.ItemID,
					name: taskRef.Name, inherited: t.set.inheritedLocked(),
				}) {
					unlock()
					return taskEnvelope{Subagent: taskRef.Name, ExecutionID: executionID, Status: "running", Turn: "joined"}, nil
				}
				// The turn ended — or was stopping — before the registry
				// took the request: its row is saved, so once the turn
				// settles the next turn replays it without a second row.
				savedJoin = true
				unlock()
				if err := waitChildSettled(runCtx, child); err != nil {
					return taskEnvelope{}, fmt.Errorf("task: %w", err)
				}
				continue
			}
			unlock()
			if !errors.Is(joinErr, backend.ErrTaskRunNotRunning) {
				if errors.Is(joinErr, backend.ErrUnknownTask) || errors.Is(joinErr, backend.ErrSubagentUnavailable) {
					return taskEnvelope{}, fmt.Errorf("task: execution %q not found for this agent", executionID)
				}
				return taskEnvelope{}, fmt.Errorf("task: join subagent task: %w", joinErr)
			}
			// The join could not be saved because the turn settled
			// first: wait out its slot (or the parent's Stop), then
			// re-read the live state and commit the request once.
			if err := waitChildSettled(runCtx, child); err != nil {
				return taskEnvelope{}, fmt.Errorf("task: %w", err)
			}
			continue
		}
		if err := checkAccess(writeCtx); err != nil {
			unlock()
			return taskEnvelope{}, err
		}
		if savedJoin {
			latest, err := t.set.tasks.LatestSubagentTaskRunNo(writeCtx, executionID, parent.AgentID, taskRef.ID)
			if err != nil {
				unlock()
				if errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) {
					return taskEnvelope{}, fmt.Errorf("task: execution %q not found for this agent", executionID)
				}
				return taskEnvelope{}, fmt.Errorf("task: lookup execution %q: %w", executionID, err)
			}
			if latest > savedJoinRun {
				// A later run already replayed the saved row; the
				// joining call must not start another turn from it.
				unlock()
				return taskEnvelope{Subagent: taskRef.Name, ExecutionID: executionID, Status: "running", Turn: "joined"}, nil
			}
		}
		env, err := t.startContinuation(writeCtx, parent, executionID, taskRef, resolveSetup, request, savedJoin)
		unlock()
		return env, err
	}
}

// startContinuation commits and starts the task's next turn from a call
// that found no live turn: from the request's saved join row when one
// was already committed, otherwise committing the request as the turn's
// own row. It uses the same continuation starter as the detached unread
// follow-up loop, so both paths share the cap check, idempotent commit
// check, and start lock.
func (t *taskTool) startContinuation(ctx context.Context, parent backend.SubagentTaskParent, executionID string,
	taskRef backend.SubagentRef, resolveSetup func(context.Context) (*subagentSetup, error), request string, fromSavedJoin bool) (taskEnvelope, error) {
	var savedInvocations []string
	if fromSavedJoin {
		savedInvocations = []string{parent.InvocationID}
	}
	_, _, err := t.set.startNextTaskTurn(ctx, continuationStart{
		executionID:      executionID,
		parent:           parent,
		subagentID:       taskRef.ID,
		resolveSetup:     resolveSetup,
		request:          request,
		appendRequest:    !fromSavedJoin,
		savedInvocations: savedInvocations,
	})
	if err != nil {
		var capErr errTaskCap
		if errors.As(err, &capErr) {
			return taskEnvelope{}, fmt.Errorf("task: %w", err)
		}
		if errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) {
			return taskEnvelope{}, fmt.Errorf("task: execution %q not found for this agent", executionID)
		}
		return taskEnvelope{}, fmt.Errorf("task: continue execution %q: %w", executionID, err)
	}
	return taskEnvelope{Subagent: taskRef.Name, ExecutionID: executionID, Status: "running", Turn: "new"}, nil
}

// waitChildSettled waits for a stopping child turn to finish its save,
// selecting on the parent run's own context so Stop ends the call.
func waitChildSettled(ctx context.Context, child *liveChild) error {
	select {
	case <-child.Done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
