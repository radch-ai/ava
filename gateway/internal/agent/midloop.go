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

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/utils"
)

// midLoopCompactThreshold is the whole-context share of the resolved
// window at which the mid-loop rotation runs. The remaining share is
// the common policy headroom for both baseline sources — no extra
// reserve is added to either side of the comparison.
const midLoopCompactThreshold = 80 // percent of the resolved window

// midLoopCompactor is one running prompt's checkpoint. Everything it
// needs was resolved at run setup — no per-checkpoint refetch,
// re-resolution, or history re-read.
type midLoopCompactor struct {
	adk.TypedBaseChatModelAgentMiddleware[*schema.AgenticMessage]
	lane    *UserAgent
	itemID  string
	cfg     backend.ResolvedModel
	emitCtx context.Context
	scrub   *backend.Scrubber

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
}

// BeforeModelRewriteState runs at the checkpoint: measure, maybe
// summarize and rotate, and replace the in-memory context so the next
// request of the SAME item continues in the successor.
func (m *midLoopCompactor) BeforeModelRewriteState(
	ctx context.Context,
	state *adk.TypedChatModelAgentState[*schema.AgenticMessage],
	_ *adk.TypedModelContext[*schema.AgenticMessage],
) (context.Context, *adk.TypedChatModelAgentState[*schema.AgenticMessage], error) {
	if m == nil || m.lane == nil || state == nil || m.lane.journal == nil {
		return ctx, state, nil
	}
	// Unknown capacity skips the percentage policy — no invented
	// window. No completed turn yet means the pre-prompt check
	// owns this boundary (or there is nothing to measure). The
	// boundary is expressed in state.Messages indexes: the saved
	// count is a replay-message count, and the checkpoint list
	// carries the persona frames ahead of that view.
	window := m.cfg.ContextWindowTokens
	if window <= 0 || len(state.Messages) <= m.boundary(state)+1 {
		return ctx, state, nil
	}

	// The baseline is the latest completed main-model response's
	// reported usage; the estimator substitutes only when the provider
	// reported none. The delta is what was appended after that
	// response — the new tool results, counted exactly once.
	last := -1
	for i := len(state.Messages) - 1; i >= 0; i-- {
		if state.Messages[i] != nil && state.Messages[i].Role == schema.AgenticRoleTypeAssistant {
			last = i
			break
		}
	}
	if last < 0 {
		return ctx, state, nil
	}
	baseline := 0
	if usage := state.Messages[last].ResponseMeta; usage != nil && usage.TokenUsage != nil &&
		usage.TokenUsage.TotalTokens > 0 {
		baseline = usage.TokenUsage.TotalTokens
	} else {
		baseline = estimateWireTokens(m.instruction, m.toolInfos, state.Messages[:last+1])
	}
	delta := estimateWireTokens("", nil, state.Messages[last+1:])
	if (baseline+delta)*100 < window*midLoopCompactThreshold {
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
	// broadcasts. The defer mirrors the pre-prompt checker's bracket:
	// any exit — degrade, stop, or success — clears the flag.
	m.lane.setCompacting(true)
	defer m.lane.setCompacting(false)
	summary, err := m.lane.summarizeForCompaction(ctx, m.cfg, selected, m.scrub)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, errSummaryStopped) {
			// Cancellation never degrades into more work: the run
			// settles through its stop path.
			return ctx, state, ctx.Err()
		}
		m.lane.logger.Error().Str("error", m.lane.scrubCopy(err.Error())).
			Str("agent_id", m.lane.state.agentID).Msg("mid-loop compaction degraded; run continues unchanged")
		return ctx, state, nil
	}

	// The rotation commits under the publication boundary, on the
	// emit context: a stop racing the transaction lands as
	// stop-after-commit, never a half-state.
	if _, err := m.lane.state.commitAndPublish(func() (*backend.JournalBatch, error) {
		_, batch, err := m.lane.journal.RotateThreadMidRun(
			m.emitCtx, m.lane.state.agentID, m.itemID, summary, retain)
		if err != nil {
			return nil, err
		}
		// Inside the publication boundary: dropping the snapshot's
		// user-row id before the batch publishes means no sync_ready
		// can observe the stale id after the refresh event exists.
		m.lane.noteMidLoopRotation()
		return batch, nil
	}); err != nil {
		if runStopped(ctx) {
			return ctx, state, ctx.Err()
		}
		m.lane.logger.Error().Str("error", m.lane.scrubCopy(err.Error())).
			Str("agent_id", m.lane.state.agentID).Msg("mid-loop rotation failed; run continues unchanged")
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
