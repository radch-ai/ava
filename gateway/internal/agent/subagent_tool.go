package agent

// The parent's task tool: one entry for the whole team. kind selects
// the runner; each action is one branch of the same tool — run starts
// a new task, continue adds a prompt to an existing one, read inspects
// a task without claiming anything, wait blocks for outcomes, and stop
// ends running tasks. A call naming a task whose child is still running
// continues it (the prompt joins the live turn); otherwise a follow-up
// run starts on the same task. The task row stays the saved record; the
// registry is the only source of liveness.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend"
)

// TaskStore is the child entry's durable half: one task's bookkeeping,
// its private conversation, the durable follow-up inbox, the context
// rotation that keeps a long child run inside its model's window, the
// two-write finish and hand-over, and the bounded inspection read the
// read action serves. *backend.RunService satisfies it.
type TaskStore interface {
	StartSubagentTask(ctx context.Context, taskID string, parent backend.SubagentTaskParent, subagentID, request string) (*backend.SubagentTask, error)
	StartNextSubagentTaskTurn(ctx context.Context, taskID string, parent backend.SubagentTaskParent, subagentID, request string) (*backend.SubagentTask, error)
	EnqueueSubagentTaskPrompt(ctx context.Context, taskID string, parent backend.SubagentTaskParent, subagentID, request string) error
	ListSubagentTaskPrompts(ctx context.Context, taskID, callingAgentID, subagentID string) ([]backend.SubagentTaskPrompt, error)
	DrainSubagentTaskPrompts(ctx context.Context, task backend.SubagentTask) ([]backend.SubagentTaskPrompt, error)
	CheckSubagentTaskAccess(ctx context.Context, taskID, callingAgentID, subagentID string) error
	LookupSubagentTask(ctx context.Context, taskID, callingAgentID string) (backend.SubagentTaskStatus, error)
	GetSubagentTaskThread(ctx context.Context, taskID, callingAgentID, subagentID string) (backend.AgentThread, error)
	SubagentTaskRunByParentInvocation(ctx context.Context, taskID, callingAgentID, subagentID, invocationID string) (backend.SubagentTask, bool, error)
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
	// The shared read's two methods: the gateway binds the run's enabled
	// set, the backend enforces task ownership.
	backend.InspectSource
}

// taskSchemaJSON is the task tool's input schema: one exact oneOf
// branch per supported (kind, action) pair. Each branch allows only its
// own top-level and payload fields; the same rules are validated before
// dispatch.
const taskSchemaJSON = `{"oneOf":[
{"title":"subagent · run","description":"Start a new background task on an enabled subagent.","type":"object","properties":{
  "action":{"type":"string","enum":["run"]},"kind":{"type":"string","enum":["subagent"]},
  "payload":{"type":"object","description":"The subagent and its complete first request.","properties":{
    "subagentname":{"type":"string","description":"Enabled subagent's name exactly as listed."},
    "prompt":{"type":"string","description":"The complete first request."}},
    "required":["subagentname","prompt"],"additionalProperties":false}},
  "required":["action","kind","payload"],"additionalProperties":false},
{"title":"subagent · continue","description":"Add a prompt to an existing task; its history is never resent.","type":"object","properties":{
  "action":{"type":"string","enum":["continue"]},"kind":{"type":"string","enum":["subagent"]},
  "task_id":{"type":"string","description":"The task to continue."},
  "payload":{"type":"object","properties":{"prompt":{"type":"string","description":"The complete follow-up request."}},
    "required":["prompt"],"additionalProperties":false}},
  "required":["action","kind","task_id","payload"],"additionalProperties":false},
{"title":"subagent · read","description":"Inspect a task without claiming anything; omit task_id to list tasks.","type":"object","properties":{
  "action":{"type":"string","enum":["read"]},"kind":{"type":"string","enum":["subagent"]},
  "task_id":{"type":"string","description":"Omit to list running tasks and tasks with an undelivered outcome."},
  "payload":{"type":"object","properties":{"cursor":{"type":"string"},"limit":{"type":"integer"},"max_chars":{"type":"integer"}},
    "additionalProperties":false}},
  "required":["action","kind"],"additionalProperties":false},
{"title":"subagent · wait","description":"Block for outcomes you cannot proceed without. At the time limit a still-running task comes back as a status entry.","type":"object","properties":{
  "action":{"type":"string","enum":["wait"]},"kind":{"type":"string","enum":["subagent"]},
  "task_ids":{"type":"array","items":{"type":"string"},"description":"Omit to wait on all running tasks in scope."},
  "payload":{"type":"object","properties":{},"additionalProperties":false,"description":"No fields; omitted and {} are the same."}},
  "required":["action","kind"],"additionalProperties":false},
{"title":"subagent · stop","description":"Stop running tasks.","type":"object","properties":{
  "action":{"type":"string","enum":["stop"]},"kind":{"type":"string","enum":["subagent"]},
  "task_ids":{"type":"array","items":{"type":"string"},"minItems":1,"description":"The tasks to stop."},
  "payload":{"type":"object","properties":{},"additionalProperties":false,"description":"No fields; omitted and {} are the same."}},
  "required":["action","kind","task_ids"],"additionalProperties":false}
]}`

const taskDescriptionShared = "Run and manage background tasks that outlive the tool call.\n\nkind selects the runner; each kind lists its actions. One call addresses one kind.\n- run starts a task and returns at once with its task_id; the outcome arrives later.\n- continue adds a prompt to an existing task_id and never resends its history.\n- read inspects a task without claiming anything; omit task_id to list tasks.\n- wait (only for kinds that support it) blocks for outcomes you cannot proceed without. At the time limit a still-running task comes back as {\"task_id\":…,\"status\":\"running\"}: only the wait ended. Wait again only for task IDs still blocking you; never poll directly with repeated waits.\n- stop ends running tasks by task_ids.\n\n"
const taskDescriptionSubagentHead = "kind \"subagent\" runs one enabled subagent of this agent's team on its own thread.\nAvailable subagents:\n"
const taskDescriptionSubagentTail = "Their outcomes reach you automatically as host task updates unless a wait claims one first. A continue on a running task joins its current run; otherwise it starts a follow-up run on the same task."

// taskInfo builds the task tool's definition from the turn-start
// snapshot: the shared guidance, the subagent section with one list
// line per enabled subagent, and the oneOf argument schema.
func taskInfo(refs []backend.SubagentRef) *schema.ToolInfo {
	var desc strings.Builder
	desc.WriteString(taskDescriptionShared)
	desc.WriteString(taskDescriptionSubagentHead)
	for _, ref := range refs {
		desc.WriteString("- " + ref.Name + ": " + ref.Description + "\n")
	}
	desc.WriteString(taskDescriptionSubagentTail)
	js := &jsonschema.Schema{}
	if err := json.Unmarshal([]byte(taskSchemaJSON), js); err != nil {
		panic(fmt.Sprintf("task schema: %v", err))
	}
	// The run branch's subagentname enum lists this turn's enabled team.
	names := make([]any, 0, len(refs))
	for _, ref := range refs {
		names = append(names, ref.Name)
	}
	for _, branch := range js.OneOf {
		action, ok := branch.Properties.Get("action")
		if !ok || len(action.Enum) != 1 || action.Enum[0] != "run" {
			continue
		}
		payload, ok := branch.Properties.Get("payload")
		if !ok {
			continue
		}
		if subagent, ok := payload.Properties.Get("subagentname"); ok {
			subagent.Enum = names
		}
	}
	return &schema.ToolInfo{
		Name:        "task",
		Desc:        desc.String(),
		ParamsOneOf: schema.NewParamsOneOfByJSONSchema(js),
	}
}

// parseTaskObject requires the top-level arguments to be a JSON object
// and returns its raw bytes; the selected action branch then decodes
// only its own fields.
func parseTaskObject(args string) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := json.Unmarshal([]byte(args), &raw); err != nil {
		return nil, fmt.Errorf("arguments must be a JSON object: %w", err)
	}
	if len(raw) == 0 || raw[0] != '{' {
		return nil, errors.New("arguments must be a JSON object")
	}
	return raw, nil
}

// decodeTaskObject decodes one action's exact top-level fields, rejecting
// every field the branch does not own.
func decodeTaskObject(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

// decodeTaskPayload decodes one action's payload object. Omitted payload
// is the zero value when required is false and a refusal when it is true;
// a present null, non-object, or unknown field is refused for every
// action.
func decodeTaskPayload(raw json.RawMessage, dst any, required bool) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if required {
			return errors.New("payload is required")
		}
		return nil
	}
	if string(trimmed) == "null" || trimmed[0] != '{' {
		return errors.New("payload must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("payload: %w", err)
	}
	return nil
}

// runPayload, continuePayload, and readPayload are the three
// kind-specific payload shapes; wait and stop carry no kind-specific
// fields.
type runPayload struct {
	Subagentname string `json:"subagentname"`
	Prompt       string `json:"prompt"`
}

type continuePayload struct {
	Prompt string `json:"prompt"`
}

type readPayload struct {
	Cursor   string `json:"cursor"`
	Limit    int    `json:"limit"`
	MaxChars int    `json:"max_chars"`
}

// The exact top-level fields each action branch owns.
type runTaskArgs struct {
	Action  string          `json:"action"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

type continueTaskArgs struct {
	Action  string          `json:"action"`
	Kind    string          `json:"kind"`
	TaskID  string          `json:"task_id"`
	Payload json.RawMessage `json:"payload"`
}

type readTaskArgs struct {
	Action  string          `json:"action"`
	Kind    string          `json:"kind"`
	TaskID  string          `json:"task_id"`
	Payload json.RawMessage `json:"payload"`
}

type waitTaskArgs struct {
	Action  string          `json:"action"`
	Kind    string          `json:"kind"`
	TaskIDs []string        `json:"task_ids"`
	Payload json.RawMessage `json:"payload"`
}

type stopTaskArgs struct {
	Action  string          `json:"action"`
	Kind    string          `json:"kind"`
	TaskIDs []string        `json:"task_ids"`
	Payload json.RawMessage `json:"payload"`
}

// taskTool is the parent run's task entry.
type taskTool struct {
	set     *subagentToolset
	info    *schema.ToolInfo
	waitCap time.Duration
}

func (t *taskTool) Info(context.Context) (*schema.ToolInfo, error) { return t.info, nil }

// InvokableRun answers one task call. The kind and action select one
// exact branch; kind-specific arguments are validated against the same
// rules the advertised schema states before anything is dispatched.
// Every refusal is a returned error whose text starts with the tool
// name — the model reads it as the call's failed outcome and goes on.
func (t *taskTool) InvokableRun(ctx context.Context, args string, _ ...tool.Option) (string, error) {
	raw, err := parseTaskObject(args)
	if err != nil {
		return "", fmt.Errorf("task: %w", err)
	}
	var route struct {
		Action string `json:"action"`
		Kind   string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &route); err != nil {
		return "", fmt.Errorf("task: %w", err)
	}
	if route.Kind != backend.TaskKindSubagent {
		return "", fmt.Errorf("task: unsupported kind %q", route.Kind)
	}
	parent, err := t.set.boundParent()
	if err != nil {
		return "", fmt.Errorf("task: %w", err)
	}
	// The parent's capture wrapper stamps its invocation id on the
	// context: the task links to the very call that made it.
	parent.InvocationID = backend.ToolInvocationID(ctx)
	// Writes outlive a parent Stop: a task that is starting still commits
	// its durable start, and the child then runs detached.
	writeCtx := context.WithoutCancel(ctx)

	var out any
	switch route.Action {
	case "run":
		var a runTaskArgs
		if err := decodeTaskObject(raw, &a); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		var p runPayload
		if err := decodeTaskPayload(a.Payload, &p, true); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		if strings.TrimSpace(p.Subagentname) == "" {
			return "", errors.New("task: payload.subagentname is required")
		}
		if strings.TrimSpace(p.Prompt) == "" {
			return "", errors.New("task: payload.prompt is required")
		}
		out, err = t.runSubagent(writeCtx, parent, p)
	case "continue":
		var a continueTaskArgs
		if err := decodeTaskObject(raw, &a); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		if a.TaskID == "" {
			return "", errors.New("task: task_id is required")
		}
		if len(a.TaskID) > maxTaskIDBytes {
			return "", fmt.Errorf("task: task_id exceeds %d bytes", maxTaskIDBytes)
		}
		var p continuePayload
		if err := decodeTaskPayload(a.Payload, &p, true); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		if strings.TrimSpace(p.Prompt) == "" {
			return "", errors.New("task: payload.prompt is required")
		}
		out, err = t.continueSubagent(ctx, writeCtx, parent, a.TaskID, p)
	case "read":
		var a readTaskArgs
		if err := decodeTaskObject(raw, &a); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		var p readPayload
		if err := decodeTaskPayload(a.Payload, &p, false); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		if len(a.TaskID) > maxTaskIDBytes {
			return "", fmt.Errorf("task: task_id exceeds %d bytes", maxTaskIDBytes)
		}
		out, err = t.readSubagent(ctx, parent, a.TaskID, p)
	case "wait":
		var a waitTaskArgs
		if err := decodeTaskObject(raw, &a); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		var p struct{}
		if err := decodeTaskPayload(a.Payload, &p, false); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		if err := validateTaskIDs(a.TaskIDs); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		out, err = t.waitSubagent(ctx, parent, parent.InvocationID, a.TaskIDs)
	case "stop":
		var a stopTaskArgs
		if err := decodeTaskObject(raw, &a); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		if len(a.TaskIDs) == 0 {
			return "", errors.New("task: task_ids is required")
		}
		if err := validateTaskIDs(a.TaskIDs); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		var p struct{}
		if err := decodeTaskPayload(a.Payload, &p, false); err != nil {
			return "", fmt.Errorf("task: %w", err)
		}
		out, err = t.stopSubagent(ctx, parent, a.TaskIDs)
	default:
		return "", fmt.Errorf("task: unsupported action %q", route.Action)
	}
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("task: encode result: %w", err)
	}
	return backend.DeliveredOutcome(string(encoded)), nil
}

// runSubagent starts a new task: resolved setup, a fresh task id, the
// durable start (header, run, thread, request row), and the detached
// child turn. The cap check and the unknown-name check precede setup,
// so a refused call resolves nothing; the cap is rechecked under the
// start lock so a concurrent start cannot commit a run past it.
func (t *taskTool) runSubagent(ctx context.Context, parent backend.SubagentTaskParent, p runPayload) (any, error) {
	ref, ok := t.set.byName(p.Subagentname)
	if !ok {
		return nil, fmt.Errorf("task: unknown subagent %q", p.Subagentname)
	}
	if t.set.reg.Draining() {
		return nil, fmt.Errorf("task: %w", errRegistryDraining)
	}
	if t.set.reg.AtCap(parent.AgentID, "") {
		return nil, fmt.Errorf("task: %w", errTaskCap{cap: t.set.reg.cap})
	}
	setup, err := t.set.cache.get(ctx, ref, t.set.inheritedLocked())
	if err != nil {
		return nil, fmt.Errorf("task: subagent %q: %w", ref.ID, err)
	}
	taskID := uuid.NewString()
	unlock := t.set.reg.LockStart()
	defer unlock()
	if t.set.reg.Draining() {
		return nil, fmt.Errorf("task: %w", errRegistryDraining)
	}
	if t.set.reg.AtCap(parent.AgentID, "") {
		return nil, fmt.Errorf("task: %w", errTaskCap{cap: t.set.reg.cap})
	}
	// Scrub once at the tool boundary: the stored request row and the
	// child's live input are the same scrubbed copy.
	request := setup.scrub(p.Prompt)
	task, err := t.set.tasks.StartSubagentTask(ctx, taskID, parent, ref.ID, request)
	if err != nil {
		return nil, fmt.Errorf("task: start subagent task: %w", err)
	}
	child, err := startChild(ctx, t.set, setup, childInput{task: *task, request: request, appendRequest: true})
	if err != nil {
		return nil, fmt.Errorf("task: %w", err)
	}
	return backend.StartedUpdate(child.TaskID), nil
}

// continueSubagent accepts a prompt into the task's durable inbox and
// continues the task: a live child that is not stopping reads it at its
// next model call; otherwise a follow-up run starts on the same task.
// The owner-scoped lookup and the enabled-set check precede every
// setup: an unknown id, another agent's task and a disabled subagent's
// task are the same not-found and resolve nothing.
func (t *taskTool) continueSubagent(runCtx, writeCtx context.Context, parent backend.SubagentTaskParent, taskID string, p continuePayload) (any, error) {
	subagentID, err := t.set.tasks.GetSubagentTaskOwner(writeCtx, taskID, parent.AgentID)
	if err != nil {
		if errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) {
			return nil, taskNotFound(taskID)
		}
		return nil, fmt.Errorf("task: lookup task_id %q: %w", taskID, err)
	}
	ref, ok := t.set.byID(subagentID)
	if !ok {
		return nil, taskNotFound(taskID)
	}
	if err := t.set.tasks.CheckSubagentTaskAccess(writeCtx, taskID, parent.AgentID, ref.ID); err != nil {
		if errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) {
			return nil, taskNotFound(taskID)
		}
		return nil, fmt.Errorf("task: check task access for task_id %q: %w", taskID, err)
	}
	live := t.set.reg.Lookup(taskID)
	stopping := false
	if live != nil {
		_, stopping = t.set.reg.StopReason(live)
	}
	if live == nil || stopping {
		if t.set.reg.Draining() {
			return nil, fmt.Errorf("task: %w", errRegistryDraining)
		}
		if t.set.reg.AtCap(parent.AgentID, taskID) {
			return nil, fmt.Errorf("task: %w", errTaskCap{cap: t.set.reg.cap})
		}
	}
	// A live run scrubs the prompt with its own setup: joining it must
	// not resolve a fresh subagent runtime. Otherwise this call resolves
	// the setup the follow-up run will use, once.
	var scrub func(string) string
	var hint *subagentSetup
	if live != nil && live.scrub != nil {
		scrub = live.scrub
	} else {
		setup, err := t.set.cache.get(writeCtx, ref, t.set.inheritedLocked())
		if err != nil {
			if errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) {
				return nil, taskNotFound(taskID)
			}
			return nil, fmt.Errorf("task: subagent %q: %w", ref.ID, err)
		}
		scrub = setup.scrub
		hint = setup
	}
	if err := t.set.tasks.EnqueueSubagentTaskPrompt(writeCtx, taskID, parent, ref.ID, scrub(p.Prompt)); err != nil {
		if errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) {
			return nil, taskNotFound(taskID)
		}
		return nil, fmt.Errorf("task: accept prompt for task_id %q: %w", taskID, err)
	}
	child, started, queuedStart, err := startFollowUpTurn(runCtx, t.set, taskID, ref.ID, false, hint)
	if err != nil {
		// The prompt is durable and startFollowUpTurn has already queued
		// the failure notice: the accepted prompt must not also surface
		// as a tool error that invites a duplicate retry.
		return backend.TaskStatus{TaskID: taskID, Status: backend.TaskStatusAccepted}, nil
	}
	if !started || child == nil || queuedStart {
		return backend.TaskStatus{TaskID: taskID, Status: backend.TaskStatusAccepted}, nil
	}
	return backend.StartedUpdate(taskID), nil
}
