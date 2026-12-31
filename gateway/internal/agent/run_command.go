package agent

// Command runs: a /new or /reset item executes as one durable thread
// switch. No model, no tools, no persona, and no user row — the work is
// the backend's switch transaction, its two lifecycle events
// (thread_changed then item_finished), and their display record. A
// failure is a message-level failure like any other, so finish pauses the
// failing entry (if still listed) and queued entries sharing its model.
// The shared command-run skeleton (executeCommandRun below) carries
// /shake; /compact runs its own skeleton in run_compact.go because its
// summarization model call sits between the durable start and the
// committed rotation.

import (
	"context"
	"errors"
	"fmt"

	"github.com/radch-ai/ava/backend"
)

// processCommand executes a new_thread item: one durable thread switch.
func (a *UserAgent) processCommand(claim *runClaim, emitCtx context.Context, msgID string) runOutcome {
	return a.executeCommandRun(claim, emitCtx, msgID, "command", "switch thread",
		func(ctx context.Context) (*backend.JournalBatch, error) {
			_, batch, err := a.journal.ExecuteThreadSwitch(ctx, a.state.agentID, msgID)
			if err == nil && a.registry != nil {
				// A queued UI stop follows the conversation through
				// compaction, not into an explicit new thread.
				a.registry.DropStopNotices(a.state.agentID)
			}
			return batch, err
		})
}

// executeCommandRun runs one command item's shared skeleton: the journal
// guard, the durable start, the backend operation, and the completion
// publication. name rides the start diagnostics; site rides the
// operation's failure log. Cancellation before the operation commits
// rolls it back and the item settles as a quiet stop; a committed
// operation is always reported, even when a Stop raced in behind it.
func (a *UserAgent) executeCommandRun(claim *runClaim, emitCtx context.Context, msgID, name, site string,
	op func(ctx context.Context) (*backend.JournalBatch, error)) runOutcome {
	if a.journal == nil {
		return a.prepareFailure(emitCtx, claim, msgID, "command", errors.New("no lifecycle journal configured"))
	}
	// The started batch publishes under the state's publication
	// boundary, exactly like a prompt's start.
	if err := a.state.startItem(func() (*backend.ItemStart, *backend.JournalBatch, error) {
		return a.journal.StartItem(claim.ctx, a.state.agentID, msgID, nil, nil)
	}); err != nil {
		return a.prepareFailure(emitCtx, claim, msgID, "start "+name,
			fmt.Errorf("persist %s start: %w", name, err))
	}
	// The backend wraps the cause, so the raw error is the whole
	// message. setupFailure owns the stop check: cancellation leaves
	// the item started, so it settles as a stop and never reappears
	// as an interruption.
	if _, err := a.state.commitAndPublish(func() (*backend.JournalBatch, error) {
		return op(claim.ctx)
	}); err != nil {
		return a.setupFailure(emitCtx, claim, msgID, site, err)
	}
	a.clearRunPrefix()
	return outcomeSucceeded
}
