package backend

// The gateway's thread sink: runs land here so a conversation
// survives restarts. One writer, strictly ordered — the read side walks
// by created_at (id only breaks exact ties, and minted ids are
// random), so equal timestamps could scramble a run's roles.
//
// Each row stores one complete schema.AgenticMessage as JSON — the
// whole message, never a projection: role, ordered blocks, response
// metadata, and message and block extras ride the payload, and replay
// unmarshals it back. Journal error rows carry plain failure text in
// the nullable error column with no payload; function_tool_result_call_id
// marks tool-outcome rows for /shake selection and page serving.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/threadpage"
)

// Ava-internal message markers riding msg.Extra — the same mechanism
// item phase. They are persisted in the payload and never read by a
// bridge: the gateway's replay rules and the display projection own
// them. The canonical definitions live in threadpage, where the
// display projection decodes them.
const (
	ExtraToolError = threadpage.ExtraToolError
	ExtraIsSummary = threadpage.ExtraIsSummary
	// ExtraSubagentResult rides a host-written subagent result row.
	ExtraSubagentResult = threadpage.ExtraSubagentResult
	// ExtraParentInvocation rides a joined request's user row.
	ExtraParentInvocation = threadpage.ExtraParentInvocation
	// ExtraToolInvocation rides a subagent task tool-outcome row and names
	// the invocation identity that produced it.
	ExtraToolInvocation = "ava_tool_invocation"
)

// ErrUnknownAgent is the pointer resolve's answer for an agent that
// does not exist — surfaced verbatim so callers can tell a missing
// agent from a storage failure.
var ErrUnknownAgent = errors.New("agent not found")

// threadOwner names a conversation's owner: exactly one of an agent or
// a subagent task. It is the one place the thread tables' nullable
// owner columns are bound. Shared statements take both columns and
// the unused owner is NULL, which never satisfies an equality
// predicate; agent-only statements take the agent column alone, which
// task rows (NULL agent_id) never match.
type threadOwner struct {
	agentID string
	taskID  string
}

func agentOwner(agentID string) threadOwner { return threadOwner{agentID: agentID} }

func taskOwner(taskID string) threadOwner { return threadOwner{taskID: taskID} }

// cols renders the owner as the two owner columns of a shared
// statement: the owner's column set, the other NULL.
func (o threadOwner) cols() (agent, task sql.NullString) {
	if o.taskID != "" {
		return sql.NullString{}, sql.NullString{String: o.taskID, Valid: true}
	}
	return sql.NullString{String: o.agentID, Valid: true}, sql.NullString{}
}

// agentCol is the agent half alone, for an agent-only statement.
func (o threadOwner) agentCol() sql.NullString {
	agent, _ := o.cols()
	return agent
}

// ThreadMessageDraft is a message queued for the thread. An empty ID
// has the sink mint one; a supplied ID (terminal error rows, so the
// failure's event can name its stored row) is used verbatim. The
// timestamp stays the sink's — it owns ordering. RunID groups the
// queue item's rows. Message is the complete Eino message to persist;
// it is nil only on journal error rows, which carry ErrorText instead.
type ThreadMessageDraft struct {
	ID        string
	RunID     string
	Message   *schema.AgenticMessage
	ErrorText string
	// IsSummary marks the seeded summary of a compaction successor;
	// only the compaction rotations set it.
	IsSummary bool
	// IsHost marks a host-written subagent result row: the message must
	// be a user message carrying Extra[ExtraSubagentResult].
	IsHost bool
}

// AgentThread is one execution thread's replay answer: the thread's
// protocol binding (nil for unbound) and its whole messages in replay
// order, oldest first. Error rows are display-only and never here; a
// row the shake engine elided answers with the placeholder naming its
// stored row, exactly as the model saw it at write time minus the
// oversized payload.
type AgentThread struct {
	ProviderProtocol *apitypes.ProviderProtocol
	Messages         []*schema.AgenticMessage
}

// ActiveThreadID resolves the agent's execution thread — the pointer
// the sink resolves when writing and replay resolves when reading for
// the next executing prompt. ErrUnknownAgent names a missing agent;
// this never repairs or creates.
func (s *RunService) ActiveThreadID(ctx context.Context, agentID string) (string, error) {
	threadID, err := s.queries.GetActiveThreadID(ctx, agentID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUnknownAgent
	} else if err != nil {
		return "", fmt.Errorf("resolve active thread: %w", err)
	}
	return threadID, nil
}

// GetAgentThread reads one thread as model input, scoped to its agent —
// the naming family of GetAgentConfig. The display page reads one
// thread per request instead (threadpage.Read). The binding is thread
// metadata, carried even when the thread has no messages; the messages
// are the stored payloads unmarshaled whole, in replay order, with
// elided tool results answering as their placeholders and failed
// outcomes as their recorded error text. Nothing is re-projected or
// reassembled: what the model wrote is what the model reads back.
func (s *RunService) GetAgentThread(ctx context.Context, agentID, threadID string) (AgentThread, error) {
	proto, err := s.queries.GetThreadProviderProtocol(ctx, db.GetThreadProviderProtocolParams{
		AgentID: agentOwner(agentID).agentCol(),
		ID:      threadID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return AgentThread{}, fmt.Errorf("load thread %s for %s: %w", threadID, agentID, ErrUnknownAgent)
	} else if err != nil {
		return AgentThread{}, fmt.Errorf("load thread binding: %w", err)
	}
	var binding *apitypes.ProviderProtocol
	if proto.Valid {
		p := apitypes.ProviderProtocol(proto.String)
		binding = &p
	}
	rows, err := s.queries.ListActiveThreadRows(ctx, db.ListActiveThreadRowsParams{
		ID:       agentID,
		AgentID:  agentOwner(agentID).agentCol(),
		TaskID:   sql.NullString{},
		ThreadID: threadID,
	})
	if err != nil {
		return AgentThread{}, fmt.Errorf("load thread rows: %w", err)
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
	return AgentThread{ProviderProtocol: binding, Messages: msgs}, nil
}

// decodeMessage parses one stored payload back into the whole Eino
// message. An undecodable payload names its row: the model must never
// see a silently corrupt history.
func decodeMessage(rowID, payload string) (*schema.AgenticMessage, error) {
	var msg schema.AgenticMessage
	if err := json.Unmarshal([]byte(payload), &msg); err != nil {
		return nil, fmt.Errorf("decode thread row %s: %w", rowID, err)
	}
	if err := threadpage.ValidateMessage(rowID, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

// toolErrorText returns a tool-outcome message's recorded failure text
// — the Extra marker a failed invocation stamps — or "" when the
// invocation succeeded.
func toolErrorText(msg *schema.AgenticMessage) string {
	if msg == nil {
		return ""
	}
	if text, ok := msg.Extra[ExtraToolError].(string); ok {
		return text
	}
	return ""
}

// substituteOutcome rewrites one replayed message's tool-result
// content into the model-facing text: the recorded error text when the
// invocation failed (the Extra marker's value), and the placeholder
// naming the stored row when the row is elided — sized by exactly the
// text it replaces. A successful, un-elided outcome passes through
// verbatim. The stored payload is never rewritten.
func substituteOutcome(rowID string, msg *schema.AgenticMessage, elided bool) {
	if errText := toolErrorText(msg); errText == "" && !elided {
		return
	}
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		r := b.FunctionToolResult
		if r == nil {
			continue
		}
		text := toolResultModelText(msg, r)
		if elided {
			text = elidedReference(rowID, len(text))
		}
		r.Content = []*schema.FunctionToolResultContentBlock{{
			Type: schema.FunctionToolResultContentBlockTypeText,
			Text: &schema.UserInputText{Text: text},
		}}
	}
}

// toolResultModelText is the model-facing text of one function tool
// result: the recorded error text when the invocation failed (the
// marker's value), else the block's own content text. Both the elision
// walk and the restore read answer through it, so the
// which-field-is-the-text rule has one home.
func toolResultModelText(msg *schema.AgenticMessage, r *schema.FunctionToolResult) string {
	if errText := toolErrorText(msg); errText != "" {
		return errText
	}
	var out []byte
	for _, c := range r.Content {
		if c != nil && c.Text != nil {
			out = append(out, c.Text.Text...)
		}
	}
	return string(out)
}

// declaredCallIDs is the call ids of a message's function tool call
// blocks, in declared order. An empty id or name, or a repeat within
// one message, is corruption the write path rejects.
func declaredCallIDs(msg *schema.AgenticMessage) ([]string, error) {
	if msg == nil {
		return nil, nil
	}
	var out []string
	seen := make(map[string]struct{})
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		if b.FunctionToolCall == nil {
			continue
		}
		c := b.FunctionToolCall
		if c.CallID == "" || c.Name == "" {
			return nil, errors.New("model message: call without id or name")
		}
		if _, dup := seen[c.CallID]; dup {
			return nil, fmt.Errorf("model message: repeated call id %q", c.CallID)
		}
		seen[c.CallID] = struct{}{}
		out = append(out, c.CallID)
	}
	return out, nil
}
