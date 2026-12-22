package agent

// Before-model middlewares for subagent traffic. The parent's inbox
// drains report-ready children into one host-message commit and appends
// the committed messages to the model's state, so a report reaches the
// parent before its next model call — after the current tool batch,
// never interrupting a stream or a running tool. A child's inbox does
// the same for requests that joined its live turn.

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

// BeforeModelRewriteState collects the agent's inbox: the host result
// rows or plain notices and the task runs' states commit together, then
// the committed messages ride the model's state at the end of the
// conversation. A failed write returns a required-write error and
// restores the inbox, so nothing is lost and the run fails as any
// required write does.
func (m *subagentInbox) BeforeModelRewriteState(ctx context.Context, state *adk.TypedChatModelAgentState[*schema.AgenticMessage], _ *adk.TypedModelContext[*schema.AgenticMessage]) (context.Context, *adk.TypedChatModelAgentState[*schema.AgenticMessage], error) {
	children, notices := m.reg.TakeInbox(m.agentID)
	if len(children) == 0 && len(notices) == 0 {
		return ctx, state, nil
	}
	drafts := append(backend.HostResultDrafts(m.runID, resultsOf(children)), backend.HostNoticeDrafts(m.runID, notices)...)
	if err := m.sink.AppendHostMessages(ctx, m.runID, drafts, tasksOf(children)); err != nil {
		m.reg.RestoreInbox(m.agentID, children, notices)
		m.logger.Error().Err(err).Str("agent_id", m.agentID).Msg("persist subagent inbox messages")
		return ctx, state, &requiredWriteError{err: err}
	}
	for _, child := range children {
		m.reg.Delivered(child)
	}
	for _, draft := range drafts {
		state.Messages = append(state.Messages, draft.Message)
	}
	return ctx, state, nil
}

// childInbox is a child turn's before-model middleware: requests the
// parent sent to the live turn since its last model call join here as
// user messages at the end of the conversation, after the turn's
// persisted assistant/tool rows they followed.
type childInbox struct {
	adk.TypedBaseChatModelAgentMiddleware[*schema.AgenticMessage]
	reg            *taskRegistry
	child          *liveChild
	tasks          TaskStore
	task           backend.SubagentTask
	writeCtx       context.Context
	compactor      *midLoopCompactor
	hookRan        bool
	accountedJoins map[string]struct{}
}

// withoutAccountedJoins filters a detached joined queue by invocation
// IDs the current turn has already seen. It retains relative order and
// never compares request text.
func withoutAccountedJoins(joined []joinedRequest, accounted map[string]struct{}) []joinedRequest {
	if len(accounted) == 0 || len(joined) == 0 {
		return joined
	}
	kept := joined[:0]
	for _, request := range joined {
		if request.invocationID != "" {
			if _, ok := accounted[request.invocationID]; ok {
				continue
			}
		}
		kept = append(kept, request)
	}
	return kept
}

// removeParentInvocationMessages removes all user messages carrying the
// invocation ID from a copy of the state slice, only when one is
// present. The input slice is never mutated.
func removeParentInvocationMessages(messages []*schema.AgenticMessage, invocationID string) ([]*schema.AgenticMessage, bool) {
	found := false
	for _, msg := range messages {
		if msg != nil && msg.Role == schema.AgenticRoleTypeUser {
			if id, ok := msg.Extra[backend.ExtraParentInvocation].(string); ok && id == invocationID {
				found = true
				break
			}
		}
	}
	if !found {
		return messages, false
	}
	kept := make([]*schema.AgenticMessage, 0, len(messages))
	for _, msg := range messages {
		if msg != nil && msg.Role == schema.AgenticRoleTypeUser {
			if id, ok := msg.Extra[backend.ExtraParentInvocation].(string); ok && id == invocationID {
				continue
			}
		}
		kept = append(kept, msg)
	}
	return kept, true
}

// BeforeModelRewriteState appends every unread joined request to the
// child's state, in acceptance order, and binds a newly accepted live
// join to the current thread tail before the checkpoint measures it.
// A request that was already saved on an earlier run is moved to the
// end (and any stale copy in the replayed prior state replaced) instead
// of appearing twice.
func (m *childInbox) BeforeModelRewriteState(ctx context.Context, state *adk.TypedChatModelAgentState[*schema.AgenticMessage], _ *adk.TypedModelContext[*schema.AgenticMessage]) (context.Context, *adk.TypedChatModelAgentState[*schema.AgenticMessage], error) {
	firstHook := !m.hookRan
	joinedReqs := withoutAccountedJoins(m.reg.TakeJoined(m.child), m.accountedJoins)
	if m.tasks != nil {
		bindCtx := m.writeCtx
		if bindCtx == nil {
			bindCtx = ctx
		}
		for _, joined := range joinedReqs {
			if joined.invocationID == "" {
				continue
			}
			err := m.tasks.AttachSavedJoinedRequest(bindCtx, m.task, backend.SubagentTaskParent{
				AgentID: m.child.AgentID, InvocationID: joined.invocationID,
			}, m.child.SubagentID)
			if err != nil {
				m.reg.RestoreJoined(m.child, joinedReqs)
				return ctx, state, &requiredWriteError{err: fmt.Errorf("bind joined request: %w", err)}
			}
		}
	}
	for _, joined := range joinedReqs {
		if firstHook && joined.invocationID != "" {
			if kept, removed := removeParentInvocationMessages(state.Messages, joined.invocationID); removed {
				state.Messages = kept
				if m.compactor != nil {
					m.compactor.forgetOlderJoined(joined.invocationID)
				}
			}
		}
		request := joined.request
		if m.child.scrub != nil {
			request = m.child.scrub(request)
		}
		msg := schema.UserAgenticMessage(request)
		if joined.invocationID != "" {
			msg.Extra = map[string]any{backend.ExtraParentInvocation: joined.invocationID}
		}
		state.Messages = append(state.Messages, msg)
	}
	if firstHook {
		if m.accountedJoins == nil {
			m.accountedJoins = make(map[string]struct{})
		}
		for _, msg := range state.Messages {
			if msg != nil && msg.Role == schema.AgenticRoleTypeUser {
				if id, ok := msg.Extra[backend.ExtraParentInvocation].(string); ok && id != "" {
					m.accountedJoins[id] = struct{}{}
				}
			}
		}
	} else if len(joinedReqs) > 0 {
		if m.accountedJoins == nil {
			m.accountedJoins = make(map[string]struct{})
		}
		for _, joined := range joinedReqs {
			if joined.invocationID != "" {
				m.accountedJoins[joined.invocationID] = struct{}{}
			}
		}
	}
	m.hookRan = true
	return ctx, state, nil
}
