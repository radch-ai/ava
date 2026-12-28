package agent

// The mid-loop compaction middleware: between two completed turns of
// one running prompt, it measures the next request against the
// resolved window and — at the threshold — summarizes the selected
// range with the shared engine and rotates the thread under the
// running item. The checkpoint runs inside the model node, after every
// outcome of the last turn is durable and before the next request:
// the hook's synchronous contract. Failure before commit degrades to
// the unchanged context; cancellation aborts the run through its
// normal stop path. One operation per checkpoint — no same-checkpoint
// re-estimation after a rotation.

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/utils"
)

// midLoopCompactThreshold is the whole-context share of the resolved
// window at which the mid-loop rotation runs. The remaining share is
// the common policy headroom for both baseline sources — no extra
// reserve is added to either side of the comparison.
const midLoopCompactThreshold = 80 // percent of the resolved window

// compactionHost is what one mid-loop checkpoint needs from its lane:
// the compaction flag it broadcasts while summarizing, the summarizer,
// the commit boundary a rotation lands in, the rotation itself, and
// the bookkeeping that follows it. The user lane (laneCompactionHost)
// and the child entry (taskCompactionHost) each supply one; the
// checkpoint is one implementation for both.
type compactionHost interface {
	setCompacting(bool)
	summarize(ctx context.Context, cfg backend.ResolvedModel, msgs []*schema.AgenticMessage, scrub *backend.Scrubber) (string, error)
	// commit runs fn inside the lane's commit boundary — the user lane
	// publishes the batch fn returns; the child entry has nothing to
	// publish.
	commit(fn func() (*backend.JournalBatch, error)) error
	rotateMidRun(ctx context.Context, itemID, summary string, retain backend.MidRunRetainMode) (*backend.JournalBatch, error)
	// noteRotation records that the rotation committed, inside the same
	// commit boundary.
	noteRotation()
	scrubCopy(string) string
}

// laneCompactionHost adapts the user lane to the checkpoint.
type laneCompactionHost struct{ lane *UserAgent }

func (h laneCompactionHost) setCompacting(v bool) { h.lane.setCompacting(v) }

func (h laneCompactionHost) summarize(ctx context.Context, cfg backend.ResolvedModel,
	msgs []*schema.AgenticMessage, scrub *backend.Scrubber) (string, error) {
	return h.lane.summarizeForCompaction(ctx, cfg, msgs, scrub)
}

func (h laneCompactionHost) commit(fn func() (*backend.JournalBatch, error)) error {
	_, err := h.lane.state.commitAndPublish(fn)
	return err
}

func (h laneCompactionHost) rotateMidRun(ctx context.Context, itemID, summary string,
	retain backend.MidRunRetainMode) (*backend.JournalBatch, error) {
	_, batch, err := h.lane.journal.RotateThreadMidRun(ctx, h.lane.state.agentID, itemID, summary, retain)
	return batch, err
}

func (h laneCompactionHost) noteRotation() { h.lane.noteMidLoopRotation() }

func (h laneCompactionHost) scrubCopy(s string) string { return h.lane.scrubCopy(s) }

// taskCompactionHost adapts the child entry: the rotation lands in the
// task's own thread chain and nothing is broadcast — the parent hears
// of the child through its registry reports.
type taskCompactionHost struct {
	tasks   TaskStore
	task    backend.SubagentTask
	scrub   func(string) string
	factory ModelFactory
}

func (taskCompactionHost) setCompacting(bool) {}

func (h taskCompactionHost) summarize(ctx context.Context, cfg backend.ResolvedModel,
	msgs []*schema.AgenticMessage, scrub *backend.Scrubber) (string, error) {
	return summarize(ctx, h.factory, cfg, msgs, scrub)
}

func (taskCompactionHost) commit(fn func() (*backend.JournalBatch, error)) error {
	_, err := fn()
	return err
}

func (h taskCompactionHost) rotateMidRun(ctx context.Context, _, summary string,
	retain backend.MidRunRetainMode) (*backend.JournalBatch, error) {
	return nil, h.tasks.RotateSubagentTaskThread(ctx, h.task, summary, retain)
}

func (taskCompactionHost) noteRotation() {}

func (h taskCompactionHost) scrubCopy(s string) string { return h.scrub(s) }

// midLoopCompactor is one running prompt's checkpoint. Everything it
// needs was resolved at run setup — no per-checkpoint refetch,
// re-resolution, or history re-read.
type midLoopCompactor struct {
	adk.TypedBaseChatModelAgentMiddleware[*schema.AgenticMessage]
	host     compactionHost
	logger   zerolog.Logger
	itemID   string
	cfg      backend.ResolvedModel
	writeCtx context.Context
	scrub    *backend.Scrubber

	// instruction and toolInfos are the run's own framing terms: the
	// estimator mirrors the request shape the provider measured.
	instruction string
	toolInfos   []*schema.ToolInfo

	// olderMessages is the pre-prompt boundary captured at run setup —
	// the ordinary path's summary range, reused without a refetch.
	olderMessages []*schema.AgenticMessage
	// olderIsSummaryOnly reports a boundary that is already only a
	// seeded compaction summary: rolling fallback applies.
	olderIsSummaryOnly bool
	// olderPrefixCount is the message count ahead of the prompt at
	// run start; the boundary the context replacement cuts at.
	olderPrefixCount int
	// checkAtBoundary lets a lane with no pre-prompt compaction step
	// measure its first model call too: state.Messages then carries the
	// persona frames, the replayed history, and the new prompt, so the
	// saved count sits exactly behind the boundary. The parent lane
	// leaves it false because preparePrompt already measured that
	// request.
	checkAtBoundary bool
	// pendingTokens, when set, measures what the agent's before-model
	// inbox hook will append after this checkpoint (reports that landed
	// during the current tool batch): the budget counts them even though
	// they are not in state.Messages yet.
	pendingTokens func() int
}

// BeforeModelRewriteState runs at the checkpoint: measure, maybe
// summarize and rotate, and replace the in-memory context so the next
// request of the SAME item continues in the successor.
func (m *midLoopCompactor) BeforeModelRewriteState(
	ctx context.Context,
	state *adk.TypedChatModelAgentState[*schema.AgenticMessage],
	_ *adk.TypedModelContext[*schema.AgenticMessage],
) (context.Context, *adk.TypedChatModelAgentState[*schema.AgenticMessage], error) {
	if m == nil || m.host == nil || state == nil {
		return ctx, state, nil
	}
	// Unknown capacity skips the percentage policy — no invented
	// window. No completed turn yet means prep under the claim owns
	// this boundary (or there is nothing to measure). The
	// boundary is expressed in state.Messages indexes: the saved
	// count is a replay-message count, and the checkpoint list
	// carries the persona frames ahead of that view.
	window := m.cfg.ContextWindowTokens
	boundary := m.boundary(state)
	if window <= 0 || len(state.Messages) <= boundary {
		return ctx, state, nil
	}
	pending := 0
	if m.pendingTokens != nil {
		pending = m.pendingTokens()
	}
	firstCheck := m.checkAtBoundary || pending > 0
	if len(state.Messages) == boundary+1 && !firstCheck {
		return ctx, state, nil
	}
	m.checkAtBoundary = false

	// The baseline is the latest completed main-model response's
	// reported usage; the estimator substitutes only when the provider
	// reported none. The delta is what was appended after that
	// response — the new tool results, counted exactly once. At a lane's
	// first checkpoint with no completed response (a replayed thread
	// carrying no assistant row), measure the whole request instead.
	last := -1
	for i := len(state.Messages) - 1; i >= 0; i-- {
		if state.Messages[i] != nil && state.Messages[i].Role == schema.AgenticRoleTypeAssistant {
			last = i
			break
		}
	}
	baseline, delta := 0, 0
	if last < 0 {
		if !firstCheck {
			return ctx, state, nil
		}
		baseline = estimateWireTokens(m.instruction, m.toolInfos, m.wireMessages(state.Messages))
	} else {
		if usage := state.Messages[last].ResponseMeta; usage != nil && usage.TokenUsage != nil &&
			usage.TokenUsage.TotalTokens > 0 {
			baseline = usage.TokenUsage.TotalTokens
		} else {
			baseline = estimateWireTokens(m.instruction, m.toolInfos, m.wireMessages(state.Messages[:last+1]))
		}
		delta = estimateWireTokens("", nil, state.Messages[last+1:])
	}
	if (baseline+delta+pending)*100 < window*midLoopCompactThreshold {
		return ctx, state, nil
	}

	// Range selection: the saved older prefix when one exists beyond a
	// seeded summary; rolling fallback otherwise.
	var (
		selected []*schema.AgenticMessage
		retain   backend.MidRunRetainMode
	)
	ordinary := !m.olderIsSummaryOnly && len(m.olderMessages) > 0
	cut := m.boundary(state)
	if ordinary {
		selected = m.olderMessages
		retain = backend.RetainCurrentRun
	} else {
		// The latest native batch: the last assistant message that
		// declared calls, plus everything after it. The checkpoint's
		// turn shape guarantees it exists.
		b := -1
		for i := len(state.Messages) - 1; i >= 0; i-- {
			msg := state.Messages[i]
			if msg != nil && msg.Role == schema.AgenticRoleTypeAssistant && len(functionToolCalls(msg)) > 0 {
				b = i
				break
			}
		}
		if b < 0 {
			return ctx, state, nil
		}
		// Never rewrite an unchanged summary with no new material
		// beyond it — the selected range must outgrow the boundary.
		if b <= m.boundary(state) {
			return ctx, state, nil
		}
		selected = state.Messages[:b]
		retain = backend.RetainLatestBatch
		cut = b
	}

	// The summarization runs outside the storage transaction and the
	// publication lock, under the compacting flag the lane already
	// broadcasts. The defer mirrors pre-prompt prep's bracket:
	// any exit — degrade, stop, or success — clears the flag.
	m.host.setCompacting(true)
	defer m.host.setCompacting(false)
	summary, err := m.host.summarize(ctx, m.cfg, selected, m.scrub)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, errSummaryStopped) {
			// Cancellation never degrades into more work: the run
			// settles through its stop path.
			return ctx, state, ctx.Err()
		}
		m.logger.Error().Str("error", m.host.scrubCopy(err.Error())).
			Msg("mid-loop compaction degraded; run continues unchanged")
		return ctx, state, nil
	}

	// The rotation commits under the lane's commit boundary, on the
	// write context: a stop racing the transaction lands as
	// stop-after-commit, never a half-state.
	if err := m.host.commit(func() (*backend.JournalBatch, error) {
		batch, err := m.host.rotateMidRun(m.writeCtx, m.itemID, summary, retain)
		if err != nil {
			return nil, err
		}
		m.host.noteRotation()
		return batch, nil
	}); err != nil {
		if runStopped(ctx) {
			return ctx, state, ctx.Err()
		}
		m.logger.Error().Str("error", m.host.scrubCopy(err.Error())).
			Msg("mid-loop rotation failed; run continues unchanged")
		return ctx, state, nil
	}

	// Replace the in-memory context: the persona frames, then the
	// seeded summary ahead of the retained tail (the prompt and its
	// turns for ordinary, the latest batch for rolling). The
	// framework persists this state; the next request of the same
	// item runs against it.
	//
	// The seed is a user-role continuation frame, matching the durable
	// seeded row in the successor: every model request must carry a
	// user-role message, and a summary is continuation context, not an
	// assistant answer.
	prefix := state.Messages[:m.personaPrefixLen(state)]
	kept := make([]*schema.AgenticMessage, 0, len(prefix)+1+len(state.Messages)-cut)
	kept = append(kept, prefix...)
	kept = append(kept, schema.UserAgenticMessage(summary))
	kept = append(kept, state.Messages[cut:]...)
	state.Messages = kept
	// The boundary is now the seeded summary alone: a later checkpoint
	// of this run takes rolling fallback against it.
	m.olderPrefixCount = 1
	m.olderIsSummaryOnly = true
	m.olderMessages = nil
	return ctx, state, nil
}

// personaPrefixLen counts the leading system frames the runner puts
// ahead of the replay view: the agent's instruction. They are not
// replay messages and are never rewritten by compaction.
func (m *midLoopCompactor) personaPrefixLen(state *adk.TypedChatModelAgentState[*schema.AgenticMessage]) int {
	offset := 0
	for offset < len(state.Messages) {
		msg := state.Messages[offset]
		if msg == nil || msg.Role != schema.AgenticRoleTypeSystem {
			break
		}
		offset++
	}
	return offset
}

// forgetOlderJoined drops a saved joined request from the fixed older
// prefix when the inbox moves its stale replayed copy to the live tail:
// the compaction boundary must follow the reordered state so the cut
// keeps the current request and does not summarize the moved row.
func (m *midLoopCompactor) forgetOlderJoined(invocationID string) {
	if m == nil || invocationID == "" || len(m.olderMessages) == 0 {
		return
	}
	kept := make([]*schema.AgenticMessage, 0, len(m.olderMessages))
	removed := 0
	for _, msg := range m.olderMessages {
		if msg != nil && msg.Role == schema.AgenticRoleTypeUser {
			if id, ok := msg.Extra[backend.ExtraParentInvocation].(string); ok && id == invocationID {
				removed++
				continue
			}
		}
		kept = append(kept, msg)
	}
	if removed == 0 {
		return
	}
	m.olderMessages = kept
	m.olderPrefixCount -= removed
	if m.olderPrefixCount < 0 {
		m.olderPrefixCount = 0
	}
	m.olderIsSummaryOnly = len(kept) == 1 && summarySeed(kept[0])
}

// wireMessages strips the leading system instruction frames when
// estimateWireTokens receives that same instruction separately; state
// carries the persona frame, so counting it in both places double-counts
// the instruction.
func (m *midLoopCompactor) wireMessages(msgs []*schema.AgenticMessage) []*schema.AgenticMessage {
	if m.instruction == "" {
		return msgs
	}
	i := 0
	for i < len(msgs) && msgs[i] != nil && msgs[i].Role == schema.AgenticRoleTypeSystem {
		i++
	}
	return msgs[i:]
}

// boundary is the state.Messages index where the current run's
// retained tail starts: the persona frames plus the saved
// replay-message count.
func (m *midLoopCompactor) boundary(state *adk.TypedChatModelAgentState[*schema.AgenticMessage]) int {
	return m.personaPrefixLen(state) + m.olderPrefixCount
}

// estimateWireTokens measures one request slice the way the pre-prompt
// estimator frames a whole context: instruction, tool definitions,
// per-message overhead, message content, and the assistant call
// groups' name+arguments — the same visible input/output boundary a
// provider's total usage covers. Exposed reasoning rides the wire with
// the assistant's content, so it counts too; the durable records the
// pre-prompt estimator measures never carry any. Measuring a delta passes
// an empty instruction and no tools.
func estimateWireTokens(instruction string, infos []*schema.ToolInfo, msgs []*schema.AgenticMessage) int {
	total := utils.EstimateTokens(instruction)
	for _, info := range infos {
		raw, _ := json.Marshal(info)
		total += utils.EstimateTokens(string(raw))
	}
	for _, msg := range msgs {
		if msg == nil {
			continue
		}
		total += utils.EstimateTokens(wireText(msg)) + perMessageOverheadTokens
	}
	return total
}
