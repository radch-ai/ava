package agent

// The one continuation starter and the detached unread-follow-up loop:
// both explicit task(execution_id) calls and the automatic next turn for
// saved joined requests commit through startNextTaskTurn, so cap
// admission, the idempotent parent-invocation check, the start lock,
// and child registration have one implementation. Only the automatic
// path retries transient startup failures and notifies the parent when
// no turn starts.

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
	executionID   string
	parent        backend.SubagentTaskParent
	subagentID    string
	resolveSetup  func(context.Context) (*subagentSetup, error)
	request       string
	appendRequest bool
	// savedInvocations names the joined request rows that the new turn
	// must read; they were saved during an earlier run, and both replay
	// and durable rotation treat them as this turn's request tail.
	savedInvocations []string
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
// including a launch failure — so callers never retry a turn that has
// started.
func (t *subagentToolset) startNextTaskTurn(ctx context.Context, c continuationStart) (*liveChild, bool, error) {
	if t.reg.AtCap(c.parent.AgentID, c.executionID) {
		return nil, false, errTaskCap{cap: t.reg.cap}
	}
	existing, found, err := t.tasks.SubagentTaskRunByParentInvocation(ctx, c.executionID,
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
	prior, err := t.tasks.GetSubagentTaskThread(ctx, c.executionID, c.parent.AgentID, c.subagentID)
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
	if t.reg.AtCap(c.parent.AgentID, c.executionID) {
		unlock()
		return nil, false, errTaskCap{cap: t.reg.cap}
	}
	var next *backend.SubagentTask
	if c.appendRequest {
		// Load the thread before committing the new request so its row is
		// not duplicated by startChild's appendRequest path.
		next, err = t.tasks.ContinueSubagentTask(ctx, c.executionID, c.parent, c.subagentID, setup.scrub(c.request))
	} else {
		next, err = t.tasks.StartNextSubagentTaskTurn(ctx, c.executionID, c.parent, c.subagentID,
			setup.scrub(c.request), c.savedInvocations)
		if err == nil && hasSavedInvocations(c.savedInvocations) {
			// Saved joined rows were moved to the end of the current
			// thread in the start transaction; reload the durable order.
			prior, err = t.tasks.GetSubagentTaskThread(ctx, c.executionID, c.parent.AgentID, c.subagentID)
			if err != nil {
				t.retireUnlaunchedRun(ctx, c.parent.AgentID, *next, err)
				unlock()
				return nil, true, err
			}
		}
	}
	if err != nil {
		// An ambiguous commit is re-read by the saved parent invocation:
		// a run that landed is launched, never inserted twice. Release the
		// start lock before the lookup/launch path, while the execution
		// turn lock remains held by the caller.
		unlock()
		existing, found, recheckErr := t.tasks.SubagentTaskRunByParentInvocation(ctx, c.executionID,
			c.parent.AgentID, c.subagentID, c.parent.InvocationID)
		if recheckErr == nil && found {
			return t.launchExistingTurn(ctx, c, existing)
		}
		return nil, false, err
	}
	child, err := startChild(ctx, t, setup, childInput{
		task: *next, prior: prior, request: c.request, appendRequest: c.appendRequest,
		savedInvocations: c.savedInvocations,
	})
	unlock()
	if err != nil {
		return nil, true, err
	}
	return child, true, nil
}

func hasSavedInvocations(ids []string) bool {
	for _, id := range ids {
		if id != "" {
			return true
		}
	}
	return false
}

// retireUnlaunchedRun marks a committed but unlaunched task run stopped
// so a launch failure does not leave a live-looking row behind.
func (t *subagentToolset) retireUnlaunchedRun(ctx context.Context, agentID string, task backend.SubagentTask, cause error) {
	if stopErr := t.tasks.StopSubagentTaskRun(context.WithoutCancel(ctx), task,
		fmt.Sprintf("launch failed: %v", cause)); stopErr != nil &&
		!errors.Is(stopErr, backend.ErrTaskRunNotRunning) {
		t.logger.Warn().Err(stopErr).
			Str("agent_id", agentID).
			Str("execution_id", task.ExecutionID).
			Int64("run_no", task.RunNo).
			Msg("retire unlaunched subagent task run")
	}
}

// launchExistingTurn starts a run whose commit already landed. It
// loads the saved thread — rechecking that the subagent is still
// enabled — including the request row and never appends a second copy.
// A thread-load or setup failure retires the unlaunched run; any
// failure is committed=true because the run exists. The caller holds
// the execution turn lock; this takes the start lock only around the
// final child registration.
func (t *subagentToolset) launchExistingTurn(ctx context.Context, c continuationStart, existing backend.SubagentTask) (*liveChild, bool, error) {
	prior, err := t.tasks.GetSubagentTaskThread(ctx, c.executionID, c.parent.AgentID, c.subagentID)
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
		task: existing, prior: prior, request: c.request, appendRequest: false,
		savedInvocations: c.savedInvocations,
	})
	if err != nil {
		return nil, true, err
	}
	return child, true, nil
}

// notifyFollowUpNotStarted tells the parent once, through the existing
// host-message route, that the saved request could not start and how to
// continue it by id.
func (t *subagentToolset) notifyFollowUpNotStarted(child *liveChild, setup *subagentSetup, reason string) {
	if setup != nil && setup.scrub != nil {
		reason = setup.scrub(reason)
	}
	t.logger.Warn().
		Str("agent_id", child.AgentID).
		Str("execution_id", child.ExecutionID).
		Str("reason", reason).
		Msg("subagent follow-up did not start")
	t.reg.EnqueueNotice(child.AgentID, backend.HostNotice{
		ExecutionID: child.ExecutionID,
		Subagent:    child.SubagentName,
		Reason:      reason,
	})
}

// startJoinedTurn starts the next turn for requests that joined child's
// turn unread: each was saved in the task's thread when accepted, so
// the next turn replays the saved conversation ending with it and
// commits no new row. It uses the shared continuation starter under the
// per-execution turn lock, retries only transient pre-commit startup
// failures within one deadline while releasing the lock between tries,
// checks the saved parent invocation before inserting another run, and
// notifies the parent once when no turn starts.
func startJoinedTurn(writeCtx context.Context, set *subagentToolset, child *liveChild, setup *subagentSetup, accounted map[string]struct{}) {
	unlock := set.reg.LockExecution(child.ExecutionID)
	joined := withoutAccountedJoins(set.reg.TakeJoined(child), accounted)
	if len(joined) == 0 {
		unlock()
		return
	}
	waitOutLive := func() bool {
		for {
			live := set.reg.Lookup(child.ExecutionID)
			if live == nil {
				return true
			}
			if _, stopping := set.reg.StopReason(live); !stopping {
				// A live turn started after the saved joined rows were
				// committed: its replay already carries them.
				return false
			}
			unlock()
			<-live.Done
			unlock = set.reg.LockExecution(child.ExecutionID)
		}
	}
	if !waitOutLive() {
		unlock()
		return
	}
	defer func() { unlock() }()

	bound, err := set.boundParent()
	if err != nil {
		set.notifyFollowUpNotStarted(child, setup, err.Error())
		return
	}
	first := joined[0]
	savedInvocations := make([]string, 0, len(joined))
	for _, j := range joined {
		if j.invocationID != "" {
			savedInvocations = append(savedInvocations, j.invocationID)
		}
	}
	parent := backend.SubagentTaskParent{
		AgentID: bound.AgentID, ItemID: first.itemID, InvocationID: first.invocationID,
	}
	if parent.ItemID == "" {
		parent.ItemID = bound.ItemID
	}
	name := first.name
	if name == "" && setup != nil {
		name = setup.displayName()
	}
	inherited := first.inherited
	if inherited == nil {
		inherited = set.inheritedLocked()
	}
	var fresh *subagentSetup
	resolveSetup := func(ctx context.Context) (*subagentSetup, error) {
		if fresh != nil {
			return fresh, nil
		}
		if set.cache == nil {
			return nil, errors.New("subagent runtime source is not bound")
		}
		if err := set.tasks.CheckSubagentTaskAccess(ctx, child.ExecutionID, parent.AgentID, child.SubagentID); err != nil {
			return nil, err
		}
		s, err := buildSubagentSetup(ctx, set.cache.factory, set.cache.source, child.SubagentID, name, inherited)
		if err != nil {
			return nil, fmt.Errorf("resolve subagent setup: %w", err)
		}
		fresh = s
		return fresh, nil
	}
	notify := func(reason string) {
		use := fresh
		if use == nil {
			use = setup
		}
		set.notifyFollowUpNotStarted(child, use, reason)
	}
	continuation := func() continuationStart {
		return continuationStart{
			executionID: child.ExecutionID, parent: parent, subagentID: child.SubagentID,
			resolveSetup: resolveSetup, request: first.request, appendRequest: false,
			savedInvocations: savedInvocations,
		}
	}
	deadline := time.Now().Add(startFollowUpDeadline)
	for attempt := 0; ; attempt++ {
		if !waitOutLive() {
			return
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
			unlock = set.reg.LockExecution(child.ExecutionID)
			return true
		}

		existing, found, err := set.tasks.SubagentTaskRunByParentInvocation(writeCtx, child.ExecutionID,
			parent.AgentID, child.SubagentID, parent.InvocationID)
		if err != nil {
			if retry(err) {
				continue
			}
			notify(err.Error())
			return
		}
		latest, err := set.tasks.LatestSubagentTaskRunNo(writeCtx, child.ExecutionID,
			parent.AgentID, child.SubagentID)
		if err != nil {
			if retry(err) {
				continue
			}
			notify(err.Error())
			return
		}
		if found && latest > existing.RunNo {
			// The uncertain commit's run is stale: another continuation
			// already picked up the saved rows as a newer run.
			if err := set.tasks.StopSubagentTaskRun(writeCtx, existing, "superseded by another continuation"); err != nil &&
				!errors.Is(err, backend.ErrTaskRunNotRunning) {
				set.logger.Warn().Err(err).
					Str("agent_id", child.AgentID).
					Str("execution_id", child.ExecutionID).
					Int64("run_no", existing.RunNo).
					Msg("retire stale subagent task run")
			}
			return
		}
		if found {
			// The saved invocation already committed a run: launch it
			// without re-committing; if Add refuses at cap, startChild
			// retires the run and the parent is notified once.
			_, _, err := set.launchExistingTurn(writeCtx, continuation(), existing)
			if err != nil {
				notify(err.Error())
			}
			return
		}
		if latest > child.RunNo {
			// Another continuation already picked up the saved rows.
			return
		}
		_, committed, err := set.startNextTaskTurn(writeCtx, continuation())
		if err == nil {
			return
		}
		if committed {
			notify(err.Error())
			return
		}
		if retry(err) {
			continue
		}
		notify(err.Error())
		return
	}
}
