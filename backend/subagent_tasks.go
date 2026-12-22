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

// SubagentTask names one child run: the task by its stable execution
// id and the run by its number. Every later write names both.
type SubagentTask struct {
	ExecutionID string
	RunNo       int64
}

// SubagentTaskResult is one ended child turn as the parent is told it.
type SubagentTaskResult struct {
	ParentAgentID string
	ExecutionID   string
	RunNo         int64
	SubagentID    string // immutable id, carried for the boot check's liveness list
	Subagent      string // display name
	Status        string // completed when Body is a report, failed when Body is a reason
	Body          string
}

// RunID is the thread rows' run_id for the child run — the grouping
// the replay projection pairs call groups and outcomes by, and the id
// the gateway's recorder stamps on the rows it drafts.
func (t SubagentTask) RunID() string {
	return fmt.Sprintf("%s/%d", t.ExecutionID, t.RunNo)
}

// StartSubagentTask creates a task with its first run and private
// thread and commits the assigned request as the thread's user row —
// one transaction, so an execution id is never observable without its
// durable conversation. The caller supplies the execution id (the
// gateway mints one before the task is created); the run starts
// running, and the returned task names it for every later write.
func (s *RunService) StartSubagentTask(ctx context.Context, executionID string, parent SubagentTaskParent,
	subagentID, request string) (*SubagentTask, error) {
	task := &SubagentTask{ExecutionID: executionID}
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
			return fmt.Errorf("subagent task %q: %w", executionID, ErrSubagentUnavailable)
		}
		if err := qtx.CreateSubagentTask(ctx, db.CreateSubagentTaskParams{
			ExecutionID:        task.ExecutionID,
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
			ID: threadID, TaskID: sql.NullString{String: task.ExecutionID, Valid: true}, CreatedAt: stamp,
		}); err != nil {
			return err
		}
		runNo, err := qtx.NextSubagentTaskRunNo(ctx, task.ExecutionID)
		if err != nil {
			return err
		}
		if err := qtx.StartSubagentTaskRun(ctx, db.StartSubagentTaskRunParams{
			ExecutionID:        task.ExecutionID,
			RunNo:              runNo,
			Request:            request,
			ParentItemID:       parent.ItemID,
			ParentInvocationID: parent.InvocationID,
			StartedMs:          stamp,
		}); err != nil {
			return err
		}
		task.RunNo = runNo
		if _, err := s.insertRows(ctx, qtx, taskOwner(task.ExecutionID), threadID, stamp, []ThreadMessageDraft{{
			RunID:   task.RunID(),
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

// ContinueSubagentTask starts the task's next run: the next run
// number, the request committed once as the thread's user row, in the
// task's current thread — one transaction, the same shell and writer
// as the first run. The header is resolved under the caller's
// authority (calling agent and target subagent), so an unknown id and a
// caller/target mismatch are the same not-found outcome; no private
// history is touched. The previous run's state is not consulted: an
// abandoned running row is history, not a lock.
func (s *RunService) ContinueSubagentTask(ctx context.Context, executionID string,
	parent SubagentTaskParent, subagentID, request string) (*SubagentTask, error) {
	return s.startSubagentTaskTurn(ctx, "continue subagent task", executionID, parent, subagentID, request, true, nil)
}

// StartNextSubagentTaskTurn starts the task's next run for a request
// already saved in the task thread (a joined request read after its
// turn ended): the request is the run's recorded text and no new user
// row commits.
func (s *RunService) StartNextSubagentTaskTurn(ctx context.Context, executionID string,
	parent SubagentTaskParent, subagentID, request string, savedInvocations []string) (*SubagentTask, error) {
	return s.startSubagentTaskTurn(ctx, "start next subagent task turn", executionID, parent, subagentID, request, false, savedInvocations)
}

func bindJoinedRequestRow(ctx context.Context, qtx *db.Queries, task SubagentTask,
	threadID, parentInvocationID string, at int64) error {
	taskID := sql.NullString{String: task.ExecutionID, Valid: true}
	invocation := sql.NullString{String: parentInvocationID, Valid: true}
	if err := qtx.DeleteJoinedRequestRefs(ctx, db.DeleteJoinedRequestRefsParams{
		TaskID:             taskID,
		ParentInvocationID: invocation,
	}); err != nil {
		return fmt.Errorf("bind joined request %q: %w", parentInvocationID, err)
	}
	n, err := qtx.BindJoinedRequestRowToRun(ctx, db.BindJoinedRequestRowToRunParams{
		RunID:              task.RunID(),
		ThreadID:           threadID,
		CreatedAt:          at,
		TaskID:             taskID,
		ParentInvocationID: invocation,
	})
	if err != nil {
		return fmt.Errorf("bind joined request %q: %w", parentInvocationID, err)
	}
	if n == 0 {
		return fmt.Errorf("bind joined request %q: no saved request row", parentInvocationID)
	}
	if n != 1 {
		return fmt.Errorf("bind joined request %q: matched %d saved request rows, want 1", parentInvocationID, n)
	}
	return nil
}

// startSubagentTaskTurn is one next-run transaction: the next run
// number and its row, plus the request's user row when the caller has
// not committed it already. For a saved joined request, joinedInvocations
// moves those pre-committed request rows into the new run's current
// thread at the start stamp, after prior context, so shared replay,
// inspection, and rotation see them in order.
func (s *RunService) startSubagentTaskTurn(ctx context.Context, label, executionID string,
	parent SubagentTaskParent, subagentID, request string, commitRequest bool, joinedInvocations []string) (*SubagentTask, error) {
	task := &SubagentTask{ExecutionID: executionID}
	err := s.taskTx(ctx, label, func(qtx *db.Queries, stamp int64) error {
		header, err := ownedTask(ctx, qtx, executionID, parent.AgentID, subagentID)
		if err != nil {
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
			return fmt.Errorf("subagent task %q: %w", executionID, ErrSubagentUnavailable)
		}
		runNo, err := qtx.NextSubagentTaskRunNo(ctx, executionID)
		if err != nil {
			return err
		}
		if err := qtx.StartSubagentTaskRun(ctx, db.StartSubagentTaskRunParams{
			ExecutionID:        executionID,
			RunNo:              runNo,
			Request:            request,
			ParentItemID:       parent.ItemID,
			ParentInvocationID: parent.InvocationID,
			StartedMs:          stamp,
		}); err != nil {
			return err
		}
		task.RunNo = runNo
		if commitRequest {
			if _, err := s.insertRows(ctx, qtx, taskOwner(executionID), header.ThreadID, stamp, []ThreadMessageDraft{{
				RunID:   task.RunID(),
				Message: schema.UserAgenticMessage(request),
			}}); err != nil {
				return err
			}
			s.lastPersistedMs = stamp
		} else {
			var bound int64
			for _, invocationID := range joinedInvocations {
				if invocationID == "" {
					continue
				}
				at := stamp + bound
				if err := bindJoinedRequestRow(ctx, qtx, *task, header.ThreadID, invocationID, at); err != nil {
					return err
				}
				bound++
			}
			if bound > 0 {
				s.lastPersistedMs = stamp + bound - 1
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return task, nil
}

// JoinSubagentTaskRun saves a request that joined a live child turn:
// the request row commits in the task's current thread before the call
// is accepted, carrying the parent invocation that submitted it, so a
// process that dies before the child reads it still has the request in
// the saved conversation. It starts no run and moves no run number.
func (s *RunService) JoinSubagentTaskRun(ctx context.Context, task SubagentTask, parent SubagentTaskParent,
	subagentID, request string) error {
	return s.taskTx(ctx, "join subagent task run", func(qtx *db.Queries, stamp int64) error {
		if _, err := ownedTask(ctx, qtx, task.ExecutionID, parent.AgentID, subagentID); err != nil {
			return err
		}
		header, err := s.requireRunningTaskRun(ctx, qtx, task)
		if err != nil {
			return err
		}
		msg := schema.UserAgenticMessage(request)
		msg.Extra = map[string]any{ExtraParentInvocation: parent.InvocationID}
		if _, err := s.insertRows(ctx, qtx, taskOwner(task.ExecutionID), header.ThreadID, stamp, []ThreadMessageDraft{{
			RunID:   task.RunID(),
			Message: msg,
		}}); err != nil {
			return err
		}
		s.lastPersistedMs = stamp
		return nil
	})
}

// AttachSavedJoinedRequest moves a request already saved by
// JoinSubagentTaskRun onto a newer live run of the same task: the row
// joins that run's current thread at the end, so childInbox can consume
// it in order without inserting a duplicate.
func (s *RunService) AttachSavedJoinedRequest(ctx context.Context, task SubagentTask,
	parent SubagentTaskParent, subagentID string) error {
	return s.taskTx(ctx, "attach saved joined request", func(qtx *db.Queries, stamp int64) error {
		header, err := ownedTask(ctx, qtx, task.ExecutionID, parent.AgentID, subagentID)
		if err != nil {
			return err
		}
		if _, err := s.requireRunningTaskRun(ctx, qtx, task); err != nil {
			return err
		}
		if err := bindJoinedRequestRow(ctx, qtx, task, header.ThreadID, parent.InvocationID, stamp); err != nil {
			return err
		}
		s.lastPersistedMs = stamp
		return nil
	})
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
		if _, err := s.insertRows(ctx, qtx, taskOwner(task.ExecutionID), header.ThreadID, stamp, msgs); err != nil {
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
			ExecutionID:  task.ExecutionID,
			RunNo:        task.RunNo,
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
			ExecutionID: task.ExecutionID, InvocationID: invocationID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return errTaskInvocationNotOpen
		} else if err != nil {
			return err
		}
		if invocation.State != "open" || invocation.RunNo != task.RunNo {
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
		if _, err := s.insertRows(ctx, qtx, taskOwner(task.ExecutionID), header.ThreadID, stamp, []ThreadMessageDraft{{
			RunID:   task.RunID(),
			Message: outcome,
		}}); err != nil {
			return err
		}
		if n, err := qtx.FinishSubagentTaskToolInvocation(ctx, db.FinishSubagentTaskToolInvocationParams{
			ExecutionID: task.ExecutionID, InvocationID: invocationID,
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
		if _, err := s.insertRows(ctx, qtx, taskOwner(task.ExecutionID), header.ThreadID, stamp, msgs); err != nil {
			return err
		}
		if n, err := qtx.EndSubagentTaskRun(ctx, db.EndSubagentTaskRunParams{
			FinalReport: sql.NullString{String: report, Valid: report != ""},
			FinishedMs:  sql.NullInt64{Int64: stamp, Valid: true},
			Reason:      sql.NullString{String: reason, Valid: reason != ""},
			ExecutionID: task.ExecutionID,
			RunNo:       task.RunNo,
		}); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%s: %w", task.RunID(), ErrTaskRunNotRunning)
		}
		if _, err := qtx.InterruptOpenSubagentTaskInvocations(ctx, db.InterruptOpenSubagentTaskInvocationsParams{
			ExecutionID: task.ExecutionID, RunNo: task.RunNo,
		}); err != nil {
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
			FinishedMs:  sql.NullInt64{Int64: stamp, Valid: true},
			Reason:      sql.NullString{String: reason, Valid: reason != ""},
			ExecutionID: task.ExecutionID,
			RunNo:       task.RunNo,
		}); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%s: %w", task.RunID(), ErrTaskRunNotRunning)
		}
		if _, err := qtx.InterruptOpenSubagentTaskInvocations(ctx, db.InterruptOpenSubagentTaskInvocationsParams{
			ExecutionID: task.ExecutionID, RunNo: task.RunNo,
		}); err != nil {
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
		n, err := qtx.SetSubagentTaskRunHandedOver(ctx, db.SetSubagentTaskRunHandedOverParams{
			ExecutionID: task.ExecutionID, RunNo: task.RunNo,
		})
		if err != nil {
			return err
		}
		if n == 1 {
			continue
		}
		if _, err := qtx.GetSubagentTaskRun(ctx, db.GetSubagentTaskRunParams{
			ExecutionID: task.ExecutionID, RunNo: task.RunNo,
		}); errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return err
		}
		return fmt.Errorf("%s: %w", task.RunID(), ErrTaskRunNotRunning)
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
				FinishedMs:  sql.NullInt64{Int64: stamp, Valid: true},
				Reason:      sql.NullString{String: interruptedNotice, Valid: true},
				ExecutionID: row.ExecutionID,
				RunNo:       row.RunNo,
			}); err != nil {
				return err
			} else if n != 1 {
				return fmt.Errorf("%s/%d: %w", row.ExecutionID, row.RunNo, ErrTaskRunNotRunning)
			}
			if _, err := qtx.InterruptOpenSubagentTaskInvocations(ctx, db.InterruptOpenSubagentTaskInvocationsParams{
				ExecutionID: row.ExecutionID, RunNo: row.RunNo,
			}); err != nil {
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
			ExecutionID:   row.ExecutionID,
			RunNo:         row.RunNo,
			SubagentID:    row.SubagentID,
			Subagent:      row.SubagentName,
			Status:        "completed",
			Body:          row.FinalReport.String,
		}
		if row.Reason.Valid && row.Reason.String != "" {
			result.Status = "failed"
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
	header, err := qtx.GetSubagentTask(ctx, task.ExecutionID)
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
		return db.SubagentTask{}, fmt.Errorf("%s: %w", task.RunID(), ErrSubagentUnavailable)
	}
	run, err := qtx.GetSubagentTaskRun(ctx, db.GetSubagentTaskRunParams{
		ExecutionID: task.ExecutionID, RunNo: task.RunNo,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return db.SubagentTask{}, ErrTaskRunNotRunning
	} else if err != nil {
		return db.SubagentTask{}, err
	}
	if run.State != "running" || run.FinishedMs.Valid {
		return db.SubagentTask{}, fmt.Errorf("%s: %w", task.RunID(), ErrTaskRunNotRunning)
	}
	return header, nil
}

// RotateSubagentTaskThread commits the mid-loop rotation for one running
// child run: a successor task thread linked to the task's current
// thread, the summary seeded as its first row, ordered references to
// the retained tail, and the header's thread pointer swapped — one
// transaction, so every later write of the run lands in the
// successor. The execution id is unchanged and nothing is published.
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
		open, err := qtx.CountOpenSubagentTaskInvocations(ctx, db.CountOpenSubagentTaskInvocationsParams{
			ExecutionID: task.ExecutionID, RunNo: task.RunNo,
		})
		if err != nil {
			return err
		}
		if open != 0 {
			return fmt.Errorf("rotate subagent task thread: run %s has %d open invocations", task.RunID(), open)
		}
		owner := taskOwner(task.ExecutionID)
		agentCol, taskCol := owner.cols()
		runRows, err := qtx.ListItemRunRows(ctx, db.ListItemRunRowsParams{
			AgentID: agentCol, TaskID: taskCol, ThreadID: source, RunID: task.RunID(),
		})
		if err != nil {
			return err
		}
		var ids []string
		if len(runRows) == 0 && retain == RetainCurrentRun {
			// A next turn started from a request row an earlier run already
			// saved has no row of its own yet: the newest row of the thread
			// is the request the first model call keeps after the boundary.
			id, err := qtx.GetTaskThreadNewestRowID(ctx, db.GetTaskThreadNewestRowIDParams{
				TaskID: taskCol, ThreadID: source,
			})
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("rotate thread mid-run: item %s retained no rows", task.RunID())
			} else if err != nil {
				return err
			}
			ids = []string{id}
		} else {
			ids, err = retainedTail(runRows, retain, task.RunID())
			if err != nil {
				return err
			}
		}
		threadID := uuid.NewString()
		if _, err := qtx.CreateTaskThreadFromTask(ctx, db.CreateTaskThreadFromTaskParams{
			ThreadID: threadID, Kind: threadpage.CompactedKind, CreatedMs: stamp, ExecutionID: task.ExecutionID,
		}); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrUnknownTask
			}
			return err
		}
		if _, err := s.seedCompactionSummary(ctx, qtx, owner, threadID, task.RunID(), summary, ids, stamp); err != nil {
			return err
		}
		// The running run's writes follow it: the expected-source
		// predicate makes a racing or stale swap fail closed.
		if n, err := qtx.SetSubagentTaskThread(ctx, db.SetSubagentTaskThreadParams{
			ThreadID: threadID, ExecutionID: task.ExecutionID, SourceThreadID: source,
		}); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%s: thread swap did not match the task's current thread", task.RunID())
		}
		// Exactly one seeded row shares the stamp; the watermark covers it.
		s.lastPersistedMs = stamp
		return nil
	})
}

// ownedTask is the one owner-scoped task resolution, over a
// transaction's queries or the pool's: an unknown id and a
// caller/target mismatch are the same not-found outcome.
func ownedTask(ctx context.Context, q *db.Queries, executionID, callingAgentID, subagentID string) (db.SubagentTask, error) {
	header, err := q.GetOwnedSubagentTask(ctx, db.GetOwnedSubagentTaskParams{
		ExecutionID:   executionID,
		ParentAgentID: callingAgentID,
		SubagentID:    subagentID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return db.SubagentTask{}, fmt.Errorf("subagent task %q: %w", executionID, ErrUnknownTask)
	} else if err != nil {
		return db.SubagentTask{}, fmt.Errorf("resolve subagent task %q: %w", executionID, err)
	}
	return header, nil
}

// ownedTask is ownedTask over the service's pool for callers without a
// transaction.
func (s *RunService) ownedTask(ctx context.Context, executionID, callingAgentID, subagentID string) (db.SubagentTask, error) {
	return ownedTask(ctx, s.queries, executionID, callingAgentID, subagentID)
}

// taskOwnerOf resolves a task's recorded subagent under the calling
// agent's authority alone, without naming a subagent: the shared task
// tools learn the recorded subagent first and check it against the
// run's enabled set themselves. An unknown id and a foreign caller are
// the same not-found outcome.
func (s *RunService) taskOwnerOf(ctx context.Context, executionID, callingAgentID string) (string, error) {
	subagentID, err := s.queries.GetSubagentTaskForAgent(ctx, db.GetSubagentTaskForAgentParams{
		ExecutionID:   executionID,
		ParentAgentID: callingAgentID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("subagent task %q: %w", executionID, ErrUnknownTask)
	} else if err != nil {
		return "", fmt.Errorf("resolve subagent task %q: %w", executionID, err)
	}
	return subagentID, nil
}

// CheckSubagentTaskAccess verifies the task belongs to the calling
// agent and its recorded subagent is currently enabled, without reading
// history. It is the cheap admission step run before runtime setup.
func (s *RunService) CheckSubagentTaskAccess(ctx context.Context, executionID, callingAgentID, subagentID string) error {
	if _, err := s.ownedTask(ctx, executionID, callingAgentID, subagentID); err != nil {
		return err
	}
	enabled, err := s.queries.SubagentEnabledForAgent(ctx, db.SubagentEnabledForAgentParams{
		AgentID: callingAgentID, SubagentID: subagentID,
	})
	if err != nil {
		return fmt.Errorf("resolve subagent membership: %w", err)
	}
	if enabled == 0 {
		return fmt.Errorf("subagent task %q: %w", executionID, ErrSubagentUnavailable)
	}
	return nil
}

// SubagentTaskRunByParentInvocation resolves the task run committed for
// one parent invocation under the caller's authority: found=false means
// no run carries that invocation yet. The lookup is the idempotency
// check before retrying a start whose commit outcome is uncertain.
func (s *RunService) SubagentTaskRunByParentInvocation(ctx context.Context, executionID, callingAgentID, subagentID, invocationID string) (SubagentTask, bool, error) {
	if _, err := s.ownedTask(ctx, executionID, callingAgentID, subagentID); err != nil {
		return SubagentTask{}, false, err
	}
	runNo, err := s.queries.GetSubagentTaskRunByParentInvocation(ctx, db.GetSubagentTaskRunByParentInvocationParams{
		ExecutionID: executionID, ParentInvocationID: invocationID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return SubagentTask{}, false, nil
	} else if err != nil {
		return SubagentTask{}, false, fmt.Errorf("resolve subagent task run for invocation %q: %w", invocationID, err)
	}
	return SubagentTask{ExecutionID: executionID, RunNo: runNo}, true, nil
}

// LatestSubagentTaskRunNo returns the task's newest run number under the
// caller's authority, for deciding whether another continuation already
// picked up saved joined requests.
func (s *RunService) LatestSubagentTaskRunNo(ctx context.Context, executionID, callingAgentID, subagentID string) (int64, error) {
	if _, err := s.ownedTask(ctx, executionID, callingAgentID, subagentID); err != nil {
		return 0, err
	}
	runNo, err := s.queries.LatestSubagentTaskRunNo(ctx, executionID)
	if err != nil {
		return 0, fmt.Errorf("latest subagent task run: %w", err)
	}
	return runNo, nil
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
func (s *RunService) GetSubagentTaskThread(ctx context.Context, executionID, callingAgentID, subagentID string) (AgentThread, error) {
	header, err := s.ownedTask(ctx, executionID, callingAgentID, subagentID)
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
		return AgentThread{}, fmt.Errorf("subagent task %q: %w", executionID, ErrSubagentUnavailable)
	}
	_, taskCol := taskOwner(executionID).cols()
	rows, err := s.queries.ListActiveThreadRows(ctx, db.ListActiveThreadRowsParams{
		ID:       executionID,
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
