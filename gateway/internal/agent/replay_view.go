package agent

import (
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
)

// callFate is what the rows after an assistant message say about one
// of its declared calls.
type callFate int

const (
	fateUnanswered callFate = iota // no result row: the run ended first
	fateAnswered                   // a result block with the same id follows
	fateSuperseded                 // a later assistant message declares the id again first
)

// replayView is the model's view of a stored thread. A call with a
// recorded result stays as stored. A call whose run ended before its
// result was saved stays too, and one user message right after it
// carries Ava's record of each such call as a function tool result:
// both providers refuse a call without one, and dropping the call would
// tell the model nothing happened. A call id declared again by a later
// assistant message belongs to that later message: the earlier
// declaration is dropped and gets no record, since its outcome is not
// this call's to state. Stored messages are never rewritten.
func replayView(msgs []*schema.AgenticMessage) []*schema.AgenticMessage {
	out := make([]*schema.AgenticMessage, 0, len(msgs))
	for i, msg := range msgs {
		if msg == nil {
			continue
		}
		if msg.Role != schema.AgenticRoleTypeAssistant || len(functionToolCalls(msg)) == 0 {
			out = append(out, msg)
			continue
		}
		kept := make([]*schema.ContentBlock, 0, len(msg.ContentBlocks))
		var unanswered []*schema.FunctionToolCall
		keptCall := false
		for _, b := range msg.ContentBlocks {
			if b == nil {
				continue
			}
			if call := b.FunctionToolCall; call != nil {
				switch callFateOf(msgs, i, call.CallID) {
				case fateSuperseded:
					continue
				case fateUnanswered:
					unanswered = append(unanswered, call)
				}
				keptCall = true
			}
			kept = append(kept, b)
		}
		if !keptCall && assistantText(msg) == "" {
			continue // only superseded declarations: the later message carries the id
		}
		if len(kept) == len(msg.ContentBlocks) {
			out = append(out, msg)
		} else {
			reduced := *msg
			reduced.ContentBlocks = kept
			out = append(out, &reduced)
		}
		if len(unanswered) > 0 {
			out = append(out, recordMessage(unanswered))
		}
	}
	return out
}

// recordMessage is the one user message that answers a run's unanswered
// calls with Ava's record, one function tool result per call.
func recordMessage(calls []*schema.FunctionToolCall) *schema.AgenticMessage {
	msg := &schema.AgenticMessage{Role: schema.AgenticRoleTypeUser}
	for _, call := range calls {
		msg.ContentBlocks = append(msg.ContentBlocks, schema.NewContentBlock(&schema.FunctionToolResult{
			CallID: call.CallID,
			Name:   call.Name,
			Content: []*schema.FunctionToolResultContentBlock{{
				Type: schema.FunctionToolResultContentBlockTypeText,
				Text: &schema.UserInputText{Text: backend.CallFactUnknown.Notice("")},
			}},
		}))
	}
	return msg
}

// callFateOf reports what the rows after the assistant message at index
// from say about callID: a result block with the id answers it, and an
// assistant message declaring the id again before any result
// supersedes it.
func callFateOf(msgs []*schema.AgenticMessage, from int, callID string) callFate {
	for j := from + 1; j < len(msgs); j++ {
		msg := msgs[j]
		if msg == nil {
			continue
		}
		if msg.Role == schema.AgenticRoleTypeAssistant {
			for _, b := range msg.ContentBlocks {
				if b == nil {
					continue
				}
				if b.FunctionToolCall != nil && b.FunctionToolCall.CallID == callID {
					return fateSuperseded
				}
			}
			continue
		}
		for _, b := range msg.ContentBlocks {
			if b == nil {
				continue
			}
			if b.FunctionToolResult != nil && b.FunctionToolResult.CallID == callID {
				return fateAnswered
			}
		}
	}
	return fateUnanswered
}
