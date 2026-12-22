package agent

// The parent's task control tools: wait blocks until the named tasks
// end (or the cap passes) and returns their envelopes as one tool
// result; stop cancels named running tasks so their turns end as
// stopped with no report. Both read ownership and liveness through the
// same seams as task: the owner-scoped lookup, the enabled set, and
// the registry.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
)

// DefaultWaitCap bounds one wait call's block when no cap is configured.
const DefaultWaitCap = 5 * time.Minute

const (
	waitDescription     = "Block until the given subagent tasks have ended or five minutes pass. Returns each task's status and report. Use it only when you cannot continue without the results: reports also arrive on their own. If the five minutes pass with tasks still running, call wait again with the same ids to keep waiting."
	stopDescription     = "Stop subagent tasks that are still running. Their turns end as stopped and no report follows."
	maxExecutionIDs     = 64
	maxExecutionIDBytes = 256
)

func validateExecutionIDs(ids []string) error {
	if len(ids) > maxExecutionIDs {
		return fmt.Errorf("execution_ids accepts at most %d ids", maxExecutionIDs)
	}
	for _, id := range ids {
		if len(id) > maxExecutionIDBytes {
			return fmt.Errorf("execution_id exceeds %d bytes", maxExecutionIDBytes)
		}
	}
	return nil
}

// waitInfo is the wait tool's definition.
func waitInfo() *schema.ToolInfo {
	return &schema.ToolInfo{
		Name: "wait",
		Desc: waitDescription,
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"execution_ids": {
				Type:     schema.Array,
				ElemInfo: &schema.ParameterInfo{Type: schema.String},
				Desc:     "Task ids to wait for; omit to wait for every running task you started.",
			},
		}),
	}
}

// stopInfo is the stop tool's definition.
func stopInfo() *schema.ToolInfo {
	return &schema.ToolInfo{
		Name: "stop",
		Desc: stopDescription,
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"execution_ids": {
				Type:     schema.Array,
				ElemInfo: &schema.ParameterInfo{Type: schema.String},
				Required: true,
				Desc:     "The task ids to stop.",
			},
		}),
	}
}

// waitTool is the parent run's wait entry. cap 0 selects DefaultWaitCap.
type waitTool struct {
	set  *subagentToolset
	info *schema.ToolInfo
	cap  time.Duration
}

func (t *waitTool) Info(context.Context) (*schema.ToolInfo, error) { return t.info, nil }

// waitEnvelope renders one reported result as a wait envelope: a
// completed report rides response, a failure reason rides reason.
func waitEnvelope(subagent string, r backend.SubagentTaskResult) taskReport {
	rep := taskReport{Subagent: subagent, ExecutionID: r.ExecutionID, Status: r.Status}
	if r.Status == "completed" {
		rep.Response = r.Body
	} else {
		rep.Reason = r.Body
	}
	return rep
}

// endedEnvelope renders an already-ended, already-delivered task: its
// status and reason and no report — so wait can be called again with
// the same ids.
func endedEnvelope(subagent, executionID string, latest backend.SubagentTaskLatest) taskReport {
	return taskReport{Subagent: subagent, ExecutionID: executionID, Status: latest.Status, Reason: latest.Reason}
}

// InvokableRun blocks until every named task has ended or the cap
// passes. Without ids it names every task of the calling agent that is
// running when the call starts. A task whose report is ready but not
// yet delivered is returned at once (the wait takes it: the outcome
// commit hands it over and delivers it); a task already ended and
// delivered comes back with its status and no report. Each report is
// delivered exactly once: a wait or a host message, never both.
func (t *waitTool) InvokableRun(ctx context.Context, args string, _ ...tool.Option) (string, error) {
	var call struct {
		ExecutionIDs []string `json:"execution_ids"`
	}
	if err := decodeTaskArguments(args, &call); err != nil {
		return "", fmt.Errorf("wait: arguments must be a JSON object: %w", err)
	}
	if err := validateExecutionIDs(call.ExecutionIDs); err != nil {
		return "", fmt.Errorf("wait: %w", err)
	}
	parent, err := t.set.boundParent()
	if err != nil {
		return "", fmt.Errorf("wait: %w", err)
	}
	agentID := parent.AgentID
	invocationID := backend.ToolInvocationID(ctx)
	takenByOther := func(refName, executionID string) (taskReport, error) {
		if res, ok := t.set.reg.ReadyResult(executionID); ok {
			rep := taskReport{Subagent: refName, ExecutionID: executionID, Status: res.Status}
			if res.Status != "completed" {
				rep.Reason = res.Body
			}
			return rep, nil
		}
		latest, err := t.set.tasks.LookupSubagentTask(ctx, executionID, parent.AgentID)
		if err != nil {
			return taskReport{}, err
		}
		return endedEnvelope(refName, executionID, latest.Latest), nil
	}
	ids := call.ExecutionIDs
	if len(ids) == 0 {
		for _, child := range t.set.reg.Running(agentID) {
			if _, enabled := t.set.byID(child.SubagentID); !enabled {
				continue
			}
			ids = append(ids, child.ExecutionID)
		}
	}
	order := make([]string, 0, len(ids))
	names := make(map[string]string, len(ids))
	reports := make(map[string]taskReport, len(ids))
	seen := make(map[string]struct{}, len(ids))
	var watched []string
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		order = append(order, id)
		subagentID, err := t.set.tasks.GetSubagentTaskOwner(ctx, id, parent.AgentID)
		if err != nil {
			if errors.Is(err, backend.ErrUnknownTask) {
				// Reports already taken for this call go back to the inbox:
				// the call fails, and nothing was announced for them.
				t.set.reg.AbandonWait(agentID, invocationID)
				return "", fmt.Errorf("wait: execution %q not found for this agent", id)
			}
			t.set.reg.AbandonWait(agentID, invocationID)
			return "", fmt.Errorf("wait: lookup execution %q: %w", id, err)
		}
		ref, ok := t.set.byID(subagentID)
		if !ok {
			t.set.reg.AbandonWait(agentID, invocationID)
			return "", fmt.Errorf("wait: execution %q not found for this agent", id)
		}
		names[id] = ref.Name
		running, pending := t.set.reg.TaskState(id)
		switch {
		case running:
			watched = append(watched, id)
		case pending:
			if child, ok := t.set.reg.TakeReport(agentID, invocationID, id); ok && child.Result != nil {
				reports[id] = waitEnvelope(ref.Name, *child.Result)
				continue
			}
			rep, err := takenByOther(ref.Name, id)
			if err != nil {
				t.set.reg.AbandonWait(agentID, invocationID)
				return "", fmt.Errorf("wait: %w", err)
			}
			reports[id] = rep
		default:
			// The task is not in the registry, so read its final status
			// now: a status fetched before TaskState may predate another
			// waiter's delivery.
			rep, err := takenByOther(ref.Name, id)
			if err != nil {
				t.set.reg.AbandonWait(agentID, invocationID)
				if errors.Is(err, backend.ErrUnknownTask) {
					return "", fmt.Errorf("wait: execution %q not found for this agent", id)
				}
				return "", fmt.Errorf("wait: lookup execution %q: %w", id, err)
			}
			reports[id] = rep
		}
	}
	if len(watched) > 0 {
		w := t.set.reg.BeginWait(agentID, invocationID, watched)
		// A report that landed between the classification above and this
		// wait's registration went to the inbox instead of the channel:
		// re-read each watched id's state now that the waiter exists, so
		// nothing that already ended is waited for again.
		still := watched[:0]
		for _, id := range watched {
			running, pending := t.set.reg.TaskState(id)
			if running {
				still = append(still, id)
				continue
			}
			if pending {
				if child, ok := t.set.reg.TakeReport(agentID, invocationID, id); ok && child.Result != nil {
					reports[id] = waitEnvelope(names[id], *child.Result)
					continue
				}
				rep, err := takenByOther(names[id], id)
				if err != nil {
					t.set.reg.EndWait(w)
					t.set.reg.AbandonWait(agentID, invocationID)
					return "", fmt.Errorf("wait: %w", err)
				}
				reports[id] = rep
				continue
			}
			latest, err := t.set.tasks.LookupSubagentTask(ctx, id, parent.AgentID)
			if err != nil {
				t.set.reg.EndWait(w)
				t.set.reg.AbandonWait(agentID, invocationID)
				return "", fmt.Errorf("wait: %w", err)
			}
			reports[id] = endedEnvelope(names[id], id, latest.Latest)
		}
		watched = still
		cap := t.cap
		if cap <= 0 {
			cap = DefaultWaitCap
		}
		timer := time.NewTimer(cap)
	waitLoop:
		for len(watched) > 0 {
			select {
			case rep := <-w.Results():
				reports[rep.ExecutionID] = rep
				filtered := watched[:0]
				for _, id := range watched {
					if id != rep.ExecutionID {
						filtered = append(filtered, id)
					}
				}
				watched = filtered
			case <-ctx.Done():
				timer.Stop()
				t.set.reg.AbandonWait(agentID, invocationID)
				return "", ctx.Err()
			case <-timer.C:
				break waitLoop
			}
		}
		timer.Stop()
		t.set.reg.EndWait(w)
		// A report claimed by this waiter before EndWait was queued on
		// its channel, not its inbox; EndWait stops further claims, so
		// take what is already queued — the wait result carries it.
		for drained := false; !drained; {
			select {
			case rep := <-w.Results():
				reports[rep.ExecutionID] = rep
			default:
				drained = true
			}
		}
	}
	out := make([]taskReport, 0, len(order))
	for _, id := range order {
		if rep, ok := reports[id]; ok {
			out = append(out, rep)
			continue
		}
		out = append(out, taskReport{Subagent: names[id], ExecutionID: id, Status: "running"})
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("wait: encode result: %w", err)
	}
	if len(encoded) > backend.MaxDeliveredBytes {
		// The result cannot fit the delivered-output ceiling: returning
		// it would replace every report with the overflow notice. Put
		// the taken reports back so the next model call receives each on
		// its own as a host message; the outcome commit then has nothing
		// left to hand over.
		t.set.reg.AbandonWait(agentID, invocationID)
	}
	return backend.DeliveredOutcome(string(encoded)), nil
}

// stopTool is the parent run's stop entry.
type stopTool struct {
	set  *subagentToolset
	info *schema.ToolInfo
}

func (t *stopTool) Info(context.Context) (*schema.ToolInfo, error) { return t.info, nil }

// InvokableRun stops the named running tasks: each turn ends as
// stopped with reason "stopped by model" and no report follows. The
// result is one envelope per named task, in the order given: stopped
// for a task it cancelled, or the task's recorded status for one that
// was not running.
func (t *stopTool) InvokableRun(ctx context.Context, args string, _ ...tool.Option) (string, error) {
	var call struct {
		ExecutionIDs []string `json:"execution_ids"`
	}
	if err := decodeTaskArguments(args, &call); err != nil {
		return "", fmt.Errorf("stop: arguments must be a JSON object: %w", err)
	}
	if len(call.ExecutionIDs) == 0 {
		return "", errors.New(`stop: "execution_ids" is required`)
	}
	if err := validateExecutionIDs(call.ExecutionIDs); err != nil {
		return "", fmt.Errorf("stop: %w", err)
	}
	parent, err := t.set.boundParent()
	if err != nil {
		return "", fmt.Errorf("stop: %w", err)
	}
	agentID := parent.AgentID
	out := make([]taskReport, 0, len(call.ExecutionIDs))
	for _, id := range call.ExecutionIDs {
		subagentID, err := t.set.tasks.GetSubagentTaskOwner(ctx, id, parent.AgentID)
		if err != nil {
			if errors.Is(err, backend.ErrUnknownTask) {
				return "", fmt.Errorf("stop: execution %q not found for this agent", id)
			}
			return "", fmt.Errorf("stop: lookup execution %q: %w", id, err)
		}
		ref, ok := t.set.byID(subagentID)
		if !ok {
			return "", fmt.Errorf("stop: execution %q not found for this agent", id)
		}
		if t.set.reg.Stop(agentID, id, taskStoppedByModel) {
			if child := t.set.reg.Lookup(id); child != nil {
				select {
				case <-child.Done:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			out = append(out, taskReport{Subagent: ref.Name, ExecutionID: id, Status: "stopped"})
			continue
		}
		if res, ok := t.set.reg.ReadyResult(id); ok {
			// The turn has ended and its report is waiting for delivery:
			// the task cannot be stopped, and the ready report's status
			// — not the still-running row — is the recorded outcome.
			rep := taskReport{Subagent: ref.Name, ExecutionID: id, Status: res.Status}
			if res.Status != "completed" {
				rep.Reason = res.Body
			}
			out = append(out, rep)
			continue
		}
		// The task is not in the registry, so read its final status now:
		// a status fetched before these checks may predate the child's
		// settlement or another consumer's delivery.
		status, err := t.set.tasks.LookupSubagentTask(ctx, id, parent.AgentID)
		if err != nil {
			if errors.Is(err, backend.ErrUnknownTask) {
				return "", fmt.Errorf("stop: execution %q not found for this agent", id)
			}
			return "", fmt.Errorf("stop: lookup execution %q: %w", id, err)
		}
		out = append(out, endedEnvelope(ref.Name, id, status.Latest))
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("stop: encode result: %w", err)
	}
	return backend.DeliveredOutcome(string(encoded)), nil
}
