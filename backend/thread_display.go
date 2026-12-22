package backend

// Wire-row derivation for the journal's write path: the display rows a
// committed batch's events carry are derived from the same stored
// messages the thread page later serves from payloads — one projection,
// in threadpage.DisplayRow, so a live event's rows and a reloaded page
// never disagree.

import (
	"context"
	"fmt"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/threadpage"
)

// displayRows derives one draft batch's wire rows, in batch order —
// the same projection the page read serves, so visibility and row shape
// agree. Assistant call groups produce their call-anchored tool items
// (empty result); an outcome draft updates the item of the declaration
// it pairs with, carrying the result and failure marker.
func displayRows(drafts []ThreadMessageDraft, ids []string, stamps []int64, runCalls map[string]*callSources) ([]apitypes.ThreadMessage, error) {
	var rows []apitypes.ThreadMessage
	for i, m := range drafts {
		if m.Message == nil {
			display, err := threadpage.DisplayRow(ids[i], m.RunID, nil, m.ErrorText, stamps[i], false, false)
			if err != nil {
				return nil, fmt.Errorf("draft %d: %w", i, err)
			}
			rows = append(rows, display...)
			continue
		}
		callID, result, errText, isOutcome := threadpage.OutcomeDisplay(m.Message)
		if isOutcome {
			src := runCalls[m.RunID]
			if src == nil {
				return nil, fmt.Errorf("draft %d: no call declarations for run %s", i, m.RunID)
			}
			decls := make([]threadpage.CallDecl, 0, len(src.committed)+len(src.inBatch))
			decls = append(decls, src.committed...)
			decls = append(decls, src.inBatch...)
			decl, call, ok := threadpage.ResolveCall(decls, m.RunID, stamps[i], ids[i], callID)
			if !ok {
				return nil, fmt.Errorf("draft %d: tool outcome %q pairs with no earlier declaration", i, callID)
			}
			rows = append(rows, threadpage.ToolItem(decl.ID, m.RunID, decl.CreatedAt, call, result, errText))
			continue
		}
		display, err := threadpage.DisplayRow(ids[i], m.RunID, m.Message, "", stamps[i], m.IsSummary, m.IsHost)
		if err != nil {
			return nil, fmt.Errorf("draft %d: %w", i, err)
		}
		rows = append(rows, display...)
	}
	return rows, nil
}

// callSources is one run's declared calls as a tool outcome's pairing
// sees them: the run's already-committed assistant messages plus the
// batch's own assistant drafts, in write order.
type callSources struct {
	committed []threadpage.CallDecl
	inBatch   []threadpage.CallDecl
}

// loadRunCalls loads one run's committed assistant messages — the call
// declarations a tool outcome must find its id in. Scoped by owner and
// run: ids are item ids, unique per owner, and a mid-run rotation
// places one run's rows across linked threads. The owner binds both
// nullable owner columns, so a task's rows (NULL agent_id) resolve
// like an agent's.
func loadRunCalls(ctx context.Context, qtx *db.Queries, owner threadOwner, runID string) (*callSources, error) {
	agentCol, taskCol := owner.cols()
	rows, err := qtx.ListRunMessagePayloads(ctx, db.ListRunMessagePayloadsParams{
		AgentID: agentCol,
		TaskID:  taskCol,
		RunID:   runID,
	})
	if err != nil {
		return nil, fmt.Errorf("load run %s calls: %w", runID, err)
	}
	src := &callSources{committed: make([]threadpage.CallDecl, 0, len(rows))}
	for _, row := range rows {
		msg, err := decodeMessage(row.ID, row.Payload.String)
		if err != nil {
			return nil, err
		}
		if msg.Role != schema.AgenticRoleTypeAssistant {
			continue
		}
		src.committed = append(src.committed, threadpage.CallDecl{
			RunID: runID, CreatedAt: row.CreatedAt, ID: row.ID, Msg: msg,
		})
	}
	return src, nil
}
