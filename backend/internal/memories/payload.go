package memories

// The retained payload: one finished item's original input and its
// terminal answer, in order. The SQL read pins the agent and run scope
// and excludes journal errors and seeded summaries; the Go projection
// keeps only visible text: tool outcomes (user-role FunctionToolResult
// blocks), mixed assistant call+text preludes, tool calls, and
// reasoning/signature blocks never enter.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/security"
	"github.com/radch-ai/ava/backend/internal/threadpage"
)

// TurnMessage is one retained conversation message, in Hindsight's
// conversation-array shape. IDs, roles, and times are the original
// records', never ingestion-time reconstructions.
type TurnMessage struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	Text      string `json:"text"`
	Timestamp string `json:"timestamp"`
}

// ErrNothingToLearn reports a finished item with no assistant answer:
// the input alone is not a learnable event.
var ErrNothingToLearn = errors.New("nothing to learn")

// BuildPayload reads the eligible rows for one finished item, scrubs
// them, and returns the JSON conversation array. The caller supplies
// the document id for the delivery.
func BuildPayload(ctx context.Context, q *db.Queries, scrubber *security.Scrubber,
	agentID, itemID string,
) (string, error) {
	rows, err := q.ListMemoryPayloadRows(ctx, db.ListMemoryPayloadRowsParams{
		AgentID: sql.NullString{String: agentID, Valid: true},
		RunID:   itemID,
	})
	if err != nil {
		return "", fmt.Errorf("read payload rows: %w", err)
	}
	if len(rows) == 0 {
		return "", fmt.Errorf("item %s has no eligible conversation rows", itemID)
	}

	// A finished run retains its original input text and only its
	// terminal answer; tool outcomes and call rounds are skipped.
	var msgs []TurnMessage
	var answer TurnMessage
	hasAnswer := false
	answerAt := 0
	for _, row := range rows {
		var msg schema.AgenticMessage
		if err := json.Unmarshal([]byte(row.Payload.String), &msg); err != nil {
			return "", fmt.Errorf("decode payload row %s: %w", row.ID, err)
		}
		if err := threadpage.ValidateMessage(row.ID, &msg); err != nil {
			return "", err
		}
		switch msg.Role {
		case schema.AgenticRoleTypeUser:
			text, ok := userPayloadText(&msg)
			if !ok {
				continue
			}
			text, _ = scrubber.ScrubString(text)
			msgs = append(msgs, TurnMessage{
				ID:        row.ID,
				Role:      string(msg.Role),
				Text:      text,
				Timestamp: threadpage.ISOTime(row.CreatedAt),
			})
		case schema.AgenticRoleTypeAssistant:
			text, ok := assistantPayloadText(&msg)
			if !ok {
				continue
			}
			answer = TurnMessage{
				ID:        row.ID,
				Role:      string(msg.Role),
				Text:      text,
				Timestamp: threadpage.ISOTime(row.CreatedAt),
			}
			hasAnswer = true
			answerAt = len(msgs)
		}
	}
	if !hasAnswer {
		return "", ErrNothingToLearn
	}
	answer.Text, _ = scrubber.ScrubString(answer.Text)
	msgs = append(msgs, TurnMessage{})
	copy(msgs[answerAt+1:], msgs[answerAt:])
	msgs[answerAt] = answer

	encoded, err := json.Marshal(msgs)
	if err != nil {
		return "", fmt.Errorf("encode payload: %w", err)
	}
	return string(encoded), nil
}

// userPayloadText projects the visible input text of a user message.
// User-role tool outcomes (FunctionToolResult blocks) are structure,
// never input, and are skipped even when the message carries text too.
func userPayloadText(msg *schema.AgenticMessage) (string, bool) {
	var out strings.Builder
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		if b.FunctionToolResult != nil || b.ToolSearchFunctionToolResult != nil ||
			b.ServerToolResult != nil || b.MCPToolResult != nil || b.MCPListToolsResult != nil {
			return "", false
		}
		if b.UserInputText != nil {
			out.WriteString(b.UserInputText.Text)
		}
	}
	if out.Len() == 0 {
		return "", false
	}
	return out.String(), true
}

// assistantPayloadText projects the visible text of a terminal answer.
// A message carrying a tool call is an intermediate round (its text is
// only a prelude), and reasoning/signature blocks are never retained.
func assistantPayloadText(msg *schema.AgenticMessage) (string, bool) {
	var out strings.Builder
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		if b.FunctionToolCall != nil || b.ServerToolCall != nil || b.MCPToolCall != nil {
			return "", false
		}
		if b.AssistantGenText != nil {
			out.WriteString(b.AssistantGenText.Text)
		}
	}
	if strings.TrimSpace(out.String()) == "" {
		return "", false
	}
	return out.String(), true
}
