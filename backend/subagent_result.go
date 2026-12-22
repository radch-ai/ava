package backend

// The host-written subagent result: one ended child turn rendered as
// the user message the parent's conversation carries, its drafts, and
// the owner-scoped task lookup the shared task tools read through.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend/internal/db"
)

// SubagentResultMessage renders one ended child turn as the host-written
// user message the parent's conversation carries: a bracket header line
// naming the result, then the report or the failure reason bounded to
// the delivered-output ceiling — every delivery path (in-run inbox, host
// item, boot check) passes through here, so none can exceed it.
func SubagentResultMessage(r SubagentTaskResult) *schema.AgenticMessage {
	msg := schema.UserAgenticMessage(fmt.Sprintf("[subagent result · %s · %s · execution %s]\n%s", r.Subagent, r.Status, r.ExecutionID, BoundHandoffText(r.Body)))
	msg.Extra = map[string]any{ExtraSubagentResult: map[string]string{
		"execution_id": r.ExecutionID,
		"subagent":     r.Subagent,
		"status":       r.Status,
	}}
	return msg
}

// HostResultDrafts turns ended child turns into the host-message drafts
// one commit writes: one host-flagged draft per result, in order.
func HostResultDrafts(runID string, results []SubagentTaskResult) []ThreadMessageDraft {
	drafts := make([]ThreadMessageDraft, 0, len(results))
	for _, r := range results {
		drafts = append(drafts, ThreadMessageDraft{
			ID:      uuid.NewString(),
			RunID:   runID,
			Message: SubagentResultMessage(r),
			IsHost:  true,
		})
	}
	return drafts
}

// HostNotice tells the parent, as a plain user message, that an accepted
// follow-up request was saved but no turn could be started for it.
type HostNotice struct {
	ExecutionID string
	Subagent    string
	Reason      string
}

// HostNoticeMessage renders one notice as a plain role-user message —
// not a fake child report: no subagent-result marker, no host flag.
func HostNoticeMessage(n HostNotice) *schema.AgenticMessage {
	reason := BoundHandoffText(n.Reason)
	return schema.UserAgenticMessage(fmt.Sprintf(
		"[subagent task notice · %s · execution %s]\nFollow-up saved but could not start: %s. Continue task %s to pick it up.",
		n.Subagent, n.ExecutionID, reason, n.ExecutionID))
}

// HostNoticeDrafts turns notices into plain user-message drafts for the
// host-message commit, in order.
func HostNoticeDrafts(runID string, notices []HostNotice) []ThreadMessageDraft {
	drafts := make([]ThreadMessageDraft, 0, len(notices))
	for _, n := range notices {
		drafts = append(drafts, ThreadMessageDraft{
			ID:      uuid.NewString(),
			RunID:   runID,
			Message: HostNoticeMessage(n),
		})
	}
	return drafts
}

// SubagentTaskStatus is one task's recorded subagent and newest run's
// outcome, as the shared task tools read it through their owner-scoped
// lookup.
type SubagentTaskStatus struct {
	SubagentID string
	Latest     SubagentTaskLatest
}

// LookupSubagentTask resolves one task under the calling agent's
// authority alone, without naming a subagent: the task tools learn the
// recorded subagent first and check it against the run's enabled set.
// An unknown id and a foreign caller are the same not-found outcome.
func (s *RunService) LookupSubagentTask(ctx context.Context, executionID, callingAgentID string) (SubagentTaskStatus, error) {
	row, err := s.queries.GetOwnedSubagentTaskLatest(ctx, db.GetOwnedSubagentTaskLatestParams{
		ExecutionID: executionID, ParentAgentID: callingAgentID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return SubagentTaskStatus{}, fmt.Errorf("subagent task %q: %w", executionID, ErrUnknownTask)
	} else if err != nil {
		return SubagentTaskStatus{}, fmt.Errorf("resolve subagent task %q: %w", executionID, err)
	}
	return SubagentTaskStatus{
		SubagentID: row.SubagentID,
		Latest: SubagentTaskLatest{
			Status: row.State,
			Report: row.FinalReport.String,
			Reason: row.Reason.String,
		},
	}, nil
}
