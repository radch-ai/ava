package agent

// The in-memory task registry: the one source of liveness for subagent
// tasks. A live child run, a queued lifecycle update, a wait's
// hand-over slot, and the idle wake all live here; the saved task rows
// stay the record. Every hook the registry calls is invoked without the
// registry lock held, and no registry method calls another component
// while holding it.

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
)

const (
	// DefaultSubagentConcurrency is the per-agent cap on live children
	// when no setting is configured.
	DefaultSubagentConcurrency = 8
	// taskStoppedByDisable and taskStoppedByDelete are the recorded
	// reasons of a child that stopped because its subagent is no longer
	// available to the calling agent: it stops at its next save.
	taskStoppedByDisable = "subagent disabled"
	taskStoppedByDelete  = "subagent deleted"
	// taskStoppedByDrain is the recorded reason of a child stopped by
	// graceful gateway shutdown; it is also the drain refusal text.
	taskStoppedByDrain = "gateway shutting down"
	// maxWakeAttempts bounds consecutive failed idle-wake deliveries for
	// one agent: once the window has failed this many times the updates
	// stay in the inbox for the next run's hook instead of hammering.
	maxWakeAttempts = 5
)

// RegistryHooks is what the registry needs from its owner. Each is
// called without the registry lock held.
type RegistryHooks struct {
	// Wake is the idle window: the first wake-eligible update of an
	// idle agent opens one timer, and updates landing inside it join
	// the same host item. Zero selects one second.
	Wake time.Duration
	// Submit accepts a host item under the caller's item id and label.
	Submit func(agentID, itemID, label string) error
	// Signal reports a task starting or ending to the pill's subscribers.
	Signal func(agentID string, started bool, view SubagentTaskView)
}

// SubagentTaskView is the pill's snapshot of one task: the task id, the
// subagent's display name, the running run's prompt, and its model.
type SubagentTaskView struct {
	TaskID       string
	SubagentName string
	Prompt       string
	Model        string
}

// liveChild is one live child run. Its identity fields are set before
// the child is added and never change (the prompt is the scrubbed copy
// the pill shows); Result and stopReason are written under
// taskRegistry.mu only.
type liveChild struct {
	AgentID, TaskID          string
	RunID                    int64
	SubagentID, SubagentName string
	Prompt, Model            string                      // the running run's request; the resolved model id
	stopReason               string                      // set by Stop before cancel
	Result                   *backend.SubagentTaskResult // set when the outcome is ready
	scrub                    func(string) string         // this run's observable-copy sanitizer
	cancel                   context.CancelFunc
	Done                     chan struct{} // closed once the run's row is settled
}

// inboxEntry is one queued model delivery for the parent: a lifecycle
// update (with the task's finished run when the event is finished, so
// the commit hands its state over), or a plain follow-up notice. wake
// marks an entry allowed to start an idle parent run.
type inboxEntry struct {
	update backend.TaskUpdate
	runID  int64
	wake   bool
	child  *liveChild          // set only for finished: the hand-over target
	notice *backend.HostNotice // set only for the follow-up notice
}

// awaitedHandOver is the hand-over one wait invocation has collected:
// entries carrying finished outcomes, routed to its outcome
// transaction. OutcomeCommitted then marks the runs delivered; a wait
// that ends without committing returns them to the inbox. Slots are
// keyed by invocation id, so concurrent waits in one model turn never
// displace each other.
type awaitedHandOver struct {
	agentID string
	entries []inboxEntry
}

// waitOutcome is what a waiter receives for one watched task: the
// finished update when this wait claimed the outcome, or a status-only
// answer otherwise.
type waitOutcome struct {
	update  backend.TaskUpdate
	status  backend.TaskStatus
	claimed bool
}

// taskWaiter is one live wait call: the channel a watched task's
// outcome lands on and the task ids this wait still watches.
type taskWaiter struct {
	invocationID string
	results      chan waitOutcome
	watch        map[string]struct{}
	agentID      string
}

// Results is the channel watched tasks' outcomes arrive on.
func (w *taskWaiter) Results() <-chan waitOutcome { return w.results }

// claim takes one watched task id out of the wait's watch set; false
// means this wait does not watch it (or already received it).
func (w *taskWaiter) claim(taskID string) bool {
	if _, ok := w.watch[taskID]; !ok {
		return false
	}
	delete(w.watch, taskID)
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
// byAgent keep entries in add order: a running run and an outcome not
// yet delivered both count as live (the cap and the liveness read see
// both), while Lookup and Running answer only running runs. A task can
// briefly appear twice (an earlier run's outcome pending while its
// follow-up run is live); finished entries are routed by pointer
// through the inbox, the queued host items, and the wait's hand-over
// slot.
type taskRegistry struct {
	mu     sync.Mutex
	cap    int
	hooks  RegistryHooks
	logger zerolog.Logger
	// draining gates new child launches and is set during Drain; children
	// tracks detached child goroutines through settlement.
	draining bool
	children sync.WaitGroup

	// startMu serializes every run's cap check, durable commit, and
	// registry Add: two concurrent task calls never both pass the cap
	// and never commit a run the registry then refuses. It is never
	// held across a wait.
	startMu sync.Mutex

	// turnLocksMu guards turnLocks, the per-task mutexes that serialize
	// one task's continue-or-next-run decision together with the run
	// start it commits, across every parent run and the detached child
	// starting a follow-up run: two decisions never commit two runs for
	// one task. Lock order is task lock then startMu; a task lock is
	// never held across a wait for a child.
	turnLocksMu sync.Mutex
	turnLocks   map[string]*taskTurnLock

	byID      map[string][]*liveChild     // task id → live entries in add order
	byAgent   map[string][]*liveChild     // agent id → live entries in add order
	active    map[string]string           // agent id → the queue item running now
	inbox     map[string][]inboxEntry     // agent id → entries awaiting the next model call or a run
	hostItems map[string][]inboxEntry     // host item id → the entries it carries
	waiters   map[string]*taskWaiter      // invocation id → the live wait
	awaited   map[string]*awaitedHandOver // invocation id → the wait's hand-over slot
	timers    map[string]*time.Timer      // agent id → the armed idle wake
	// wakeAttempts counts consecutive failed idle-wake deliveries per
	// agent: the window stops re-arming at maxWakeAttempts until a run
	// or a delivery clears it.
	wakeAttempts map[string]int
}

// taskTurnLock is one task's continue-or-next-run mutex with a waiter
// count, so its map entry is released once no caller holds or awaits it.
type taskTurnLock struct {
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
		cap:          cap,
		hooks:        hooks,
		logger:       zerolog.Nop(),
		turnLocks:    make(map[string]*taskTurnLock),
		byID:         make(map[string][]*liveChild),
		byAgent:      make(map[string][]*liveChild),
		active:       make(map[string]string),
		inbox:        make(map[string][]inboxEntry),
		hostItems:    make(map[string][]inboxEntry),
		waiters:      make(map[string]*taskWaiter),
		awaited:      make(map[string]*awaitedHandOver),
		timers:       make(map[string]*time.Timer),
		wakeAttempts: make(map[string]int),
	}
}

// LockExecution serializes one task's continue-or-next-run decision
// together with the run start it commits; the returned function
// unlocks. Callers never hold it across a wait for a parent stop or a
// run's settlement except through the waiting helpers here.
func (r *taskRegistry) LockExecution(taskID string) func() {
	r.turnLocksMu.Lock()
	l := r.turnLocks[taskID]
	if l == nil {
		l = &taskTurnLock{}
		r.turnLocks[taskID] = l
	}
	l.refs++
	r.turnLocksMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		r.turnLocksMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(r.turnLocks, taskID)
		}
		r.turnLocksMu.Unlock()
	}
}

// LockStart serializes a run's cap check, durable commit, and registry
// Add; the returned function unlocks. It is never held across a wait.
func (r *taskRegistry) LockStart() func() {
	r.startMu.Lock()
	return r.startMu.Unlock
}

func viewOf(child *liveChild) SubagentTaskView {
	return SubagentTaskView{
		TaskID:       child.TaskID,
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

// liveCountLocked counts the agent's live entries (running runs and
// undelivered outcomes), excluding the given task's own outcome-ready
// entries: a task's next run is not refused by its previous run's
// outcome still waiting for the parent.
func (r *taskRegistry) liveCountLocked(agentID, taskID string) int {
	n := 0
	for _, c := range r.byAgent[agentID] {
		if taskID != "" && c.TaskID == taskID && c.Result != nil {
			continue
		}
		n++
	}
	return n
}

// AtCap reports whether the agent already holds the configured number
// of live children (running runs and undelivered outcomes). taskID
// names the task a continuation would continue (empty for a new task):
// that task's own undelivered outcome does not count against its next
// run.
func (r *taskRegistry) AtCap(agentID, taskID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.liveCountLocked(agentID, taskID) >= r.cap
}

// Add registers a running child run. A second running run for the same
// task and a call past the cap are both refused; the cap counts the
// agent's live entries minus the same task's own undelivered outcomes.
// The caller signals the start (startChild) once the run is live.
func (r *taskRegistry) Add(child *liveChild) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.draining {
		return errRegistryDraining
	}
	for _, existing := range r.byID[child.TaskID] {
		if existing.Result == nil {
			return fmt.Errorf("task %q is already live", child.TaskID)
		}
	}
	if r.liveCountLocked(child.AgentID, child.TaskID) >= r.cap {
		return errTaskCap{cap: r.cap}
	}
	r.byID[child.TaskID] = append(r.byID[child.TaskID], child)
	r.byAgent[child.AgentID] = append(r.byAgent[child.AgentID], child)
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
// run, and clears idle wake timers so no new host work starts during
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

// Lookup returns the running child for the task id, or nil when no run
// is running. Only immutable fields may be read off the result without
// the registry lock.
func (r *taskRegistry) Lookup(taskID string) *liveChild {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.byID[taskID] {
		if c.Result == nil {
			return c
		}
	}
	return nil
}

// Running returns the agent's running runs in registry order.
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

// LiveTasks lists the agent's running runs and its outcomes not yet
// delivered: running runs first, then every outcome-ready entry. A task
// with a new running run keeps its earlier undelivered outcome listed
// too. Liveness is read from here only, never from the database.
func (r *taskRegistry) LiveTasks(agentID string) []backend.LiveTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]backend.LiveTask, 0, len(r.byAgent[agentID]))
	for _, c := range r.byAgent[agentID] {
		if c.Result == nil {
			out = append(out, backend.LiveTask{
				TaskID: c.TaskID, Subagent: c.SubagentName, SubagentID: c.SubagentID, Running: true,
			})
		}
	}
	for _, c := range r.byAgent[agentID] {
		if c.Result != nil {
			out = append(out, backend.LiveTask{
				TaskID: c.TaskID, Subagent: c.SubagentName, SubagentID: c.SubagentID, Running: false,
			})
		}
	}
	return out
}

// TaskState answers one task's liveness: a running run and an outcome
// not yet delivered.
func (r *taskRegistry) TaskState(taskID string) (running, reportPending bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.byID[taskID] {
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
// budget has to see those updates too.
func (r *taskRegistry) PendingReportTokens(agentID string) int {
	r.mu.Lock()
	msgs := make([]*schema.AgenticMessage, 0, len(r.inbox[agentID]))
	for _, e := range r.inbox[agentID] {
		if e.notice != nil {
			msgs = append(msgs, backend.HostNoticeMessage(*e.notice))
		} else {
			msgs = append(msgs, e.update.Message())
		}
	}
	r.mu.Unlock()
	total := 0
	for _, msg := range msgs {
		total += estimateWireTokens("", nil, []*schema.AgenticMessage{msg})
	}
	return total
}

// startedQueuedLocked reports whether the run's started update is
// still queued ahead of its finished update. The caller holds r.mu.
func (r *taskRegistry) startedQueuedLocked(agentID, taskID string, runID int64) bool {
	match := func(entries []inboxEntry) bool {
		for _, e := range entries {
			if e.update.Event == backend.TaskEventStarted && e.update.TaskID == taskID && e.runID == runID {
				return true
			}
		}
		return false
	}
	if match(r.inbox[agentID]) {
		return true
	}
	for _, entries := range r.hostItems {
		if match(entries) {
			return true
		}
	}
	return false
}

// taskUpdateEntry builds the queued entry a lifecycle update becomes:
// a finished update carries its child as the hand-over target.
func taskUpdateEntry(u backend.TaskUpdate, child *liveChild, wakeIfIdle bool) inboxEntry {
	entry := inboxEntry{update: u, runID: child.RunID, wake: wakeIfIdle}
	if u.Event == backend.TaskEventFinished {
		entry.child = child
	}
	return entry
}

// finishedUpdateStatus is the status a waiter receives when it cannot
// claim a finished outcome: the recorded result, else the update's own
// finished payload.
func finishedUpdateStatus(u backend.TaskUpdate, child *liveChild) string {
	if child != nil && child.Result != nil {
		return child.Result.Status
	}
	if payload, ok := u.Payload.(backend.TaskFinishedPayload); ok {
		return payload.Status
	}
	return ""
}

// emitTaskUpdateLocked is the one lock-held emission path for runner
// lifecycle updates. A finished update first claims an active waiter
// unless its same-run started update is still queued or an earlier
// waiter already claimed it; an unclaimed update joins the agent's
// inbox. The caller holds r.mu.
func (r *taskRegistry) emitTaskUpdateLocked(u backend.TaskUpdate, child *liveChild, wakeIfIdle bool) {
	if child == nil {
		return
	}
	entry := taskUpdateEntry(u, child, wakeIfIdle)
	if u.Event == backend.TaskEventFinished {
		startedQueued := r.startedQueuedLocked(child.AgentID, child.TaskID, child.RunID)
		claimed := false
		for _, w := range r.waiters {
			if w.agentID != child.AgentID || !w.claim(child.TaskID) {
				continue
			}
			if !startedQueued && !claimed {
				claimed = true
				w.results <- waitOutcome{update: u, claimed: true}
				slot := r.awaitedLocked(w.invocationID, w.agentID)
				slot.entries = append(slot.entries, entry)
				continue
			}
			w.results <- waitOutcome{status: backend.TaskStatus{
				TaskID: child.TaskID, Status: finishedUpdateStatus(u, child),
			}}
		}
		if claimed {
			return
		}
	}
	r.inbox[child.AgentID] = append(r.inbox[child.AgentID], entry)
	r.ensureWakeLocked(child.AgentID)
}

// emitTaskUpdate is the one entry point for runner lifecycle updates:
// it queues the update for the parent's next model call (in order, and
// wakeIfIdle decides whether a queued update may start an idle parent
// run) or hands a finished outcome to a waiter, then signals the task's
// live state to the pill.
func (r *taskRegistry) emitTaskUpdate(u backend.TaskUpdate, child *liveChild, wakeIfIdle bool) {
	if child == nil {
		return
	}
	r.mu.Lock()
	r.emitTaskUpdateLocked(u, child, wakeIfIdle)
	r.mu.Unlock()
	r.signalTaskState(child)
}

// signalTaskState tells the pill whether the task has any live run: a
// run is live while an entry has no result yet. When a live follow-up
// run exists it is the snapshot the pill receives, so an older run's
// settlement never shows the ended view over the live one.
func (r *taskRegistry) signalTaskState(child *liveChild) {
	r.mu.Lock()
	var live *liveChild
	for _, c := range r.byID[child.TaskID] {
		if c.Result == nil {
			live = c
			break
		}
	}
	r.mu.Unlock()
	if live != nil {
		r.signal(live.AgentID, true, viewOf(live))
		return
	}
	r.signal(child.AgentID, false, viewOf(child))
}

// ReportReady records a run's outcome and routes it. Under the lock the
// child is marked ready and its Done closed; a waiter that claims the
// task takes the finished update on its channel and in its hand-over
// slot; any other waiter naming the same task is told the status
// without the outcome; an unclaimed outcome joins the agent's inbox as
// a finished update with wakeIfIdle true. A stop that reached the run
// under this lock is not overridden: nothing is announced and false is
// returned, so the caller settles it stopped.
func (r *taskRegistry) ReportReady(child *liveChild, result backend.SubagentTaskResult) bool {
	res := result
	update := backend.FinishedUpdate(res)
	r.mu.Lock()
	if child.stopReason != "" {
		r.mu.Unlock()
		return false
	}
	child.Result = &res
	close(child.Done)
	r.emitTaskUpdateLocked(update, child, true)
	r.mu.Unlock()
	r.signalTaskState(child)
	return true
}

// Settled removes a run that ended without an outcome — a stop, or an
// end write that could not land — closes its Done channel so a waiter
// on the stop returns, and releases any wait watching the task with a
// status-only answer. A user stop (ReasonStoppedByUser) queues a
// stopped update with wakeIfIdle false; every other stop only signals
// the task ended. No hand-over follows: there is nothing to mark.
func (r *taskRegistry) Settled(child *liveChild, status string) {
	r.mu.Lock()
	r.removeChildLocked(child)
	close(child.Done)
	for _, w := range r.waiters {
		if w.agentID == child.AgentID && w.claim(child.TaskID) {
			w.results <- waitOutcome{status: backend.TaskStatus{TaskID: child.TaskID, Status: status}}
		}
	}
	stoppedByUser := child.stopReason == backend.ReasonStoppedByUser
	r.mu.Unlock()
	if stoppedByUser {
		r.emitTaskUpdate(backend.StoppedUpdate(child.TaskID, backend.ReasonStoppedByUser), child, false)
		return
	}
	r.signalTaskState(child)
}

// Delivered removes the outcome-ready entry a hand-over committed: the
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
// retry bound: a prep that fails restores updates and must keep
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
// arms the idle wake when wake-eligible updates remain.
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
		if len(a.entries) > 0 {
			r.inbox[agentID] = append(a.entries, r.inbox[agentID]...)
		}
	}
	r.ensureWakeLocked(agentID)
	r.mu.Unlock()
}

// TakeInbox drains the agent's queued updates for the active run's next
// model call and stops the idle wake.
func (r *taskRegistry) TakeInbox(agentID string) []inboxEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries := r.inbox[agentID]
	delete(r.inbox, agentID)
	delete(r.wakeAttempts, agentID)
	if t := r.timers[agentID]; t != nil {
		t.Stop()
		delete(r.timers, agentID)
	}
	return entries
}

// RestoreInbox returns entries to the front of the agent's inbox when
// the write or run that carried them failed. Each restore counts as a
// failed idle delivery attempt, bounding the wake's retries.
func (r *taskRegistry) RestoreInbox(agentID string, entries []inboxEntry) {
	if len(entries) == 0 {
		return
	}
	r.mu.Lock()
	r.inbox[agentID] = append(entries, r.inbox[agentID]...)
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
	r.inbox[agentID] = append(r.inbox[agentID], inboxEntry{notice: &notice, wake: true})
	r.ensureWakeLocked(agentID)
	r.mu.Unlock()
}

// TakeHostItem hands the run the entries its host item carries.
func (r *taskRegistry) TakeHostItem(itemID string) []inboxEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries := r.hostItems[itemID]
	delete(r.hostItems, itemID)
	return entries
}

// HasQueuedUpdates reports whether any queued update or notice for the
// task is still undelivered to the parent: a new run's started must
// follow those updates in the parent's inbox rather than arrive first
// as the tool result.
func (r *taskRegistry) HasQueuedUpdates(agentID, taskID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	match := func(entries []inboxEntry) bool {
		for _, e := range entries {
			if e.update.TaskID == taskID || (e.notice != nil && e.notice.TaskID == taskID) {
				return true
			}
		}
		return false
	}
	if match(r.inbox[agentID]) {
		return true
	}
	for _, a := range r.awaited {
		if a.agentID == agentID && match(a.entries) {
			return true
		}
	}
	for _, entries := range r.hostItems {
		if match(entries) {
			return true
		}
	}
	return false
}

// DropStopNotices removes queued stopped updates from the agent's
// inbox: a queued UI stop follows the parent conversation through
// compaction, not into an explicit new thread.
func (r *taskRegistry) DropStopNotices(agentID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries := r.inbox[agentID]
	if len(entries) == 0 {
		return
	}
	kept := entries[:0]
	for _, e := range entries {
		if e.update.Event == backend.TaskEventStopped {
			continue
		}
		kept = append(kept, e)
	}
	if len(kept) == 0 {
		delete(r.inbox, agentID)
	} else {
		r.inbox[agentID] = kept
	}
}

// Stop cancels the agent's running run for the task with the given
// reason. An outcome-ready or unknown task is not stopped: false. A
// second stop never overwrites the reason a stop already recorded.
func (r *taskRegistry) Stop(agentID, taskID, reason string) bool {
	r.mu.Lock()
	var cancel context.CancelFunc
	recorded := false
	for _, c := range r.byID[taskID] {
		if c.AgentID == agentID && c.Result == nil {
			if c.stopReason == "" {
				c.stopReason = reason
				recorded = true
				cancel = c.cancel
			}
			break
		}
	}
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return recorded
}

// StopReason returns the recorded stop reason of a child run, when a
// stop reached it: settlement reads it under the registry lock instead
// of touching the field.
func (r *taskRegistry) StopReason(child *liveChild) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return child.stopReason, child.stopReason != ""
}

// ReadyResult returns the recorded outcome of a run that has ended and
// is waiting for delivery (the oldest when more than one is ready): a
// task that cannot be stopped because its outcome is already announced.
func (r *taskRegistry) ReadyResult(taskID string) (backend.SubagentTaskResult, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.byID[taskID] {
		if c.Result != nil {
			return *c.Result, true
		}
	}
	return backend.SubagentTaskResult{}, false
}

// BeginWait registers one wait call over the named running tasks: each
// task reporting or settling while watched lands on the waiter's
// channel, and a reporting task joins this invocation's hand-over slot.
// Waiters and slots are keyed by invocation id, so two wait calls in
// one model turn never displace each other.
func (r *taskRegistry) BeginWait(agentID, invocationID string, watchIDs []string) *taskWaiter {
	w := &taskWaiter{
		invocationID: invocationID,
		results:      make(chan waitOutcome, len(watchIDs)),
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

// TakeReport claims the oldest pending outcome for the task — the
// lowest run id across the agent's inbox and every queued host item —
// and moves it into this wait invocation's hand-over slot. While any
// queued entry is still the run's own started update, the outcome is
// left in place: a wait result must not overtake it in the parent's
// next request.
func (r *taskRegistry) TakeReport(agentID, invocationID, taskID string) (*liveChild, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	type location struct {
		hostItem string
		index    int
		entry    inboxEntry
	}
	var pick *location
	find := func(hostItem string, entries []inboxEntry) {
		for i, e := range entries {
			if e.child == nil || e.update.Event != backend.TaskEventFinished || e.update.TaskID != taskID {
				continue
			}
			if pick == nil || e.runID < pick.entry.runID {
				pick = &location{hostItem: hostItem, index: i, entry: e}
			}
		}
	}
	find("", r.inbox[agentID])
	for itemID, entries := range r.hostItems {
		find(itemID, entries)
	}
	if pick == nil {
		return nil, false
	}
	if r.startedQueuedLocked(agentID, taskID, pick.entry.runID) {
		return nil, false
	}
	if pick.hostItem == "" {
		entries := r.inbox[agentID]
		rest := append(entries[:pick.index], entries[pick.index+1:]...)
		if len(rest) == 0 {
			delete(r.inbox, agentID)
		} else {
			r.inbox[agentID] = rest
		}
	} else {
		entries := r.hostItems[pick.hostItem]
		rest := append(entries[:pick.index], entries[pick.index+1:]...)
		if len(rest) == 0 {
			delete(r.hostItems, pick.hostItem)
		} else {
			r.hostItems[pick.hostItem] = rest
		}
	}
	slot := r.awaitedLocked(invocationID, agentID)
	pick.entry.wake = true
	slot.entries = append(slot.entries, pick.entry)
	return pick.entry.child, true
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
// removed and the invocation's collected outcomes go back to the inbox.
func (r *taskRegistry) AbandonWait(agentID, invocationID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.waiters, invocationID)
	if a := r.awaited[invocationID]; a != nil {
		delete(r.awaited, invocationID)
		if len(a.entries) > 0 {
			r.inbox[agentID] = append(a.entries, r.inbox[agentID]...)
		}
	}
}

// AwaitedTasks names the finished runs a wait invocation collected for
// its outcome write. The recorder reads them before committing the tool
// result so the wait row and the runs' end states land together.
func (r *taskRegistry) AwaitedTasks(invocationID string) []backend.SubagentTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.awaited[invocationID]
	if a == nil {
		return nil
	}
	out := make([]backend.SubagentTask, 0, len(a.entries))
	for _, e := range a.entries {
		if e.child != nil {
			out = append(out, backend.SubagentTask{TaskID: e.child.TaskID, RunID: e.child.RunID})
		}
	}
	return out
}

// OutcomeCommitted is the wait call's completion hook: the outcome
// transaction already handed over the awaited runs, so it only marks
// the outcomes delivered and releases the slot.
func (r *taskRegistry) OutcomeCommitted(_, invocationID string) {
	r.mu.Lock()
	a := r.awaited[invocationID]
	if a == nil {
		r.mu.Unlock()
		return
	}
	delete(r.awaited, invocationID)
	var children []*liveChild
	for _, e := range a.entries {
		if e.child != nil {
			children = append(children, e.child)
		}
	}
	r.mu.Unlock()
	for _, c := range children {
		r.Delivered(c)
	}
}

// DeliverBoot submits the pending outcomes of one parent agent as one
// host item, with no idle window: they were saved before the restart
// and the parent is not running. Entries are finished updates with
// wake true; nothing is signalled to the pill.
func (r *taskRegistry) DeliverBoot(agentID string, results []backend.SubagentTaskResult) error {
	if len(results) == 0 {
		return nil
	}
	children := make([]*liveChild, 0, len(results))
	entries := make([]inboxEntry, 0, len(results))
	for i := range results {
		res := results[i]
		done := make(chan struct{})
		close(done)
		child := &liveChild{
			AgentID: agentID, TaskID: res.TaskID, RunID: res.RunID,
			SubagentID: res.SubagentID, SubagentName: res.Subagent, Result: &res, Done: done,
		}
		children = append(children, child)
		entries = append(entries, taskUpdateEntry(backend.FinishedUpdate(res), child, true))
	}
	itemID := uuid.NewString()
	label := hostItemLabel(entries)
	r.mu.Lock()
	r.hostItems[itemID] = entries
	for _, c := range children {
		r.byID[c.TaskID] = append(r.byID[c.TaskID], c)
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

// forgetHostItem drops a host item's entries after a failed submit.
func (r *taskRegistry) forgetHostItem(itemID string, children []*liveChild) {
	r.mu.Lock()
	delete(r.hostItems, itemID)
	for _, c := range children {
		r.removeChildLocked(c)
	}
	r.mu.Unlock()
}

// hostItemLabel is the accepted content of a host item: the names of
// the subagents whose finished outcomes or notices it carries.
func hostItemLabel(entries []inboxEntry) string {
	var reportNames, noticeNames []string
	for _, e := range entries {
		if e.notice != nil {
			noticeNames = append(noticeNames, e.notice.Subagent)
			continue
		}
		if e.update.Event == backend.TaskEventFinished && e.child != nil {
			reportNames = append(reportNames, e.child.SubagentName)
		}
	}
	switch {
	case len(reportNames) == 0 && len(noticeNames) == 0:
		return "subagent task updates"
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
// preserving entries already taken for the same wait.
func (r *taskRegistry) awaitedLocked(invocationID, agentID string) *awaitedHandOver {
	a := r.awaited[invocationID]
	if a == nil {
		a = &awaitedHandOver{agentID: agentID}
		r.awaited[invocationID] = a
	}
	return a
}

// hasWakeEntry reports whether any queued entry may start an idle
// parent run: a queued started or stopped update alone never wakes.
func hasWakeEntry(entries []inboxEntry) bool {
	for _, e := range entries {
		if e.wake {
			return true
		}
	}
	return false
}

// ensureWakeLocked arms the idle window when wake-eligible entries wait
// in the inbox, no run is active, no timer is already armed, and the
// window has not failed maxWakeAttempts times in a row: a persistently
// failing delivery stops hammering and leaves the entries for the next
// run's before-model hook (or a restart).
func (r *taskRegistry) ensureWakeLocked(agentID string) {
	if r.draining || r.active[agentID] != "" || !hasWakeEntry(r.inbox[agentID]) ||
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
// item. A run that started meanwhile leaves the entries for its hook;
// a failed submit returns them to the inbox and re-arms the window
// while attempts remain.
func (r *taskRegistry) wakeFired(agentID string) {
	r.mu.Lock()
	delete(r.timers, agentID)
	if r.draining || r.active[agentID] != "" || !hasWakeEntry(r.inbox[agentID]) {
		r.mu.Unlock()
		return
	}
	entries := r.inbox[agentID]
	delete(r.inbox, agentID)
	itemID := uuid.NewString()
	r.hostItems[itemID] = entries
	label := hostItemLabel(entries)
	submit := r.hooks.Submit
	r.mu.Unlock()
	if submit == nil {
		r.restoreAfterFailedWake(agentID, itemID, entries)
		return
	}
	if err := submit(agentID, itemID, label); err != nil {
		r.logger.Warn().Err(err).Str("agent_id", agentID).Msg("submit subagent inbox host item")
		r.restoreAfterFailedWake(agentID, itemID, entries)
		return
	}
}

func (r *taskRegistry) restoreAfterFailedWake(agentID, itemID string, entries []inboxEntry) {
	r.mu.Lock()
	delete(r.hostItems, itemID)
	if len(entries) > 0 {
		r.inbox[agentID] = append(entries, r.inbox[agentID]...)
	}
	if !r.draining {
		r.wakeAttempts[agentID]++
		r.ensureWakeLocked(agentID)
	}
	r.mu.Unlock()
}

// removeChildLocked drops one live entry from the liveness indexes.
func (r *taskRegistry) removeChildLocked(child *liveChild) {
	if entries := r.byID[child.TaskID]; entries != nil {
		filtered := entries[:0]
		for _, c := range entries {
			if c != child {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) == 0 {
			delete(r.byID, child.TaskID)
		} else {
			r.byID[child.TaskID] = filtered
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

// removeFromInboxLocked drops one entry from the agent's inbox.
func (r *taskRegistry) removeFromInboxLocked(child *liveChild) {
	entries := r.inbox[child.AgentID]
	if entries == nil {
		return
	}
	filtered := entries[:0]
	for _, e := range entries {
		if e.child != child {
			filtered = append(filtered, e)
		}
	}
	if len(filtered) == 0 {
		delete(r.inbox, child.AgentID)
	} else {
		r.inbox[child.AgentID] = filtered
	}
}
