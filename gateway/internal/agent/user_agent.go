package agent

import (
	"context"
	"encoding/json"
	"errors"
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
	// StartItem resolves the execution thread and commits a prompt's
	// user row with the transition; a non-nil bind stores the resolved
	// model's provider protocol on the thread in the same transaction.
	StartItem(ctx context.Context, agentID, itemID string, bind *apitypes.ProviderProtocol) (*backend.ItemStart, *backend.JournalBatch, error)
	// RecordToolStarted records an invocation's intent before it runs.
	RecordToolStarted(ctx context.Context, agentID, itemID, invocationID, callID, name, args string) (*backend.JournalBatch, error)
	// RecordToolFinished commits an invocation's outcome row.
	RecordToolFinished(ctx context.Context, agentID, itemID, invocationID, result string, errText *string) (*backend.JournalBatch, error)
	// AppendItemMessages commits a started item's nonterminal rows.
	AppendItemMessages(ctx context.Context, agentID, itemID string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error)
	// FinishItem settles the item with its one terminal outcome and any
	// final rows.
	FinishItem(ctx context.Context, agentID, itemID, outcome, reason string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error)
	// FailUnstartedItem settles an accepted item that never started:
	// one failed outcome and event, no thread row, no binding change.
	FailUnstartedItem(ctx context.Context, agentID, itemID, reason string) (*backend.JournalBatch, error)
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

// runOutcome classifies a settled run for the queue: only
// outcomeMessageFailed pauses automatic dispatch.
type runOutcome int

const (
	outcomeSucceeded runOutcome = iota
	outcomeStopped
	outcomeToolFailed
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
	Logger zerolog.Logger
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
	// auto-compaction's summarization call in flight — the pre-prompt
	// checker's or a mid-loop rotation's. All guarded by mu.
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
	runSeq       atomic.Int64
	recorder     *runRecorder

	onExit         func(*UserAgent)
	logger         zerolog.Logger
	resolveModel   ModelResolver
	getAgentConfig AgentConfigSource
	tools          AgentToolsFunc
	activeThreadID ActiveThreadIDSource
	getAgentThread AgentThreadSource
	journal        LifecycleJournal
	// memory is the conversation-memory seam; nil means off.
	memory MemorySeam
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
		state:          opts.State,
		logger:         opts.Logger,
		resolveModel:   opts.ResolveModel,
		getAgentConfig: opts.GetAgentConfig,
		tools:          opts.Tools,
		activeThreadID: opts.ActiveThreadID,
		getAgentThread: opts.GetAgentThread,
		journal:        opts.Journal,
		memory:         opts.Memory,
		onExit:         opts.OnExit,
	}

	go a.loop()
	return a
}

// scrubCopy sanitizes one observable copy of tool-call content: the
// live run's resolved scrubber (the agent's servers' known values
// plus the pattern battery) when tools resolved, the pattern battery
// alone otherwise, then the run's provider key by exact value. Never
// fails the run.
func (a *UserAgent) scrubCopy(content string) string {
	if content == "" {
		return content
	}
	scrub, key := a.scrubber()
	var sanitized string
	if scrub == nil {
		sanitized = fanOutScrubber(content)
	} else {
		sanitized, _ = scrub.ScrubString(content)
	}
	return redactExact(sanitized, key)
}

// scrubArguments sanitizes one JSON tool-argument string on its way to
// storage or the wire: the structured walk decodes escaped spellings a
// flat scan cannot see (`\u0063anary`), and anything that is not
// exactly one JSON value takes the escape-aware flat path. Dispatched
// arguments stay byte-identical; only the observable copies change.
func (a *UserAgent) scrubArguments(raw string) string {
	if raw == "" {
		return raw
	}
	scrub, key := a.scrubber()
	if scrub == nil {
		scrub = backend.NewPatternScrubber()
	}
	if out, _, ok := scrub.ScrubJSON(raw); ok {
		return redactExact(out, key)
	}
	sanitized, _ := scrub.ScrubEscaped(raw)
	return redactExact(sanitized, key)
}

// minOpaqueSecretRunes is the shortest known value a write guard treats
// as a secret in opaque data. Shorter values — an MCP env DEBUG=1, a
// local endpoint key — match call IDs, statuses, and base64 signatures
// by coincidence; they are still redacted from ordinary text.
const minOpaqueSecretRunes = 16

// hasSecret reports whether a marshaled message still carries a
// high-confidence credential in a field that must stay unchanged. The
// run's scrubber knows the provider key (see scrubber), so JSON text is
// inspected per string and an escaped spelling counts; short known
// values are ignored here while still redacted from text.
func (a *UserAgent) hasSecret(content string) bool {
	if content == "" {
		return false
	}
	scrub, _ := a.scrubber()
	if scrub == nil {
		scrub = backend.NewPatternScrubber()
	}
	dec := json.NewDecoder(strings.NewReader(content))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return len(scrub.HighConfidenceFindingsIn(content, minOpaqueSecretRunes)) > 0
	}
	return len(scrub.HighConfidenceFindingsIn(tree, minOpaqueSecretRunes)) > 0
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
	if a.recorder != nil {
		prefix.Invocations = a.recorder.snapshotInvocations()
	}
	return prefix
}

func (a *UserAgent) loop() {
	for {
		var handoff *prePromptHandoff
		if peeked := a.state.peekClaimable(); peeked != nil &&
			peeked.kind == wstypes.QueueItemKindPrompt {
			handoff = a.runPrePromptCheck(peeked)
		}
		claim := a.state.claim()
		if claim == nil {
			// Nothing may run now — paused, drained, or empty. Exit
			// outright: the transcript lives in the backend's thread
			// store, and runnable work respawns a worker on arrival.
			a.exit()
			return
		}
		if handoff != nil && !handoff.matches(claim) {
			// A send-now overtook the checked item, or rebound its
			// selection while the checker measured: the claim runs
			// unchecked — the same benign one-off degradation as any
			// checker seam failure; its own claim was never peeked.
			// No recheck here: running the checker after the claim
			// installs checking while the run context is live, and a
			// stop or send-now in that window would cancel the claimed
			// prompt instead of skipping automation.
			handoff = nil
		}
		a.setWorking(true)
		outcome := a.processRun(claim, handoff)
		a.setWorking(false)
		// finish reports whether more work may run now; its false
		// arm is claim's own nil predicate, so the worker retires
		// here instead of paying another claim round to learn it.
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

// processRun runs exactly one claimed item: persist its prompt, read
// the conversation the backend owns, run the model, and settle —
// assembled, or whatever streamed when the item was stopped. A
// non-nil handoff carries the pre-prompt checker's single read and
// resolutions; the run then performs no second fetch or resolution.
// The returned outcome drives the queue's pause gate.
func (a *UserAgent) processRun(claim *runClaim, handoff *prePromptHandoff) runOutcome {
	msgID := claim.item.id
	entry := claim.item.model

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

	// The seams a prompt needs are required up front, like the journal:
	// resolve, thread-pointer, history, and start. The resolver is
	// immutable after construction, read directly like every other seam.
	if a.journal == nil {
		a.logger.Error().Str("agent_id", a.state.agentID).Msg("lane has no lifecycle journal")
		a.failRun(emitCtx, msgID, "no lifecycle journal configured", "")
		return outcomeMessageFailed
	}
	if a.resolveModel == nil {
		a.logger.Error().Str("agent_id", a.state.agentID).Msg("lane has no model resolver")
		return a.preStartFailure(emitCtx, claim, msgID, "resolve model", errors.New("no model resolver configured"))
	}
	if a.activeThreadID == nil || a.getAgentThread == nil {
		a.logger.Error().Str("agent_id", a.state.agentID).Msg("lane has no thread source")
		return a.preStartFailure(emitCtx, claim, msgID, "resolve active thread", errors.New("no thread source configured"))
	}
	// Resolve and read the thread BEFORE the prompt row commits: the
	// pre-prompt history the input builds from, plus the binding the
	// check decides against. A checker handoff replaces both reads with
	// the pair it measured — the same instances, fetched before the
	// claim, without the prompt (its row commits only at StartItem).
	var (
		thread backend.AgentThread
		cfg    backend.ResolvedModel
		err    error
	)
	if handoff != nil {
		thread, cfg = handoff.thread, handoff.cfg
	} else {
		cfg, err = a.resolveModel(claim.ctx, entry)
		if err != nil {
			return a.preStartFailure(emitCtx, claim, msgID, "resolve model", err)
		}
		var threadID string
		threadID, err = a.activeThreadID(claim.ctx, a.state.agentID)
		if err != nil {
			return a.preStartFailure(emitCtx, claim, msgID, "resolve active thread", err)
		}
		thread, err = a.getAgentThread(claim.ctx, a.state.agentID, threadID)
		if err != nil {
			return a.preStartFailure(emitCtx, claim, msgID, "load conversation history", err)
		}
	}
	// The provider credential is a known value for this run: observable
	// copies redact it exactly, whatever the pattern battery misses.
	a.setRunAPIKey(cfg.APIKey)
	// The one protocol check, before any history leaves or any row
	// changes: a bound thread accepts only its own protocol's models.
	// The failure settles exactly like any other pre-start failure —
	// nothing was written, the binding stands, and the item is settled
	// terminally instead of being left accepted for a restart to
	// resurrect.
	if err := checkThreadProtocol(thread.ProviderProtocol, cfg); err != nil {
		return a.preStartFailure(emitCtx, claim, msgID, "thread protocol", err)
	}
	// One assembly decision drives both memory surfaces: the recall
	// stage runs only while ready, and the memory tools are advertised
	// while enabled. A pre-prompt handoff already made that decision;
	// the no-handoff path performs the one lookup here.
	var memoryEnabled, memoryReady bool
	if handoff != nil {
		memoryEnabled, memoryReady = handoff.memoryEnabled, handoff.memoryReady
	} else if a.memory != nil {
		memoryEnabled, memoryReady = a.memory.MemoryStatus(claim.ctx)
	}
	// The replay view, computed once: a call left without a result
	// stays with Ava's record after it, so the mid-loop cut and the
	// request agree on one view.
	replayed := replayView(thread.Messages)
	// Starting is the first durable step: the execution thread resolves,
	// the user row commits, and the item is running before any model or
	// tool work. A prompt that cannot start never reaches the model. A
	// first prompt on an unbound, effectively empty thread binds its
	// model's protocol here; the SQL guard inside the backend keeps the
	// write exact — it never overwrites an existing binding — and the
	// lane's single worker per agent serializes prompts in-process.
	bind := promptBind(thread, cfg)
	if err := a.state.startItem(func() (*backend.ItemStart, *backend.JournalBatch, error) {
		return a.journal.StartItem(claim.ctx, a.state.agentID, msgID, bind)
	}); err != nil {
		a.logger.Error().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).Msg("start item")
		a.failRun(emitCtx, msgID, "persist item start: "+err.Error(), "")
		return outcomeMessageFailed
	}
	// The one automatic recall for this Eino run: after any pre-prompt
	// maintenance shaped the history and the prompt's start is durable,
	// before model assembly. The block stays local to the run; the
	// projector attaches it to outgoing requests. The pre-prompt records
	// are the same on both paths and exclude the prompt itself.
	memoryBlock := a.recallStage(claim.ctx, memoryReady, claim.item.content, thread.Messages)
	// The model's input is the pre-prompt history — a call left without
	// a result carried with Ava's record, never invented as an outcome,
	// never rerun — plus the incoming prompt exactly once: its row
	// committed just now, so appending it here is the same single
	// appearance the handoff path has always had.
	runInput := replayed
	runInput = append(runInput, schema.UserAgenticMessage(claim.item.content))
	bridge, err := createModel(claim.ctx, cfg)
	if err != nil {
		return a.setupFailure(emitCtx, claim, msgID, "build model", err)
	}
	// The persona is fetched per run: config edits apply to the next
	// prompt without lane churn. A missing config or a failed read
	// fails open — a persona-less answer beats none, unlike the
	// resolver, where no model means no answer at all — but the tool
	// call notices section is Ava's, not the agent's: the read failure
	// still builds the rule-only prompt. The checker's instruction rides
	// the handoff instead.
	var instruction string
	if handoff != nil {
		instruction = handoff.instruction
	} else if a.getAgentConfig != nil {
		cfg, err := a.getAgentConfig(claim.ctx, a.state.agentID)
		if err != nil {
			a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
				Msg("fetch agent config; run proceeds without persona")
			instruction = BuildSystemPrompt(nil)
		} else {
			instruction = BuildSystemPrompt(cfg)
		}
	}
	// The recorder owns this run's replay rows: the native assistant
	// hook writes call groups, the tool wrapper writes outcomes. Its
	// window closes on every exit from here — a setup failure must not
	// leave the recorder accepting rows after the run is over.
	rec := newRunRecorder(a, msgID, emitCtx)
	rec.protocol = cfg.ProviderProtocol
	a.setRecorder(rec)
	defer rec.close()
	// Tools arrive through their own seam — permissions and global
	// switches already applied, ready to wrap; the bound backend seam
	// always includes the internal read tool, so only an unbound seam
	// runs a tool-less run. A failed read or an unreadable manifest
	// fails the run. A stop during setup is not a failure.
	var resolved backend.RunTools
	if handoff != nil {
		resolved = handoff.tools
		// The run's scrubber rides the same resolution, empty toolset
		// included: known values and implementations come from one
		// pass, and a tool-less run must not fall back to the pattern
		// battery over its seam's scrubber.
		a.setRunScrubber(resolved.Scrubber, cfg.APIKey)
	} else if a.tools != nil {
		fetched, err := a.tools(claim.ctx, a.state.agentID, triggerUser, memoryEnabled)
		if err != nil {
			return a.setupFailure(emitCtx, claim, msgID, "resolve tools", err)
		}
		resolved = fetched
		// The run's scrubber rides the same resolution, empty toolset
		// included: known values and implementations come from one
		// pass, and a tool-less run must not fall back to the pattern
		// battery over its seam's scrubber.
		a.setRunScrubber(resolved.Scrubber, cfg.APIKey)
	}
	var runTools []tool.BaseTool
	if len(resolved.Impls) > 0 {
		var err error
		if runTools, err = a.wrapTools(rec, resolved); err != nil {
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
	mlc := &midLoopCompactor{
		lane: a, itemID: msgID, cfg: cfg, emitCtx: emitCtx,
		instruction: instruction, toolInfos: resolved.Infos, scrub: resolved.Scrubber,
		olderMessages:      replayed,
		olderIsSummaryOnly: len(replayed) == 1 && summarySeed(replayed[0]),
		olderPrefixCount:   len(replayed),
	}
	handlers := []adk.TypedChatModelAgentMiddleware[*schema.AgenticMessage]{rec, mlc}
	// The projector rides last: the compaction checkpoint sees the
	// unwrapped state, and only the outgoing request carries the block.
	handlers = append(handlers, &memoryProjector{
		block:       memoryBlock,
		cfg:         cfg,
		instruction: instruction,
		toolInfos:   resolved.Infos,
	})
	einoAgent, err := buildEinoAgent(claim.ctx, a.state.agentID, instruction, bridge, runTools, handlers)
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
			if err := a.streamAnswer(emitCtx, out.MessageStream, msgID, &answer); err != nil {
				return a.failEvent(emitCtx, claim, msgID, err, &answer, rec)
			}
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
		if a.failRun(emitCtx, msgID, "build terminal assistant row: "+err.Error(), "") {
			return outcomeMessageFailed
		}
		return outcomeTerminalUnrecorded
	}
	return a.settleRun(emitCtx, msgID, draft)
}

// failEvent classifies one run error. A required-write failure wins
// over the stop check: a write racing a user stop is still a message
// failure. A stopped run settles quietly; anything else fails the
// run (tool-attributed failures do not pause the queue).
func (a *UserAgent) failEvent(emitCtx context.Context, claim *runClaim, msgID string, err error, answer *strings.Builder, rec *runRecorder) runOutcome {
	rec.close()
	var rwe *requiredWriteError
	if errors.As(err, &rwe) {
		a.logger.Error().Str("error", a.scrubCopy(rwe.err.Error())).Str("agent_id", a.state.agentID).Msg("persist run message")
		if a.failRun(emitCtx, msgID, "persist run message: "+rwe.err.Error(), "") {
			return outcomeMessageFailed
		}
		return outcomeTerminalUnrecorded
	}
	if runStopped(claim.ctx) {
		return a.finishInterrupted(emitCtx, msgID, answer)
	}
	a.logger.Error().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).Msg("model query")
	text, toolName := runError(err)
	if a.failRun(emitCtx, msgID, text, toolName) {
		// A tool-attributed failure already shows on its own row and
		// must not pause the queue.
		if toolName != "" {
			return outcomeToolFailed
		}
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
// An intentional cancel (a send-now reservation landing before the
// first token) is a stop, not a failure.
func (a *UserAgent) setupFailure(emitCtx context.Context, claim *runClaim, msgID, site string, err error) runOutcome {
	if runStopped(claim.ctx) {
		return a.finishInterrupted(emitCtx, msgID, &strings.Builder{})
	}
	a.logger.Error().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).Msg(site)
	if a.failRun(emitCtx, msgID, err.Error(), "") {
		return outcomeMessageFailed
	}
	return outcomeTerminalUnrecorded
}

// preStartFailure settles a failure that precedes the durable start.
// The item is settled terminally — never left accepted, where a
// restart would resurrect a prompt the model can never serve — with
// one item_finished event and no thread row: nothing was written, the
// binding stands, and the transient error frame carries the cause.
// A settlement that cannot commit halts the lane like any unrecorded
// terminal outcome. A stop here is the quiet stop: the prompt never
// ran, so it stays queued exactly as a crash between the two would
// leave it.
func (a *UserAgent) preStartFailure(emitCtx context.Context, claim *runClaim, msgID, site string, err error) runOutcome {
	if runStopped(claim.ctx) {
		// The run never started: retire the replay state so a device
		// synchronizing while the worker moves on is not handed a
		// prefix naming the stopped item.
		a.clearRunPrefix()
		return outcomeStopped
	}
	a.logger.Error().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).Msg(site)
	message := a.scrubCopy(err.Error())
	if a.journal != nil {
		if _, jerr := a.state.commitAndPublish(func() (*backend.JournalBatch, error) {
			return a.journal.FailUnstartedItem(emitCtx, a.state.agentID, msgID, message)
		}); jerr != nil {
			a.logger.Warn().Str("error", a.scrubCopy(jerr.Error())).Str("agent_id", a.state.agentID).Msg("persist item outcome")
			a.emitError(emitCtx, message, "", msgID)
			return outcomeTerminalUnrecorded
		}
	}
	a.emitError(emitCtx, message, "", msgID)
	return outcomeMessageFailed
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
		a.emitError(emitCtx, a.scrubCopy("persist run outcome: "+err.Error()), "", msgID)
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
func (a *UserAgent) settleRun(emitCtx context.Context, msgID string, draft backend.ThreadMessageDraft) runOutcome {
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
		if a.failRun(emitCtx, msgID, "persist assistant message: "+err.Error(), "") {
			return outcomeMessageFailed
		}
		return outcomeTerminalUnrecorded
	}
	// Learning starts only after the durable commit: a failed or stopped
	// run never reaches this point, so nothing is retained for it. The
	// committed item_finished thread id is the document. A failed enqueue
	// is logged and never surfaces — the reply already stands, and the
	// queue is the only thing lost.
	if a.memory != nil {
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
// the prefix after the cut. Same locks as the streaming flush's cut.
func (a *UserAgent) dropCommittedPrefix() {
	a.state.snapMu.Lock()
	defer a.state.snapMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runPrefix.Reset()
	a.runPrefixGen++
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
// extends the replay prefix mid-run joins receive. Recv blocks, so
// it runs beside the loop and the flush window can fire while the
// stream is quiet. A join between a chunk's arrival and its flush is
// safe: the unflushed text can only enqueue after the join's backlog,
// so it arrives as subsequent chunks — never lost, never duplicated.
func (a *UserAgent) streamAnswer(ctx context.Context, stream *schema.StreamReader[*schema.AgenticMessage], msgID string, answer *strings.Builder) error {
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
	// uncommitted: a turn whose rows committed mid-drain rides the
	// journal, so its chunks keep flowing to live connections but stop
	// extending the replay prefix.
	a.mu.Lock()
	gen := a.runPrefixGen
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
		if a.runPrefixGen == gen {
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
