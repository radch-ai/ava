package backend

// The task lifecycle update: one event envelope the parent's
// conversation carries as a host-written user message (a pushed
// update), its drafts, and the owner-scoped task lookup the shared
// task actions read through.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend/internal/db"
)

const (
	// TaskUpdateType is the envelope's type discriminator.
	TaskUpdateType = "task_update"
	// TaskKindSubagent is the only task kind.
	TaskKindSubagent = "subagent"

	// TaskEventStarted, TaskEventFinished, and TaskEventStopped are the
	// only lifecycle events.
	TaskEventStarted  = "started"
	TaskEventFinished = "finished"
	TaskEventStopped  = "stopped"

	// Recorded task and run states, reported as a lifecycle payload's
	// status or a status-only answer.
	TaskStatusRunning     = "running"
	TaskStatusCompleted   = "completed"
	TaskStatusFailed      = "failed"
	TaskStatusStopped     = "stopped"
	TaskStatusInterrupted = "interrupted"
	TaskStatusAccepted    = "accepted"

	// ReasonStoppedByUser and ReasonStoppedByModel are the two recorded
	// stop reasons.
	ReasonStoppedByUser  = "stopped by user"
	ReasonStoppedByModel = "stopped by model"
)

// TaskUpdate is one lifecycle event: the JSON envelope every delivery
// path carries, with no text prefix or notification counter.
type TaskUpdate struct {
	Type    string `json:"type"`
	Kind    string `json:"kind"`
	Event   string `json:"event"`
	TaskID  string `json:"task_id"`
	Payload any    `json:"payload"`
}

// TaskStartedPayload is the started event's exact payload.
type TaskStartedPayload struct {
	Status string `json:"status"`
}

// TaskFinishedPayload is the finished event's payload: a completed
// report or a failed reason, bounded to the delivered-output ceiling.
type TaskFinishedPayload struct {
	Status string `json:"status"`
	Report string `json:"report,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// TaskStoppedPayload is the stopped event's payload.
type TaskStoppedPayload struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// TaskStatus is a status-only answer: the task id and its recorded
// state, without an event payload.
type TaskStatus struct {
	TaskID string `json:"task_id"`
	Status string `json:"status"`
}

// StartedUpdate is a task's running state in event form.
func StartedUpdate(taskID string) TaskUpdate {
	return TaskUpdate{
		Type:    TaskUpdateType,
		Kind:    TaskKindSubagent,
		Event:   TaskEventStarted,
		TaskID:  taskID,
		Payload: TaskStartedPayload{Status: TaskStatusRunning},
	}
}

// finishedUpdateWithBody builds the finished envelope around one
// already-bounded raw body.
func finishedUpdateWithBody(r SubagentTaskResult, body string) TaskUpdate {
	payload := TaskFinishedPayload{Status: TaskStatusCompleted, Report: body}
	if r.Status == TaskStatusFailed {
		payload = TaskFinishedPayload{Status: TaskStatusFailed, Reason: body}
	}
	return TaskUpdate{
		Type:    TaskUpdateType,
		Kind:    TaskKindSubagent,
		Event:   TaskEventFinished,
		TaskID:  r.TaskID,
		Payload: payload,
	}
}

// FinishedUpdate is a run's outcome in event form: a completed report,
// or a failed reason. Every delivery path (in-run inbox, host item,
// wait result, boot check) passes through here, so the serialized
// envelope (including JSON escaping) stays within the delivered-output
// ceiling.
func FinishedUpdate(r SubagentTaskResult) TaskUpdate {
	body := BoundHandoffText(r.Body)
	update := finishedUpdateWithBody(r, body)
	encoded, err := json.Marshal(update)
	if err == nil && len(encoded) <= MaxDeliveredBytes {
		return update
	}
	// JSON escaping can expand the raw body beyond the ceiling: find
	// the largest raw prefix budget whose complete serialized envelope
	// still fits.
	lo, hi := 0, len(body)
	best := 0
	for lo <= hi {
		mid := (lo + hi) / 2
		candidate := finishedUpdateWithBody(r, BoundHandoffTextTo(r.Body, mid))
		raw, err := json.Marshal(candidate)
		if err == nil && len(raw) <= MaxDeliveredBytes {
			best = mid
			lo = mid + 1
			continue
		}
		hi = mid - 1
	}
	return finishedUpdateWithBody(r, BoundHandoffTextTo(r.Body, best))
}

// StoppedUpdate is a task's stopped state in event form.
func StoppedUpdate(taskID, reason string) TaskUpdate {
	return TaskUpdate{
		Type:    TaskUpdateType,
		Kind:    TaskKindSubagent,
		Event:   TaskEventStopped,
		TaskID:  taskID,
		Payload: TaskStoppedPayload{Status: TaskStatusStopped, Reason: reason},
	}
}

// Message renders the update as the role-user message the parent's
// conversation carries: the exact envelope JSON, nothing else.
func (u TaskUpdate) Message() *schema.AgenticMessage {
	raw, _ := json.Marshal(u)
	return schema.UserAgenticMessage(string(raw))
}

// HostTaskUpdateDrafts turns lifecycle updates into the host-message
// drafts one commit writes: one host-flagged draft per update, in
// order.
func HostTaskUpdateDrafts(runID string, updates []TaskUpdate) []ThreadMessageDraft {
	drafts := make([]ThreadMessageDraft, 0, len(updates))
	for _, u := range updates {
		drafts = append(drafts, ThreadMessageDraft{
			ID:      uuid.NewString(),
			RunID:   runID,
			Message: u.Message(),
			IsHost:  true,
		})
	}
	return drafts
}

// HostNotice tells the parent, as a plain user message, that an accepted
// follow-up request was saved but no turn could be started for it.
type HostNotice struct {
	TaskID   string
	Subagent string
	Reason   string
}

// HostNoticeMessage renders one notice as a plain role-user message —
// not a task update and not a fake child report, with no host flag.
func HostNoticeMessage(n HostNotice) *schema.AgenticMessage {
	reason := BoundHandoffText(n.Reason)
	return schema.UserAgenticMessage(fmt.Sprintf(
		"[subagent task notice · %s · task %s]\nFollow-up saved but could not start: %s. Continue task %s to pick it up.",
		n.Subagent, n.TaskID, reason, n.TaskID))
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
// outcome, as the shared task actions read it through their owner-scoped
// lookup.
type SubagentTaskStatus struct {
	SubagentID string
	Latest     SubagentTaskLatest
}

// LookupSubagentTask resolves one task under the calling agent's
// authority alone, without naming a subagent: the task actions learn the
// recorded subagent first and check it against the run's enabled set.
// An unknown id and a foreign caller are the same not-found outcome.
func (s *RunService) LookupSubagentTask(ctx context.Context, taskID, callingAgentID string) (SubagentTaskStatus, error) {
	row, err := s.queries.GetOwnedSubagentTaskLatest(ctx, db.GetOwnedSubagentTaskLatestParams{
		TaskID: taskID, ParentAgentID: callingAgentID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return SubagentTaskStatus{}, fmt.Errorf("subagent task %q: %w", taskID, ErrUnknownTask)
	} else if err != nil {
		return SubagentTaskStatus{}, fmt.Errorf("resolve subagent task %q: %w", taskID, err)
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
