package agent

// Automatic memory injection: one bounded wait for pending extraction,
// one recall, and a request-local block immediately before the current
// input. The block exists only in outgoing model requests; it is never a
// durable row and never re-enters retention.

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/utils"
)

const (
	// memoryWaitBudget bounds how long the next prompt waits for the
	// previous turn's extraction; the wait is skipped when nothing is
	// pending.
	memoryWaitBudget = 2 * time.Second
	memoryWaitPoll   = 50 * time.Millisecond
	// memoryRecentTurns is the small user/assistant window composed
	// into the recall query beside the current prompt.
	memoryRecentTurns = 6
	// triggerUser is the trusted invocation origin for a WebSocket
	// prompt; scheduled and delegated callers supply their own.
	triggerUser = "user"
)

// recallStage runs the one automatic recall for this Eino run after a
// bounded wait for pending extraction. The block it returns is run
// state only: the projector attaches it to each outgoing model
// request, and nothing durable ever sees it.
func (a *UserAgent) recallStage(ctx context.Context, ready bool, prompt string, records []*schema.AgenticMessage) string {
	if !ready {
		return ""
	}
	a.waitForPendingMemory(ctx)

	block, err := a.memory.RecallForTurn(ctx, a.state.agentID, prompt, recentMemoryTurns(records))
	if err != nil {
		// Memory is a supplement: an unavailable lookup never fails the
		// turn, and never pretends to have matched nothing.
		a.logger.Debug().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
			Msg("memory recall unavailable for this turn")
		return ""
	}
	if len(block.Unavailable) > 0 {
		// A failed bank is not an empty one: keep the distinction
		// observable even though the turn proceeds without it.
		a.logger.Debug().Strs("banks", block.Unavailable).Str("agent_id", a.state.agentID).
			Msg("memory bank unavailable for this turn")
	}
	if strings.TrimSpace(block.Text) == "" {
		return ""
	}
	return block.Text
}

// memoryProjector attaches the run's recalled block to each outgoing
// model request, immediately before the current prompt — or before
// the user-side continuation frame of a rolling rewrite that replaced
// it. The rewrite is forwarded unchanged; only the wire input grows.
// With a known context window, each call re-fits the block to the
// request it is about to send.
type memoryProjector struct {
	adk.TypedBaseChatModelAgentMiddleware[*schema.AgenticMessage]
	block       string
	cfg         backend.ResolvedModel
	instruction string
	toolInfos   []*schema.ToolInfo
}

// WrapModel returns the model wrapped so every Generate/Stream call
// carries the projected input. The run's recall result is reused; no
// model call re-recalls.
func (p *memoryProjector) WrapModel(_ context.Context, m model.BaseModel[*schema.AgenticMessage], _ *adk.TypedModelContext[*schema.AgenticMessage]) (model.BaseModel[*schema.AgenticMessage], error) {
	if p == nil || strings.TrimSpace(p.block) == "" {
		return m, nil
	}
	return &projectedModel{
		BaseModel:   m,
		block:       p.block,
		window:      p.cfg.ContextWindowTokens,
		instruction: p.instruction,
		toolInfos:   p.toolInfos,
	}, nil
}

// projectedModel is the per-request wire input with the memory block;
// the wrapped model sees nothing else change.
type projectedModel struct {
	model.BaseModel[*schema.AgenticMessage]
	block       string
	window      int
	instruction string
	toolInfos   []*schema.ToolInfo
}

func (m *projectedModel) Generate(ctx context.Context, input []*schema.AgenticMessage, opts ...model.Option) (*schema.AgenticMessage, error) {
	block := fitMemoryBlock(m.block, m.window, m.instruction, m.toolInfos, input)
	if block == "" {
		return m.BaseModel.Generate(ctx, input, opts...)
	}
	return m.BaseModel.Generate(ctx, withMemoryBlock(input, block), opts...)
}

func (m *projectedModel) Stream(ctx context.Context, input []*schema.AgenticMessage, opts ...model.Option) (*schema.StreamReader[*schema.AgenticMessage], error) {
	block := fitMemoryBlock(m.block, m.window, m.instruction, m.toolInfos, input)
	if block == "" {
		return m.BaseModel.Stream(ctx, input, opts...)
	}
	return m.BaseModel.Stream(ctx, withMemoryBlock(input, block), opts...)
}

// fitMemoryBlock sizes the block against the request it is about to
// ride: with a known window, the whole projected wire estimate must
// stay under the same 80% margin the mid-loop check uses, leaving
// generation headroom. Whole facts are dropped from the block's end;
// when not even the smallest block fits, it is omitted.
func fitMemoryBlock(block string, window int, instruction string, toolInfos []*schema.ToolInfo, input []*schema.AgenticMessage) string {
	if window <= 0 || block == "" {
		return block
	}
	// A projected block is one extra text message; the rest of the
	// request's estimate is identical for every candidate.
	remaining := window*midLoopCompactThreshold/100 -
		estimateWireTokens(instruction, toolInfos, input) - perMessageOverheadTokens
	if remaining <= 0 {
		return ""
	}
	if utils.EstimateTokens(block) <= remaining {
		return block
	}
	// The automatic block's framing: open line, preamble line, facts,
	// close line. Drop one fact per pass, keeping the framing intact.
	const framingLines = 3
	lines := strings.Split(block, "\n")
	for end := len(lines) - 2; end >= framingLines; end-- {
		candidate := strings.Join(lines[:end], "\n") + "\n" + lines[len(lines)-1]
		if utils.EstimateTokens(candidate) <= remaining {
			return candidate
		}
	}
	return ""
}

// withMemoryBlock adds the block immediately before the current prompt
// or rolling continuation frame. Tool outcomes also have the user role
// in AgenticMessage; inserting between a call and its result breaks the
// native sequence, so they are never insertion points.
func withMemoryBlock(input []*schema.AgenticMessage, block string) []*schema.AgenticMessage {
	for i := len(input) - 1; i >= 0; i-- {
		if !memoryUserInput(input[i]) {
			continue
		}
		out := make([]*schema.AgenticMessage, 0, len(input)+1)
		out = append(out, input[:i]...)
		out = append(out, schema.UserAgenticMessage(block))
		return append(out, input[i:]...)
	}
	return input
}

func memoryUserInput(msg *schema.AgenticMessage) bool {
	if msg == nil || msg.Role != schema.AgenticRoleTypeUser {
		return false
	}
	var text bool
	for _, block := range msg.ContentBlocks {
		if block == nil {
			continue
		}
		if block.FunctionToolResult != nil {
			return false
		}
		text = text || block.UserInputText != nil
	}
	return text
}

// waitForPendingMemory polls until nothing is extracting or the
// queue-based window ends. The window is measured from the batch's
// original queue time and never extends on a later prompt or retry.
// One wait covers whatever is pending, and the turn proceeds with
// whatever is ready.
func (a *UserAgent) waitForPendingMemory(ctx context.Context) {
	deadline := time.Now().Add(memoryWaitBudget)
	for time.Now().Before(deadline) {
		waitCtx, cancel := context.WithDeadline(ctx, deadline)
		queuedAt, err := a.memory.LatestPendingMemoryQueuedAt(waitCtx, a.state.agentID)
		cancel()
		if err != nil || queuedAt.IsZero() {
			return
		}
		if queuedDeadline := queuedAt.Add(memoryWaitBudget); queuedDeadline.Before(deadline) {
			deadline = queuedDeadline
		}
		if !time.Now().Before(deadline) {
			return
		}
		timer := time.NewTimer(min(memoryWaitPoll, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// recentMemoryTurns projects visible text from pre-prompt history.
// The incoming prompt is separate on both handoff and direct runs.
func recentMemoryTurns(records []*schema.AgenticMessage) []apitypes.MemoryTurn {
	turns := make([]apitypes.MemoryTurn, 0, min(len(records), memoryRecentTurns))
	for i := len(records) - 1; i >= 0 && len(turns) < memoryRecentTurns; i-- {
		msg := records[i]
		if msg == nil {
			continue
		}
		role := msg.Role
		var text string
		switch {
		case role == schema.AgenticRoleTypeAssistant:
			text = assistantText(msg)
		case memoryUserInput(msg):
			text = userText(msg)
			if summarySeed(msg) {
				role = schema.AgenticRoleTypeAssistant
			}
		}
		if text = strings.TrimSpace(text); text != "" {
			turns = append(turns, apitypes.MemoryTurn{Role: string(role), Text: text})
		}
	}
	slices.Reverse(turns)
	return turns
}
