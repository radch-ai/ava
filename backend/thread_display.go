package backend

// Wire-row derivation for the journal's write path: the display rows a
// committed batch's events carry are derived from the same stored
// messages the thread page later serves from payloads — one projection,
// in threadpage.DisplayRow, so a live event's rows and a reloaded page
// never disagree.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/threadpage"
)

// displayRows derives one draft batch's wire rows, in batch order,
// including the hidden structure-only rows today's events have always
// carried — the live reducer and the page read agree on visibility.
// Tool outcomes read their paired call's arguments from the run's
// earlier assistant rows: the committed ones plus the batch's own
// earlier assistant drafts, exactly the declarations validation
// checked against.
func displayRows(drafts []ThreadMessageDraft, ids []string, stamps []int64, runCalls map[string]*callSources) ([]apitypes.ThreadMessage, error) {
	rows := make([]apitypes.ThreadMessage, 0, len(drafts))
	for i, m := range drafts {
		if m.Message == nil {
			rows = append(rows, apitypes.ThreadMessage{
				ID:        ids[i],
				Role:      apitypes.ThreadRoleError,
				Content:   m.ErrorText,
				CreatedAt: threadpage.ISOTime(stamps[i]),
			})
			continue
		}
		var argsByCall map[string]json.RawMessage
		if src := runCalls[m.RunID]; src != nil {
			decls := make([]threadpage.CallDecl, 0, len(src.committed)+len(src.inBatch))
			decls = append(decls, src.committed...)
			decls = append(decls, src.inBatch...)
			argsByCall = threadpage.CallArgs(decls, stamps[i], ids[i])
		}
		row, _, err := threadpage.DisplayRow(ids[i], m.Message, "", stamps[i], m.IsSummary, argsByCall)
		if err != nil {
			return nil, fmt.Errorf("draft %d: %w", i, err)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// callSources is one run's declared calls as a tool outcome's args
// lookup sees them: the run's already-committed assistant messages plus
// the batch's own assistant drafts, in write order.
type callSources struct {
	committed []threadpage.CallDecl
	inBatch   []threadpage.CallDecl
}

// loadRunCalls loads one run's committed assistant messages — the call
// declarations a tool outcome must find its id in, and the paired
// arguments its display envelope reads. Scoped by run: ids are item
// ids, unique per agent, and a mid-run rotation places one run's rows
// across linked threads.
func loadRunCalls(ctx context.Context, qtx *db.Queries, agentID, runID string) (*callSources, error) {
	payloads, err := qtx.ListRunAssistantPayloads(ctx, db.ListRunAssistantPayloadsParams{
		AgentID: agentID,
		RunID:   runID,
	})
	if err != nil {
		return nil, fmt.Errorf("load run %s calls: %w", runID, err)
	}
	src := &callSources{committed: make([]threadpage.CallDecl, 0, len(payloads))}
	for _, row := range payloads {
		msg, err := decodeMessage(row.ID, row.Payload)
		if err != nil {
			return nil, err
		}
		src.committed = append(src.committed, threadpage.CallDecl{
			CreatedAt: row.CreatedAt, ID: row.ID, Msg: msg,
		})
	}
	return src, nil
}
