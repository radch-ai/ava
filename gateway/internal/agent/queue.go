package agent

// The authoritative per-agent queue: one pending list holding every
// admitted entry until its start is saved, entry pauses, the lane hold,
// and the active run. Manager-owned, so the queue and its subscriptions
// outlive the disposable runtime worker.

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/wsconn"
	"github.com/radch-ai/ava/gateway/wstypes"
)

// queueCapacity bounds an agent's waiting work: queued and paused
// entries count; the preparing entry does not.
const queueCapacity = 20

// Internal entry statuses. Only queued and paused are ever projected;
// preparing is omitted from the queue list while its run is active.
const (
	statusQueued    = "queued"
	statusPaused    = "paused"
	statusPreparing = "preparing"
)

// Pause reasons are display text only, never state.
const (
	pauseReasonModelFailed = "model failed"
	pauseReasonEditing     = "editing"
)

// Queue admission and control rejections; user-facing text rides
// queue_result, so no queue state changes on rejection.
var (
	errQueueDraining = errors.New("shutting down; try again once the service restarts")
	errQueueFull     = errors.New("queue is full; wait for pending work to finish")
	errQueueHalted   = errors.New("queue is halted until the service restarts")
	errDuplicateItem = errors.New("item id is already in use")
	errItemNotFound  = errors.New("item is not in this queue")
	errItemNotQueued = errors.New("item is not queued")
	errItemNotPaused = errors.New("item is not paused")
	errItemPreparing = errors.New("item is preparing to run")
)

// queuedItem is one admitted prompt or command. Content, kind, and
// model are replaced only by edit_update while the entry is paused;
// status is queued, paused, or preparing; pauseReason is display text
// for a paused entry.
type queuedItem struct {
	id          string
	content     string
	kind        string
	model       *apitypes.ModelEntry
	status      string
	pauseReason string
	// seq is when the entry was last queued — its admission or its
	// edit_update — used to bound a failure stamp to work already queued
	// when the failure was recorded.
	seq uint64
}

// runClaim is an item moving to execution, with the context the run
// runs on. The persisted user row's identity is assigned by the backend
// when the run starts, so the claim carries none.
type runClaim struct {
	item *queuedItem
	ctx  context.Context
}

// agentState is one agent's queue plus its subscribers. Lock order:
// pubMu before snapMu before mu, and none held across a network write
// except pubMu's own publication calls — mu guards data only; pubMu
// serializes durable-mutate-then-publish so subscribers see queue
// snapshots and lifecycle frames in commit order; snapMu cuts the
// streaming answer (prefix extension, sequence, chunk frame) so the cut
// never queues behind a journal write.
type agentState struct {
	agentID string

	pubMu  sync.Mutex
	snapMu sync.Mutex
	mu     sync.Mutex

	pending []*queuedItem
	// admissionSeq orders queued-work transitions; failureCutoff is the
	// last sequence covered by the active failure's pause stamp.
	admissionSeq  uint64
	failureCutoff uint64

	active *queuedItem
	// userMsgID names the started active item's persisted user row,
	// assigned by the backend's durable start. Empty until it commits,
	// and for commands that never own a row.
	userMsgID string
	// held is the lane-level stop hold: Stop sets it when waiting work
	// remains, and an accepted prompt, send-now, or edit_update clears
	// it.
	held bool
	// halted stops all dispatch after a run whose terminal outcome
	// could not be recorded; only service recovery — which settles the
	// stuck item before the next process serves the lane — clears it.
	halted bool
	cancel context.CancelFunc // cancels the active item's run ctx

	// rootCtx parents every run's context; the manager's root, set
	// once when the state is created.
	rootCtx context.Context

	conns *wsconn.Broadcaster

	// publish emits one queue snapshot; injectable for tests.
	publish func(wstypes.QueueStateEvent)

	// ensureWorker starts the runtime worker when work can run; set
	// by the manager, nil in unit tests.
	ensureWorker func()

	// draining gates admission and claims for good once shutdown starts.
	draining atomic.Bool

	// runWG counts claimed runs still settling; the manager's Drain
	// waits on it instead of polling the lane flags.
	runWG *sync.WaitGroup

	// workerMu guards the disposable runtime worker handle; the
	// queue itself never depends on it.
	workerMu sync.Mutex
	worker   *UserAgent
}

func newAgentState(agentID string, rootCtx context.Context, runWG *sync.WaitGroup, logger zerolog.Logger) *agentState {
	s := &agentState{
		agentID: agentID,
		rootCtx: rootCtx,
		conns:   wsconn.NewBroadcaster(logger),
		runWG:   runWG,
	}
	s.publish = func(ev wstypes.QueueStateEvent) {
		_ = s.conns.WriteJSON(context.Background(), wstypes.Event{
			Type:    wstypes.EventTypeQueueState,
			AgentID: s.agentID,
			Data:    ev,
		})
	}
	return s
}

// drainingNow reports whether shutdown has gated the queue.
func (s *agentState) drainingNow() bool { return s.draining.Load() }

// gateDrain flips the drain gate immediately so new claims and
// admissions reject without waiting on an in-flight publication.
func (s *agentState) gateDrain() { s.draining.Store(true) }

// beginDrain closes the drain gate under the publication boundary so
// an admission already inside that boundary finishes before drain
// proceeds, and every later admission observes the gate.
func (s *agentState) beginDrain() {
	s.pubMu.Lock()
	s.draining.Store(true)
	s.pubMu.Unlock()
}

// admit records one submission and queues it. The early drain check
// rejects at once; the halt, capacity, and duplicate checks run under
// the publication boundary, and drain is rechecked there before durable
// acceptance so no admission can pass a concurrent drain. The durable
// acceptance commits before the item exists in the runtime queue: a
// rejected admission writes nothing, and an accepted one is never
// acknowledged before it is durable. An accepted prompt admission
// clears the stop hold (validation already passed); a host item — a
// subagent report — runs under the hold and leaves it set, so a report
// never resumes the prompts the user's Stop held.
func (s *agentState) admit(itemID, content string, model *apitypes.ModelEntry, kind string, accept func(context.Context) (*backend.JournalBatch, error)) (*queuedItem, error) {
	if s.drainingNow() {
		return nil, errQueueDraining
	}

	s.pubMu.Lock()
	if s.drainingNow() {
		s.pubMu.Unlock()
		return nil, errQueueDraining
	}

	s.mu.Lock()
	if s.halted {
		s.mu.Unlock()
		s.pubMu.Unlock()
		return nil, errQueueHalted
	}
	waiting := 0
	for _, it := range s.pending {
		if it.id == itemID {
			s.mu.Unlock()
			s.pubMu.Unlock()
			return nil, errDuplicateItem
		}
		if it.status != statusPreparing {
			waiting++
		}
	}
	if waiting >= queueCapacity {
		s.mu.Unlock()
		s.pubMu.Unlock()
		return nil, errQueueFull
	}
	s.mu.Unlock()

	batch, err := accept(s.rootCtx)
	if err != nil {
		s.pubMu.Unlock()
		return nil, err
	}
	if batch != nil {
		// The committed acceptance is published before the runtime
		// queue names the item: a live client's cursor stays
		// contiguous with replay, never skipping the positions the
		// accepted event committed.
		s.publishLifecycleLocked(batch)
	}

	s.mu.Lock()
	s.admissionSeq++
	item := &queuedItem{
		id:      itemID,
		content: content,
		kind:    kind,
		model:   model,
		status:  statusQueued,
		seq:     s.admissionSeq,
	}
	s.pending = append(s.pending, item)
	if kind != wstypes.QueueItemKindHost {
		s.held = false
	}
	snapshot := s.snapshotLocked()
	s.mu.Unlock()

	s.publish(snapshot)
	s.pubMu.Unlock()

	if s.ensureWorker != nil {
		s.ensureWorker()
	}
	return item, nil
}

// publishLifecycleLocked enqueues one committed journal batch as a
// lifecycle frame. Caller holds pubMu: the frame's cursor order and the
// queue snapshots around it share one serialization, so a subscriber
// applies durable facts in commit order. Publication is best-effort —
// a device that misses frames resynchronizes from the journal, which
// is why nothing here can fail a run.
func (s *agentState) publishLifecycleLocked(batch *backend.JournalBatch) {
	if batch == nil || len(batch.Events) == 0 {
		return
	}
	events := make([]json.RawMessage, 0, len(batch.Events))
	for _, ev := range batch.Events {
		raw, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		events = append(events, raw)
	}
	if len(events) == 0 {
		return
	}
	_ = s.conns.WriteJSON(context.Background(), wstypes.Event{
		Type:    wstypes.EventTypeLifecycle,
		AgentID: s.agentID,
		Data:    wstypes.LifecycleBatchEvent{Cursor: batch.Cursor, Events: events},
	})
}

// commitAndPublish runs one durable mutation inside the publication
// boundary so enqueue order can never diverge from commit order: the
// journal write and the lifecycle frame carrying it share one pubMu
// section. The mutation itself is the caller's — its guard queries and
// error classification stay where they run. It returns the committed
// batch so settlement can read the item_finished thread identity.
func (s *agentState) commitAndPublish(mutate func() (*backend.JournalBatch, error)) (*backend.JournalBatch, error) {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()
	batch, err := mutate()
	if err != nil {
		return nil, err
	}
	s.publishLifecycleLocked(batch)
	return batch, nil
}

// startItem is the save point for an active entry: the committed
// start's user row identity lands on the active run and the entry
// leaves the pending list. No queue snapshot is published here — the
// claim already hid the preparing entry and the lifecycle batch carries
// the durable started fact.
func (s *agentState) startItem(mutate func() (*backend.ItemStart, *backend.JournalBatch, error)) error {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()
	start, batch, err := mutate()
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.active != nil {
		itemID := s.active.id
		for i, it := range s.pending {
			if it.id == itemID {
				s.pending = append(s.pending[:i], s.pending[i+1:]...)
				break
			}
		}
	}
	s.userMsgID = start.UserMessageID
	s.mu.Unlock()
	s.publishLifecycleLocked(batch)
	return nil
}

// dropActive removes the active entry from the waiting list without a
// durable start: an accepted item settled before execution (a host item
// with nothing to deliver) is no longer waiting.
func (s *agentState) dropActive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		return
	}
	itemID := s.active.id
	for i, it := range s.pending {
		if it.id == itemID {
			s.pending = append(s.pending[:i], s.pending[i+1:]...)
			break
		}
	}
}

// claim takes the first queued entry to execute. It becomes preparing
// in memory (the item stays accepted in the journal), is omitted from
// the snapshot, and runs with a fresh context so an interrupt can land
// before streaming starts. onClaim, when present, runs under pubMu
// after the state transition and before the snapshot publishes so a
// worker's working transition is visible to HandOff atomically with
// the claim. Returns nil when nothing may run now.
func (s *agentState) claim() *runClaim {
	return s.claimWith(nil)
}

func (s *agentState) claimWith(onClaim func()) *runClaim {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()

	s.mu.Lock()
	if !s.runnableLocked() {
		s.mu.Unlock()
		return nil
	}
	var item *queuedItem
	for _, it := range s.pending {
		if it.status != statusQueued {
			continue
		}
		// A stop hold gates prompts only: a host item (a subagent
		// report) still runs under it.
		if s.held && it.kind != wstypes.QueueItemKindHost {
			continue
		}
		item = it
		break
	}
	if item == nil {
		s.mu.Unlock()
		return nil
	}
	item.status = statusPreparing
	item.pauseReason = ""
	claim := s.activateLocked(item)
	s.runWG.Add(1)
	snapshot := s.snapshotLocked()
	s.mu.Unlock()

	if onClaim != nil {
		onClaim()
	}
	s.publish(snapshot)
	return claim
}

// activateLocked installs the item as active with a fresh run
// context; caller holds mu.
func (s *agentState) activateLocked(item *queuedItem) *runClaim {
	ctx, cancel := context.WithCancel(s.rootCtx)
	s.active = item
	s.cancel = cancel
	// The backend assigns the user row when the item starts; commands
	// never own one.
	s.userMsgID = ""
	return &runClaim{item: item, ctx: ctx}
}

// pendingByIDLocked finds one entry in the pending list; caller holds mu.
func (s *agentState) pendingByIDLocked(itemID string) *queuedItem {
	for _, it := range s.pending {
		if it.id == itemID {
			return it
		}
	}
	return nil
}

// markPausedLocked pauses one entry with a display reason; an
// already-paused entry is unchanged. Caller holds mu.
func (s *agentState) markPausedLocked(it *queuedItem, reason string) {
	if it == nil || it.status == statusPaused {
		return
	}
	it.status = statusPaused
	it.pauseReason = reason
}

// markFailureBoundaryLocked records the admitted-work cutoff for the
// active run's failure stamp. Caller holds pubMu so an admission cannot
// cross between the failure evidence and this boundary.
func (s *agentState) markFailureBoundaryLocked() {
	s.mu.Lock()
	s.failureCutoff = s.admissionSeq
	s.mu.Unlock()
}

// markFailureBoundary records the failure stamp cutoff for a pre-start
// failure that publishes no journal mutation boundary.
func (s *agentState) markFailureBoundary() {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()
	s.markFailureBoundaryLocked()
}

// finish records the active run's end and reports whether another
// entry may run now. A terminal outcome nobody recorded halts the lane
// for good. A message failure pauses the failing entry if it is still
// in the list and every queued entry sharing its model that was admitted
// before the failure boundary; other outcomes mark a still-pending
// interrupted entry queued again. The run's context is cancelled here.
func (s *agentState) finish(outcome runOutcome) bool {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()

	s.mu.Lock()
	active := s.active
	cancel := s.cancel
	cutoff := s.failureCutoff
	if cutoff == 0 {
		// A failure without a recorded boundary stamps all currently listed
		// work.
		cutoff = s.admissionSeq
	}
	s.failureCutoff = 0
	s.active = nil
	s.cancel = nil
	s.userMsgID = ""
	switch outcome {
	case outcomeTerminalUnrecorded:
		s.halted = true
	case outcomeMessageFailed:
		if active != nil {
			if it := s.pendingByIDLocked(active.id); it != nil {
				s.markPausedLocked(it, pauseReasonModelFailed)
			}
			for _, it := range s.pending {
				if it.id == active.id {
					continue
				}
				if it.status == statusQueued && it.seq <= cutoff && sameModelEntry(it.model, active.model) {
					s.markPausedLocked(it, pauseReasonModelFailed)
				}
			}
		}
	default:
		if active != nil {
			if it := s.pendingByIDLocked(active.id); it != nil {
				it.status = statusQueued
				it.pauseReason = ""
			}
		}
	}
	canRun := s.runnableLocked()
	snapshot := s.snapshotLocked()
	s.mu.Unlock()

	s.publish(snapshot)
	if cancel != nil {
		defer cancel()
	}
	s.runWG.Done()
	return canRun
}

// sendNow moves one queued entry to the front of the list, clears the
// stop hold, interrupts the active run, and wakes the worker. It is
// rejected for unknown, paused, preparing, draining, or halted lanes
// without changing state. Validation and the move happen under the
// state lock, and the active run is cancelled before waiting on pubMu:
// a durable mutation holding pubMu may be waiting on that run's context,
// so the interrupt must never queue behind the boundary it must release.
// The snapshot is captured fresh under the publication boundary, so a
// claim that slips in while this call waits still publishes the truth.
func (s *agentState) sendNow(itemID string) error {
	if s.drainingNow() {
		return errQueueDraining
	}

	s.mu.Lock()
	if s.drainingNow() {
		s.mu.Unlock()
		return errQueueDraining
	}
	if s.halted {
		s.mu.Unlock()
		return errQueueHalted
	}
	idx := -1
	for i, it := range s.pending {
		if it.id == itemID {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		return errItemNotFound
	}
	item := s.pending[idx]
	if item.status != statusQueued {
		s.mu.Unlock()
		return errItemNotQueued
	}
	s.pending = append(s.pending[:idx], s.pending[idx+1:]...)
	s.pending = append([]*queuedItem{item}, s.pending...)
	s.held = false
	cancel := s.cancel
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	s.pubMu.Lock()
	defer s.pubMu.Unlock()
	if s.drainingNow() {
		// Drain won after the early checks: skip publishing and waking
		// behind its back; the lane is closing.
		return nil
	}
	s.mu.Lock()
	snapshot := s.snapshotLocked()
	s.mu.Unlock()
	s.publish(snapshot)
	if s.ensureWorker != nil && !s.drainingNow() {
		// Wake under the publication boundary so a concurrent Drain
		// cannot return before the worker is spawned.
		s.ensureWorker()
	}
	return nil
}

// editBegin pauses a queued or paused entry for editing; a preparing
// entry is refused. Setting editing on an already-paused entry changes
// nothing (the failure reason stays). The stop hold is untouched.
func (s *agentState) editBegin(itemID string) error {
	if s.drainingNow() {
		return errQueueDraining
	}

	s.pubMu.Lock()
	defer s.pubMu.Unlock()
	s.mu.Lock()
	if s.drainingNow() {
		s.mu.Unlock()
		return errQueueDraining
	}
	if s.halted {
		s.mu.Unlock()
		return errQueueHalted
	}
	item := s.pendingByIDLocked(itemID)
	if item == nil {
		s.mu.Unlock()
		return errItemNotFound
	}
	if item.status == statusPreparing {
		s.mu.Unlock()
		return errItemPreparing
	}
	if item.status != statusPaused {
		item.status = statusPaused
		item.pauseReason = pauseReasonEditing
	}
	snapshot := s.snapshotLocked()
	s.mu.Unlock()

	s.publish(snapshot)
	return nil
}

// editUpdate replaces a paused entry's durable and runtime content,
// kind, and model, then marks it queued and clears the stop hold.
// The durable update commits before the runtime fields change; a
// failed update leaves the entry paused and the hold unchanged.
func (s *agentState) editUpdate(itemID, content, kind string, model *apitypes.ModelEntry, update func(context.Context) error) error {
	if s.drainingNow() {
		return errQueueDraining
	}

	s.pubMu.Lock()
	wake := false
	defer func() {
		s.pubMu.Unlock()
		if wake && s.ensureWorker != nil {
			s.ensureWorker()
		}
	}()

	s.mu.Lock()
	if s.drainingNow() {
		s.mu.Unlock()
		return errQueueDraining
	}
	if s.halted {
		s.mu.Unlock()
		return errQueueHalted
	}
	item := s.pendingByIDLocked(itemID)
	if item == nil {
		s.mu.Unlock()
		return errItemNotFound
	}
	if item.status != statusPaused {
		s.mu.Unlock()
		return errItemNotPaused
	}
	s.mu.Unlock()

	if update != nil {
		if err := update(s.rootCtx); err != nil {
			return err
		}
	}

	s.mu.Lock()
	// pubMu has been held since the paused check: no other path can
	// remove, edit, or pause the entry while the durable update runs.
	item.content = content
	item.kind = kind
	item.model = model
	item.status = statusQueued
	item.pauseReason = ""
	s.admissionSeq++
	item.seq = s.admissionSeq
	s.held = false
	snapshot := s.snapshotLocked()
	s.mu.Unlock()

	s.publish(snapshot)
	wake = true
	return nil
}

// sameModelEntry compares two selections; nil is default routing and
// matches only nil.
func sameModelEntry(a, b *apitypes.ModelEntry) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// interruptActive cancels the active run's context, if one exists.
func (s *agentState) interruptActive() {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// stopNow is the Stop button: interrupt the active run and, while any
// queued or preparing entry remains, set the lane hold so nothing is
// claimed until an accepted prompt, send-now, or edit_update clears it.
func (s *agentState) stopNow() {
	// The interrupt lands before the publication boundary is taken: a
	// durable mutation in flight runs under pubMu and may itself be
	// waiting on this run's context, so the cancel must never queue
	// behind the boundary it is meant to release.
	s.mu.Lock()
	cancel := s.cancel
	armed := false
	if !s.drainingNow() {
		for _, it := range s.pending {
			if it.status == statusQueued || it.status == statusPreparing {
				if !s.held {
					s.held = true
					armed = true
				}
				break
			}
		}
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	s.pubMu.Lock()
	defer s.pubMu.Unlock()
	if s.drainingNow() {
		// Drain gates every claim itself; undo only the provisional hold
		// this Stop armed, preserving any hold that predated it. If a
		// publication captured the provisional hold while Stop waited,
		// republish so the last delivered snapshot matches the state.
		if armed {
			s.mu.Lock()
			s.held = false
			snapshot := s.snapshotLocked()
			s.mu.Unlock()
			s.publish(snapshot)
		}
		return
	}

	s.mu.Lock()
	// Re-evaluate under the publication boundary: waiting work still
	// requires the hold, while the provisional arm above is undone if a
	// mutation or finish removed the waiting work first. A hold that
	// predates this Stop is preserved.
	waiting := false
	if !s.drainingNow() {
		for _, it := range s.pending {
			if it.status == statusQueued || it.status == statusPreparing {
				waiting = true
				break
			}
		}
	}
	switch {
	case waiting:
		s.held = true
	case armed:
		s.held = false
	}
	// A run claimed between the early interrupt and this section has a
	// fresh cancel; Stop still owns the lane until the hold publishes.
	latestCancel := s.cancel
	snapshot := s.snapshotLocked()
	s.mu.Unlock()

	if latestCancel != nil {
		latestCancel()
	}
	s.publish(snapshot)
}

// snapshotLocked renders the wire snapshot; caller holds mu.
func (s *agentState) snapshotLocked() wstypes.QueueStateEvent {
	ev := wstypes.QueueStateEvent{
		Items: make([]wstypes.QueueItem, 0, len(s.pending)),
		Held:  s.held,
	}
	for _, it := range s.pending {
		if it.status == statusPreparing {
			continue
		}
		ev.Items = append(ev.Items, queueItemWire(it))
	}
	return ev
}

// stateSnapshot captures the current wire snapshot for a join or
// status reply.
func (s *agentState) stateSnapshot() wstypes.QueueStateEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

// runnableLocked reports whether claim() would hand out an item right
// now: not draining, not halted, no active run, and at least one
// queued entry claimable under the stop hold (a held lane claims only
// host items). Caller holds s.mu.
func (s *agentState) runnableLocked() bool {
	if s.drainingNow() || s.halted || s.active != nil {
		return false
	}
	for _, it := range s.pending {
		if it.status == statusQueued && (!s.held || it.kind == wstypes.QueueItemKindHost) {
			return true
		}
	}
	return false
}

// queueItemWire renders one waiting entry for a snapshot.
func queueItemWire(it *queuedItem) wstypes.QueueItem {
	var model *wstypes.ModelRef
	if it.model != nil {
		model = &wstypes.ModelRef{ID: it.model.ID, ProviderID: it.model.ProviderID}
	}
	reason := ""
	if it.status == statusPaused {
		reason = it.pauseReason
	}
	return wstypes.QueueItem{
		ID:          it.id,
		Content:     it.content,
		Kind:        it.kind,
		Status:      it.status,
		PauseReason: reason,
		Model:       model,
	}
}

// activeModelID reports the active item's model id for lane_status;
// empty when nothing runs or the item follows default routing.
func (s *agentState) activeModelID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil || s.active.model == nil {
		return ""
	}
	return s.active.model.ID
}
