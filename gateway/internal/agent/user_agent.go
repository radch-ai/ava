package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/wstypes"
)

// streamCoalesceWindow and streamCoalesceBytes bound one answer-chunk
// frame: buffered deltas flush every window at the latest, or sooner
// once they reach the byte cap. A long answer costs a handful of
// frames per second instead of one per token; per-connection FIFO
// keeps the chunks in order.
const (
	streamCoalesceWindow = 40 * time.Millisecond
	streamCoalesceBytes  = 4 << 10
)

// ModelResolver maps a selection to a callable endpoint. An alias of
// backend RunService.ResolveModel, so the bound method value needs
// no adapter.
type ModelResolver = func(ctx context.Context, entry *apitypes.ModelEntry) (backend.ResolvedModel, error)

// MemorySeam is the conversation-memory surface the gateway consumes.
// An unbound seam means memory is off: every call site is skipped.
type MemorySeam interface {
	// MemoryStatus reports whether memory is enabled and whether a live
	// client can be built right now. Off disables both; a saved Local
	// mode with a stopped runtime is enabled but not ready.
	MemoryStatus(ctx context.Context) (enabled, ready bool)
	LatestPendingMemoryQueuedAt(ctx context.Context, agentID string) (time.Time, error)
	RecallForTurn(ctx context.Context, agentID, prompt string, recent []apitypes.MemoryTurn) (apitypes.MemoryBlock, error)
	EnqueueRetention(ctx context.Context, agentID, trigger, itemID, documentID string) error
}

// LifecycleJournal is the durable half of a run: item bookkeeping, the
// conversation rows each transition commits, and the ordered event feed
// every subscriber receives. *backend.RunService satisfies it, so the
// binary binds the service directly. The backend owns item, thread, and
// row identities — the gateway never mints them.
type LifecycleJournal interface {
	// AcceptItem records one admitted submission under its stable item id.
	AcceptItem(ctx context.Context, agentID, itemID, content, kind string, model *apitypes.ModelEntry) (*backend.JournalBatch, error)
	// UpdateAcceptedItem replaces accepted content/kind/model before start;
	// no lifecycle event.
	UpdateAcceptedItem(ctx context.Context, agentID, itemID, content, kind string, model *apitypes.ModelEntry) error
	// LatestPromptModel returns the concrete model selection recorded
	// when the newest prompt started for one agent (including a resolved
	// default), or nil when none has started.
	LatestPromptModel(ctx context.Context, agentID string) (*apitypes.ModelEntry, error)
	// StartItem resolves the execution thread and commits a prompt's
	// user row with the transition; a non-nil bind stores the resolved
	// model's provider protocol on the thread in the same transaction,
	// and an optional resolved selection is recorded for host runs.
	StartItem(ctx context.Context, agentID, itemID string, bind *apitypes.ProviderProtocol,
		resolvedModel *apitypes.ModelEntry) (*backend.ItemStart, *backend.JournalBatch, error)
	// RecordToolStarted records an invocation's intent before it runs.
	RecordToolStarted(ctx context.Context, agentID, itemID, invocationID, callID, name, args string) (*backend.JournalBatch, error)
	// RecordToolFinished commits an invocation's outcome row.
	RecordToolFinished(ctx context.Context, agentID, itemID, invocationID, result string, errText *string) (*backend.JournalBatch, error)
	// RecordToolFinishedWithHandOver commits a wait outcome and the named
	// child runs' end states in one transaction.
	RecordToolFinishedWithHandOver(ctx context.Context, agentID, itemID, invocationID, result string, errText *string, tasks []backend.SubagentTask) (*backend.JournalBatch, error)
	// AppendItemMessages commits a started item's nonterminal rows.
	AppendItemMessages(ctx context.Context, agentID, itemID string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error)
	// StartHostItem moves an accepted host item to execution: its
	// subagent result rows commit with the transition and the named task
	// runs are handed over in the same transaction.
	StartHostItem(ctx context.Context, agentID, itemID string, bind *apitypes.ProviderProtocol, msgs []backend.ThreadMessageDraft, tasks []backend.SubagentTask) (*backend.ItemStart, *backend.JournalBatch, error)
	// AppendHostMessages commits host-written subagent result rows into a
	// started item's thread and hands over the named task runs in the
	// same transaction.
	AppendHostMessages(ctx context.Context, agentID, itemID string, msgs []backend.ThreadMessageDraft, tasks []backend.SubagentTask) (*backend.JournalBatch, error)
	// CancelAcceptedHostItem settles an accepted host item that carries
	// no results: cancelled, no rows, no transcript notice.
	CancelAcceptedHostItem(ctx context.Context, agentID, itemID string) (*backend.JournalBatch, error)
	// FinishItem settles the item with its one terminal outcome and any
	// final rows.
	FinishItem(ctx context.Context, agentID, itemID, outcome, reason string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error)
	// ExecuteThreadSwitch runs a command's durable thread switch.
	ExecuteThreadSwitch(ctx context.Context, agentID, itemID string) (*backend.ActivatedThread, *backend.JournalBatch, error)
	// ExecuteCompaction commits a compact item's rotation: successor
	// thread seeded with the summary, pointer swap, completion.
	ExecuteCompaction(ctx context.Context, agentID, itemID, summary string) (*backend.ActivatedThread, *backend.JournalBatch, error)
	// ShakeThreadContext elides this agent's old large tool results
	// from the replay projection and settles the shake item.
	ShakeThreadContext(ctx context.Context, agentID, itemID string) (int, *backend.JournalBatch, error)
	// ShakeAgentContext runs the itemless durable shake for pre-prompt
	// automation; zero events by design.
	ShakeAgentContext(ctx context.Context, agentID string) (int, error)
	// RotateThreadCompacted commits the itemless compaction rotation,
	// tagged with the upcoming prompt's item id.
	RotateThreadCompacted(ctx context.Context, agentID, tagItemID, summary string) (*backend.ActivatedThread, *backend.JournalBatch, error)
	// RotateThreadMidRun commits the mid-loop rotation for one running
	// prompt item: successor thread seeded with the summary, ordered
	// references to the retained rows, pointer swap, and the item's
	// rebind — published as one refresh event.
	RotateThreadMidRun(ctx context.Context, agentID, itemID, summary string, retain backend.MidRunRetainMode) (*backend.ActivatedThread, *backend.JournalBatch, error)
	// ReplayAfter answers one bounded replay page, validating the
	// cursor's history inside the same read.
	ReplayAfter(ctx context.Context, agentID, historyID string, afterPos int64, limit int) (*backend.JournalPage, error)
	// JournalStatus reports the history identity and the agent's
	// committed coordinates.
	JournalStatus(ctx context.Context, agentID string) (historyID string, head, floor int64, err error)
	// SyncSnapshot answers the authoritative baseline.
	SyncSnapshot(ctx context.Context, agentID string, pageLimit int64) (*backend.SyncSnapshot, error)
}

// AgentConfigSource reads an agent's editable config — the prompt
// texts a run needs. An alias of backend RunService.GetAgentConfig,
// so the bound method value needs no adapter.
type AgentConfigSource = func(ctx context.Context, agentID string) (*apitypes.AgentConfig, error)

// ActiveThreadIDSource resolves the agent's execution thread — an alias
// of backend RunService.ActiveThreadID, so the bound method value needs
// no adapter.
type ActiveThreadIDSource = func(ctx context.Context, agentID string) (string, error)

// AgentThreadSource reads one thread as the run's model input, scoped
// to its agent. An alias of backend RunService.GetAgentThread, so the
// bound method value needs no adapter.
type AgentThreadSource = func(ctx context.Context, agentID, threadID string) (backend.AgentThread, error)

// AgentToolsFunc fetches an agent's effective tools for a run —
// permissions applied, metadata and the run's scrubber resolved in the
// same pass, ready for the capture wrapper. trigger is the trusted
// invocation origin and memoryEnabled the lane's one assembly-time
// memory decision; the tool set never refreshes mid-run. An alias of
// backend RunService.AgentTools, so the bound method value needs no
// adapter.
type AgentToolsFunc = func(ctx context.Context, agentID, trigger string, memoryEnabled bool) (backend.RunTools, error)

// AgentSubagentsSource lists the subagents an agent may call, as a
// parent run advertises them. An alias of backend
// RunService.EnabledSubagents, so the bound method value needs no
// adapter.
type AgentSubagentsSource = func(ctx context.Context, agentID string) ([]backend.SubagentRef, error)

// SubagentRuntimeSource resolves one subagent's run inputs on its
// first call in a parent run; inherited is that run's model
// selection, used when the subagent stores no override. An alias of
// backend RunService.SubagentRuntime.
type SubagentRuntimeSource = func(ctx context.Context, subagentID string, inherited *apitypes.ModelEntry) (backend.SubagentRuntime, error)

// runOutcome classifies a settled run for the queue: only
// outcomeMessageFailed pauses automatic dispatch.
type runOutcome int

const (
	outcomeSucceeded runOutcome = iota
	outcomeStopped
	outcomeMessageFailed
	// outcomeTerminalUnrecorded marks a started item whose terminal
	// outcome could not be committed: the lane halts rather than let
	// anything else run ahead of an outcome nobody recorded.
	outcomeTerminalUnrecorded
)

type UserAgentOptions struct {
	State  *agentState
	OnExit func(*UserAgent)
	// ResolveModel maps a selection to a callable endpoint for
	// every lane; bound by the gateway at boot.
	ResolveModel ModelResolver
	// ModelFactory connects the run's resolved endpoint; nil selects
	// createModel.
	ModelFactory ModelFactory
	// Journal is the durable lifecycle feed every transition commits
	// through; bound by the gateway at boot. An unbound journal fails
	// every run and command closed.
	Journal LifecycleJournal
	// GetAgentConfig reads the agent's config for each run's
	// prompt; bound by the gateway at boot.
	GetAgentConfig AgentConfigSource
	// Tools fetches the agent's effective tools for each run —
	// permissions applied; bound by the gateway at boot. A failed
	// read fails the run; a user stop during it settles as a stop.
	Tools AgentToolsFunc
	// ActiveThreadID resolves the agent's execution thread; bound by
	// the gateway at boot.
	ActiveThreadID ActiveThreadIDSource
	// GetAgentThread reads one thread as the run's model input;
	// bound by the gateway at boot.
	GetAgentThread AgentThreadSource
	// Memory is the conversation-memory seam; nil means off.
	Memory MemorySeam
	// Subagents lists the subagents each run offers to its task tool;
	// bound by the gateway at boot. nil offers none.
	Subagents AgentSubagentsSource
	// SubagentRuntime resolves a subagent's runtime on its first call in
	// a run; required when Subagents is bound.
	SubagentRuntime SubagentRuntimeSource
	// Tasks is the child entry's durable half — the private task store;
	// required when Subagents is bound. *backend.RunService satisfies it.
	Tasks TaskStore
	// Registry is the manager-owned liveness registry shared by every
	// lane; required when Subagents is bound.
	Registry *taskRegistry
	// WaitCap bounds one wait call's block; zero selects DefaultWaitCap.
	WaitCap time.Duration
	Logger  zerolog.Logger
}

// UserAgent is one agent's disposable runtime worker: it executes
// queue items one at a time and owns nothing the queue depends on.
// Subscriptions and pending work live on the manager-owned state. A
// worker exits as soon as no runnable work remains — the transcript
// lives in the backend's thread store, not a live worker.
type UserAgent struct {
	state *agentState
	mu    sync.Mutex

	// working reports a run in flight; reasoning reports the model
	// streaming reasoning tokens within it; compacting reports
	// auto-compaction's summarization call in flight — the claim's prep
	// or a mid-loop rotation's. All guarded by mu.
	working    bool
	reasoning  bool
	compacting bool

	// runMsgID, runPrefix, and recorder describe the live run: its
	// streamed text and invocation states, the prefix a synchronizing
	// device receives before the chunks still to come. runSeq is the
	// stream's own increasing sequence, read atomically by the prefix
	// snapshot. runPrefixGen bumps when a turn's rows commit — the
	// committed turn rides the journal, so a stream whose generation
	// is behind stops extending the prefix. Guarded by mu except
	// runSeq.
	runMsgID     string
	runPrefix    strings.Builder
	runPrefixGen uint64
	// committedGroups counts the run's assistant tool-call groups whose
	// rows committed: a stream drained after its own group committed
	// rides the journal and must not extend the prefix. Bumped in the
	// same critical section as the cut.
	committedGroups uint64
	runSeq          atomic.Int64
	recorder        *runRecorder

	onExit         func(*UserAgent)
	logger         zerolog.Logger
	resolveModel   ModelResolver
	modelFactory   ModelFactory
	getAgentConfig AgentConfigSource
	tools          AgentToolsFunc
	activeThreadID ActiveThreadIDSource
	getAgentThread AgentThreadSource
	journal        LifecycleJournal
	// memory is the conversation-memory seam; nil means off.
	memory          MemorySeam
	subagents       AgentSubagentsSource
	subagentRuntime SubagentRuntimeSource
	tasks           TaskStore
	registry        *taskRegistry
	waitCap         time.Duration
	// runScrub is the live run's resolved scrubber (the agent's
	// servers' known values plus the pattern battery); nil outside a
	// run keeps the pattern battery alone. Guarded by mu.
	runScrub *backend.Scrubber
	// runAPIKey is the live run's provider credential: a known value
	// the pattern battery cannot be relied on to recognize, redacted
	// exactly on every observable copy. Guarded by mu.
	runAPIKey string
}

// newUserAgent creates a worker and starts its claim loop. Run
// contexts are minted from the state's root context, so cancelling the
// root ends any run still in progress.
func newUserAgent(opts UserAgentOptions) *UserAgent {
	a := &UserAgent{
		state:           opts.State,
		logger:          opts.Logger,
		resolveModel:    opts.ResolveModel,
		modelFactory:    opts.ModelFactory,
		getAgentConfig:  opts.GetAgentConfig,
		tools:           opts.Tools,
		activeThreadID:  opts.ActiveThreadID,
		getAgentThread:  opts.GetAgentThread,
		journal:         opts.Journal,
		memory:          opts.Memory,
		subagents:       opts.Subagents,
		subagentRuntime: opts.SubagentRuntime,
		tasks:           opts.Tasks,
		registry:        opts.Registry,
		waitCap:         opts.WaitCap,
		onExit:          opts.OnExit,
	}

	go a.loop()
	return a
}

// scrubCopy sanitizes one observable copy of tool-call content through
// the shared run-scrubber trio: the live run's resolved scrubber (the
// agent's servers' known values plus the pattern battery) when tools
// resolved, the pattern battery alone otherwise — already extended with
// the run's provider key by setRunScrubber — then the key redacted
// exactly. Never fails the run.
func (a *UserAgent) scrubCopy(content string) string {
	scrub, key := a.scrubber()
	return runScrubber{scrubber: scrub, key: key}.copy(content)
}

// scrubArguments sanitizes one JSON tool-argument string on its way to
// storage or the wire through the shared trio: the structured walk
// decodes escaped spellings a flat scan cannot see (`\u0063anary`), and
// anything that is not exactly one JSON value takes the escape-aware
// flat path. Dispatched arguments stay byte-identical; only the
// observable copies change.
func (a *UserAgent) scrubArguments(raw string) string {
	scrub, key := a.scrubber()
	return runScrubber{scrubber: scrub, key: key}.arguments(raw)
}

// hasSecret reports whether a marshaled message still carries a
// high-confidence credential in a field that must stay unchanged. The
// run's scrubber knows the provider key (see scrubber), so JSON text is
// inspected per string and an escaped spelling counts; short known
// values are ignored here while still redacted from text.
func (a *UserAgent) hasSecret(content string) bool {
	scrub, key := a.scrubber()
	return runScrubber{scrubber: scrub, key: key}.hasSecret(content)
}

// minOpaqueSecretRunes is the shortest known value a write guard treats
// as a secret in opaque data. Shorter values — an MCP env DEBUG=1, a
// local endpoint key — match call IDs, statuses, and base64 signatures
// by coincidence; they are still redacted from ordinary text.
const minOpaqueSecretRunes = 16

// runScrubber is one run's observable-copy sanitizer trio, shared by
// the user lane and the child entry: the owner's resolved scrubber (its
// servers' known values plus the pattern battery), extended with the
// run's provider key, then the key redacted exactly. The user lane
// wraps its stored (key-extended) scrubber snapshot per call; the child
// entry builds one from its resolved runtime.
type runScrubber struct {
	scrubber *backend.Scrubber
	key      string
}

func newRunScrubber(scrubber *backend.Scrubber, key string) runScrubber {
	if key != "" {
		if scrubber == nil {
			scrubber = backend.NewPatternScrubber()
		}
		scrubber = scrubber.PlusKnown(key)
	}
	return runScrubber{scrubber: scrubber, key: key}
}

func (s runScrubber) copy(content string) string {
	if content == "" {
		return content
	}
	var sanitized string
	if s.scrubber == nil {
		sanitized = fanOutScrubber(content)
	} else {
		sanitized, _ = s.scrubber.ScrubString(content)
	}
	return redactExact(sanitized, s.key)
}

func (s runScrubber) arguments(raw string) string {
	if raw == "" {
		return raw
	}
	structured := s.scrubber
	if structured == nil {
		structured = backend.NewPatternScrubber()
	}
	if out, _, ok := structured.ScrubJSON(raw); ok {
		return redactExact(out, s.key)
	}
	sanitized, _ := structured.ScrubEscaped(raw)
	return redactExact(sanitized, s.key)
}

func (s runScrubber) hasSecret(content string) bool {
	if content == "" {
		return false
	}
	structured := s.scrubber
	if structured == nil {
		structured = backend.NewPatternScrubber()
	}
	dec := json.NewDecoder(strings.NewReader(content))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return len(structured.HighConfidenceFindingsIn(content, minOpaqueSecretRunes)) > 0
	}
	return len(structured.HighConfidenceFindingsIn(tree, minOpaqueSecretRunes)) > 0
}

// scrubber returns the run's scrubber and provider key as one
// snapshot; either may be empty outside a run. A run whose seam
// resolved no scrubber still gets the pattern battery extended with
// its key, so no copy this run writes is key-blind.
func (a *UserAgent) scrubber() (*backend.Scrubber, string) {
	a.mu.Lock()
	scrub, key := a.runScrub, a.runAPIKey
	a.mu.Unlock()
	if scrub == nil && key != "" {
		// No seam scrubber was installed: the pattern battery plus the
		// run key still covers every copy this run writes.
		scrub = backend.NewPatternScrubber().PlusKnown(key)
	}
	return scrub, key
}

// setRunScrubber installs the run's scrubber, extended with the
// provider credential as a known value: the structured walk then
// redacts escaped spellings of the key that an exact replacement
// misses, and the same value feeds the opaque-field write guard.
func (a *UserAgent) setRunScrubber(scrub *backend.Scrubber, key string) {
	if scrub != nil && key != "" {
		scrub = scrub.PlusKnown(key)
	}
	a.mu.Lock()
	a.runScrub = scrub
	a.mu.Unlock()
}

// setRunAPIKey records the run's provider credential for exact-value
// redaction.
func (a *UserAgent) setRunAPIKey(key string) {
	a.mu.Lock()
	a.runAPIKey = key
	a.mu.Unlock()
}

// redactedSecret is the scrubber's marker for a known secret value,
// applied to the provider key the pattern battery may not recognize.
const redactedSecret = "[REDACTED:secret]"

// redactExact replaces one known value; empty content or key passes
// through without work.
func redactExact(content, key string) string {
	if key == "" || !strings.Contains(content, key) {
		return content
	}
	return strings.ReplaceAll(content, key, redactedSecret)
}

// prefixSnapshotLocked captures the live run's replayable state, or
// nil when no run is in progress, for the final synchronization hand-off: a
// synchronizing device receives the text and invocations that precede
// the chunks still to come. Caller holds the agent state's snapMu
// across the whole hand-off step, so the cut and the connection
// registration are atomic — a chunk flushed after the snapshot follows
// the registration instead of falling between the two. The streaming
// flush shares snapMu: a prefix never includes a chunk whose frame has
// not been written, and never omits one that has.
func (a *UserAgent) prefixSnapshotLocked() *wstypes.RunPrefix {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runMsgID == "" {
		return nil
	}
	prefix := &wstypes.RunPrefix{
		ItemID:  a.runMsgID,
		Text:    a.runPrefix.String(),
		LastSeq: a.runSeq.Load(),
	}
	a.state.mu.Lock()
	if a.state.active != nil && a.state.active.id == a.runMsgID &&
		a.state.active.kind == wstypes.QueueItemKindPrompt && a.state.userMsgID != "" {
		prefix.UserMessageID = a.state.userMsgID
		prefix.Content = a.state.active.content
	}
	a.state.mu.Unlock()
	if a.recorder != nil {
		prefix.Invocations = a.recorder.snapshotInvocations()
	}
	return prefix
}

func (a *UserAgent) loop() {
	for {
		claim := a.state.claimWith(func() { a.setWorking(true) })
		if claim == nil {
			// Nothing may run now — held, draining, halted, or empty.
			// Exit outright: the transcript lives in the backend's
			// thread store, and runnable work respawns a worker on
			// arrival.
			a.exit()
			return
		}
		outcome := a.processRun(claim)
		a.setWorking(false)
		// finish reports whether more work may run now; its false arm is
		// claim's own nil predicate, so the worker retires here instead
		// of paying another claim round to learn it.
		if !a.state.finish(outcome) {
			a.exit()
			return
		}
	}
}

// exit tells the lane's connections the worker is gone, then runs
// the exit hook exactly once. The final run bracket leaves active
// true while the worker lives; without this broadcast the strip
// shows a live lane until the next status reply. The broadcast
// precedes the hook so a respawned worker's own events can never be
// overtaken by this one.
func (a *UserAgent) exit() {
	status := a.LaneStatus()
	status.Active = false
	_ = a.state.conns.WriteJSON(a.state.rootCtx, wstypes.Event{
		Type:    wstypes.EventTypeLaneStatus,
		AgentID: a.state.agentID,
		Data:    status,
	})
	if a.onExit != nil {
		a.onExit(a)
	}
}

// processRun runs exactly one claimed item: for a prompt, prep runs
// under the claim, the durable start commits the user row and removes
// the pending entry, the model runs, and the run settles. A command
// runs its own skeleton. The returned outcome tells finish whether to
// pause, mark queued again, or halt.
func (a *UserAgent) processRun(claim *runClaim) runOutcome {
	msgID := claim.item.id

	// Events outlive the run's context: an interrupted run still
	// reports why it ended.
	emitCtx := context.WithoutCancel(claim.ctx)

	// The run's replay state starts now: joins during this run
	// replay whatever streams from here on.
	a.beginRun(msgID)

	// A command item is the whole run: a durable thread switch, a
	// context elision, or — for /compact — one summarization model call
	// wrapped by durable effects; never a user row.
	switch claim.item.kind {
	case wstypes.QueueItemKindNewThread:
		return a.processCommand(claim, emitCtx, msgID)
	case wstypes.QueueItemKindShake:
		return a.processShake(claim, emitCtx, msgID)
	case wstypes.QueueItemKindCompact:
		return a.processCompact(claim, emitCtx, msgID)
	}

	// The run is active before prep: prep can call the model (prompt
	// compaction) and a subagent report landing meanwhile must stay in
	// the inbox for this run's first before-model hook, never open the
	// idle wake. Deferred cleanup restores the inbox wake on every exit.
	if a.registry != nil {
		a.registry.RunPreparing(a.state.agentID, msgID)
		defer a.registry.RunEnded(a.state.agentID, msgID)
	}

	// A host item is the host-started run that delivers pending subagent
	// results: it carries the reports in place of a prompt, and its start
	// commits the host rows and the task runs' hand-over together. The
	// reports are claimed before prep so every failure between here and
	// the committed start returns them to the inbox; an item that carries
	// nothing — a wait took its only report after admission — is retired
	// quietly, with no model call and no error.
	host := claim.item.kind == wstypes.QueueItemKindHost
	var hostChildren []*liveChild
	var hostNotices []backend.HostNotice
	var hostDrafts []backend.ThreadMessageDraft
	var hostMessages []*schema.AgenticMessage
	if host {
		hostChildren, hostNotices = a.registry.TakeHostItem(msgID)
		if len(hostChildren) == 0 && len(hostNotices) == 0 {
			return a.settleHostItem(emitCtx, claim, msgID, nil, nil, nil)
		}
		hostDrafts = append(backend.HostResultDrafts(msgID, resultsOf(hostChildren)), backend.HostNoticeDrafts(msgID, hostNotices)...)
		hostMessages = make([]*schema.AgenticMessage, 0, len(hostDrafts))
		for _, draft := range hostDrafts {
			hostMessages = append(hostMessages, draft.Message)
		}
	}
	// Prep runs under the claim: resolve, load and check the thread,
	// fetch persona and tools, and run any compaction or shake. Every
	// seam failure here precedes the durable start; the entry stays in
	// the queue and is marked paused by finish, with a quiet stop when
	// the claim context was cancelled.
	prepared, err := a.preparePrompt(claim.ctx, claim.item, hostMessages)
	if err != nil {
		if host {
			return a.settleHostItem(emitCtx, claim, msgID, hostChildren, hostNotices, err)
		}
		return a.prepareFailure(emitCtx, claim, msgID, "prepare prompt", err)
	}
	if runStopped(claim.ctx) {
		if host {
			return a.settleHostItem(emitCtx, claim, msgID, hostChildren, hostNotices, claim.ctx.Err())
		}
		return a.prepareFailure(emitCtx, claim, msgID, "prepare prompt", claim.ctx.Err())
	}
	// Starting is the first durable step: the execution thread resolves,
	// the user row commits, and the pending entry is removed. A prompt
	// that cannot start never reaches the model. A first prompt on an
	// unbound, effectively empty thread binds its model's protocol here;
	// the SQL guard inside the backend keeps the write exact — it never
	// overwrites an existing binding — and the lane's single worker per
	// agent serializes prompts in-process.
	bind := promptBind(prepared.thread, prepared.cfg)
	if err := a.state.startItem(func() (*backend.ItemStart, *backend.JournalBatch, error) {
		if host {
			return a.journal.StartHostItem(claim.ctx, a.state.agentID, msgID, bind, hostDrafts, tasksOf(hostChildren))
		}
		return a.journal.StartItem(claim.ctx, a.state.agentID, msgID, bind,
			&apitypes.ModelEntry{ID: prepared.cfg.Model, ProviderID: prepared.cfg.ProviderID})
	}); err != nil {
		if host {
			return a.settleHostItem(emitCtx, claim, msgID, hostChildren, hostNotices, fmt.Errorf("persist item start: %w", err))
		}
		return a.prepareFailure(emitCtx, claim, msgID, "start item", fmt.Errorf("persist item start: %w", err))
	}
	// The one automatic recall for this Eino run: after any pre-prompt
	// maintenance shaped the history and the prompt's start is durable,
	// before model assembly. The block stays local to the run; the
	// projector attaches it to outgoing requests. Prep's records
	// exclude the prompt itself.
	memoryBlock := a.recallStage(claim.ctx, prepared.memoryReady, claim.item.content, prepared.thread.Messages)
	if host {
		// The host rows and the runs' states committed in the same write:
		// the reports are no longer pending in the registry.
		for _, child := range hostChildren {
			a.registry.Delivered(child)
		}
	}
	// The model's input is the pre-prompt history — a call left without
	// a result carried with Ava's record, never invented as an outcome,
	// never rerun — plus the incoming prompt exactly once: its row
	// committed just now, so appending it here is the same single
	// appearance the stored row carries. A host run appends its host
	// rows instead of a prompt.
	replayed := replayView(prepared.thread.Messages)
	runInput := make([]*schema.AgenticMessage, 0, len(replayed)+len(hostMessages)+1)
	runInput = append(runInput, replayed...)
	if host {
		runInput = append(runInput, hostMessages...)
	} else {
		runInput = append(runInput, schema.UserAgenticMessage(claim.item.content))
	}
	bridge, err := buildModel(claim.ctx, a.modelFactory, prepared.cfg)
	if err != nil {
		return a.setupFailure(emitCtx, claim, msgID, "build model", err)
	}
	instruction := prepared.instruction
	// The recorder owns this run's replay rows: the native assistant
	// hook writes call groups, the tool wrapper writes outcomes. Its
	// window closes on every exit from here — a setup failure must not
	// leave the recorder accepting rows after the run is over.
	rec := newRunRecorder(laneRunSink{lane: a}, msgID, emitCtx,
		a.scrubCopy, a.scrubArguments, a.hasSecret, prepared.cfg.ProviderProtocol,
		a.logger, a.state.agentID)
	if a.registry != nil {
		// A wait call's outcome transaction carries the runs it took;
		// the post-commit hook only marks them delivered.
		rec.outcomeTasks = func(invocationID string) []backend.SubagentTask {
			return a.registry.AwaitedTasks(invocationID)
		}
		rec.afterOutcome = func(invocationID string) {
			a.registry.OutcomeCommitted(a.state.agentID, invocationID)
		}
	}
	a.setRecorder(rec)
	defer rec.close()
	resolved := prepared.tools
	toolset := prepared.subagents
	// The run's subagent entries name this item and its model from here
	// on: every task they start links to the one invocation that
	// started it, and a subagent without an override inherits the
	// model this run actually resolved.
	if toolset != nil {
		toolset.bind(backend.SubagentTaskParent{AgentID: a.state.agentID, ItemID: msgID},
			&apitypes.ModelEntry{ID: prepared.cfg.Model, ProviderID: prepared.cfg.ProviderID})
	}
	if a.registry != nil {
		// The run was active through prep; the durable start clears the
		// idle-wake retry bound for this run.
		a.registry.RunStarted(a.state.agentID)
	}
	var runTools []tool.BaseTool
	if len(resolved.Impls) > 0 {
		var err error
		if runTools, err = wrapTools(rec, resolved.Impls, resolved.Infos, a.scrubCopy, a.scrubArguments); err != nil {
			return a.setupFailure(emitCtx, claim, msgID, "wrap tools", err)
		}
	}
	// The mid-loop boundary: the replay view the input was built from —
	// prompt excluded on both paths, because the read preceded
	// StartItem. Its count must be the filtered view's, or a history
	// carrying structure-only unanswered calls would cut past the
	// current prompt. The compactor is attached on every prompt,
	// empty threads included: a first run that crosses the threshold
	// compacts through the rolling fallback. The run's tool infos ride
	// the same resolution — no refetch at any checkpoint.
	// The lane logger is shared across agents; the checkpoint names the
	// owner on every line it logs.
	mlc := &midLoopCompactor{
		host:   laneCompactionHost{lane: a},
		logger: a.logger.With().Str("agent_id", a.state.agentID).Logger(),
		itemID: msgID, cfg: prepared.cfg, writeCtx: emitCtx,
		instruction: instruction, toolInfos: resolved.Infos, scrub: resolved.Scrubber,
		olderMessages:      replayed,
		olderIsSummaryOnly: len(replayed) == 1 && summarySeed(replayed[0]),
		olderPrefixCount:   len(replayed),
		pendingTokens: func() int {
			if a.registry == nil {
				return 0
			}
			return a.registry.PendingReportTokens(a.state.agentID)
		},
	}
	// The recorder and the compactor register first; the inbox drains
	// last, so host-written reports are the final state before the model
	// call — after the current tool batch.
	handlers := []adk.TypedChatModelAgentMiddleware[*schema.AgenticMessage]{rec, mlc}
	if a.registry != nil {
		handlers = append(handlers, &subagentInbox{
			reg: a.registry, agentID: a.state.agentID, runID: msgID,
			sink: laneRunSink{lane: a}, logger: a.logger,
		})
	}
	// The projector rides last: the compaction checkpoint sees the
	// unwrapped state, and only the outgoing request carries the block.
	handlers = append(handlers, &memoryProjector{
		block:       memoryBlock,
		cfg:         prepared.cfg,
		instruction: instruction,
		toolInfos:   resolved.Infos,
	})
	einoAgent, err := buildEinoAgent(claim.ctx, a.state.agentID, instruction, bridge, runTools, unknownToolHandler(rec), handlers)
	if err != nil {
		return a.setupFailure(emitCtx, claim, msgID, "build agent", err)
	}
	runner, err := buildEinoRunner(claim.ctx, einoAgent)
	if err != nil {
		return a.setupFailure(emitCtx, claim, msgID, "build runner", err)
	}

	var answer strings.Builder
	// The model receives the conversation the backend returned — prior
	// runs' replay-eligible history plus this prompt exactly once. The
	// system instruction rides the agent, so stale personas never
	// accumulate in the history itself.
	iterator := runner.Run(claim.ctx, runInput)
	// streams counts the assistant stream events drained so far;
	// streamAnswer compares it with committedGroups.
	var streams uint64
	for event, ok := iterator.Next(); ok; event, ok = iterator.Next() {
		if event.Err != nil {
			return a.failEvent(emitCtx, claim, msgID, event.Err, &answer, rec)
		}
		if event.Output == nil || event.Output.MessageOutput == nil {
			continue
		}
		// Tool turns surface as user-role result messages here and are
		// skipped; wire events and replay rows for them come from the
		// recorder and its tool wrappers, which run beside this loop.
		out := event.Output.MessageOutput
		if out.AgenticRole != schema.AgenticRoleTypeAssistant {
			continue
		}
		if out.MessageStream != nil {
			if err := a.streamAnswer(emitCtx, out.MessageStream, msgID, &answer, streams); err != nil {
				return a.failEvent(emitCtx, claim, msgID, err, &answer, rec)
			}
			streams++
			continue
		}
		if out.Message != nil {
			answer.WriteString(assistantText(out.Message))
		}
	}
	// Recording is over before settlement: a stale invocation may
	// still report its wire event, but cannot add a durable row after
	// this run's closing row.
	rec.close()
	// The answer settles: persist first so the UI's refetch cannot
	// outrun the write, then broadcast. A failed run settles through
	// failRun instead; a crash between the two leaves the user row
	// standing alone. The terminal row carries the terminal turn's text
	// and payload — earlier turns are their own recorded rows.
	draft, err := rec.terminalDraft(answer.String())
	if err != nil {
		// A terminal row without its payload would replay as Ava-written
		// text: fail the run instead of degrading the history.
		a.logger.Error().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).Msg("build terminal assistant row")
		if a.failRun(emitCtx, msgID, "build terminal assistant row: "+err.Error()) {
			return outcomeMessageFailed
		}
		return outcomeTerminalUnrecorded
	}
	return a.settleRun(emitCtx, msgID, draft, host)
}

// failEvent classifies one run error. A required-write failure wins
// over the stop check: a write racing a user stop is still a message
// failure. A stopped run settles quietly; anything else fails the run
// and pauses the queue.
func (a *UserAgent) failEvent(emitCtx context.Context, claim *runClaim, msgID string, err error, answer *strings.Builder, rec *runRecorder) runOutcome {
	rec.close()
	var rwe *requiredWriteError
	if errors.As(err, &rwe) {
		a.logger.Error().Str("error", a.scrubCopy(rwe.err.Error())).Str("agent_id", a.state.agentID).Msg("persist run message")
		if a.failRun(emitCtx, msgID, "persist run message: "+rwe.err.Error()) {
			return outcomeMessageFailed
		}
		return outcomeTerminalUnrecorded
	}
	if runStopped(claim.ctx) {
		return a.finishInterrupted(emitCtx, msgID, answer)
	}
	a.logger.Error().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).Msg("model query")
	if a.failRun(emitCtx, msgID, runError(err)) {
		return outcomeMessageFailed
	}
	return outcomeTerminalUnrecorded
}

// promptBind returns the protocol a first prompt binds its thread to:
// nil unless the loaded thread is unbound and its pre-prompt history is
// empty or a lone summary seed — the eligibility the backend's SQL
// guard enforces again inside the binding transaction.
func promptBind(thread backend.AgentThread, cfg backend.ResolvedModel) *apitypes.ProviderProtocol {
	if thread.ProviderProtocol != nil {
		return nil
	}
	if len(thread.Messages) == 0 ||
		(len(thread.Messages) == 1 && summarySeed(thread.Messages[0])) {
		proto := cfg.ProviderProtocol
		return &proto
	}
	return nil
}

// summarySeed reports whether a message is a compaction successor's
// seeded summary — the marker the replay side reads, because it sees
// whole messages only.
func summarySeed(msg *schema.AgenticMessage) bool {
	seed, _ := msg.Extra[backend.ExtraIsSummary].(bool)
	return seed
}

// setupFailure classifies a failure after the durable start: the item
// is running, so the message-level failure settles durably — and when
// even that write fails, the outcome is unrecorded and the lane halts.
// An intentional cancel (Stop or Send now before the first token) is a
// stop, not a failure.
func (a *UserAgent) setupFailure(emitCtx context.Context, claim *runClaim, msgID, site string, err error) runOutcome {
	if runStopped(claim.ctx) {
		return a.finishInterrupted(emitCtx, msgID, &strings.Builder{})
	}
	a.logger.Error().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).Msg(site)
	if a.failRun(emitCtx, msgID, err.Error()) {
		return outcomeMessageFailed
	}
	return outcomeTerminalUnrecorded
}

// prepareFailure handles any failure before the item's durable start.
// Nothing was written, so the entry stays in the queue and finish marks
// it paused (and stamps same-model queued entries); the failure is
// reported transiently. A stop here is quiet: the entry is marked
// queued again and nothing is emitted.
func (a *UserAgent) prepareFailure(emitCtx context.Context, claim *runClaim, msgID, site string, err error) runOutcome {
	return a.prepareFailureWithMessage(emitCtx, claim, msgID, site, err.Error(), err)
}

// prepareFailureWithMessage is prepareFailure with a fixed user-facing
// message and the underlying cause logged separately, so one failure
// emits one scrubbed cause line and the intended bubble.
func (a *UserAgent) prepareFailureWithMessage(emitCtx context.Context, claim *runClaim, msgID, site, message string, cause error) runOutcome {
	if runStopped(claim.ctx) {
		// The run never started: retire the replay state so a device
		// synchronizing while the worker moves on is not handed a
		// prefix naming the stopped item.
		a.clearRunPrefix()
		return outcomeStopped
	}
	a.logger.Error().Str("error", a.scrubCopy(cause.Error())).Str("agent_id", a.state.agentID).Msg(site)
	a.state.markFailureBoundary()
	a.emitError(emitCtx, a.scrubCopy(message), msgID)
	return outcomeMessageFailed
}

// settleHostItem retires a host item that never ran — it carries no
// results, or its prep or start failed — without a model call, a
// transcript row, or a visible error: the reports, when it had any, go
// back to the agent's inbox, the accepted item is cancelled, and the
// waiting entry leaves the queue. A stop during prep leaves the item
// queued, the quiet-stop path every item takes.
func (a *UserAgent) settleHostItem(emitCtx context.Context, claim *runClaim, msgID string,
	children []*liveChild, notices []backend.HostNotice, cause error) runOutcome {
	if cause != nil {
		a.logger.Warn().Str("error", a.scrubCopy(cause.Error())).Str("agent_id", a.state.agentID).Msg("host item did not start")
	}
	if children != nil || notices != nil {
		a.registry.RestoreInbox(a.state.agentID, children, notices)
	}
	if runStopped(claim.ctx) {
		a.clearRunPrefix()
		return outcomeStopped
	}
	_, err := a.state.commitAndPublish(func() (*backend.JournalBatch, error) {
		if a.journal == nil {
			return nil, errors.New("no lifecycle journal configured")
		}
		batch, err := a.journal.CancelAcceptedHostItem(emitCtx, a.state.agentID, msgID)
		if err != nil {
			return nil, err
		}
		a.state.dropActive()
		return batch, nil
	})
	if err != nil {
		a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).Msg("cancel host item")
		a.state.dropActive()
	}
	a.clearRunPrefix()
	return outcomeSucceeded
}

// runStopped separates a user stop from a real failure: the run's
// context has exactly one cancel source (the queue's interrupt), so a
// canceled context alone identifies a stop.
func runStopped(queryCtx context.Context) bool {
	return queryCtx.Err() != nil
}

// finishInterrupted ends a user-stopped run: the item settles as
// stopped, carrying whatever streamed as its answer row. A quiet stop
// commits no row at all — no error bubble, no empty assistant row: a
// stop is not a failure, the user message already stands in the
// transcript, and the next prompt is simply another user run.
func (a *UserAgent) finishInterrupted(emitCtx context.Context, msgID string, answer *strings.Builder) runOutcome {
	var drafts []backend.ThreadMessageDraft
	if answer.Len() > 0 {
		// The settlement sink applies the same scrub as mid-run rows:
		// the partial answer is persisted exactly like any other
		// assistant content, as the Ava-written text message it is.
		drafts = []backend.ThreadMessageDraft{{
			RunID:   msgID,
			Message: avaAssistantText(a.scrubCopy(answer.String())),
		}}
	}
	_, err := a.state.commitAndPublish(func() (*backend.JournalBatch, error) {
		return a.journal.FinishItem(emitCtx, a.state.agentID, msgID, apitypes.ItemStopped, "", drafts)
	})
	if err != nil {
		a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).Msg("persist stopped item")
		a.emitError(emitCtx, a.scrubCopy("persist run outcome: "+err.Error()), msgID)
		return outcomeTerminalUnrecorded
	}
	a.clearRunPrefix()
	return outcomeStopped
}

// settleRun persists the terminal answer and broadcasts the committed
// batch — the persist-before-emit ordering is what keeps the durable
// feed evidence of a recorded outcome rather than a claim. A failed
// persist settles the item as failed through failRun; when even that
// cannot commit, the outcome is unrecorded and the lane must halt.
func (a *UserAgent) settleRun(emitCtx context.Context, msgID string, draft backend.ThreadMessageDraft, host bool) runOutcome {
	// The draft is already the scrubbed stored copy — the settlement
	// sink never scrubs a second time. Only the run identity lands
	// here; settlement owns the row's role by construction.
	draft.RunID = msgID
	batch, err := a.state.commitAndPublish(func() (*backend.JournalBatch, error) {
		return a.journal.FinishItem(emitCtx, a.state.agentID, msgID, apitypes.ItemCompleted, "",
			[]backend.ThreadMessageDraft{draft})
	})
	if err != nil {
		a.logger.Error().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).Msg("persist assistant message")
		if a.failRun(emitCtx, msgID, "persist assistant message: "+err.Error()) {
			return outcomeMessageFailed
		}
		return outcomeTerminalUnrecorded
	}
	// Learning starts only after the durable commit: a failed or stopped
	// run never reaches this point, so nothing is retained for it. The
	// committed item_finished thread id is the document. A failed enqueue
	// is logged and never surfaces — the reply already stands, and the
	// queue is the only thing lost. Host items deliver subagent reports,
	// not user statements, so they never retain.
	if a.memory != nil && !host {
		documentID, ok := finishedThreadID(batch)
		if !ok {
			a.logger.Warn().Str("agent_id", a.state.agentID).
				Msg("memory retention skipped: finish batch has no thread id")
		} else if err := a.memory.EnqueueRetention(context.WithoutCancel(emitCtx),
			a.state.agentID, triggerUser, msgID, documentID); err != nil {
			a.logger.Warn().Str("error", a.scrubCopy(err.Error())).
				Str("agent_id", a.state.agentID).Msg("memory retention enqueue failed")
		}
	}
	a.clearRunPrefix()
	return outcomeSucceeded
}

// finishedThreadID returns the thread id from the batch's item_finished
// event, if any.
func finishedThreadID(batch *backend.JournalBatch) (string, bool) {
	if batch == nil {
		return "", false
	}
	for _, ev := range batch.Events {
		if ev.Kind == apitypes.LifecycleItemFinished && ev.ThreadID != "" {
			return ev.ThreadID, true
		}
	}
	return "", false
}

// beginRun resets the replay state for a new run; a synchronizing
// device receives whatever streams from here on.
func (a *UserAgent) beginRun(msgID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runMsgID = msgID
	a.runPrefix.Reset()
	a.committedGroups = 0
	a.recorder = nil
	a.runScrub = nil
	a.runAPIKey = ""
	a.runSeq.Store(0)
}

// setRecorder installs the run's recorder for prefix snapshots; nil at
// run end.
func (a *UserAgent) setRecorder(rec *runRecorder) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recorder = rec
}

// clearRunPrefix retires the replay state at run end, before the
// closing event goes out.
func (a *UserAgent) clearRunPrefix() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runPrefix.Reset()
	a.runMsgID = ""
	a.recorder = nil
	a.runScrub = nil
	a.runAPIKey = ""
}

// dropCommittedPrefix retires committed turns' text from the replay
// prefix: those rows ride the journal now, so a mid-run snapshot must
// not repeat them. The generation bump also stops the committed turn's
// own stream — whose drain may still be flushing — from re-extending
// the prefix after the cut. countGroup marks an assistant tool-call
// group commit: the count lands atomically with the cut, so a drain
// starting after its own group committed never extends the prefix.
// Same locks as the streaming flush's cut.
func (a *UserAgent) dropCommittedPrefix(countGroup bool) {
	a.state.snapMu.Lock()
	defer a.state.snapMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runPrefix.Reset()
	a.runPrefixGen++
	if countGroup {
		a.committedGroups++
	}
}

// noteMidLoopRotation records that the live run's prompt row is
// durably placed by the committed rotation — referenced into the
// successor (ordinary) or left in its earlier segment (rolling). The
// queue snapshot stops naming the user row, so a reconnecting device's
// restored live prefix cannot insert the original submission again at
// the tail: the canonical projection already carries or precedes it.
// The caller runs it inside the rotation's publication boundary,
// before the refresh event exists, so no snapshot can observe the
// stale id after it.
func (a *UserAgent) noteMidLoopRotation() {
	a.state.mu.Lock()
	a.state.userMsgID = ""
	a.state.mu.Unlock()
}

// streamAnswer relays one streamed answer in coalesced deltas and
// accumulates the text for the final message event; each flush also
// extends the replay prefix mid-run joins receive. streams is how many
// assistant stream events the run drained before this one: a drain
// whose own group already committed (the model node commits before
// delivering its event) still flows to live connections but never
// re-extends the prefix. Recv blocks, so it runs beside the loop and
// the flush window can fire while the stream is quiet. A join between a
// chunk's arrival and its flush is safe: the unflushed text can only
// enqueue after the join's backlog, so it arrives as subsequent chunks
// — never lost, never duplicated.
func (a *UserAgent) streamAnswer(ctx context.Context, stream *schema.StreamReader[*schema.AgenticMessage], msgID string, answer *strings.Builder, streams uint64) error {
	defer stream.Close()

	type recvResult struct {
		chunk *schema.AgenticMessage
		err   error
	}
	// Buffered so a recv never blocks the reader while the loop is
	// flushing: coalescing is the ticker's and the byte cap's job.
	recv := make(chan recvResult, 8)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			chunk, err := stream.Recv()
			select {
			case recv <- recvResult{chunk: chunk, err: err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	var pending strings.Builder
	// The prefix carries only this turn's text while it is still
	// uncommitted: a turn whose rows committed before or during this
	// drain rides the journal, so its chunks keep flowing to live
	// connections but stop extending the replay prefix. Both readings
	// share one lock section with the commit's cut, so neither is stale.
	a.mu.Lock()
	gen := a.runPrefixGen
	extend := a.committedGroups <= streams
	a.mu.Unlock()
	flush := func() {
		if pending.Len() == 0 {
			return
		}
		delta := pending.String()
		pending.Reset()
		// The prefix extension, its sequence, and the frame share one cut
		// under snapMu, so a device registering mid-run receives text
		// and sequence that agree — never a chunk it already has in the
		// prefix, never a hole. The cut is deliberately not pubMu: a
		// journal write must never queue behind streaming frames.
		a.state.snapMu.Lock()
		a.mu.Lock()
		if extend && a.runPrefixGen == gen {
			a.runPrefix.WriteString(delta)
		}
		a.mu.Unlock()
		// The sequence is stream-local: a synchronizing device compares
		// it with the prefix's last sequence and reconnects on a gap
		// instead of displaying torn text.
		seq := a.runSeq.Add(1)
		_ = a.state.conns.WriteJSON(ctx, wstypes.Event{
			Type:    wstypes.EventTypeMessageChunk,
			AgentID: a.state.agentID,
			Data:    wstypes.MessageChunkEvent{ID: msgID, Delta: delta, Seq: seq},
		})
		a.state.snapMu.Unlock()
	}
	// The reasoning flag covers the whole stream: on while reasoning
	// tokens arrive, off once the answer or the stream ends. The
	// buffered tail flushes before that closing status.
	defer a.setReasoning(false)
	defer flush()

	ticker := time.NewTicker(streamCoalesceWindow)
	defer ticker.Stop()
	for {
		select {
		case r := <-recv:
			if r.err != nil {
				if errors.Is(r.err, io.EOF) {
					return nil
				}
				return r.err
			}
			if r.chunk == nil {
				continue
			}
			// The flag is a transition signal, not a per-token pulse:
			// setReasoning broadcasts only when the value changes, so
			// these calls cost one status frame per phase change. A
			// status-only chunk carries neither text nor reasoning.
			text, reasoning := agenticChunkText(r.chunk)
			if text != "" {
				a.setReasoning(false)
			} else if reasoning {
				a.setReasoning(true)
			}
			if text == "" {
				continue
			}
			answer.WriteString(text)
			pending.WriteString(text)
			if pending.Len() >= streamCoalesceBytes {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

// LaneStatus snapshots the worker onto the wire type. Locks are
// taken and released in order — worker flags, then queue data — and
// never held across a broadcaster call.
func (a *UserAgent) LaneStatus() wstypes.LaneStatus {
	if a == nil {
		return wstypes.LaneStatus{}
	}
	a.mu.Lock()
	working := a.working
	reasoning := a.reasoning
	compacting := a.compacting
	a.mu.Unlock()

	return wstypes.LaneStatus{
		// Process liveness, not a per-worker signal: a live root
		// context means this process still owns the lane. exit()
		// settles the final status by reporting the worker gone;
		// Drain is what cancels the root context.
		Active:     a.state.rootCtx.Err() == nil,
		Working:    working,
		Reasoning:  reasoning,
		Compacting: compacting,
		Model:      a.state.activeModelID(),
	}
}

// setWorking flips the run-in-progress flag and, on change, tells the
// lane's connections.
func (a *UserAgent) setWorking(working bool) {
	a.mu.Lock()
	if a.working == working {
		a.mu.Unlock()
		return
	}
	a.working = working
	a.mu.Unlock()
	_ = a.state.conns.WriteJSON(a.state.rootCtx, wstypes.Event{
		Type:    wstypes.EventTypeLaneStatus,
		AgentID: a.state.agentID,
		Data:    a.LaneStatus(),
	})
}

// setCompacting flips the auto-compaction flag and, on change, tells
// the lane's connections.
func (a *UserAgent) setCompacting(compacting bool) {
	a.mu.Lock()
	if a.compacting == compacting {
		a.mu.Unlock()
		return
	}
	a.compacting = compacting
	a.mu.Unlock()
	_ = a.state.conns.WriteJSON(a.state.rootCtx, wstypes.Event{
		Type:    wstypes.EventTypeLaneStatus,
		AgentID: a.state.agentID,
		Data:    a.LaneStatus(),
	})
}

// setReasoning flips the model-reasoning flag and, on change, tells
// the lane's connections.
func (a *UserAgent) setReasoning(reasoning bool) {
	a.mu.Lock()
	if a.reasoning == reasoning {
		a.mu.Unlock()
		return
	}
	a.reasoning = reasoning
	a.mu.Unlock()
	_ = a.state.conns.WriteJSON(a.state.rootCtx, wstypes.Event{
		Type:    wstypes.EventTypeLaneStatus,
		AgentID: a.state.agentID,
		Data:    a.LaneStatus(),
	})
}
