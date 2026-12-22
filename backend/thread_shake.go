package backend

// /shake's durable half plus the reference retrieval that restores what
// it elided. The stored row is never rewritten: elision flips one flag,
// and the projection swaps the payload for a placeholder naming the row.
// The same file owns the model-facing text of both ends — the
// placeholder and the restored original — so they can never drift.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/threadpage"
	"github.com/radch-ai/ava/backend/internal/tooladmission"
)

// Elision bound. Below the minimum, the placeholder costs nearly as
// much as the result it replaces. The restore side needs no bound of
// its own: the delivered-output ceiling in tooladmission governs it.
// Exported for the gateway's in-range compaction reduction, which
// applies the same floor to its in-memory projection.
const ShakeMinResultBytes = 2048

// errUnknownReference is the retrieval answer for a reference that names
// no tool row of the calling agent. A cross-agent id reads the same.
var errUnknownReference = errors.New("unknown tool output reference")

// elidedReference is the placeholder the projection emits instead of an
// elided tool result. It names the row so the agent can restore the
// exact original with read_tool_output.
func elidedReference(rowID string, size int) string {
	return fmt.Sprintf("[elided tool output: %d bytes. Restore it with the read_tool_output tool: {\"reference\":%q}]", size, rowID)
}

// ShakeThreadContext runs one shake item: it marks this agent's active
// thread's old tool rows as elided, settles the item completed, and
// journals exactly one event. The stored rows keep their content — only
// the replay projection changes. The newest run is protected: its
// exchanges are the ones the model is still reasoning about. The anchor
// is the thread's newest row's run, so a newest run without tool rows
// of its own still leaves every older payload elidable. Zero eligible
// rows is a successful no-op.
func (s *RunService) ShakeThreadContext(ctx context.Context, agentID, itemID string) (int, *JournalBatch, error) {
	var elided int
	batch, err := journalTx(ctx, s, agentID, "shake context",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			item, err := qtx.GetQueueItem(ctx, db.GetQueueItemParams{AgentID: agentID, ID: itemID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errItemNotStarted
			} else if err != nil {
				return nil, err
			}
			if item.Kind != itemKindShake {
				return nil, fmt.Errorf("shake context: item %s has kind %q", itemID, item.Kind)
			}
			threadID, err := qtx.GetActiveThreadID(ctx, agentID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrUnknownAgent
			} else if err != nil {
				return nil, fmt.Errorf("resolve active thread: %w", err)
			}
			// The active exchange is the thread's newest run, whatever
			// rows it carries; an empty thread has nothing to protect.
			protected := ""
			if latest, err := qtx.GetThreadNewestRun(ctx, db.GetThreadNewestRunParams{
				AgentID: agentOwner(agentID).agentCol(), ThreadID: threadID,
			}); err == nil {
				protected = latest
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("resolve newest run: %w", err)
			}
			elided, err = s.elideOversizedToolRows(ctx, qtx, agentID, threadID, protected)
			if err != nil {
				return nil, err
			}
			if n, err := qtx.SetQueueItemTerminal(ctx, db.SetQueueItemTerminalParams{
				State:      apitypes.ItemCompleted,
				FinishedMs: sql.NullInt64{Int64: stamp, Valid: true},
				AgentID:    agentID,
				ID:         itemID,
			}); err != nil {
				return nil, err
			} else if n != 1 {
				return nil, fmt.Errorf("%s: %w", itemID, errItemNotStarted)
			}

			return s.appendEvents(ctx, qtx, agentID, itemID, head, stamp, []apitypes.LifecycleEvent{{
				Kind:      apitypes.LifecycleItemFinished,
				ItemID:    itemID,
				ItemKind:  item.Kind,
				ThreadID:  threadID,
				Outcome:   apitypes.ItemCompleted,
				CreatedAt: threadpage.ISOTime(stamp),
			}})
		})
	if err != nil {
		elided = 0 // a failed call reports no flips, whatever the store did
	}
	return elided, batch, err
}

// ShakeAgentContext is the pre-prompt automation's durable shake: the
// same tail-protected walk /shake runs, without an item to settle —
// the prompt whose claim armed it is still queued. Zero events by
// design: the run that follows publishes everything observable.
func (s *RunService) ShakeAgentContext(ctx context.Context, agentID string) (int, error) {
	var elided int
	_, err := journalTx(ctx, s, agentID, "shake agent context",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			threadID, err := qtx.GetActiveThreadID(ctx, agentID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrUnknownAgent
			} else if err != nil {
				return nil, err
			}
			protected := ""
			if latest, err := qtx.GetThreadNewestRun(ctx, db.GetThreadNewestRunParams{
				AgentID: agentOwner(agentID).agentCol(), ThreadID: threadID,
			}); err == nil {
				protected = latest
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			elided, err = s.elideOversizedToolRows(ctx, qtx, agentID, threadID, protected)
			if err != nil {
				return nil, err
			}
			// Empty-events append: a non-nil batch commits the flag
			// flips; zero events publish nothing.
			return s.appendEvents(ctx, qtx, agentID, "", head, stamp, nil)
		})
	if err != nil {
		elided = 0 // a failed call reports no flips, whatever the store did
	}
	return elided, err
}

// elideOversizedToolRows is the shared shaking engine: it walks the
// thread's oversized tool rows and flips their elided flag, skipping
// every row of protectRunID (an empty id protects nothing — run ids
// are uuids). The caller owns the transaction; this walk only mutates
// row state.
func (s *RunService) elideOversizedToolRows(ctx context.Context, qtx *db.Queries, agentID, threadID, protectRunID string) (int, error) {
	rows, err := qtx.ListShakeCandidateRows(ctx, db.ListShakeCandidateRowsParams{
		AgentID:  agentOwner(agentID).agentCol(),
		ThreadID: threadID,
		MinBytes: ShakeMinResultBytes,
	})
	if err != nil {
		return 0, fmt.Errorf("load shake candidates: %w", err)
	}
	elided := 0
	for _, row := range rows {
		if row.RunID == protectRunID {
			continue
		}
		msg, err := decodeMessage(row.ID, row.Payload.String)
		if err != nil {
			return 0, err
		}
		oversized := false
		for _, b := range msg.ContentBlocks {
			if b == nil {
				continue
			}
			if b.FunctionToolResult == nil {
				continue
			}
			if len(toolResultModelText(msg, b.FunctionToolResult)) >= ShakeMinResultBytes {
				oversized = true
				break
			}
		}
		if !oversized {
			continue
		}
		n, err := qtx.MarkThreadRowElided(ctx, db.MarkThreadRowElidedParams{
			AgentID: agentOwner(agentID).agentCol(),
			ID:      row.ID,
		})
		if err != nil {
			return 0, fmt.Errorf("mark row %s elided: %w", row.ID, err)
		}
		if n == 1 {
			elided++
		}
	}
	return elided, nil
}

// ReadToolOutput restores one elided tool result: the exact model-facing
// text the row carried before elision, bounded on redelivery by the same
// delivered-output ceiling a live tool's outcome faces. The read is
// agent-scoped, so a reference from another agent's conversation — like
// every reference naming no elided row of this agent, empty included —
// reads as unknown.
func (s *RunService) ReadToolOutput(ctx context.Context, agentID, reference string) (string, error) {
	payload, err := s.queries.GetThreadToolRow(ctx, db.GetThreadToolRowParams{
		AgentID: agentOwner(agentID).agentCol(),
		ID:      reference,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", errUnknownReference
	} else if err != nil {
		return "", fmt.Errorf("read tool output: %w", err)
	}
	if !payload.Valid {
		return "", errUnknownReference
	}
	msg, err := decodeMessage(reference, payload.String)
	if err != nil {
		return "", err
	}
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		if b.FunctionToolResult == nil {
			continue
		}
		text := toolResultModelText(msg, b.FunctionToolResult)
		return tooladmission.DeliveredOutcome(text), nil
	}
	return "", errUnknownReference
}
