package agent

// The detached child entry: a subagent task runs the same Eino
// ChatModelAgent/ReAct loop the user lane runs, over its own private
// task thread and its own instruction, model, and tools. It is started
// by the parent's task tool and returns there at once; the child runs
// free of the parent's cancel (the registry's Stop is the only cancel)
// and reports through the registry when its turn ends. Every turn is
// the same construction: one recorder over the task sink, the capture
// wrapper, the mid-loop compactor, and the child inbox that reads
// requests the parent sent to the live turn.

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

// subagentSetup is the immutable half a parent run shares across calls
// to one subagent: the resolved runtime, the connected model, and the
// composed instruction. Every call still builds its own agent,
// recorder, and wrappers — Eino freezes the handlers into an agent at
// its first run, so a shared agent would share a recorder.
type subagentSetup struct {
	runtime backend.SubagentRuntime
	bridge  model.BaseModel[*schema.AgenticMessage]
	// name is the display name the parent turn advertised for this
	// subagent (its SubagentRef snapshot): a rename mid-turn changes only
	// the list text of later turns, never this turn's envelopes, pill or
	// host results.
	name        string
	instruction string
	// scrub sanitizes every persisted and returned copy; scrubArgs the
	// JSON tool arguments through the structured walk; hasSecret guards
	// the fields a scrub must leave unchanged. All three work with the
	// child's own known secrets, its model's key, and the pattern
	// battery — the same redaction the user lane installs per run.
	scrub     func(string) string
	scrubArgs func(string) string
	hasSecret func(string) bool
}

// subagentID is the subagent's immutable id as the runtime resolved it.
func (s *subagentSetup) subagentID() string {
	if s.runtime.Config == nil {
		return ""
	}
	return s.runtime.Config.ID
}

// displayName is the display name the parent turn advertised for this
// subagent, falling back to the runtime's name and then the id when no
// snapshot name was set.
func (s *subagentSetup) displayName() string {
	if s.name != "" {
		return s.name
	}
	if s.runtime.Config == nil {
		return ""
	}
	if name := s.runtime.Config.Name; name != "" {
		return name
	}
	return s.runtime.Config.ID
}

type setupCell struct {
	once  sync.Once
	setup *subagentSetup
	err   error
}

// setupCache resolves each subagent's setup at most once per parent run
// and shares the outcome — success or failure — across concurrent and
// repeated calls. It dies with the run.
type setupCache struct {
	source  SubagentRuntimeSource
	factory ModelFactory
	mu      sync.Mutex
	cells   map[string]*setupCell
}

func newSetupCache(source SubagentRuntimeSource, factory ModelFactory) *setupCache {
	return &setupCache{source: source, factory: factory, cells: make(map[string]*setupCell)}
}

func (c *setupCache) get(ctx context.Context, ref backend.SubagentRef, inherited *apitypes.ModelEntry) (*subagentSetup, error) {
	c.mu.Lock()
	cell, ok := c.cells[ref.ID]
	if !ok {
		cell = &setupCell{}
		c.cells[ref.ID] = cell
	}
	c.mu.Unlock()
	cell.once.Do(func() {
		cell.setup, cell.err = buildSubagentSetup(ctx, c.factory, c.source, ref.ID, ref.Name, inherited)
	})
	return cell.setup, cell.err
}

// buildSubagentSetup resolves one subagent's runtime and connects its
// model. Nothing here runs the child: an unused entry never reaches it.
// name is the parent turn's advertised display name for the subagent.
func buildSubagentSetup(ctx context.Context, factory ModelFactory, source SubagentRuntimeSource,
	subagentID, name string, inherited *apitypes.ModelEntry) (*subagentSetup, error) {
	if source == nil {
		return nil, errors.New("subagent runtime source is not bound")
	}
	runtime, err := source(ctx, subagentID, inherited)
	if err != nil {
		return nil, err
	}
	bridge, err := buildModel(ctx, factory, runtime.Model)
	if err != nil {
		return nil, fmt.Errorf("subagent %q: build model: %w", subagentID, err)
	}
	// The observable-copy sanitizer trio: the child's own known values
	// over the pattern battery when it resolved none, extended with its
	// model's key — the same construction the user lane runs per run.
	scrubbers := newRunScrubber(runtime.Tools.Scrubber, runtime.Model.APIKey)
	return &subagentSetup{
		runtime:     runtime,
		bridge:      bridge,
		name:        name,
		instruction: appendMcpServers(subagentInstruction(runtime.Config), runtime.Tools.Servers),
		scrub:       scrubbers.copy,
		scrubArgs:   scrubbers.arguments,
		hasSecret:   scrubbers.hasSecret,
	}, nil
}

// subagentInstruction composes a subagent's prompt fields through the
// same composer the user lane uses: Soul, Operating Instructions, and
// Tool Guidance. A subagent carries no user information, and its
// caller-facing description is routing text for the parent, never part
// of its own instruction.
func subagentInstruction(cfg *apitypes.SubagentConfigWithIdentity) string {
	if cfg == nil {
		return ""
	}
	return BuildSystemPrompt(&apitypes.AgentConfig{
		AgentEditableFields: apitypes.AgentEditableFields{
			Soul:                  cfg.Soul,
			OperatingInstructions: cfg.OperatingInstructions,
			ToolsContext:          cfg.ToolsContext,
		},
	})
}

// taskRunSink is the child entry's recording sink: one child run's
// rows commit into its private task through the task store. Nothing is
// published — the parent hears of the run through its registry report —
// so the commit boundary is the write itself.
type taskRunSink struct {
	store TaskStore
	task  backend.SubagentTask
}

func (s taskRunSink) AppendRunMessages(ctx context.Context, _ string, msgs []backend.ThreadMessageDraft, committed func()) error {
	if err := s.store.AppendSubagentTaskMessages(ctx, s.task, msgs); err != nil {
		return err
	}
	if committed != nil {
		committed()
	}
	return nil
}

func (s taskRunSink) RecordToolStarted(ctx context.Context, _, invocationID, callID, name, args string, committed func()) error {
	if err := s.store.RecordSubagentTaskToolStarted(ctx, s.task, invocationID, callID, name, args); err != nil {
		return err
	}
	if committed != nil {
		committed()
	}
	return nil
}

func (s taskRunSink) RecordToolFinished(ctx context.Context, _, invocationID, result string, errText *string, _ []backend.SubagentTask, committed func()) error {
	if err := s.store.RecordSubagentTaskToolFinished(ctx, s.task, invocationID, result, errText); err != nil {
		return err
	}
	if committed != nil {
		committed()
	}
	return nil
}

// childInput is what one child turn runs over: the durable task run,
// the task's saved thread loaded before this turn's request row lands
// (empty for a fresh task), the request's model-facing text, and
// whether that request still has to be appended to the replay — false
// when the saved thread already ends with it.
type childInput struct {
	task          backend.SubagentTask
	prior         backend.AgentThread
	request       string
	appendRequest bool
	// savedInvocations names the saved joined request rows already moved to
	// the end of this turn's replay; they are excluded from the older
	// compaction prefix but remain in model input in durable order.
	savedInvocations []string
}

// withoutSavedInvocations returns prior history without the joined rows
// already placed at the end of the current turn's replay, so compaction
// summarizes only the older prefix.
func withoutSavedInvocations(replayed []*schema.AgenticMessage, invocations []string) []*schema.AgenticMessage {
	wanted := make(map[string]struct{}, len(invocations))
	for _, id := range invocations {
		if id != "" {
			wanted[id] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return replayed
	}
	kept := make([]*schema.AgenticMessage, 0, len(replayed))
	for _, msg := range replayed {
		if msg != nil && msg.Role == schema.AgenticRoleTypeUser {
			if id, ok := msg.Extra[backend.ExtraParentInvocation].(string); ok {
				if _, found := wanted[id]; found {
					continue
				}
			}
		}
		kept = append(kept, msg)
	}
	return kept
}

// startChild registers one live child turn in the registry and runs it
// detached from the parent's tool call: the parent's cancel never
// reaches the child (only the registry's Stop cancels it), and its
// identity and turn come from the bound parent and the task. The setup
// is shared with the parent turn's other children of the same subagent.
func startChild(ctx context.Context, set *subagentToolset, setup *subagentSetup, in childInput) (*liveChild, error) {
	parent, _ := set.boundParent()
	childCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	child := &liveChild{
		AgentID:      parent.AgentID,
		ExecutionID:  in.task.ExecutionID,
		RunNo:        in.task.RunNo,
		SubagentID:   setup.subagentID(),
		SubagentName: setup.displayName(),
		// The pill shows the initial prompt; it is an observable copy,
		// so it carries the scrubbed text like every stored or shown copy.
		Prompt: setup.scrub(in.request),
		Model:  setup.runtime.Model.Model,
		scrub:  setup.scrub,
		cancel: cancel,
		Done:   make(chan struct{}),
	}
	track, err := set.reg.TrackChild()
	if err != nil {
		cancel()
		_ = set.tasks.StopSubagentTaskRun(context.WithoutCancel(ctx), in.task, err.Error())
		return nil, err
	}
	if err := set.reg.Add(child); err != nil {
		cancel()
		track()
		_ = set.tasks.StopSubagentTaskRun(context.WithoutCancel(ctx), in.task, err.Error())
		return nil, err
	}
	go func() {
		defer track()
		runChild(childCtx, set, child, setup, in)
	}()
	return child, nil
}

// runChild runs one detached child turn to settlement and then starts
// the next turn for requests that joined the turn unread.
func runChild(ctx context.Context, set *subagentToolset, child *liveChild, setup *subagentSetup, in childInput) {
	inbox := &childInbox{reg: set.reg, child: child, tasks: set.tasks, task: in.task}
	if runChildTurn(ctx, set, child, setup, in, inbox) == childStopped {
		return
	}
	startJoinedTurn(context.WithoutCancel(ctx), set, child, setup, inbox.accountedJoins)
}

// childTurnOutcome tells runChild whether the turn settled (a report or
// a failure was recorded; unread joined requests may start the next
// turn) or was stopped (the child is gone).
type childTurnOutcome int

const (
	childSettled childTurnOutcome = iota
	childStopped
)

// stopTaskReason maps a task save failure that means the subagent is
// no longer available to the calling agent to the stop reason the turn
// records: the child stops at its next save with no report.
func stopTaskReason(err error) (string, bool) {
	switch {
	case errors.Is(err, backend.ErrSubagentUnavailable):
		return taskStoppedByDisable, true
	case errors.Is(err, backend.ErrUnknownTask):
		return taskStoppedByDelete, true
	}
	return "", false
}

// runChildTurn runs one child turn over the task's private thread: the
// same Eino loop, recorder, capture wrapper, and mid-loop protection as
// the user lane, over the child's own instruction, model, and tools.
// Settlement is the two-write finish: the turn's rows and finish record
// (EndSubagentTaskRun) commit first, and its report becomes ready for
// the parent last. A stopped turn settles as stopped with no report; a
// turn whose end write cannot land is settled without one too, so no
// report is ever announced that could not be marked.
func runChildTurn(ctx context.Context, set *subagentToolset, child *liveChild, setup *subagentSetup, in childInput, inbox *childInbox) childTurnOutcome {
	writeCtx := context.WithoutCancel(ctx)
	task := in.task
	name := setup.displayName()
	sink := taskRunSink{store: set.tasks, task: task}
	rec := newRunRecorder(sink, task.RunID(), writeCtx, setup.scrub, setup.scrubArgs, setup.hasSecret,
		setup.runtime.Model.ProviderProtocol, set.logger, child.AgentID)
	result := func(status, body string) backend.SubagentTaskResult {
		return backend.SubagentTaskResult{
			ParentAgentID: child.AgentID, ExecutionID: task.ExecutionID, RunNo: task.RunNo,
			SubagentID: child.SubagentID, Subagent: name, Status: status, Body: body,
		}
	}
	// settleStopped ends the turn as stopped with reason and no report.
	// writeRow false is the deleted-task case: its row is already gone.
	settleStopped := func(reason string, writeRow bool) childTurnOutcome {
		rec.close()
		if writeRow {
			if err := set.tasks.StopSubagentTaskRun(writeCtx, task, reason); err != nil {
				set.logger.Warn().Err(err).Str("execution_id", task.ExecutionID).Msg("stop subagent task run")
			}
		}
		set.reg.Settled(child, "stopped", reason)
		return childStopped
	}
	stopped := func() childTurnOutcome {
		reason, _ := set.reg.StopReason(child)
		return settleStopped(reason, true)
	}
	// settleFailed records a failed turn: the cause commits as the run's
	// reason, and only a committed row is announced as a report. A
	// failed end write leaves the row for the boot check, which marks it
	// interrupted; releasing waiters carries that same status, never a
	// failed outcome the row does not hold. A stop that reached the turn
	// first wins over the failure.
	settleFailed := func(cause string) childTurnOutcome {
		rec.close()
		if err := set.tasks.EndSubagentTaskRun(writeCtx, task, cause, nil); err != nil {
			set.logger.Error().Err(err).Str("execution_id", task.ExecutionID).Msg("end failed subagent task run")
			if reason, ok := stopTaskReason(err); ok {
				return settleStopped(reason, reason == taskStoppedByDisable)
			}
			set.reg.Settled(child, "interrupted", cause)
			return childSettled
		}
		if !set.reg.ReportReady(child, result("failed", cause)) {
			return stopped()
		}
		return childSettled
	}
	settleError := func(err error) childTurnOutcome {
		if reason, ok := stopTaskReason(err); ok {
			return settleStopped(reason, reason == taskStoppedByDisable)
		}
		return settleFailed(rec.cleanCopy(cleanToolError(err)))
	}
	runTools, err := wrapTools(rec, setup.runtime.Tools.Impls, setup.runtime.Tools.Infos, setup.scrub, setup.scrubArgs)
	if err != nil {
		return settleError(err)
	}
	replayed := replayView(in.prior.Messages)
	older := replayed
	runInput := make([]*schema.AgenticMessage, 0, len(replayed)+1)
	if in.appendRequest {
		// The stored turn row carries the child scrubber's copy; live
		// input uses that same copy so replay matches what the model saw.
		runInput = append(runInput, replayed...)
		runInput = append(runInput, schema.UserAgenticMessage(setup.scrub(in.request)))
	} else {
		runInput = append(runInput, replayed...)
		if len(in.savedInvocations) > 0 {
			older = withoutSavedInvocations(replayed, in.savedInvocations)
		} else if len(older) > 0 {
			older = older[:len(older)-1]
		}
	}
	handlers := []adk.TypedChatModelAgentMiddleware[*schema.AgenticMessage]{rec}
	var compactor *midLoopCompactor
	if setup.runtime.Model.ContextWindowTokens > 0 {
		compactor = &midLoopCompactor{
			host:               taskCompactionHost{tasks: set.tasks, task: task, scrub: setup.scrub, factory: set.cache.factory},
			logger:             set.logger.With().Str("agent_id", child.AgentID).Str("execution_id", task.ExecutionID).Logger(),
			itemID:             task.RunID(),
			cfg:                setup.runtime.Model,
			writeCtx:           writeCtx,
			scrub:              setup.runtime.Tools.Scrubber,
			instruction:        setup.instruction,
			toolInfos:          setup.runtime.Tools.Infos,
			olderMessages:      older,
			olderIsSummaryOnly: len(older) == 1 && summarySeed(older[0]),
			olderPrefixCount:   len(older),
			// No pre-prompt compaction step exists for a child turn:
			// the first model call is measured at the boundary too.
			checkAtBoundary: true,
		}
	}
	// The inbox drains before the checkpoint: joined requests are then
	// part of state.Messages (and bound to the durable thread tail) and
	// the budget measures them directly, rather than as pending tokens.
	inbox.writeCtx = writeCtx
	inbox.compactor = compactor
	handlers = append(handlers, inbox)
	if compactor != nil {
		handlers = append(handlers, compactor)
	}
	einoAgent, err := buildEinoAgent(ctx, child.SubagentID, setup.instruction, setup.bridge, runTools, unknownToolHandler(rec), handlers)
	if err != nil {
		return settleError(err)
	}
	runner, err := buildEinoRunner(ctx, einoAgent)
	if err != nil {
		return settleError(err)
	}
	var terminalText string
	terminal := false
	iterator := runner.Run(ctx, runInput)
	for event, ok := iterator.Next(); ok; event, ok = iterator.Next() {
		if event.Err != nil {
			if runStopped(ctx) {
				return stopped()
			}
			return settleError(event.Err)
		}
		if event.Action != nil && event.Action.Interrupted != nil {
			return settleFailed(rec.cleanCopy("interrupted subagent runs cannot resume"))
		}
		if event.Output == nil || event.Output.MessageOutput == nil {
			continue
		}
		out := event.Output.MessageOutput
		msg := out.Message
		if out.IsStreaming {
			assembled, err := out.GetMessage()
			if err != nil {
				if runStopped(ctx) {
					return stopped()
				}
				return settleError(fmt.Errorf("read the child's answer: %w", err))
			}
			msg = assembled
		}
		if out.AgenticRole == schema.AgenticRoleTypeAssistant && msg != nil && len(functionToolCalls(msg)) == 0 {
			terminalText = assistantText(msg)
			terminal = true
		}
	}
	if !terminal {
		if runStopped(ctx) {
			return stopped()
		}
		return settleFailed(rec.cleanCopy("the child ended without a final report"))
	}
	draft, err := rec.terminalDraft(terminalText)
	if err != nil {
		rec.close()
		return settleFailed(rec.cleanCopy(err.Error()))
	}
	rec.close()
	// A stop that landed after the final answer but before the report is
	// announced still ends the turn as stopped: the stop call answered
	// stopped, and no report follows.
	if _, isStopped := set.reg.StopReason(child); isStopped {
		return stopped()
	}
	if err := set.tasks.EndSubagentTaskRun(writeCtx, task, "", []backend.ThreadMessageDraft{draft}); err != nil {
		set.logger.Error().Err(err).Str("execution_id", task.ExecutionID).Msg("end subagent task run")
		if reason, ok := stopTaskReason(err); ok {
			return settleStopped(reason, reason == taskStoppedByDisable)
		}
		set.reg.Settled(child, "interrupted", rec.cleanCopy(cleanToolError(err)))
		return childSettled
	}
	if _, isStopped := set.reg.StopReason(child); isStopped {
		return stopped()
	}
	report := assistantText(draft.Message)
	if !set.reg.ReportReady(child, result("completed", backend.BoundHandoffText(report))) {
		return stopped()
	}
	return childSettled
}
