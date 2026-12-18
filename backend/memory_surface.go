package backend

// Exported conversation-memory surface. The gateway binds these method
// values into its config and never sees a bank id, a scope resolver, or
// the delivery queue.

import (
	"context"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/memories"
)

// MemoryStatus reports the assembly-time memory decision: enabled
// controls the memory tool set, ready controls the live recall. A saved
// Local mode with a stopped runtime is enabled but not ready.
func (s *RunService) MemoryStatus(ctx context.Context) (bool, bool) {
	if s.memSvc == nil {
		return false, false
	}
	return s.memSvc.Status(ctx)
}

// LatestPendingMemoryQueuedAt reports the original queue time of the
// newest progressable memory batch for this agent. Zero means none.
func (s *RunService) LatestPendingMemoryQueuedAt(ctx context.Context, agentID string) (time.Time, error) {
	if s.memDeliver == nil {
		return time.Time{}, nil
	}
	return s.memDeliver.LatestPendingQueuedAt(ctx, agentID)
}

// RecallForTurn is the automatic pre-request recall.
func (s *RunService) RecallForTurn(ctx context.Context, agentID, prompt string, recent []apitypes.MemoryTurn) (apitypes.MemoryBlock, error) {
	if s.memSvc == nil {
		return apitypes.MemoryBlock{}, nil
	}
	turns := make([]memories.TurnMessage, 0, len(recent))
	for _, turn := range recent {
		turns = append(turns, memories.TurnMessage{Role: turn.Role, Text: turn.Text})
	}
	block, err := s.memSvc.RecallForTurn(ctx, agentID, prompt, turns)
	if err != nil {
		return apitypes.MemoryBlock{}, err
	}
	return apitypes.MemoryBlock{Text: block.Text, Unavailable: block.Unavailable}, nil
}

// EnqueueRetention queues one successful invocation's conversation for
// its destination banks under the supplied final thread document id. It
// is a no-op when memory is off.
func (s *RunService) EnqueueRetention(ctx context.Context, agentID, trigger, itemID, documentID string) error {
	if s.memDeliver == nil {
		return nil
	}
	return s.memDeliver.EnqueueConversation(ctx, agentID, trigger, itemID, documentID)
}
