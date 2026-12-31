package backend

// The subagent task sink: one child task's durable bookkeeping and its
// private conversation. A task is the second conversation owner beside
// agents — the same row store, writer lock, stamp sequence, and
// transaction shell as item_journal.go, without the agent lifecycle
// feed: nothing here appends events or advances a sync head. Every
// write is one transaction with the state guard the agent sink applies
// to queue items: a mid-run write needs a running run, a tool outcome
// needs an open invocation, and a run reaches exactly one terminal
// outcome.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/threadpage"
)

var (
	// ErrUnknownTask names a task no header records.
	ErrUnknownTask = errors.New("subagent task not found")
	// ErrSubagentUnavailable names a task whose subagent is no longer
	// enabled for the calling agent: the grant is checked on every save,
	// so a disabled subagent's running child stops at its next write.
	ErrSubagentUnavailable = errors.New("subagent is not enabled for this agent")
	// ErrTaskRunNotRunning is the guard every mid-run write applies.
	ErrTaskRunNotRunning = errors.New("subagent task run is not running")
	// errTaskInvocationNotOpen is the guard a tool outcome applies.
	errTaskInvocationNotOpen = errors.New("subagent task tool invocation is not open")
)

// SubagentTaskParent links a task to the parent run and tool
// invocation that started it. The item and invocation are plain
// references on purpose: parent queue-item pruning never cascades into
// a retained child conversation.
type SubagentTaskParent struct {
	AgentID      string
	ItemID       string
	InvocationID string
}

// SubagentTask names one child run: the task by its stable task id and
// the run by its database-assigned id. Every later write names both.
type SubagentTask struct {
	TaskID string
	RunID  int64
}

// SubagentTaskResult is one ended child turn as the parent is told it.
type SubagentTaskResult struct {
	ParentAgentID string
	TaskID        string
	RunID         int64
	SubagentID    string // immutable id, carried for the boot check's liveness list
	Subagent      string // display name
	Status        string // completed when Body is a report, failed when Body is a reason
	Body          string
}

// SubagentTaskPrompt is one accepted follow-up prompt waiting in the
// task's inbox.
type SubagentTaskPrompt struct {
	TaskID             string
	Position           int64
	Request            string
	ParentItemID       string
	ParentInvocationID string
	AcceptedMs         int64
}

// ThreadRunID is the thread rows' run_id for the child run — the
// grouping the replay projection pairs call groups and outcomes by, and
// the id the gateway's recorder stamps on the rows it drafts.
func (t SubagentTask) ThreadRunID() string {
	return strconv.FormatInt(t.RunID, 10)
}

// label names the task and run together in error text.
func (t SubagentTask) label() string {
	return fmt.Sprintf("%s/%d", t.TaskID, t.RunID)
}

// StartSubagentTask creates a task with its first run and private
// thread and commits the assigned request as the thread's user row —
// one transaction, so a task id is never observable without its
// durable conversation. The caller supplies the task id (the gateway
// mints one before the task is created); the run starts running, and
// the returned task names it for every later write.
func (s *RunService) StartSubagentTask(ctx context.Context, taskID string, parent SubagentTaskParent,
	subagentID, request string) (*SubagentTask, error) {
	task := &SubagentTask{TaskID: taskID}
	threadID := uuid.NewString()
	err := s.taskTx(ctx, "start subagent task", func(qtx *db.Queries, stamp int64) error {
		// The membership is read on the first start too: a new task for a
		// subagent no longer enabled for the agent is never committed, so
		// no model call is spent before the child would stop.
		enabled, err := qtx.SubagentEnabledForAgent(ctx, db.SubagentEnabledForAgentParams{
			AgentID: parent.AgentID, SubagentID: subagentID,
		})
		if err != nil {
			return err
		}
		if enabled == 0 {
			return fmt.Errorf("subagent task %q: %w", taskID, ErrSubagentUnavailable)
		}
		if err := qtx.CreateSubagentTask(ctx, db.CreateSubagentTaskParams{
			TaskID:             task.TaskID,
			ParentAgentID:      parent.AgentID,
			ParentItemID:       parent.ItemID,
			ParentInvocationID: parent.InvocationID,
			SubagentID:         subagentID,
			ThreadID:           threadID,
			CreatedMs:          stamp,
		}); err != nil {
			return err
		}
		if err := qtx.CreateTaskThread(ctx, db.CreateTaskThreadParams{
			ID: threadID, TaskID: sql.NullString{String: task.TaskID, Valid: true}, CreatedAt: stamp,
		}); err != nil {
			return err
		}
		runID, err := qtx.StartSubagentTaskRun(ctx, db.StartSubagentTaskRunParams{
			TaskID:             task.TaskID,
			Request:            request,
			ParentItemID:       parent.ItemID,
			ParentInvocationID: parent.InvocationID,
			StartedMs:          stamp,
		})
		if err != nil {
			return err
		}
		task.RunID = runID
		if _, err := s.insertRows(ctx, qtx, taskOwner(task.TaskID), threadID, stamp, []ThreadMessageDraft{{
			RunID:   task.ThreadRunID(),
			Message: schema.UserAgenticMessage(request),
		}}); err != nil {
			return err
		}
		s.lastPersistedMs = stamp
		return nil
	})
	if err != nil {
		return nil, err
	}
	return task, nil
}

// StartNextSubagentTaskTurn starts the task's next run under the
// caller's authority (calling agent and target subagent): an unknown
// id and a caller/target mismatch are the same not-found outcome; no
// private history is touched. The request text is recorded with the
// run and no request row commits here — the child drains its pending
// inbox prompts into the thread in the transaction that reads them.
// The previous run's state is not consulted: an abandoned running row
// is history, not a lock.
func (s *RunService) StartNextSubagentTaskTurn(ctx context.Context, taskID string,
	parent SubagentTaskParent, subagentID, request string) (*SubagentTask, error) {
	task := &SubagentTask{TaskID: taskID}
	err := s.taskTx(ctx, "start next subagent task turn", func(qtx *db.Queries, stamp int64) error {
		if _, err := ownedTask(ctx, qtx, taskID, parent.AgentID, subagentID); err != nil {
			return err
		}
		// The membership is read on the start too: a next turn for a
		// subagent no longer enabled for the agent is never committed,
		// so no model call is spent before the child would stop.
		enabled, err := qtx.SubagentEnabledForAgent(ctx, db.SubagentEnabledForAgentParams{
			AgentID: parent.AgentID, SubagentID: subagentID,
		})
		if err != nil {
			return err
		}
		if enabled == 0 {
			return fmt.Errorf("subagent task %q: %w", taskID, ErrSubagentUnavailable)
		}
		runID, err := qtx.StartSubagentTaskRun(ctx, db.StartSubagentTaskRunParams{
			TaskID:             taskID,
			Request:            request,
			ParentItemID:       parent.ItemID,
			ParentInvocationID: parent.InvocationID,
			StartedMs:          stamp,
		})
		if err != nil {
			return err
		}
		task.RunID = runID
		return nil
	})
	if err != nil {
		return nil, err
	}
	return task, nil
}

// EnqueueSubagentTaskPrompt accepts one follow-up prompt into the
// task's durable inbox: the task must belong to the calling agent and
// the subagent, and the subagent must still be enabled for the agent.
// No thread row commits here — a pending prompt is not transcript
// until the child drains it.
func (s *RunService) EnqueueSubagentTaskPrompt(ctx context.Context, taskID string, parent SubagentTaskParent,
	subagentID, request string) error {
	return s.taskTx(ctx, "enqueue subagent task prompt", func(qtx *db.Queries, stamp int64) error {
		if _, err := ownedTask(ctx, qtx, taskID, parent.AgentID, subagentID); err != nil {
			return err
		}
		enabled, err := qtx.SubagentEnabledForAgent(ctx, db.SubagentEnabledForAgentParams{
			AgentID: parent.AgentID, SubagentID: subagentID,
		})
		if err != nil {
			return err
		}
		if enabled == 0 {
			return fmt.Errorf("subagent task %q: %w", taskID, ErrSubagentUnavailable)
		}
		position, err := qtx.NextSubagentTaskInboxPosition(ctx, taskID)
		if err != nil {
			return err
		}
		return qtx.InsertSubagentTaskInboxPrompt(ctx, db.InsertSubagentTaskInboxPromptParams{
			TaskID:             taskID,
			Position:           position,
			Request:            request,
			ParentItemID:       parent.ItemID,
			ParentInvocationID: parent.InvocationID,
			AcceptedMs:         stamp,
		})
	})
}

// ListSubagentTaskPrompts reads one task's unread prompts in acceptance
// order under the caller's ownership: an unknown id and a caller/target
// mismatch are the same not-found outcome.
func (s *RunService) ListSubagentTaskPrompts(ctx context.Context, taskID, callingAgentID, subagentID string) ([]SubagentTaskPrompt, error) {
	if _, err := s.ownedTask(ctx, taskID, callingAgentID, subagentID); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListSubagentTaskInboxPrompts(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("list subagent task prompts: %w", err)
	}
	out := make([]SubagentTaskPrompt, 0, len(rows))
	for _, row := range rows {
		out = append(out, SubagentTaskPrompt{
			TaskID:             row.TaskID,
			Position:           row.Position,
			Request:            row.Request,
			ParentItemID:       row.ParentItemID,
			ParentInvocationID: row.ParentInvocationID,
			AcceptedMs:         row.AcceptedMs,
		})
	}
	return out, nil
}

// DrainSubagentTaskPrompts appends the task's unread prompts to its
// current thread in acceptance order and removes them in the same
// transaction, so after a crash each accepted prompt is pending or
// already a thread row, never both or neither. It has no ownership
// check: the caller is the child run that already passed admission,
// but the named run must still be running (and its subagent enabled) so
// an ended or retired run never consumes pending prompts.
func (s *RunService) DrainSubagentTaskPrompts(ctx context.Context, task SubagentTask) ([]SubagentTaskPrompt, error) {
	var drained []SubagentTaskPrompt
	err := s.taskTx(ctx, "drain subagent task prompts", func(qtx *db.Queries, stamp int64) error {
		header, err := s.requireRunningTaskRun(ctx, qtx, task)
		if err != nil {
			return err
		}
		rows, err := qtx.ListSubagentTaskInboxPrompts(ctx, task.TaskID)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for i, row := range rows {
			if _, err := s.insertRows(ctx, qtx, taskOwner(task.TaskID), header.ThreadID, stamp+int64(i), []ThreadMessageDraft{{
				RunID:   task.ThreadRunID(),
				Message: schema.UserAgenticMessage(row.Request),
			}}); err != nil {
				return err
			}
			drained = append(drained, SubagentTaskPrompt{
				TaskID:             row.TaskID,
				Position:           row.Position,
				Request:            row.Request,
				ParentItemID:       row.ParentItemID,
				ParentInvocationID: row.ParentInvocationID,
				AcceptedMs:         row.AcceptedMs,
			})
		}
		if err := qtx.DeleteSubagentTaskInboxPrompts(ctx, task.TaskID); err != nil {
			return err
		}
		s.lastPersistedMs = stamp + int64(len(rows)) - 1
		return nil
	})
	if err != nil {
		return nil, err
	}
	return drained, nil
}

// AppendSubagentTaskMessages commits a running run's nonterminal rows —
// the assistant call groups the child writes mid-run — in the task's
// thread.
func (s *RunService) AppendSubagentTaskMessages(ctx context.Context, task SubagentTask, msgs []ThreadMessageDraft) error {
	if len(msgs) == 0 {
		return nil
	}
	return s.taskTx(ctx, "append subagent task messages", func(qtx *db.Queries, stamp int64) error {
		header, err := s.requireRunningTaskRun(ctx, qtx, task)
		if err != nil {
			return err
		}
		if _, err := s.insertRows(ctx, qtx, taskOwner(task.TaskID), header.ThreadID, stamp, msgs); err != nil {
			return err
		}
		s.lastPersistedMs = stamp + int64(len(msgs)) - 1
		return nil
	})
}

// RecordSubagentTaskToolStarted commits one invocation's intent before
// it runs: the run must be running, and an intent the store cannot
// hold stops the invocation before the tool executes. The intent's
// stamp advances the writer watermark, so the outcome row the call
// later writes always sorts strictly after its intent — the inspection
// scan pairs the two by that order without loading the whole chain.
func (s *RunService) RecordSubagentTaskToolStarted(ctx context.Context, task SubagentTask,
	invocationID, callID, name, args string) error {
	return s.taskTx(ctx, "record subagent task tool start", func(qtx *db.Queries, stamp int64) error {
		if _, err := s.requireRunningTaskRun(ctx, qtx, task); err != nil {
			return err
		}
		if err := qtx.InsertSubagentTaskToolInvocation(ctx, db.InsertSubagentTaskToolInvocationParams{
			RunID:        task.RunID,
			InvocationID: invocationID,
			CallID:       callID,
			Name:         name,
			Args:         args,
			StartedMs:    stamp,
		}); err != nil {
			return err
		}
		s.lastPersistedMs = stamp
		return nil
	})
}

// RecordSubagentTaskToolFinished commits one invocation's actual outcome
// as a tool-outcome row in the task's thread and closes the invocation.
// The gateway hands over the raw strings; the call-anchored tool item
// is derived from the stored message by the display projection.
func (s *RunService) RecordSubagentTaskToolFinished(ctx context.Context, task SubagentTask,
	invocationID, result string, errText *string) error {
	return s.taskTx(ctx, "record subagent task tool finish", func(qtx *db.Queries, stamp int64) error {
		invocation, err := qtx.GetSubagentTaskToolInvocation(ctx, db.GetSubagentTaskToolInvocationParams{
			RunID: task.RunID, InvocationID: invocationID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return errTaskInvocationNotOpen
		} else if err != nil {
			return err
		}
		if invocation.State != "open" || invocation.RunID != task.RunID {
			return fmt.Errorf("%s: %w", invocationID, errTaskInvocationNotOpen)
		}
		header, err := s.requireRunningTaskRun(ctx, qtx, task)
		if err != nil {
			return err
		}
		// The outcome is one whole user message: the function tool
		// result block carries the exact result the tool returned, and
		// a failed invocation stamps its rendered cause as the Extra
		// marker — replay answers with it, and the call-anchored tool
		// item carries it as the error field.
		outcome := &schema.AgenticMessage{
			Role: schema.AgenticRoleTypeUser,
			ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolResult{
				CallID: invocation.CallID,
				Name:   invocation.Name,
				Content: []*schema.FunctionToolResultContentBlock{{
					Type: schema.FunctionToolResultContentBlockTypeText,
					Text: &schema.UserInputText{Text: result},
				}},
			})},
			Extra: map[string]any{ExtraToolInvocation: invocationID},
		}
		if errText != nil && *errText != "" {
			outcome.Extra[ExtraToolError] = *errText
		}
		if _, err := s.insertRows(ctx, qtx, taskOwner(task.TaskID), header.ThreadID, stamp, []ThreadMessageDraft{{
			RunID:   task.ThreadRunID(),
			Message: outcome,
		}}); err != nil {
			return err
		}
		if n, err := qtx.FinishSubagentTaskToolInvocation(ctx, db.FinishSubagentTaskToolInvocationParams{
			RunID: task.RunID, InvocationID: invocationID,
		}); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%s: %w", invocationID, errTaskInvocationNotOpen)
		}
		s.lastPersistedMs = stamp
		return nil
	})
}

// EndSubagentTaskRun is the first of the two finish writes: the run's
// final rows (the report, a persisted error, or nothing for a quiet
// turn) commit in the task's thread and the run records its report,
// reason and finish time while the state stays running — the parent
// has not been told yet. The hand-over delivers the outcome and sets
// the state.
func (s *RunService) EndSubagentTaskRun(ctx context.Context, task SubagentTask, reason string, msgs []ThreadMessageDraft) error {
	report := ""
	for _, m := range msgs {
		if m.Message != nil && m.Message.Role == schema.AgenticRoleTypeAssistant {
			report = threadpage.AssistantText(m.Message)
		}
	}
	return s.taskTx(ctx, "end subagent task run", func(qtx *db.Queries, stamp int64) error {
		header, err := s.requireRunningTaskRun(ctx, qtx, task)
		if err != nil {
			return err
		}
		if _, err := s.insertRows(ctx, qtx, taskOwner(task.TaskID), header.ThreadID, stamp, msgs); err != nil {
			return err
		}
		if n, err := qtx.EndSubagentTaskRun(ctx, db.EndSubagentTaskRunParams{
			FinalReport: sql.NullString{String: report, Valid: report != ""},
			FinishedMs:  sql.NullInt64{Int64: stamp, Valid: true},
			Reason:      sql.NullString{String: reason, Valid: reason != ""},
			RunID:       task.RunID,
		}); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%s: %w", task.label(), ErrTaskRunNotRunning)
		}
		if _, err := qtx.InterruptOpenSubagentTaskInvocations(ctx, task.RunID); err != nil {
			return err
		}
		if len(msgs) > 0 {
			s.lastPersistedMs = stamp + int64(len(msgs)) - 1
		}
		return nil
	})
}

// StopSubagentTaskRun ends a running turn as stopped: one write sets
// the state, reason and finish time and closes every invocation still
// open — a stopped turn produces no report and no parent hand-over.
func (s *RunService) StopSubagentTaskRun(ctx context.Context, task SubagentTask, reason string) error {
	return s.taskTx(ctx, "stop subagent task run", func(qtx *db.Queries, stamp int64) error {
		if n, err := qtx.StopSubagentTaskRun(ctx, db.StopSubagentTaskRunParams{
			FinishedMs: sql.NullInt64{Int64: stamp, Valid: true},
			Reason:     sql.NullString{String: reason, Valid: reason != ""},
			RunID:      task.RunID,
		}); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%s: %w", task.label(), ErrTaskRunNotRunning)
		}
		if _, err := qtx.InterruptOpenSubagentTaskInvocations(ctx, task.RunID); err != nil {
			return err
		}
		return nil
	})
}

// handOverTaskRuns is the second finish write inside a caller's
// transaction: each ended run moves to completed or failed, so the
// host message rows and the states commit together. A run whose row no
// longer exists — its subagent or parent agent was deleted after the
// saved outcome was taken — is skipped: the saved report is still
// delivered, and there is nothing left to mark. A row that exists but
// is not in a hand-overable state is a contract break and fails the
// write, so a report can never be delivered twice.
func handOverTaskRuns(ctx context.Context, qtx *db.Queries, tasks []SubagentTask) error {
	for _, task := range tasks {
		n, err := qtx.SetSubagentTaskRunHandedOver(ctx, task.RunID)
		if err != nil {
			return err
		}
		if n == 1 {
			continue
		}
		if _, err := qtx.GetSubagentTaskRun(ctx, task.RunID); errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return err
		}
		return fmt.Errorf("%s: %w", task.label(), ErrTaskRunNotRunning)
	}
	return nil
}

// RecoverStaleSubagentTaskRuns is the boot half for task runs: every
// run still running with no recorded finish is interrupted by the
// restart; a run that ended its work but was never handed over stays
// running for the gateway's boot delivery.
func (s *RunService) RecoverStaleSubagentTaskRuns(ctx context.Context) error {
	return s.taskTx(ctx, "recover stale subagent task runs", func(qtx *db.Queries, stamp int64) error {
		rows, err := qtx.ListUnsettledSubagentTaskRuns(ctx)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.FinishedMs.Valid {
				continue
			}
			if n, err := qtx.InterruptSubagentTaskRun(ctx, db.InterruptSubagentTaskRunParams{
				FinishedMs: sql.NullInt64{Int64: stamp, Valid: true},
				Reason:     sql.NullString{String: interruptedNotice, Valid: true},
				RunID:      row.RunID,
			}); err != nil {
				return err
			} else if n != 1 {
				return fmt.Errorf("%s/%d: %w", row.TaskID, row.RunID, ErrTaskRunNotRunning)
			}
			if _, err := qtx.InterruptOpenSubagentTaskInvocations(ctx, row.RunID); err != nil {
				return err
			}
		}
		return nil
	})
}

// PendingSubagentTaskResults is the boot check's read: every run
// whose work ended but whose outcome was never handed over, oldest
// first, as the parent is told it.
func (s *RunService) PendingSubagentTaskResults(ctx context.Context) ([]SubagentTaskResult, error) {
	rows, err := s.queries.ListUnsettledSubagentTaskRuns(ctx)
	if err != nil {
		return nil, fmt.Errorf("list pending subagent task results: %w", err)
	}
	var out []SubagentTaskResult
	for _, row := range rows {
		if !row.FinishedMs.Valid {
			continue
		}
		result := SubagentTaskResult{
			ParentAgentID: row.ParentAgentID,
			TaskID:        row.TaskID,
			RunID:         row.RunID,
			SubagentID:    row.SubagentID,
			Subagent:      row.SubagentName,
			Status:        TaskStatusCompleted,
			Body:          row.FinalReport.String,
		}
		if row.Reason.Valid && row.Reason.String != "" {
			result.Status = TaskStatusFailed
			result.Body = row.Reason.String
		}
		out = append(out, result)
	}
	return out, nil
}

// requireRunningTaskRun loads the task header and asserts the named
// run is running and its subagent is still enabled for the parent
// agent — the guard of every mid-run write, the task twin of the
// queue-item guards in item_journal.go. The header carries the thread
// the write resolves to. Membership is read on every save, never
// cached: disabling the subagent stops a running child at its next
// write.
func (s *RunService) requireRunningTaskRun(ctx context.Context, qtx *db.Queries, task SubagentTask) (db.SubagentTask, error) {
	header, err := qtx.GetSubagentTask(ctx, task.TaskID)
	if errors.Is(err, sql.ErrNoRows) {
		return db.SubagentTask{}, ErrUnknownTask
	} else if err != nil {
		return db.SubagentTask{}, err
	}
	enabled, err := qtx.SubagentEnabledForAgent(ctx, db.SubagentEnabledForAgentParams{
		AgentID: header.ParentAgentID, SubagentID: header.SubagentID,
	})
	if err != nil {
		return db.SubagentTask{}, err
	}
	if enabled == 0 {
		return db.SubagentTask{}, fmt.Errorf("%s: %w", task.label(), ErrSubagentUnavailable)
	}
	run, err := qtx.GetSubagentTaskRun(ctx, task.RunID)
	if errors.Is(err, sql.ErrNoRows) {
		return db.SubagentTask{}, ErrTaskRunNotRunning
	} else if err != nil {
		return db.SubagentTask{}, err
	}
	if run.TaskID != task.TaskID || run.State != "running" || run.FinishedMs.Valid {
		return db.SubagentTask{}, fmt.Errorf("%s: %w", task.label(), ErrTaskRunNotRunning)
	}
	return header, nil
}

// RotateSubagentTaskThread commits the mid-loop rotation for one running
// child run: a successor task thread linked to the task's current
// thread, the summary seeded as its first row, ordered references to
// the retained tail, and the header's thread pointer swapped — one
// transaction, so every later write of the run lands in the
// successor. The task id is unchanged and nothing is published.
func (s *RunService) RotateSubagentTaskThread(ctx context.Context, task SubagentTask,
	summary string, retain MidRunRetainMode) error {
	if summary == "" {
		return errors.New("rotate subagent task thread: empty summary")
	}
	return s.taskTx(ctx, "rotate subagent task thread", func(qtx *db.Queries, stamp int64) error {
		header, err := s.requireRunningTaskRun(ctx, qtx, task)
		if err != nil {
			return err
		}
		source := header.ThreadID
		// Between rounds only: a checkpoint with an invocation still
		// open is not a boundary the rotation may cross.
		open, err := qtx.CountOpenSubagentTaskInvocations(ctx, task.RunID)
		if err != nil {
			return err
		}
		if open != 0 {
			return fmt.Errorf("rotate subagent task thread: run %s has %d open invocations", task.label(), open)
		}
		owner := taskOwner(task.TaskID)
		agentCol, taskCol := owner.cols()
		runRows, err := qtx.ListItemRunRows(ctx, db.ListItemRunRowsParams{
			AgentID: agentCol, TaskID: taskCol, ThreadID: source, RunID: task.ThreadRunID(),
		})
		if err != nil {
			return err
		}
		var ids []string
		if len(runRows) == 0 && retain == RetainCurrentRun {
			// A next turn started without a row of its own yet: the
			// newest row of the thread is the request the first model
			// call keeps after the boundary.
			id, err := qtx.GetTaskThreadNewestRowID(ctx, db.GetTaskThreadNewestRowIDParams{
				TaskID: taskCol, ThreadID: source,
			})
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("rotate thread mid-run: item %s retained no rows", task.label())
			} else if err != nil {
				return err
			}
			ids = []string{id}
		} else {
			ids, err = retainedTail(runRows, retain, task.ThreadRunID())
			if err != nil {
				return err
			}
		}
		threadID := uuid.NewString()
		if _, err := qtx.CreateTaskThreadFromTask(ctx, db.CreateTaskThreadFromTaskParams{
			ThreadID: threadID, Kind: threadpage.CompactedKind, CreatedMs: stamp, TaskID: task.TaskID,
		}); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrUnknownTask
			}
			return err
		}
		if _, err := s.seedCompactionSummary(ctx, qtx, owner, threadID, task.ThreadRunID(), summary, ids, stamp); err != nil {
			return err
		}
		// The running run's writes follow it: the expected-source
		// predicate makes a racing or stale swap fail closed.
		if n, err := qtx.SetSubagentTaskThread(ctx, db.SetSubagentTaskThreadParams{
			ThreadID: threadID, TaskID: task.TaskID, SourceThreadID: source,
		}); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%s: thread swap did not match the task's current thread", task.label())
		}
		// Exactly one seeded row shares the stamp; the watermark covers it.
		s.lastPersistedMs = stamp
		return nil
	})
}

// ownedTask is the one owner-scoped task resolution, over a
// transaction's queries or the pool's: an unknown id and a
// caller/target mismatch are the same not-found outcome.
func ownedTask(ctx context.Context, q *db.Queries, taskID, callingAgentID, subagentID string) (db.SubagentTask, error) {
	header, err := q.GetOwnedSubagentTask(ctx, db.GetOwnedSubagentTaskParams{
		TaskID:        taskID,
		ParentAgentID: callingAgentID,
		SubagentID:    subagentID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return db.SubagentTask{}, fmt.Errorf("subagent task %q: %w", taskID, ErrUnknownTask)
	} else if err != nil {
		return db.SubagentTask{}, fmt.Errorf("resolve subagent task %q: %w", taskID, err)
	}
	return header, nil
}

// ownedTask is ownedTask over the service's pool for callers without a
// transaction.
func (s *RunService) ownedTask(ctx context.Context, taskID, callingAgentID, subagentID string) (db.SubagentTask, error) {
	return ownedTask(ctx, s.queries, taskID, callingAgentID, subagentID)
}

// taskOwnerOf resolves a task's recorded subagent under the calling
// agent's authority alone, without naming a subagent: the shared task
// tools learn the recorded subagent first and check it against the
// run's enabled set themselves. An unknown id and a foreign caller are
// the same not-found outcome.
func (s *RunService) taskOwnerOf(ctx context.Context, taskID, callingAgentID string) (string, error) {
	subagentID, err := s.queries.GetSubagentTaskForAgent(ctx, db.GetSubagentTaskForAgentParams{
		TaskID:        taskID,
		ParentAgentID: callingAgentID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("subagent task %q: %w", taskID, ErrUnknownTask)
	} else if err != nil {
		return "", fmt.Errorf("resolve subagent task %q: %w", taskID, err)
	}
	return subagentID, nil
}

// CheckSubagentTaskAccess verifies the task belongs to the calling
// agent and its recorded subagent is currently enabled, without reading
// history. It is the cheap admission step run before runtime setup.
func (s *RunService) CheckSubagentTaskAccess(ctx context.Context, taskID, callingAgentID, subagentID string) error {
	if _, err := s.ownedTask(ctx, taskID, callingAgentID, subagentID); err != nil {
		return err
	}
	enabled, err := s.queries.SubagentEnabledForAgent(ctx, db.SubagentEnabledForAgentParams{
		AgentID: callingAgentID, SubagentID: subagentID,
	})
	if err != nil {
		return fmt.Errorf("resolve subagent membership: %w", err)
	}
	if enabled == 0 {
		return fmt.Errorf("subagent task %q: %w", taskID, ErrSubagentUnavailable)
	}
	return nil
}

// SubagentTaskRunByParentInvocation resolves the task run committed for
// one parent invocation under the caller's authority: found=false means
// no run carries that invocation yet. The lookup is the idempotency
// check before retrying a start whose commit outcome is uncertain.
func (s *RunService) SubagentTaskRunByParentInvocation(ctx context.Context, taskID, callingAgentID, subagentID, invocationID string) (SubagentTask, bool, error) {
	if _, err := s.ownedTask(ctx, taskID, callingAgentID, subagentID); err != nil {
		return SubagentTask{}, false, err
	}
	runID, err := s.queries.GetSubagentTaskRunByParentInvocation(ctx, db.GetSubagentTaskRunByParentInvocationParams{
		TaskID: taskID, ParentInvocationID: invocationID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return SubagentTask{}, false, nil
	} else if err != nil {
		return SubagentTask{}, false, fmt.Errorf("resolve subagent task run for invocation %q: %w", invocationID, err)
	}
	return SubagentTask{TaskID: taskID, RunID: runID}, true, nil
}

// GetSubagentTaskThread reads one task's conversation as model input —
// its current thread and chain through the same replay projection the
// user lane's GetAgentThread serves. The read is admitted only for the
// calling agent and the subagent the call is addressed to, and only
// while that subagent remains enabled for the caller: an unknown id and
// a caller/target mismatch are the same not-found outcome, a disabled
// subagent returns ErrSubagentUnavailable, and no private row is
// returned before those checks. Task threads carry no protocol binding:
// the binding is nil, like any unbound thread.
func (s *RunService) GetSubagentTaskThread(ctx context.Context, taskID, callingAgentID, subagentID string) (AgentThread, error) {
	header, err := s.ownedTask(ctx, taskID, callingAgentID, subagentID)
	if err != nil {
		return AgentThread{}, err
	}
	enabled, err := s.queries.SubagentEnabledForAgent(ctx, db.SubagentEnabledForAgentParams{
		AgentID: callingAgentID, SubagentID: subagentID,
	})
	if err != nil {
		return AgentThread{}, fmt.Errorf("resolve subagent membership: %w", err)
	}
	if enabled == 0 {
		return AgentThread{}, fmt.Errorf("subagent task %q: %w", taskID, ErrSubagentUnavailable)
	}
	_, taskCol := taskOwner(taskID).cols()
	rows, err := s.queries.ListActiveThreadRows(ctx, db.ListActiveThreadRowsParams{
		ID:       taskID,
		AgentID:  sql.NullString{},
		TaskID:   taskCol,
		ThreadID: header.ThreadID,
	})
	if err != nil {
		return AgentThread{}, fmt.Errorf("load subagent task rows: %w", err)
	}
	msgs := make([]*schema.AgenticMessage, 0, len(rows))
	for _, row := range rows {
		if row.Error.Valid {
			continue // display-only: failures never feed the model
		}
		msg, err := decodeMessage(row.ID, row.Payload.String)
		if err != nil {
			return AgentThread{}, err
		}
		substituteOutcome(row.ID, msg, row.Elided != 0)
		msgs = append(msgs, msg)
	}
	return AgentThread{Messages: msgs}, nil
}
