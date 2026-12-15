package agent

// Block walking and message building shared by the recorder, the run
// path, the mid-loop checkpoint and the summarization call: the one place
// that knows how a schema.AgenticMessage's blocks map to Ava's text,
// wire-relevant fields and replay rows.

import (
	"errors"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/cloudwego/eino/schema/openai"
)

// assistantText is the visible text of a message: its assistant text
// blocks, concatenated in order.
func assistantText(msg *schema.AgenticMessage) string {
	if msg == nil {
		return ""
	}
	var out strings.Builder
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		if b.AssistantGenText != nil {
			out.WriteString(b.AssistantGenText.Text)
		}
	}
	return out.String()
}

// functionToolCalls is the message's function call blocks, in declared
// order.
func functionToolCalls(msg *schema.AgenticMessage) []*schema.FunctionToolCall {
	if msg == nil {
		return nil
	}
	var out []*schema.FunctionToolCall
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		if b.FunctionToolCall != nil {
			out = append(out, b.FunctionToolCall)
		}
	}
	return out
}

// wireText renders every payload field that rides the wire: text,
// reasoning text and signature, call names and arguments, and tool-result
// name and text. Estimators count exactly this.
func wireText(msg *schema.AgenticMessage) string {
	if msg == nil {
		return ""
	}
	var out strings.Builder
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		switch {
		case b.UserInputText != nil:
			out.WriteString(b.UserInputText.Text)
		case b.AssistantGenText != nil:
			out.WriteString(b.AssistantGenText.Text)
		case b.Reasoning != nil:
			out.WriteString(b.Reasoning.Text)
			out.WriteString(b.Reasoning.Signature)
			if b.Reasoning.OpenAIExtension != nil {
				for _, c := range b.Reasoning.OpenAIExtension.Content {
					if c != nil {
						out.WriteString(c.Text)
					}
				}
			}
		case b.FunctionToolCall != nil:
			out.WriteString(b.FunctionToolCall.Name)
			out.WriteString(b.FunctionToolCall.Arguments)
		case b.FunctionToolResult != nil:
			out.WriteString(b.FunctionToolResult.Name)
			for _, c := range b.FunctionToolResult.Content {
				if c != nil && c.Text != nil {
					out.WriteString(c.Text.Text)
				}
			}
		}
	}
	return out.String()
}

// functionToolResults is the message's function tool result blocks.
func functionToolResults(msg *schema.AgenticMessage) []*schema.FunctionToolResult {
	if msg == nil {
		return nil
	}
	var out []*schema.FunctionToolResult
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		if b.FunctionToolResult != nil {
			out = append(out, b.FunctionToolResult)
		}
	}
	return out
}

// toolResultText is the model-facing text of one function tool result.
func toolResultText(r *schema.FunctionToolResult) string {
	if r == nil {
		return ""
	}
	var out strings.Builder
	for _, c := range r.Content {
		if c != nil && c.Text != nil {
			out.WriteString(c.Text.Text)
		}
	}
	return out.String()
}

// userText is the visible text of user and system input blocks.
func userText(msg *schema.AgenticMessage) string {
	if msg == nil {
		return ""
	}
	var out strings.Builder
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		if b.UserInputText != nil {
			out.WriteString(b.UserInputText.Text)
		}
	}
	return out.String()
}

// agenticChunkText classifies one streamed chunk: its assistant text
// (empty when it carries none) and whether it carries reasoning. A chunk
// with neither is a status-only chunk.
func agenticChunkText(chunk *schema.AgenticMessage) (string, bool) {
	if chunk == nil {
		return "", false
	}
	var text strings.Builder
	reasoning := false
	for _, b := range chunk.ContentBlocks {
		if b == nil {
			continue
		}
		if b.AssistantGenText != nil {
			text.WriteString(b.AssistantGenText.Text)
		}
		if b.Reasoning != nil {
			reasoning = true
		}
	}
	return text.String(), reasoning
}

// requireCompleted refuses any assistant message whose status is not a
// successful completion. Each bridge records its provider's outcome in
// the response metadata without failing the stream, so this check turns
// an incomplete reply into a run error.
//
// OpenAI: only the completed status passes. Anthropic: end_turn settles
// an answer and tool_use hands an intermediate request to the existing
// tool loop; max_tokens and model_context_window_exceeded are
// incomplete even when text arrived, and an unhandled or missing stop
// reason never counts as success.
func requireCompleted(msg *schema.AgenticMessage) error {
	if msg == nil || msg.ResponseMeta == nil {
		return errors.New("assistant response carries no status")
	}
	if ext := msg.ResponseMeta.ClaudeExtension; ext != nil {
		switch ext.StopReason {
		case "end_turn":
			return nil
		case "tool_use":
			// An intermediate request only when it actually carries
			// the call it asks the loop to run; otherwise the reply
			// would settle as a final answer with nothing to answer.
			if len(functionToolCalls(msg)) == 0 {
				return errors.New(`assistant response stop reason "tool_use" carries no tool call`)
			}
			return nil
		case "":
			return errors.New("assistant response carries no stop reason")
		default:
			detail := ""
			if ext.StopDetails != nil && ext.StopDetails.Explanation != "" {
				detail = "; " + ext.StopDetails.Explanation
			}
			return fmt.Errorf("assistant response stop reason %q%s", ext.StopReason, detail)
		}
	}
	if msg.ResponseMeta.OpenAIExtension == nil {
		return errors.New("assistant response carries no status")
	}
	ext := msg.ResponseMeta.OpenAIExtension
	if ext.Status == openai.ResponseStatusCompleted {
		return nil
	}
	detail := ""
	if ext.IncompleteDetails != nil && ext.IncompleteDetails.Reason != "" {
		detail = "; reason: " + ext.IncompleteDetails.Reason
	}
	if ext.Error != nil {
		detail = fmt.Sprintf("%s; error: %s %s", detail, ext.Error.Code, ext.Error.Message)
	}
	return fmt.Errorf("assistant response status %q%s", ext.Status, detail)
}

// requireCompletedAnswer is the completion rule for a tool-less caller:
// a tool request has no loop to enter there, so only a final answer
// settles. OpenAI's completed status keeps its meaning.
func requireCompletedAnswer(msg *schema.AgenticMessage) error {
	if err := requireCompleted(msg); err != nil {
		return err
	}
	if ext := msg.ResponseMeta.ClaudeExtension; ext != nil && ext.StopReason != "end_turn" {
		return fmt.Errorf("assistant response stop reason %q on a tool-less call", ext.StopReason)
	}
	return nil
}
