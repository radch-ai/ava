package agent

// UserAgentManager owns one agentState per agent — the authoritative
// queue and its subscribers — and the spawning of disposable runtime
// workers on demand. A worker's exit releases the worker only;
// pending work, pause state, and connections stay behind.

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/wstypes"
)

// UserAgentManagerOptions configures a new UserAgentManager.
type UserAgentManagerOptions struct {
	// ResolveModel maps a selection to a callable endpoint for
	// every lane; bound by the gateway at boot.
	ResolveModel ModelResolver
	// ModelFactory connects each run's resolved endpoint; nil selects
	// NewModel. Tests bind an in-process double.
	ModelFactory ModelFactory
	// Journal is the durable lifecycle feed every transition commits
	// through; bound by the gateway at boot. An unbound journal fails
	// every admission and run closed.
	Journal LifecycleJournal
	// GetAgentConfig reads an agent's editable config — the prompt
	// texts a run needs; bound by the gateway at boot.
	GetAgentConfig AgentConfigSource
	// Tools fetches each lane's effective tools per run —
	// permissions applied; nil leaves lanes tool-less.
	Tools AgentToolsFunc
	// ActiveThreadID resolves the agent's execution thread; bound by
	// the gateway at boot. Required: an unbound seam fails each run at
	// message level.
	ActiveThreadID ActiveThreadIDSource
	// GetAgentThread reads one thread as the run's model input; bound
	// by the gateway at boot. Required: an unbound source fails each
	// run at message level.
	GetAgentThread AgentThreadSource
	// Memory is the conversation-memory seam; nil means off.
	Memory MemorySeam
	// Subagents lists the subagents each run offers to its task tool;
	// bound by the gateway at boot. nil offers none.
	Subagents AgentSubagentsSource
	// SubagentRuntime resolves a subagent's runtime on its first call in
	// a run; required when Subagents is bound.
	SubagentRuntime SubagentRuntimeSource
	// Tasks is the child entry's durable half; required when Subagents
	// is bound.
	Tasks TaskStore
	// SubagentConcurrency caps live subagent children per agent;
	// zero selects DefaultSubagentConcurrency.
	SubagentConcurrency int
	// SubagentWake is the idle window that collects reports into one
	// host item; zero selects one second.
	SubagentWake time.Duration
	// SubagentWaitCap caps one wait call's block; zero selects
	// DefaultWaitCap.
	SubagentWaitCap time.Duration
}

// UserAgentManager manages per-agent queue states with thread-safe
// access. States are never removed — a submitted item outlives its
// worker — so a plain map under a read lock is the cheapest fit.
type UserAgentManager struct {
	statesMu sync.RWMutex
	states   map[string]*agentState
	// draining is set under statesMu when Drain starts. A state created
	// after the snapshot is gated before it is returned, so no admission
	// or claim can escape the manager-level drain.
	draining bool

	logger          zerolog.Logger
	resolveModel    ModelResolver
	modelFactory    ModelFactory
	getAgentConfig  AgentConfigSource
	tools           AgentToolsFunc
	activeThreadID  ActiveThreadIDSource
	getAgentThread  AgentThreadSource
	journal         LifecycleJournal
	memory          MemorySeam
	subagents       AgentSubagentsSource
	subagentRuntime SubagentRuntimeSource
	tasks           TaskStore
	// registry is the one source of subagent task liveness, shared by
	// every lane of every agent; waitCap bounds one wait call.
	registry *taskRegistry
	waitCap  time.Duration

	// runs counts claimed runs across every lane; Drain waits on it.
	runs sync.WaitGroup

	rootCtx    context.Context
	rootCancel context.CancelFunc
}

// NewUserAgentManager creates a new UserAgentManager.
func NewUserAgentManager(logger zerolog.Logger, opts *UserAgentManagerOptions) *UserAgentManager {
	m := &UserAgentManager{
		logger: logger,
		states: make(map[string]*agentState),
	}
	var concurrency int
	var wake time.Duration
	if opts != nil {
		m.resolveModel = opts.ResolveModel
		m.modelFactory = opts.ModelFactory
		m.getAgentConfig = opts.GetAgentConfig
		m.tools = opts.Tools
		m.activeThreadID = opts.ActiveThreadID
		m.subagents = opts.Subagents
		m.subagentRuntime = opts.SubagentRuntime
		m.tasks = opts.Tasks
		m.getAgentThread = opts.GetAgentThread
		m.journal = opts.Journal
		m.memory = opts.Memory
		concurrency = opts.SubagentConcurrency
		wake = opts.SubagentWake
		m.waitCap = opts.SubagentWaitCap
	}
	m.registry = newTaskRegistry(concurrency, RegistryHooks{
		Wake: wake,
		// The manager's Submit admission records the host item under the
		// registry's item id.
		Submit: func(agentID, itemID, label string) error {
			return m.Submit(agentID, itemID, label, nil, wstypes.QueueItemKindHost)
		},
		Signal: func(agentID string, started bool, view SubagentTaskView) {
			m.signalSubagentTask(agentID, started, view)
		},
	})
	m.registry.logger = m.logger
	m.rootCtx, m.rootCancel = context.WithCancel(context.Background())
	return m
}

// state returns the agent's queue state, creating it if needed. The
// state exists before any prompt: subscriptions attach to it even
// while no worker runs.
func (m *UserAgentManager) state(agentID string) *agentState {
	m.statesMu.RLock()
	s, ok := m.states[agentID]
	m.statesMu.RUnlock()
	if ok {
		return s
	}

	m.statesMu.Lock()
	defer m.statesMu.Unlock()
	if s, ok := m.states[agentID]; ok {
		return s
	}
	s = newAgentState(agentID, m.rootCtx, &m.runs, m.logger)
	if m.draining {
		s.gateDrain()
	}
	s.ensureWorker = func() { m.ensureWorker(s) }
	m.states[agentID] = s
	return s
}

// ensureWorker installs exactly one live worker on the state; the
// worker claims from the queue and exits as soon as nothing may run,
// without touching the state's lifetime.
func (m *UserAgentManager) ensureWorker(s *agentState) {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if s.worker != nil {
		return
	}
	s.worker = m.newWorker(s)
}

// newWorker builds and starts a worker; caller holds workerMu.
func (m *UserAgentManager) newWorker(s *agentState) *UserAgent {
	return newUserAgent(UserAgentOptions{
		State:           s,
		ResolveModel:    m.resolveModel,
		ModelFactory:    m.modelFactory,
		GetAgentConfig:  m.getAgentConfig,
		Tools:           m.tools,
		ActiveThreadID:  m.activeThreadID,
		GetAgentThread:  m.getAgentThread,
		Journal:         m.journal,
		Memory:          m.memory,
		Logger:          m.logger,
		OnExit:          func(w *UserAgent) { m.workerExited(s, w) },
		Subagents:       m.subagents,
		SubagentRuntime: m.subagentRuntime,
		Tasks:           m.tasks,
		Registry:        m.registry,
		WaitCap:         m.waitCap,
	})
}

// workerExited clears a worker that finished. Only the matching
// generation clears; a replacement may already be installed. A
// replacement spawns only when work can run right now — claim's own
// predicate — so a paused queue never respawn-loops against a worker
// that has nothing to do; its manager-owned state (items, pause,
// subscribers) stays intact without a live worker and for the
// process's lifetime. Work that arrived while the worker was leaving
// still spawns one: an accepted item is never stranded in a dead
// worker's wake. A draining queue ends for good: no replacement runs
// a gated claim.
func (m *UserAgentManager) workerExited(s *agentState, w *UserAgent) {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if s.worker != w {
		return
	}
	s.worker = nil
	s.mu.Lock()
	runnable := s.runnableLocked()
	s.mu.Unlock()
	if runnable {
		s.worker = m.newWorker(s)
	}
}

// Journal returns the durable lifecycle journal the manager's workers
// commit through, nil when the binary bound none.
func (m *UserAgentManager) Journal() LifecycleJournal { return m.journal }

// Submit admits one prompt or command under the caller's client-minted
// item id. The durable acceptance commits before the item enters the
// runtime queue, so a rejected submission writes nothing and an
// accepted one can never be lost from the journal; the caller answers
// the requesting connection with queue_result, and subscribers learn of
// it through the lifecycle feed.
func (m *UserAgentManager) Submit(agentID, itemID, content string, model *apitypes.ModelEntry, kind string) error {
	if kind == "" {
		kind = wstypes.QueueItemKindPrompt
	}
	if m.journal == nil {
		return errors.New("no lifecycle journal configured")
	}
	s := m.state(agentID)
	_, err := s.admit(itemID, content, model, kind, func(ctx context.Context) (*backend.JournalBatch, error) {
		return m.journal.AcceptItem(ctx, agentID, itemID, content, kind, model)
	})
	return err
}

// SendNow moves one queued entry to the front, clears the stop hold,
// interrupts the active run, and wakes the worker. The gateway maps
// the error to a rejected queue_result; the queue mutates only on
// success.
func (m *UserAgentManager) SendNow(agentID, itemID string) error {
	return m.state(agentID).sendNow(itemID)
}

// EditBegin pauses one queued or paused entry for editing; a preparing
// entry is rejected.
func (m *UserAgentManager) EditBegin(agentID, itemID string) error {
	return m.state(agentID).editBegin(itemID)
}

// errEditUpdateFailed is the stable user-facing rejection for an edit
// whose durable update failed; the detailed cause is logged separately.
var errEditUpdateFailed = errors.New("could not save the edit; try again")

// EditUpdate replaces one paused entry's durable and runtime content,
// kind, and model, then marks it queued and wakes the worker.
func (m *UserAgentManager) EditUpdate(agentID, itemID, content, kind string, model *apitypes.ModelEntry) error {
	if kind == "" {
		kind = wstypes.QueueItemKindPrompt
	}
	if m.journal == nil {
		m.logger.Error().Str("agent_id", agentID).Str("item_id", itemID).Msg("edit_update: no lifecycle journal configured")
		return errEditUpdateFailed
	}
	s := m.state(agentID)
	return s.editUpdate(itemID, content, kind, model, func(ctx context.Context) error {
		if err := m.journal.UpdateAcceptedItem(ctx, agentID, itemID, content, kind, model); err != nil {
			m.logger.Error().Err(err).Str("agent_id", agentID).Str("item_id", itemID).Msg("save accepted edit")
			return errEditUpdateFailed
		}
		return nil
	})
}

// ReplyQueueResult answers one mutating frame on its requesting
// connection. It rides that connection's outbound queue after any
// queue_state or lifecycle frames the mutation enqueued, so the client
// applies the mutation's snapshot before its acknowledgement.
func (m *UserAgentManager) ReplyQueueResult(agentID, connID, itemID string, queueErr error) error {
	result := wstypes.QueueResultEvent{ItemID: itemID}
	if queueErr != nil {
		result.Error = queueErr.Error()
	} else {
		result.Accepted = true
	}
	s, ok := m.peek(agentID)
	if !ok {
		return errors.New("agent state not found")
	}
	return s.conns.WriteJSONTo(connID, wstypes.Event{
		Type:    wstypes.EventTypeQueueResult,
		AgentID: agentID,
		Data:    result,
	})
}

// HandOff finishes one connection's synchronization: under the agent's
// publication boundary it compares the client's position with the
// committed head and, when they still match, registers the connection
// with sync_ready as its ordered backlog. The prefix cut and the
// registration share the streaming cut's snapMu, so a chunk flushed
// between the two cannot miss the new connection — the backlog is the
// continuation point the prefix names. Live events enqueued after the
// boundary releases follow that backlog, so nothing committed between
// the last replay batch and the registration is lost. false means the
// head moved off the position the empty replay page ended on, so the
// page cannot advance the client — the caller closes without
// sync_ready and the device recovers through a fresh sync. The
// returned head is the one the comparison read.
func (m *UserAgentManager) HandOff(ctx context.Context, agentID, connID string, conn *websocket.Conn, pos int64) (bool, int64, error) {
	if m.journal == nil {
		return false, 0, errors.New("no lifecycle journal configured")
	}
	s := m.state(agentID)
	s.pubMu.Lock()
	defer s.pubMu.Unlock()

	serverHistory, head, _, err := m.journal.JournalStatus(ctx, agentID)
	if err != nil {
		return false, 0, err
	}
	if head != pos {
		return false, head, nil
	}
	s.workerMu.Lock()
	w := s.worker
	s.workerMu.Unlock()
	// The cut and the registration are one step under snapMu; the lock
	// order matches the streaming flush (snapMu → worker.mu, snapMu →
	// conns), so nothing inverts.
	s.snapMu.Lock()
	var prefix *wstypes.RunPrefix
	if w != nil {
		prefix = w.prefixSnapshotLocked()
	}
	ready := wstypes.Event{
		Type:    wstypes.EventTypeSyncReady,
		AgentID: agentID,
		Data: wstypes.SyncReadyEvent{
			Cursor: backend.FormatCursor(serverHistory, head),
			Queue:  s.stateSnapshot(),
			Lane:   w.LaneStatus(),
			Prefix: prefix,
		},
	}
	s.conns.AddWithBacklog(connID, conn, func() []any {
		backlog := []any{ready}
		// A socket syncing while children run gets one started event per
		// running turn: the running pill survives a reload.
		for _, child := range m.registry.Running(agentID) {
			backlog = append(backlog, wstypes.Event{
				Type:    wstypes.EventTypeSubagentTaskStarted,
				AgentID: agentID,
				Data:    subagentTaskStartedEvent(viewOf(child)),
			})
		}
		return backlog
	})
	s.snapMu.Unlock()
	return true, head, nil
}

// DeliverPendingSubagentResults is the boot check's second branch:
// every subagent task run whose work ended but whose outcome was never
// handed over is submitted to its parent agent as one host item, with
// no idle window. Call it once after the manager is built; on error the
// rows stay running (with finished_ms set) and the next restart tries
// again.
func (m *UserAgentManager) DeliverPendingSubagentResults(ctx context.Context) error {
	if m.tasks == nil {
		return nil
	}
	pending, err := m.tasks.PendingSubagentTaskResults(ctx)
	if err != nil {
		return err
	}
	order := make([]string, 0)
	byAgent := make(map[string][]backend.SubagentTaskResult)
	for _, result := range pending {
		if _, seen := byAgent[result.ParentAgentID]; !seen {
			order = append(order, result.ParentAgentID)
		}
		byAgent[result.ParentAgentID] = append(byAgent[result.ParentAgentID], result)
	}
	var firstErr error
	for _, agentID := range order {
		if err := m.registry.DeliverBoot(agentID, byAgent[agentID]); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// StopSubagentTask is the user's stop for one running child run: the
// run ends as stopped with reason "stopped by user" and no report
// follows. False when the task has no running run.
func (m *UserAgentManager) StopSubagentTask(agentID, taskID string) bool {
	return m.registry.Stop(agentID, taskID, backend.ReasonStoppedByUser)
}

// signalSubagentTask tells the agent's subscribers one task started or
// ended; no state or no subscribers is a no-op.
func (m *UserAgentManager) signalSubagentTask(agentID string, started bool, view SubagentTaskView) {
	s, ok := m.peek(agentID)
	if !ok {
		return
	}
	ev := wstypes.Event{AgentID: agentID}
	if started {
		ev.Type = wstypes.EventTypeSubagentTaskStarted
		ev.Data = subagentTaskStartedEvent(view)
	} else {
		ev.Type = wstypes.EventTypeSubagentTaskEnded
		ev.Data = wstypes.SubagentTaskEndedEvent{TaskID: view.TaskID, Kind: backend.TaskKindSubagent}
	}
	_ = s.conns.WriteJSON(context.Background(), ev)
}

// subagentTaskStartedEvent maps one registry view onto the wire event.
func subagentTaskStartedEvent(view SubagentTaskView) wstypes.SubagentTaskStartedEvent {
	return wstypes.SubagentTaskStartedEvent{
		TaskID:        view.TaskID,
		Kind:          backend.TaskKindSubagent,
		SubagentName:  view.SubagentName,
		InitialPrompt: view.Prompt,
		Model:         view.Model,
	}
}

// peek returns the agent's queue state without creating one; false
// means no state exists — nothing was ever admitted for the agent.
func (m *UserAgentManager) peek(agentID string) (*agentState, bool) {
	m.statesMu.RLock()
	defer m.statesMu.RUnlock()
	s, ok := m.states[agentID]
	return s, ok
}

// Interrupt is the Stop button: cancel the active item, if any, and,
// while waiting work remains, set the lane hold so nothing is claimed
// until an accepted prompt, send-now, or edit_update clears it. Send-now's
// own interrupt never sets the hold.
func (m *UserAgentManager) Interrupt(agentID string) {
	if s, ok := m.peek(agentID); ok {
		s.stopNow()
	}
}

// RemoveConn drops a connection from the agent's subscribers, worker
// or not. States are per-agent and live for the process: collecting
// them here could only race a concurrent Submit that already loaded
// the state, orphaning its admitted work.
func (m *UserAgentManager) RemoveConn(agentID, connID string) {
	if s, ok := m.peek(agentID); ok {
		s.conns.Remove(connID)
	}
}

// Drain ends the manager's live work: every queue stops admitting
// and claiming, each running item is interrupted — its partial
// answer settles into the thread per the interrupt rules — and the
// call waits, bounded by timeout, for the items to finish
// persisting. Workers then wind down with the manager's context.
// Pending queue items are in-memory state and do not outlive the
// process; transcript retention belongs to the backend and durable
// storage rebuilds it.
func (m *UserAgentManager) Drain(timeout time.Duration) {
	m.statesMu.Lock()
	m.draining = true
	states := make([]*agentState, 0, len(m.states))
	for _, s := range m.states {
		s.gateDrain()
		states = append(states, s)
	}
	m.statesMu.Unlock()

	for _, s := range states {
		s.interruptActive()
	}
	m.registry.BeginDrain()
	// Wait for any admission already inside the publication boundary so
	// it cannot commit after Drain returns, and for every interrupted
	// run and detached child to settle, under the same bounded timeout.
	beginDrained := make(chan struct{})
	go func() {
		for _, s := range states {
			s.beginDrain()
		}
		close(beginDrained)
	}()
	settled := make(chan struct{})
	go func() {
		m.runs.Wait()
		m.registry.WaitChildren()
		close(settled)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for beginDrained != nil || settled != nil {
		select {
		case <-beginDrained:
			beginDrained = nil
		case <-settled:
			settled = nil
		case <-timer.C:
			m.rootCancel()
			return
		}
	}
	m.rootCancel()
}
