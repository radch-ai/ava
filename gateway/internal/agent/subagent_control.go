package agent

// The task tool's read, wait, and stop actions: wait blocks until named
// tasks end or the cap passes, stop cancels named running tasks so
// their turns end as stopped with no report, and read inspects a task
// without claiming anything. All three read ownership and liveness
// through the same seams as run and continue: the owner-scoped lookup,
// the enabled set, and the registry.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/radch-ai/ava/backend"
)

// DefaultWaitCap bounds one wait call's block when no cap is configured.
const DefaultWaitCap = 5 * time.Minute

const (
	maxTaskIDs     = 64
	maxTaskIDBytes = 256
)

func validateTaskIDs(ids []string) error {
	if len(ids) > maxTaskIDs {
		return fmt.Errorf("task_ids accepts at most %d ids", maxTaskIDs)
	}
	for _, id := range ids {
		if len(id) > maxTaskIDBytes {
			return fmt.Errorf("task_id exceeds %d bytes", maxTaskIDBytes)
		}
	}
	return nil
}

// taskNotFound is the one refusal for an unknown, foreign, or disabled
// task id: the three must not be distinguishable.
func taskNotFound(taskID string) error {
	return fmt.Errorf("task: task_id %q not found for this agent", taskID)
}

// taskIDOf names the task a wait outcome belongs to.
func (o waitOutcome) taskIDOf() string {
	if o.claimed {
		return o.update.TaskID
	}
	return o.status.TaskID
}

// readSubagent answers the read action: without a task id it lists the
// calling agent's live tasks and undelivered outcomes scoped to the
// run's enabled subagents; with one it reads the owner-scoped
// inspection and adds its liveness flags. Nothing is claimed and no
// event is emitted.
func (t *taskTool) readSubagent(ctx context.Context, parent backend.SubagentTaskParent, taskID string, p readPayload) (any, error) {
	out, err := backend.ReadSubagentTask(ctx, t.set.tasks, t.set.reg, parent.AgentID, t.set.enabledSubagentIDs(), taskID,
		backend.SubagentTaskWindow{Cursor: p.Cursor, Limit: p.Limit, MaxChars: p.MaxChars})
	if err != nil {
		if errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) {
			return nil, taskNotFound(taskID)
		}
		if errors.Is(err, backend.ErrInvalidCursor) {
			return nil, fmt.Errorf("task: %w", err)
		}
		return nil, fmt.Errorf("task: read task_id %q: %w", taskID, err)
	}
	return out, nil
}

// waitSubagent blocks until every named task has a pending or recorded
// outcome, or the cap passes. Without ids it names every running task
// of the calling agent in scope. A task whose outcome is ready is
// answered at once: a wait claim returns the finished update (the
// outcome commit hands it over), a status-only outcome (already
// delivered, or its run's started still queued ahead of it) returns a
// plain status entry. A task still running at the cap returns a plain
// running entry. Each outcome is delivered exactly once: a wait or the
// inbox, never both.
func (t *taskTool) waitSubagent(ctx context.Context, parent backend.SubagentTaskParent, invocationID string, taskIDs []string) ([]any, error) {
	agentID := parent.AgentID
	ids := taskIDs
	if len(ids) == 0 {
		for _, child := range t.set.reg.Running(agentID) {
			if _, enabled := t.set.byID(child.SubagentID); !enabled {
				continue
			}
			ids = append(ids, child.TaskID)
		}
	}
	if len(ids) == 0 {
		return []any{}, nil
	}
	order := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		order = append(order, id)
	}
	results := make(map[string]any, len(order))
	var watched []string
	fail := func(err error, id string) ([]any, error) {
		t.set.reg.AbandonWait(agentID, invocationID)
		if errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) {
			return nil, taskNotFound(id)
		}
		return nil, fmt.Errorf("task: wait task_id %q: %w", id, err)
	}
	// statusFor answers a task whose outcome is not claimed by this
	// call: the ready report's recorded status, else the stored latest
	// run's status.
	statusFor := func(id string) (any, error) {
		if res, ok := t.set.reg.ReadyResult(id); ok {
			return backend.TaskStatus{TaskID: id, Status: res.Status}, nil
		}
		latest, err := t.set.tasks.LookupSubagentTask(ctx, id, parent.AgentID)
		if err != nil {
			return nil, err
		}
		return backend.TaskStatus{TaskID: id, Status: latest.Latest.Status}, nil
	}
	for _, id := range order {
		subagentID, err := t.set.tasks.GetSubagentTaskOwner(ctx, id, parent.AgentID)
		if err != nil {
			return fail(err, id)
		}
		if _, ok := t.set.byID(subagentID); !ok {
			return fail(backend.ErrUnknownTask, id)
		}
		running, pending := t.set.reg.TaskState(id)
		switch {
		case pending:
			if child, ok := t.set.reg.TakeReport(agentID, invocationID, id); ok && child.Result != nil {
				results[id] = backend.FinishedUpdate(*child.Result)
				continue
			}
			v, err := statusFor(id)
			if err != nil {
				return fail(err, id)
			}
			results[id] = v
		case running:
			watched = append(watched, id)
		default:
			v, err := statusFor(id)
			if err != nil {
				return fail(err, id)
			}
			results[id] = v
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
			if running && !pending {
				still = append(still, id)
				continue
			}
			if pending {
				if child, ok := t.set.reg.TakeReport(agentID, invocationID, id); ok && child.Result != nil {
					results[id] = backend.FinishedUpdate(*child.Result)
					continue
				}
			}
			v, err := statusFor(id)
			if err != nil {
				t.set.reg.EndWait(w)
				return fail(err, id)
			}
			results[id] = v
		}
		watched = still
		cap := t.waitCap
		if cap <= 0 {
			cap = DefaultWaitCap
		}
		timer := time.NewTimer(cap)
	waitLoop:
		for len(watched) > 0 {
			select {
			case out := <-w.Results():
				id := out.taskIDOf()
				if out.claimed {
					results[id] = out.update
				} else {
					results[id] = out.status
				}
				filtered := watched[:0]
				for _, w := range watched {
					if w != id {
						filtered = append(filtered, w)
					}
				}
				watched = filtered
			case <-ctx.Done():
				timer.Stop()
				t.set.reg.AbandonWait(agentID, invocationID)
				return nil, fmt.Errorf("task: %w", ctx.Err())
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
			case out := <-w.Results():
				id := out.taskIDOf()
				if out.claimed {
					results[id] = out.update
				} else {
					results[id] = out.status
				}
			default:
				drained = true
			}
		}
	}
	out := make([]any, 0, len(order))
	for _, id := range order {
		if v, ok := results[id]; ok {
			out = append(out, v)
			continue
		}
		out = append(out, backend.TaskStatus{TaskID: id, Status: backend.TaskStatusRunning})
	}
	if encoded, err := json.Marshal(out); err == nil && len(encoded) > backend.MaxDeliveredBytes {
		// The result cannot fit the delivered-output ceiling: returning
		// it would replace every update with the overflow notice. Put
		// the taken outcomes back so the next model call receives each
		// on its own as a host message.
		t.set.reg.AbandonWait(agentID, invocationID)
	}
	return out, nil
}

// stopSubagent stops the named running tasks: each turn ends as stopped
// with reason "stopped by model" and no report follows. The result is
// one entry per named task, in the order given: a stopped update for a
// task this call stopped, or the task's recorded status otherwise.
func (t *taskTool) stopSubagent(ctx context.Context, parent backend.SubagentTaskParent, ids []string) ([]any, error) {
	agentID := parent.AgentID
	out := make([]any, 0, len(ids))
	for _, id := range ids {
		subagentID, err := t.set.tasks.GetSubagentTaskOwner(ctx, id, parent.AgentID)
		if err != nil {
			if errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) {
				return nil, taskNotFound(id)
			}
			return nil, fmt.Errorf("task: lookup task_id %q: %w", id, err)
		}
		if _, ok := t.set.byID(subagentID); !ok {
			return nil, taskNotFound(id)
		}
		if t.set.reg.Stop(agentID, id, backend.ReasonStoppedByModel) {
			if child := t.set.reg.Lookup(id); child != nil {
				select {
				case <-child.Done:
				case <-ctx.Done():
					return nil, fmt.Errorf("task: %w", ctx.Err())
				}
			}
			out = append(out, backend.StoppedUpdate(id, backend.ReasonStoppedByModel))
			continue
		}
		if child := t.set.reg.Lookup(id); child != nil {
			select {
			case <-child.Done:
			case <-ctx.Done():
				return nil, fmt.Errorf("task: %w", ctx.Err())
			}
		}
		if res, ok := t.set.reg.ReadyResult(id); ok {
			// The turn has ended and its outcome is waiting for
			// delivery: the task cannot be stopped, and the ready
			// outcome's status — not the still-running row — is the
			// recorded result.
			out = append(out, backend.TaskStatus{TaskID: id, Status: res.Status})
			continue
		}
		// The task is not in the registry, so read its final status now:
		// a status fetched before these checks may predate the child's
		// settlement or another consumer's delivery.
		status, err := t.set.tasks.LookupSubagentTask(ctx, id, parent.AgentID)
		if err != nil {
			if errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) {
				return nil, taskNotFound(id)
			}
			return nil, fmt.Errorf("task: lookup task_id %q: %w", id, err)
		}
		out = append(out, backend.TaskStatus{TaskID: id, Status: status.Latest.Status})
	}
	return out, nil
}
