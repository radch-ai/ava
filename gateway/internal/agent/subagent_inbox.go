package agent

// Before-model middlewares for subagent traffic. The parent's inbox
// drains queued task updates into one host-message commit and appends
// the committed messages to the model's state, so updates reach the
// parent before its next model call — after the current tool batch,
// never interrupting a stream or a running tool. A child's inbox drains
// its durable follow-up prompts into the current thread and appends
// them to its state at the same boundary.

import (
	"context"
	"fmt"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
)

// subagentInbox is the parent run's before-model middleware. It is
// registered after the recorder and the mid-loop compactor, so the host
// messages it appends are the last state before the model call.
type subagentInbox struct {
	adk.TypedBaseChatModelAgentMiddleware[*schema.AgenticMessage]
	reg            *taskRegistry
	agentID, runID string
	sink           laneRunSink
	logger         zerolog.Logger
}

// inboxDelivery turns one drained queue into the host-message drafts and
// the task runs their hand-over sets, in queue order: one draft per
// entry, and one task per entry carrying a finished outcome.
func inboxDelivery(runID string, entries []inboxEntry) ([]backend.ThreadMessageDraft, []backend.SubagentTask) {
	drafts := make([]backend.ThreadMessageDraft, 0, len(entries))
	var tasks []backend.SubagentTask
	for _, e := range entries {
		if e.notice != nil {
			drafts = append(drafts, backend.HostNoticeDrafts(runID, []backend.HostNotice{*e.notice})...)
			continue
		}
		drafts = append(drafts, backend.HostTaskUpdateDrafts(runID, []backend.TaskUpdate{e.update})...)
		if e.child != nil {
			tasks = append(tasks, backend.SubagentTask{TaskID: e.child.TaskID, RunID: e.child.RunID})
		}
	}
	return drafts, tasks
}

// BeforeModelRewriteState collects the agent's inbox: the queued
// lifecycle updates and notices and the finished runs' hand-over states
// commit together, then the committed messages ride the model's state
// at the end of the conversation in queue order. A failed write returns
// a required-write error and restores the inbox, so nothing is lost and
// the run fails as any required write does.
func (m *subagentInbox) BeforeModelRewriteState(ctx context.Context, state *adk.TypedChatModelAgentState[*schema.AgenticMessage], _ *adk.TypedModelContext[*schema.AgenticMessage]) (context.Context, *adk.TypedChatModelAgentState[*schema.AgenticMessage], error) {
	entries := m.reg.TakeInbox(m.agentID)
	if len(entries) == 0 {
		return ctx, state, nil
	}
	drafts, tasks := inboxDelivery(m.runID, entries)
	if err := m.sink.AppendHostMessages(ctx, m.runID, drafts, tasks); err != nil {
		m.reg.RestoreInbox(m.agentID, entries)
		m.logger.Error().Err(err).Str("agent_id", m.agentID).Msg("persist subagent inbox messages")
		return ctx, state, &requiredWriteError{err: err}
	}
	for _, e := range entries {
		if e.child != nil {
			m.reg.Delivered(e.child)
		}
	}
	for _, draft := range drafts {
		state.Messages = append(state.Messages, draft.Message)
	}
	return ctx, state, nil
}

// childInbox is a child turn's before-model middleware: accepted
// follow-up prompts live in the task's durable inbox until the child's
// next model request; here they are appended to the task's current
// thread and removed from the inbox in the same transaction, and the
// committed copies ride the model's state at the end of the
// conversation, after the turn's persisted rows.
type childInbox struct {
	adk.TypedBaseChatModelAgentMiddleware[*schema.AgenticMessage]
	tasks    TaskStore
	task     backend.SubagentTask
	writeCtx context.Context
}

// BeforeModelRewriteState drains the durable inbox into the task's
// current thread and appends the committed copies to the child's state,
// in acceptance order.
func (m *childInbox) BeforeModelRewriteState(ctx context.Context, state *adk.TypedChatModelAgentState[*schema.AgenticMessage], _ *adk.TypedModelContext[*schema.AgenticMessage]) (context.Context, *adk.TypedChatModelAgentState[*schema.AgenticMessage], error) {
	writeCtx := m.writeCtx
	if writeCtx == nil {
		writeCtx = ctx
	}
	prompts, err := m.tasks.DrainSubagentTaskPrompts(writeCtx, m.task)
	if err != nil {
		return ctx, state, &requiredWriteError{err: fmt.Errorf("drain task inbox: %w", err)}
	}
	for _, p := range prompts {
		// The durable inbox stores the scrubbed copy; the committed row
		// and the model input are that same copy.
		state.Messages = append(state.Messages, schema.UserAgenticMessage(p.Request))
	}
	return ctx, state, nil
}
