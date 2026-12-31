package agent

// The one continuation starter and the follow-up runner: both an
// explicit task continue and the automatic follow-up after a settled
// child commit through startNextTaskTurn, so cap admission, the
// idempotent parent-invocation check, the start lock, and child
// registration have one implementation. The follow-up path retries
// transient startup failures and notifies the parent once when no run
// starts.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/radch-ai/ava/backend"
)

const (
	// startFollowUpMaxRetries is the number of in-process retries after
	// the immediate startup attempt.
	startFollowUpMaxRetries = 2
	// startFollowUpDeadline bounds the whole immediate-plus-retry window.
	startFollowUpDeadline = 250 * time.Millisecond
)

// startFollowUpDelays is the pause before each retry; locks are released
// while sleeping and admission is rechecked on the next attempt.
var startFollowUpDelays = []time.Duration{25 * time.Millisecond, 75 * time.Millisecond}

// continuationStart is one continuation attempt's durable inputs.
type continuationStart struct {
	parent       backend.SubagentTaskParent
	taskID       string
	subagentID   string
	request      string
	resolveSetup func(context.Context) (*subagentSetup, error)
	queueStarted bool
}

// retryableStartFailure admits only known transient SQLite failures in
// the pre-commit startup path. Definitive refusals — cap, deleted task,
// disabled or misconfigured subagent, context cancellation, and any
// post-commit failure — are never retried.
func retryableStartFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, backend.ErrUnknownTask) || errors.Is(err, backend.ErrSubagentUnavailable) ||
		errors.Is(err, backend.ErrTaskRunNotRunning) {
		return false
	}
	var capErr errTaskCap
	if errors.As(err, &capErr) {
		return false
	}
	var coded interface{ Code() int }
	if !errors.As(err, &coded) {
		return false
	}
	switch coded.Code() & 0xff {
	case 5, 6, 10: // SQLITE_BUSY, SQLITE_LOCKED, SQLITE_IOERR
		return true
	}
	return false
}

// startNextTaskTurn is the shared continuation starter: before taking
// the start lock it checks the cap, returns an already-committed run
// for this parent invocation instead of inserting another, otherwise
// loads the authorized prior thread and resolves setup; under the
// start lock it rechecks admission, commits the next run, and starts
// the child. The committed result is true once a run is durable —
// including a launch failure — so callers never retry a run that has
// started.
func (t *subagentToolset) startNextTaskTurn(ctx context.Context, c continuationStart) (*liveChild, bool, error) {
	if t.reg.AtCap(c.parent.AgentID, c.taskID) {
		return nil, false, errTaskCap{cap: t.reg.cap}
	}
	existing, found, err := t.tasks.SubagentTaskRunByParentInvocation(ctx, c.taskID,
		c.parent.AgentID, c.subagentID, c.parent.InvocationID)
	if err != nil {
		return nil, false, err
	}
	if found {
		return t.launchExistingTurn(ctx, c, existing)
	}
	if t.reg.Draining() {
		return nil, false, errRegistryDraining
	}
	// Authorized context loading precedes runtime setup resolution: a
	// refused or unreadable history resolves nothing.
	prior, err := t.tasks.GetSubagentTaskThread(ctx, c.taskID, c.parent.AgentID, c.subagentID)
	if err != nil {
		return nil, false, err
	}
	setup, err := c.resolveSetup(ctx)
	if err != nil {
		return nil, false, err
	}
	unlock := t.reg.LockStart()
	if t.reg.Draining() {
		unlock()
		return nil, false, errRegistryDraining
	}
	if t.reg.AtCap(c.parent.AgentID, c.taskID) {
		unlock()
		return nil, false, errTaskCap{cap: t.reg.cap}
	}
	// The prompt was scrubbed with the child's scrubber when the
	// durable inbox accepted it; scrubbing again would redact the
	// redaction marker's own text.
	next, err := t.tasks.StartNextSubagentTaskTurn(ctx, c.taskID, c.parent, c.subagentID, c.request)
	if err != nil {
		// An ambiguous commit is re-read by the saved parent invocation:
		// a run that landed is launched, never inserted twice. Release
		// the start lock before the lookup/launch path, while the task
		// lock remains held by the caller.
		unlock()
		existing, found, recheckErr := t.tasks.SubagentTaskRunByParentInvocation(ctx, c.taskID,
			c.parent.AgentID, c.subagentID, c.parent.InvocationID)
		if recheckErr == nil && found {
			return t.launchExistingTurn(ctx, c, existing)
		}
		return nil, false, err
	}
	child, err := startChild(ctx, t, setup, childInput{
		task: *next, prior: prior, request: c.request, queueStarted: c.queueStarted,
	})
	unlock()
	if err != nil {
		return nil, true, err
	}
	return child, true, nil
}

// retireUnlaunchedRun marks a committed but unlaunched task run stopped
// so a launch failure does not leave a live-looking row behind.
func (t *subagentToolset) retireUnlaunchedRun(ctx context.Context, agentID string, task backend.SubagentTask, cause error) {
	if stopErr := t.tasks.StopSubagentTaskRun(context.WithoutCancel(ctx), task,
		fmt.Sprintf("launch failed: %v", cause)); stopErr != nil &&
		!errors.Is(stopErr, backend.ErrTaskRunNotRunning) {
		t.logger.Warn().Err(stopErr).
			Str("agent_id", agentID).
			Str("task_id", task.TaskID).
			Int64("run_id", task.RunID).
			Msg("retire unlaunched subagent task run")
	}
}

// launchExistingTurn starts a run whose commit already landed. It loads
// the saved thread — rechecking that the subagent is still enabled —
// and registers the child; the pending control-flow request flows in
// through the child inbox. A thread-load or setup failure retires the
// unlaunched run; any failure is committed=true because the run exists.
// The caller holds the task lock; this takes the start lock only around
// the final child registration.
func (t *subagentToolset) launchExistingTurn(ctx context.Context, c continuationStart, existing backend.SubagentTask) (*liveChild, bool, error) {
	current, found, err := t.tasks.SubagentTaskRunByParentInvocation(ctx, c.taskID,
		c.parent.AgentID, c.subagentID, c.parent.InvocationID)
	if err != nil {
		return nil, true, err
	}
	if !found || current.RunID != existing.RunID {
		return nil, true, fmt.Errorf("subagent task %q run %d: %w", existing.TaskID, existing.RunID, backend.ErrTaskRunNotRunning)
	}
	prior, err := t.tasks.GetSubagentTaskThread(ctx, c.taskID, c.parent.AgentID, c.subagentID)
	if err != nil {
		t.retireUnlaunchedRun(ctx, c.parent.AgentID, existing, err)
		return nil, true, err
	}
	setup, err := c.resolveSetup(ctx)
	if err != nil {
		t.retireUnlaunchedRun(ctx, c.parent.AgentID, existing, err)
		return nil, true, err
	}
	unlock := t.reg.LockStart()
	defer unlock()
	child, err := startChild(ctx, t, setup, childInput{
		task: existing, prior: prior, request: c.request, queueStarted: c.queueStarted,
	})
	if err != nil {
		return nil, true, err
	}
	return child, true, nil
}

// notifyFollowUpNotStarted tells the parent once, through the inbox
// notice route, that the saved follow-up prompt could not start and how
// to continue it by id.
func (t *subagentToolset) notifyFollowUpNotStarted(agentID, taskID, subagentName string, scrub func(string) string, reason string) {
	if scrub != nil {
		reason = scrub(reason)
	}
	t.logger.Warn().
		Str("agent_id", agentID).
		Str("task_id", taskID).
		Str("reason", reason).
		Msg("subagent follow-up did not start")
	t.reg.EnqueueNotice(agentID, backend.HostNotice{
		TaskID:   taskID,
		Subagent: subagentName,
		Reason:   reason,
	})
}

// startFollowUpTurn starts the next run for the task's pending inbox
// prompts, under the task's continue lock: a live child that is not
// stopping reads the prompts itself (started=false, nil error); a
// stopping child is waited out first. It uses the shared continuation
// starter, retries only transient pre-commit startup failures within
// one deadline while releasing the lock between tries, checks the saved
// parent invocation before inserting another run, and notifies the
// parent once when no run starts. queuedStart reports whether the new
// run's started update was queued in the parent's inbox before launch
// (so the caller must return accepted rather than a started result).
func startFollowUpTurn(ctx context.Context, set *subagentToolset, taskID, subagentID string, autoQueueStarted bool, hint ...*subagentSetup) (*liveChild, bool, bool, error) {
	unlock := set.reg.LockExecution(taskID)
	// waitOutLive reports whether no live run holds the task: a running
	// non-stopping run drains the pending prompts itself (false), a
	// stopping run is waited out — selecting on ctx so a cancelled
	// caller never blocks behind a held tool — and nil error means the
	// task is free to start.
	waitOutLive := func() (free bool, err error) {
		for {
			live := set.reg.Lookup(taskID)
			if live == nil {
				return true, nil
			}
			if _, stopping := set.reg.StopReason(live); !stopping {
				return false, nil
			}
			unlock()
			select {
			case <-live.Done:
				unlock = set.reg.LockExecution(taskID)
			case <-ctx.Done():
				unlock = set.reg.LockExecution(taskID)
				return false, ctx.Err()
			}
		}
	}
	if free, err := waitOutLive(); err != nil {
		unlock()
		return nil, false, false, err
	} else if !free {
		unlock()
		return nil, false, false, nil
	}
	defer func() { unlock() }()

	bound, err := set.boundParent()
	if err != nil {
		return nil, false, false, err
	}
	ref, ok := set.byID(subagentID)
	if !ok {
		err := fmt.Errorf("subagent %q is not enabled for this agent", subagentID)
		set.notifyFollowUpNotStarted(bound.AgentID, taskID, subagentID, nil, err.Error())
		return nil, false, false, err
	}
	writeCtx := context.WithoutCancel(ctx)
	waiting, err := set.tasks.ListSubagentTaskPrompts(writeCtx, taskID, bound.AgentID, subagentID)
	if err != nil {
		set.notifyFollowUpNotStarted(bound.AgentID, taskID, ref.Name, nil, err.Error())
		return nil, false, false, err
	}
	if len(waiting) == 0 {
		return nil, false, false, nil
	}
	first := waiting[0]
	parent := backend.SubagentTaskParent{
		AgentID: bound.AgentID, ItemID: first.ParentItemID, InvocationID: first.ParentInvocationID,
	}
	if parent.ItemID == "" {
		parent.ItemID = bound.ItemID
	}
	var fresh *subagentSetup
	resolveSetup := func(ctx context.Context) (*subagentSetup, error) {
		if fresh != nil {
			return fresh, nil
		}
		if len(hint) > 0 && hint[0] != nil {
			// The continue call that accepted this request already
			// resolved the setup for the run it starts.
			fresh = hint[0]
			return fresh, nil
		}
		if set.cache == nil {
			return nil, errors.New("subagent runtime source is not bound")
		}
		if err := set.tasks.CheckSubagentTaskAccess(ctx, taskID, parent.AgentID, subagentID); err != nil {
			return nil, err
		}
		s, err := set.cache.fresh(ctx, ref, set.inheritedLocked())
		if err != nil {
			return nil, fmt.Errorf("resolve subagent %q: %w", ref.ID, err)
		}
		fresh = s
		return fresh, nil
	}
	notify := func(reason string) {
		var scrub func(string) string
		if fresh != nil {
			scrub = fresh.scrub
		}
		set.notifyFollowUpNotStarted(parent.AgentID, taskID, ref.Name, scrub, reason)
	}
	continuation := func() continuationStart {
		return continuationStart{
			parent: parent, taskID: taskID, subagentID: subagentID,
			request: first.Request, resolveSetup: resolveSetup,
			queueStarted: autoQueueStarted || set.reg.HasQueuedUpdates(parent.AgentID, taskID),
		}
	}
	deadline := time.Now().Add(startFollowUpDeadline)
	for attempt := 0; ; attempt++ {
		if free, err := waitOutLive(); err != nil {
			return nil, false, false, err
		} else if !free {
			return nil, false, false, nil
		}
		retry := func(err error) bool {
			if !retryableStartFailure(err) || attempt >= startFollowUpMaxRetries || len(startFollowUpDelays) <= attempt {
				return false
			}
			delay := startFollowUpDelays[attempt]
			if !time.Now().Add(delay).Before(deadline) {
				return false
			}
			unlock()
			time.Sleep(delay)
			unlock = set.reg.LockExecution(taskID)
			return true
		}

		existing, found, err := set.tasks.SubagentTaskRunByParentInvocation(writeCtx, taskID,
			parent.AgentID, subagentID, parent.InvocationID)
		if err != nil {
			if retry(err) {
				continue
			}
			notify(err.Error())
			return nil, false, false, err
		}
		if found {
			// The saved invocation already committed a run: launch it
			// without re-committing; if Add refuses at cap, startChild
			// retires the run and the parent is notified once.
			c := continuation()
			child, _, err := set.launchExistingTurn(writeCtx, c, existing)
			if err != nil {
				notify(err.Error())
				return nil, false, false, err
			}
			return child, true, c.queueStarted, nil
		}
		c := continuation()
		child, committed, err := set.startNextTaskTurn(writeCtx, c)
		if err == nil {
			return child, true, c.queueStarted, nil
		}
		if committed {
			notify(err.Error())
			return nil, true, false, err
		}
		if retry(err) {
			continue
		}
		notify(err.Error())
		return nil, false, false, err
	}
}
