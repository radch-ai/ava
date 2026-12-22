package agent

// The in-memory task registry: the one source of liveness for subagent
// tasks. A live child turn, a report not yet delivered, a joined
// request, a wait's hand-over slot, and the idle wake all live here;
// the subagent_task_runs row stays the saved record. Every hook the
// registry calls is invoked without the registry lock held, and no
// registry method calls another component while holding it.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

const (
	// DefaultSubagentConcurrency is the per-agent cap on live children
	// when no setting is configured.
	DefaultSubagentConcurrency = 8
	// taskStoppedByUser is the recorded reason of a user stop (a row's
	// stop button and the Stop drawer).
	taskStoppedByUser = "stopped by user"
	// taskStoppedByModel is the recorded reason of the model's stop tool.
	taskStoppedByModel = "stopped by model"
	// taskStoppedByDisable and taskStoppedByDelete are the recorded
	// reasons of a child that stopped because its subagent is no longer
	// available to the calling agent: it stops at its next save.
	taskStoppedByDisable = "subagent disabled"
	taskStoppedByDelete  = "subagent deleted"
	// taskStoppedByDrain is the recorded reason of a child stopped by
	// graceful gateway shutdown; it is also the drain refusal text.
	taskStoppedByDrain = "gateway shutting down"
	// maxWakeAttempts bounds consecutive failed idle-wake deliveries for
	// one agent: once the window has failed this many times the reports
	// stay in the inbox for the next run's hook instead of hammering.
	maxWakeAttempts = 5
)

// RegistryHooks is what the registry needs from its owner. Each is
// called without the registry lock held.
type RegistryHooks struct {
	// Wake is the idle window: the first report of an idle agent opens
	// one timer, and reports landing inside it join the same host
	// item. Zero selects one second.
	Wake time.Duration
	// Submit accepts a host item under the caller's item id and label.
	Submit func(agentID, itemID, label string) error
	// Signal reports a child starting or ending to the pill's subscribers.
	Signal func(agentID string, started bool, view SubagentTaskView)
}

// SubagentTaskView is the pill's snapshot of one child turn.
type SubagentTaskView struct {
	ExecutionID  string
	SubagentID   string
	SubagentName string
	Prompt       string
	Model        string
}

// joinedRequest is one request accepted for a live turn: the text the
// child reads, the parent tool invocation and item that submitted it,
// the display name the submitting parent turn advertised, and its
// inherited model selection. A later turn for an unread request resolves
// current setup when it starts and links to the submitting invocation.
type joinedRequest struct {
	request      string
	invocationID string
	itemID       string
	name         string
	// inherited is the joining parent turn's model selection, kept so a
	// later automatic turn can build current configuration lazily without
	// resolving setup during the live join.
	inherited *apitypes.ModelEntry
}

// liveChild is one live child turn. Its identity fields are set before
// the child is added and never change (the prompt is the scrubbed copy
// the pill shows); Result, stopReason, and joined are written under
// taskRegistry.mu only.
type liveChild struct {
	AgentID, ExecutionID     string
	RunNo                    int64
	SubagentID, SubagentName string
	Prompt, Model            string                      // the running turn's request; the resolved model id
	stopReason               string                      // set by Stop before cancel
	Result                   *backend.SubagentTaskResult // set when the report is ready
	joined                   []joinedRequest             // accepted requests the child has not read
	scrub                    func(string) string         // this turn's observable-copy sanitizer for joins
	cancel                   context.CancelFunc
	Done                     chan struct{} // closed once the turn's row is settled
}

// awaitedHandOver is the hand-over one wait invocation has collected:
// children that reported while it waited or were taken report-ready.
// The recorder reads them into the wait outcome's transaction, and
// OutcomeCommitted then marks them delivered; a wait that ends without
// committing returns them to the inbox. Slots are keyed by invocation
// id, so concurrent waits in one model turn never displace each other.
type awaitedHandOver struct {
	agentID  string
	children []*liveChild
}

// taskWaiter is one live wait call: the channel a watched child's
// result lands on and the execution ids this wait still watches.
type taskWaiter struct {
	invocationID string
	results      chan taskReport
	watch        map[string]struct{}
	agentID      string
}

// Results is the channel watched children's results arrive on.
func (w *taskWaiter) Results() <-chan taskReport { return w.results }

// claim takes one watched id out of the wait's watch set; false means
// this wait does not watch it (or already received it).
func (w *taskWaiter) claim(executionID string) bool {
	if _, ok := w.watch[executionID]; !ok {
		return false
	}
	delete(w.watch, executionID)
	return true
}

// errTaskCap is the refusal of a call above the per-agent cap.
type errTaskCap struct{ cap int }

// errRegistryDraining refuses a child launch once graceful shutdown has
// begun.
var errRegistryDraining = errors.New(taskStoppedByDrain)

// Error names the count and the two ways out, as the model reads it.
func (e errTaskCap) Error() string {
	return fmt.Sprintf("%d subagent tasks are already running for this agent; wait for one to end or stop one", e.cap)
}

// taskRegistry holds every live child of this gateway's agents. byID and
// byAgent keep entries in add order: a running turn and a report not yet
// delivered both count as live (the cap and the liveness read see
// both), while Lookup and Running answer only running turns. A task can
// briefly appear twice (a report pending while the next turn starts);
// report-ready entries are routed by pointer through inbox, hostItems,
// and the wait's hand-over slot.
type taskRegistry struct {
	mu     sync.Mutex
	cap    int
	hooks  RegistryHooks
	logger zerolog.Logger
	// draining gates new child launches and is set during Drain; children
	// tracks detached child goroutines through settlement.
	draining bool
	children sync.WaitGroup

	// startMu serializes every turn's cap check, durable commit, and
	// registry Add: two concurrent task calls never both pass the cap
	// and never commit a run the registry then refuses. It is never
	// held across a wait.
	startMu sync.Mutex

	// turnLocksMu guards turnLocks, the per-execution mutexes that
	// serialize one execution id's join-or-next-turn decision together
	// with the turn start it commits, across every parent run and the
	// detached child starting a turn for unread joined requests: two
	// decisions never commit two turns for one execution id. Lock order
	// is execution lock then startMu; a turn lock is never held across a
	// wait.
	turnLocksMu sync.Mutex
	turnLocks   map[string]*executionTurnLock

	byID            map[string][]*liveChild         // execution id → live entries in add order
	byAgent         map[string][]*liveChild         // agent id → live entries in add order
	active          map[string]string               // agent id → the queue item running now
	inbox           map[string][]*liveChild         // agent id → reports awaiting the next model call or a run
	notices         map[string][]backend.HostNotice // agent id → notices awaiting the next model call or a run
	hostItems       map[string][]*liveChild         // host item id → the reports it carries
	hostItemNotices map[string][]backend.HostNotice // host item id → the notices it carries
	waiters         map[string]*taskWaiter          // invocation id → the live wait
	awaited         map[string]*awaitedHandOver     // invocation id → the wait's hand-over slot
	timers          map[string]*time.Timer          // agent id → the armed idle wake
	// wakeAttempts counts consecutive failed idle-wake deliveries per
	// agent: the window stops re-arming at maxWakeAttempts until a run
	// or a delivery clears it.
	wakeAttempts map[string]int
}

// executionTurnLock is one execution id's join-or-next-turn mutex with
// a waiter count, so its map entry is released once no caller holds or
// awaits it.
type executionTurnLock struct {
	mu   sync.Mutex
	refs int
}

// newTaskRegistry builds a registry with a silent logger; the manager
// binds its own logger right after construction.
func newTaskRegistry(cap int, hooks RegistryHooks) *taskRegistry {
	if cap <= 0 {
		cap = DefaultSubagentConcurrency
	}
	return &taskRegistry{
		cap:             cap,
		hooks:           hooks,
		logger:          zerolog.Nop(),
		turnLocks:       make(map[string]*executionTurnLock),
		byID:            make(map[string][]*liveChild),
		byAgent:         make(map[string][]*liveChild),
		active:          make(map[string]string),
		inbox:           make(map[string][]*liveChild),
		notices:         make(map[string][]backend.HostNotice),
		hostItems:       make(map[string][]*liveChild),
		hostItemNotices: make(map[string][]backend.HostNotice),
		waiters:         make(map[string]*taskWaiter),
		awaited:         make(map[string]*awaitedHandOver),
		timers:          make(map[string]*time.Timer),
		wakeAttempts:    make(map[string]int),
	}
}

// LockExecution serializes one execution id's join-or-next-turn
// decision together with the turn start it commits; the returned
// function unlocks. Callers never hold it across a wait for a child or
// for a parent stop.
func (r *taskRegistry) LockExecution(executionID string) func() {
	r.turnLocksMu.Lock()
	l := r.turnLocks[executionID]
	if l == nil {
		l = &executionTurnLock{}
		r.turnLocks[executionID] = l
	}
	l.refs++
	r.turnLocksMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		r.turnLocksMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(r.turnLocks, executionID)
		}
		r.turnLocksMu.Unlock()
	}
}

// LockStart serializes a turn's cap check, durable commit, and registry
// Add; the returned function unlocks. It is never held across a wait.
func (r *taskRegistry) LockStart() func() {
	r.startMu.Lock()
	return r.startMu.Unlock
}

func viewOf(child *liveChild) SubagentTaskView {
	return SubagentTaskView{
		ExecutionID:  child.ExecutionID,
		SubagentID:   child.SubagentID,
		SubagentName: child.SubagentName,
		Prompt:       child.Prompt,
		Model:        child.Model,
	}
}

func (r *taskRegistry) signal(agentID string, started bool, view SubagentTaskView) {
	if r.hooks.Signal != nil {
		r.hooks.Signal(agentID, started, view)
	}
}

// liveCountLocked counts the agent's live entries (running turns and
// undelivered reports), excluding the given execution id's own
// report-ready entries: a task's next turn is not refused by its
// previous turn's report still waiting for the parent.
func (r *taskRegistry) liveCountLocked(agentID, executionID string) int {
	n := 0
	for _, c := range r.byAgent[agentID] {
		if executionID != "" && c.ExecutionID == executionID && c.Result != nil {
			continue
		}
		n++
	}
	return n
}

// AtCap reports whether the agent already holds the configured number
// of live children (running turns and undelivered reports). executionID
// names the task a continuation would continue (empty for a new task):
// that task's own undelivered report does not count against its next
// turn.
func (r *taskRegistry) AtCap(agentID, executionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.liveCountLocked(agentID, executionID) >= r.cap
}

// Add registers a running child turn and signals its start. A second
// running turn for the same execution id and a call past the cap are
// both refused; the cap counts the agent's live entries minus the same
// task's own undelivered reports.
func (r *taskRegistry) Add(child *liveChild) error {
	r.mu.Lock()
	if r.draining {
		r.mu.Unlock()
		return errRegistryDraining
	}
	for _, existing := range r.byID[child.ExecutionID] {
		if existing.Result == nil {
			r.mu.Unlock()
			return fmt.Errorf("execution %q is already live", child.ExecutionID)
		}
	}
	if r.liveCountLocked(child.AgentID, child.ExecutionID) >= r.cap {
		r.mu.Unlock()
		return errTaskCap{cap: r.cap}
	}
	r.byID[child.ExecutionID] = append(r.byID[child.ExecutionID], child)
	r.byAgent[child.AgentID] = append(r.byAgent[child.AgentID], child)
	r.mu.Unlock()
	r.signal(child.AgentID, true, viewOf(child))
	return nil
}

// TrackChild registers one detached child goroutine before launch and
// returns the completion callback; during Drain it refuses new work.
func (r *taskRegistry) TrackChild() (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.draining {
		return nil, errRegistryDraining
	}
	r.children.Add(1)
	return r.children.Done, nil
}

// BeginDrain stops accepting new children, cancels every running child
// turn, and clears idle wake timers so no new host work starts during
// shutdown. Callers wait with WaitChildren before closing resources.
func (r *taskRegistry) BeginDrain() {
	var cancels []context.CancelFunc
	r.mu.Lock()
	r.draining = true
	for id, t := range r.timers {
		t.Stop()
		delete(r.timers, id)
	}
	for _, entries := range r.byID {
		for _, c := range entries {
			if c.Result != nil {
				continue
			}
			if c.stopReason == "" {
				c.stopReason = taskStoppedByDrain
			}
			if c.cancel != nil {
				cancels = append(cancels, c.cancel)
			}
		}
	}
	r.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// Draining reports whether graceful shutdown has closed the registry to
// new child work.
func (r *taskRegistry) Draining() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.draining
}

// WaitChildren waits for every launched child goroutine to finish.
func (r *taskRegistry) WaitChildren() { r.children.Wait() }

// Lookup returns the running child for the execution id, or nil when
// no turn is running. Only immutable fields may be read off the result
// without the registry lock.
func (r *taskRegistry) Lookup(executionID string) *liveChild {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.byID[executionID] {
		if c.Result == nil {
			return c
		}
	}
	return nil
}

// Running returns the agent's running turns in registry order.
func (r *taskRegistry) Running(agentID string) []*liveChild {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*liveChild
	for _, c := range r.byAgent[agentID] {
		if c.Result == nil {
			out = append(out, c)
		}
	}
	return out
}

// LiveTasks lists the agent's running turns and its reports not yet
// delivered: running turns first, then every report-ready entry. A task
// with a new running turn keeps its earlier undelivered report listed
// too. Liveness is read from here only, never from the database.
func (r *taskRegistry) LiveTasks(agentID string) []backend.LiveTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]backend.LiveTask, 0, len(r.byAgent[agentID]))
	for _, c := range r.byAgent[agentID] {
		if c.Result == nil {
			out = append(out, backend.LiveTask{
				ExecutionID: c.ExecutionID, Subagent: c.SubagentName, SubagentID: c.SubagentID, Running: true,
			})
		}
	}
	for _, c := range r.byAgent[agentID] {
		if c.Result != nil {
			out = append(out, backend.LiveTask{
				ExecutionID: c.ExecutionID, Subagent: c.SubagentName, SubagentID: c.SubagentID, Running: false,
			})
		}
	}
	return out
}

// TaskState answers one task's liveness: a running turn and a report
// not yet delivered.
func (r *taskRegistry) TaskState(executionID string) (running, reportPending bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.byID[executionID] {
		if c.Result == nil {
			running = true
		} else {
			reportPending = true
		}
	}
	return running, reportPending
}

// PendingReportTokens measures the model-visible tokens the agent's
// inbox will append at its next model call: the before-model inbox hook
// drains the inbox after the compactor's check, so the checkpoint's
// budget has to see those reports too.
func (r *taskRegistry) PendingReportTokens(agentID string) int {
	r.mu.Lock()
	msgs := make([]*schema.AgenticMessage, 0, len(r.inbox[agentID])+len(r.notices[agentID]))
	for _, c := range r.inbox[agentID] {
		if c.Result != nil {
			msgs = append(msgs, backend.SubagentResultMessage(*c.Result))
		}
	}
	for _, n := range r.notices[agentID] {
		msgs = append(msgs, backend.HostNoticeMessage(n))
	}
	r.mu.Unlock()
	total := 0
	for _, msg := range msgs {
		total += estimateWireTokens("", nil, []*schema.AgenticMessage{msg})
	}
	return total
}

// ReportReady records a turn's report and routes it: the wait watching
// the task takes it on its channel (and in its hand-over slot) — any
// other wait naming the same id is told the status without the report,
// like a task already delivered — while any unclaimed report joins the
// agent's inbox, collected before the next model call when a run is
// active or opening the idle wake otherwise. Waiters and slots are keyed
// by invocation id, so concurrent waits never displace each other. A
// stop that reached the turn under this lock is not overridden: nothing
// is announced and false is returned, so the caller settles it stopped.
func (r *taskRegistry) ReportReady(child *liveChild, result backend.SubagentTaskResult) bool {
	res := result
	r.mu.Lock()
	if child.stopReason != "" {
		r.mu.Unlock()
		return false
	}
	child.Result = &res
	close(child.Done)
	claimed := false
	for _, w := range r.waiters {
		if w.agentID != child.AgentID || !w.claim(child.ExecutionID) {
			continue
		}
		if !claimed {
			claimed = true
			w.results <- waitEnvelope(res.Subagent, res)
			slot := r.awaitedLocked(w.invocationID, w.agentID)
			slot.children = append(slot.children, child)
			continue
		}
		rep := taskReport{Subagent: res.Subagent, ExecutionID: res.ExecutionID, Status: res.Status}
		if res.Status != "completed" {
			rep.Reason = res.Body
		}
		w.results <- rep
	}
	if !claimed {
		r.inbox[child.AgentID] = append(r.inbox[child.AgentID], child)
		r.ensureWakeLocked(child.AgentID)
	}
	r.mu.Unlock()
	r.signal(child.AgentID, false, viewOf(child))
	return true
}

// Settled removes a turn that ended without a report — a stop, or an end
// write that could not land — closes its Done channel so a waiter on the
// stop returns, and releases any wait watching the task with the status
// and reason the turn ended with. No hand-over follows: there is nothing
// to mark.
func (r *taskRegistry) Settled(child *liveChild, status, body string) {
	r.mu.Lock()
	r.removeChildLocked(child)
	close(child.Done)
	outcome := taskReport{Subagent: child.SubagentName, ExecutionID: child.ExecutionID, Status: status, Reason: body}
	for _, w := range r.waiters {
		if w.agentID == child.AgentID && w.claim(child.ExecutionID) {
			w.results <- outcome
		}
	}
	r.mu.Unlock()
	r.signal(child.AgentID, false, viewOf(child))
}

// Delivered removes the report-ready entry a hand-over committed: the
// consumer took it before the write, so it is no longer live.
func (r *taskRegistry) Delivered(child *liveChild) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeChildLocked(child)
	r.removeFromInboxLocked(child)
	delete(r.wakeAttempts, child.AgentID)
}

// RunPreparing records the active run while its prep is still running
// and cancels any already-armed idle wake, without resetting the wake
// retry bound: a prep that fails restores reports and must keep
// counting toward that bound. RunStarted clears the bound once the run
// has durably started.
func (r *taskRegistry) RunPreparing(agentID, itemID string) {
	r.mu.Lock()
	r.active[agentID] = itemID
	if t := r.timers[agentID]; t != nil {
		t.Stop()
		delete(r.timers, agentID)
	}
	r.mu.Unlock()
}

// RunStarted clears the idle-wake retry bound once the run is durably
// started; RunPreparing already marked the agent active for this run.
func (r *taskRegistry) RunStarted(agentID string) {
	r.mu.Lock()
	delete(r.wakeAttempts, agentID)
	r.mu.Unlock()
}

// RunEnded clears the active run, returns the run's uncommitted wait
// hand-overs and drops its waiters (a wait cannot outlive its run), and
// arms the idle wake when reports remain.
func (r *taskRegistry) RunEnded(agentID, itemID string) {
	r.mu.Lock()
	if r.active[agentID] == itemID {
		delete(r.active, agentID)
	}
	for invocationID, w := range r.waiters {
		if w.agentID == agentID {
			delete(r.waiters, invocationID)
		}
	}
	for invocationID, a := range r.awaited {
		if a.agentID != agentID {
			continue
		}
		delete(r.awaited, invocationID)
		if len(a.children) > 0 {
			r.inbox[agentID] = append(a.children, r.inbox[agentID]...)
		}
	}
	r.ensureWakeLocked(agentID)
	r.mu.Unlock()
}

// TakeInbox drains the agent's report inbox and task notices for the
// active run's next model call and stops the idle wake.
func (r *taskRegistry) TakeInbox(agentID string) ([]*liveChild, []backend.HostNotice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	children := r.inbox[agentID]
	notices := r.notices[agentID]
	delete(r.inbox, agentID)
	delete(r.notices, agentID)
	delete(r.wakeAttempts, agentID)
	if t := r.timers[agentID]; t != nil {
		t.Stop()
		delete(r.timers, agentID)
	}
	return children, notices
}

// RestoreInbox returns reports and notices to the agent's inbox when
// the write or run that carried them failed. Each restore counts as a
// failed idle delivery attempt, bounding the wake's retries.
func (r *taskRegistry) RestoreInbox(agentID string, children []*liveChild, notices []backend.HostNotice) {
	r.mu.Lock()
	if len(children) > 0 {
		r.inbox[agentID] = append(children, r.inbox[agentID]...)
	}
	if len(notices) > 0 {
		r.notices[agentID] = append(notices, r.notices[agentID]...)
	}
	if !r.draining {
		r.wakeAttempts[agentID]++
		r.ensureWakeLocked(agentID)
	}
	r.mu.Unlock()
}

// EnqueueNotice queues one plain user notice for the agent's next model
// call or idle wake. Notices live only in memory: a crash before the
// host commit loses the notice, while the saved task request remains.
func (r *taskRegistry) EnqueueNotice(agentID string, notice backend.HostNotice) {
	r.mu.Lock()
	r.notices[agentID] = append(r.notices[agentID], notice)
	r.ensureWakeLocked(agentID)
	r.mu.Unlock()
}

// TakeHostItem hands the run the reports and notices its host item
// carries.
func (r *taskRegistry) TakeHostItem(itemID string) ([]*liveChild, []backend.HostNotice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	children := r.hostItems[itemID]
	notices := r.hostItemNotices[itemID]
	delete(r.hostItems, itemID)
	delete(r.hostItemNotices, itemID)
	return children, notices
}

// Join appends one request to a running turn's inbox; false when the
// task has no running turn that will read it — none is live, or the
// live turn was already stopped and settles without reading.
func (r *taskRegistry) Join(executionID string, req joinedRequest) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.byID[executionID] {
		if c.Result == nil && c.stopReason == "" {
			c.joined = append(c.joined, req)
			return true
		}
	}
	return false
}

// TakeJoined returns and clears the requests accepted for the child's
// turn that it has not read yet.
func (r *taskRegistry) TakeJoined(child *liveChild) []joinedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	joined := child.joined
	child.joined = nil
	return joined
}

// RestoreJoined returns unread requests to the front of the child's
// join queue in their original order after a failed consumption stops
// the hook before they could be read or bound. It takes ownership of
// the detached joined slice.
func (r *taskRegistry) RestoreJoined(child *liveChild, joined []joinedRequest) {
	if len(joined) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	child.joined = append(joined, child.joined...)
}

// Stop cancels the agent's running turn for the task with the given
// reason. A report-ready or unknown turn is not stopped: false.
func (r *taskRegistry) Stop(agentID, executionID, reason string) bool {
	r.mu.Lock()
	var cancel context.CancelFunc
	for _, c := range r.byID[executionID] {
		if c.AgentID == agentID && c.Result == nil {
			c.stopReason = reason
			cancel = c.cancel
			break
		}
	}
	r.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// StopReason returns the recorded stop reason of a child turn, when a
// stop reached it: settlement reads it under the registry lock instead
// of touching the field.
func (r *taskRegistry) StopReason(child *liveChild) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return child.stopReason, child.stopReason != ""
}

// ReadyResult returns the recorded report of a turn that has ended and
// is waiting for delivery, when one is ready: a task that cannot be
// stopped because its report is already announced.
func (r *taskRegistry) ReadyResult(executionID string) (backend.SubagentTaskResult, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.byID[executionID] {
		if c.Result != nil {
			return *c.Result, true
		}
	}
	return backend.SubagentTaskResult{}, false
}

// BeginWait registers one wait call over the named running tasks: each
// child reporting or settling while watched lands on the waiter's
// channel, and a reporting child joins this invocation's hand-over
// slot. Waiters and slots are keyed by invocation id, so two wait calls
// in one model turn never displace each other.
func (r *taskRegistry) BeginWait(agentID, invocationID string, watchIDs []string) *taskWaiter {
	w := &taskWaiter{
		invocationID: invocationID,
		results:      make(chan taskReport, len(watchIDs)),
		watch:        make(map[string]struct{}, len(watchIDs)),
		agentID:      agentID,
	}
	for _, id := range watchIDs {
		w.watch[id] = struct{}{}
	}
	r.mu.Lock()
	r.waiters[invocationID] = w
	r.awaitedLocked(invocationID, agentID)
	r.mu.Unlock()
	return w
}

// TakeReport takes one report-ready entry for the wait invocation: it
// leaves the inbox (or a queued host item not yet claimed) and joins
// this invocation's hand-over slot, so the outcome commit hands it over
// and delivers it exactly once.
func (r *taskRegistry) TakeReport(agentID, invocationID, executionID string) (*liveChild, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found *liveChild
	for i, c := range r.inbox[agentID] {
		if c.ExecutionID == executionID && c.Result != nil {
			found = c
			r.inbox[agentID] = append(r.inbox[agentID][:i], r.inbox[agentID][i+1:]...)
			if len(r.inbox[agentID]) == 0 {
				delete(r.inbox, agentID)
			}
			break
		}
	}
	if found == nil {
		for itemID, children := range r.hostItems {
			for i, c := range children {
				if c.AgentID == agentID && c.ExecutionID == executionID && c.Result != nil {
					found = c
					rest := append(children[:i], children[i+1:]...)
					if len(rest) == 0 && len(r.hostItemNotices[itemID]) == 0 {
						delete(r.hostItems, itemID)
					} else {
						r.hostItems[itemID] = rest
					}
					break
				}
			}
			if found != nil {
				break
			}
		}
	}
	if found == nil {
		return nil, false
	}
	slot := r.awaitedLocked(invocationID, agentID)
	slot.children = append(slot.children, found)
	return found, true
}

// EndWait stops watching: a task that reports after the wait call
// returned reaches the inbox instead of the waiter's channel.
func (r *taskRegistry) EndWait(w *taskWaiter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.waiters[w.invocationID] == w {
		delete(r.waiters, w.invocationID)
	}
}

// AbandonWait cancels a wait call that could not return: the waiter is
// removed and the invocation's collected reports go back to the inbox.
func (r *taskRegistry) AbandonWait(agentID, invocationID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.waiters, invocationID)
	if a := r.awaited[invocationID]; a != nil {
		delete(r.awaited, invocationID)
		if len(a.children) > 0 {
			r.inbox[agentID] = append(a.children, r.inbox[agentID]...)
		}
	}
}

// AwaitedTasks names the ended runs a wait invocation collected for its
// outcome write. The recorder reads them before committing the tool
// result so the wait row and the runs' end states land together.
func (r *taskRegistry) AwaitedTasks(invocationID string) []backend.SubagentTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.awaited[invocationID]
	if a == nil {
		return nil
	}
	return tasksOf(a.children)
}

// OutcomeCommitted is the wait call's completion hook: the outcome
// transaction already handed over the awaited runs, so it only marks
// the reports delivered and releases the slot.
func (r *taskRegistry) OutcomeCommitted(_, invocationID string) {
	r.mu.Lock()
	a := r.awaited[invocationID]
	if a == nil {
		r.mu.Unlock()
		return
	}
	delete(r.awaited, invocationID)
	children := a.children
	r.mu.Unlock()
	for _, c := range children {
		r.Delivered(c)
	}
}

// DeliverBoot submits the pending results of one parent agent as one
// host item, with no idle window: they were saved before the restart
// and the parent is not running.
func (r *taskRegistry) DeliverBoot(agentID string, results []backend.SubagentTaskResult) error {
	if len(results) == 0 {
		return nil
	}
	children := make([]*liveChild, 0, len(results))
	for i := range results {
		res := results[i]
		done := make(chan struct{})
		close(done)
		children = append(children, &liveChild{
			AgentID: agentID, ExecutionID: res.ExecutionID, RunNo: res.RunNo,
			SubagentID: res.SubagentID, SubagentName: res.Subagent, Result: &res, Done: done,
		})
	}
	itemID := uuid.NewString()
	label := hostItemLabel(children, nil)
	r.mu.Lock()
	r.hostItems[itemID] = children
	for _, c := range children {
		r.byID[c.ExecutionID] = append(r.byID[c.ExecutionID], c)
		r.byAgent[agentID] = append(r.byAgent[agentID], c)
	}
	submit := r.hooks.Submit
	r.mu.Unlock()
	if submit == nil {
		r.forgetHostItem(itemID, children)
		return errors.New("no host item submitter")
	}
	if err := submit(agentID, itemID, label); err != nil {
		r.forgetHostItem(itemID, children)
		return err
	}
	return nil
}

// forgetHostItem drops a host item's children after a failed submit.
func (r *taskRegistry) forgetHostItem(itemID string, children []*liveChild) {
	r.mu.Lock()
	delete(r.hostItems, itemID)
	delete(r.hostItemNotices, itemID)
	for _, c := range children {
		r.removeChildLocked(c)
	}
	r.mu.Unlock()
}

// hostItemLabel is the accepted content of a host item: the names of
// the subagents whose reports or notices it carries.
func hostItemLabel(children []*liveChild, notices []backend.HostNotice) string {
	reportNames := make([]string, 0, len(children))
	for _, c := range children {
		reportNames = append(reportNames, c.SubagentName)
	}
	noticeNames := make([]string, 0, len(notices))
	for _, n := range notices {
		noticeNames = append(noticeNames, n.Subagent)
	}
	switch {
	case len(reportNames) == 0 && len(noticeNames) == 0:
		return "subagent results: "
	case len(reportNames) == 0:
		return "subagent task notice: " + strings.Join(noticeNames, ", ")
	case len(noticeNames) == 0:
		return "subagent results: " + strings.Join(reportNames, ", ")
	default:
		return "subagent results: " + strings.Join(reportNames, ", ") +
			"; subagent task notice: " + strings.Join(noticeNames, ", ")
	}
}

// awaitedLocked returns the hand-over slot for this wait invocation,
// preserving children already taken for the same wait.
func (r *taskRegistry) awaitedLocked(invocationID, agentID string) *awaitedHandOver {
	a := r.awaited[invocationID]
	if a == nil {
		a = &awaitedHandOver{agentID: agentID}
		r.awaited[invocationID] = a
	}
	return a
}

// ensureWakeLocked arms the idle window when reports wait in the inbox,
// no run is active, no timer is already armed, and the window has not
// failed maxWakeAttempts times in a row: a persistently failing
// delivery stops hammering and leaves the reports for the next run's
// before-model hook (or a restart).
func (r *taskRegistry) ensureWakeLocked(agentID string) {
	if r.draining || r.active[agentID] != "" || (len(r.inbox[agentID]) == 0 && len(r.notices[agentID]) == 0) ||
		r.timers[agentID] != nil || r.wakeAttempts[agentID] >= maxWakeAttempts {
		return
	}
	wake := r.hooks.Wake
	if wake <= 0 {
		wake = time.Second
	}
	r.timers[agentID] = time.AfterFunc(wake, func() { r.wakeFired(agentID) })
}

// wakeFired is the idle window's end: the whole inbox becomes one host
// item. A run that started meanwhile leaves the reports for its hook;
// a failed submit returns them to the inbox and re-arms the window
// while attempts remain.
func (r *taskRegistry) wakeFired(agentID string) {
	r.mu.Lock()
	delete(r.timers, agentID)
	if r.draining || r.active[agentID] != "" || (len(r.inbox[agentID]) == 0 && len(r.notices[agentID]) == 0) {
		r.mu.Unlock()
		return
	}
	children := r.inbox[agentID]
	notices := r.notices[agentID]
	delete(r.inbox, agentID)
	delete(r.notices, agentID)
	itemID := uuid.NewString()
	if len(children) > 0 {
		r.hostItems[itemID] = children
	}
	if len(notices) > 0 {
		r.hostItemNotices[itemID] = notices
	}
	label := hostItemLabel(children, notices)
	submit := r.hooks.Submit
	r.mu.Unlock()
	if submit == nil {
		r.restoreAfterFailedWake(agentID, itemID, children, notices)
		return
	}
	if err := submit(agentID, itemID, label); err != nil {
		r.logger.Warn().Err(err).Str("agent_id", agentID).Msg("submit subagent inbox host item")
		r.restoreAfterFailedWake(agentID, itemID, children, notices)
		return
	}
}

func (r *taskRegistry) restoreAfterFailedWake(agentID, itemID string, children []*liveChild, notices []backend.HostNotice) {
	r.mu.Lock()
	delete(r.hostItems, itemID)
	delete(r.hostItemNotices, itemID)
	if len(children) > 0 {
		r.inbox[agentID] = append(children, r.inbox[agentID]...)
	}
	if len(notices) > 0 {
		r.notices[agentID] = append(notices, r.notices[agentID]...)
	}
	if !r.draining {
		r.wakeAttempts[agentID]++
		r.ensureWakeLocked(agentID)
	}
	r.mu.Unlock()
}

// removeChildLocked drops one live entry from the liveness indexes.
func (r *taskRegistry) removeChildLocked(child *liveChild) {
	if entries := r.byID[child.ExecutionID]; entries != nil {
		filtered := entries[:0]
		for _, c := range entries {
			if c != child {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) == 0 {
			delete(r.byID, child.ExecutionID)
		} else {
			r.byID[child.ExecutionID] = filtered
		}
	}
	if entries := r.byAgent[child.AgentID]; entries != nil {
		filtered := entries[:0]
		for _, c := range entries {
			if c != child {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) == 0 {
			delete(r.byAgent, child.AgentID)
		} else {
			r.byAgent[child.AgentID] = filtered
		}
	}
}

// removeFromInboxLocked drops one report from the agent's inbox.
func (r *taskRegistry) removeFromInboxLocked(child *liveChild) {
	entries := r.inbox[child.AgentID]
	if entries == nil {
		return
	}
	filtered := entries[:0]
	for _, c := range entries {
		if c != child {
			filtered = append(filtered, c)
		}
	}
	if len(filtered) == 0 {
		delete(r.inbox, child.AgentID)
	} else {
		r.inbox[child.AgentID] = filtered
	}
}

// resultsOf reads the results of report-ready children in order.
func resultsOf(children []*liveChild) []backend.SubagentTaskResult {
	out := make([]backend.SubagentTaskResult, 0, len(children))
	for _, c := range children {
		if c.Result == nil {
			continue
		}
		out = append(out, *c.Result)
	}
	return out
}

// tasksOf names the runs the hand-over sets.
func tasksOf(children []*liveChild) []backend.SubagentTask {
	out := make([]backend.SubagentTask, 0, len(children))
	for _, c := range children {
		out = append(out, backend.SubagentTask{ExecutionID: c.ExecutionID, RunNo: c.RunNo})
	}
	return out
}
