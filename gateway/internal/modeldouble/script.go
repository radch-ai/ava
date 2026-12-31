package modeldouble

import (
	"github.com/cloudwego/eino/schema"
	"github.com/cloudwego/eino/schema/claude"
	"github.com/cloudwego/eino/schema/openai"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

// Reply is one model call's answer: a sequence of steps, or an error.
type Reply struct {
	steps []Step
	fail  error
}

// Step is one chunk or the terminal marker of a Reply.
type Step struct {
	kind      stepKind
	deltas    []string
	text      string
	signature string
	callID    string
	name      string
	args      string
	gate      string
	usage     *schema.TokenUsage
	reason    string
	code      string
	message   string
}

type stepKind int

const (
	stepText stepKind = iota
	stepThink
	stepTool
	stepHold
	stepCut
	stepDone
	stepIncomplete
	stepFailed
)

// Turn scripts one call's steps in order. A terminal step (Done,
// StopIncomplete, StopFailed, Cut) ends the reply; without one the
// reply ends after its last step. Steps after the first terminal step
// are not emitted, matching a provider stream that ends at its terminal
// event.
func Turn(steps ...Step) Reply {
	return Reply{steps: steps}
}

// Say answers with assistant text deltas and a completed status.
func Say(deltas ...string) Reply {
	return Turn(append([]Step{Text(deltas...)}, Done())...)
}

// ToolCall answers with one tool call and a completed status. (The
// recorded-call type is Call; this constructor is ToolCall.)
func ToolCall(callID, name, args string) Reply {
	return Turn(Tool(callID, name, args), Done())
}

// Reasoning answers with a signed thinking block, text deltas, and a
// completed status.
func Reasoning(text, signature string, deltas ...string) Reply {
	steps := []Step{Think(text, signature)}
	if len(deltas) > 0 {
		steps = append(steps, Text(deltas...))
	}
	return Turn(append(steps, Done())...)
}

// Incomplete answers with text deltas and an incomplete terminal status.
func Incomplete(reason string, deltas ...string) Reply {
	steps := []Step{}
	if len(deltas) > 0 {
		steps = append(steps, Text(deltas...))
	}
	return Turn(append(steps, StopIncomplete(reason))...)
}

// Failed answers with a failed terminal status (no content).
func Failed(code, message string) Reply {
	return Turn(StopFailed(code, message))
}

// Fail returns err from the call itself.
func Fail(err error) Reply {
	return Reply{fail: err}
}

// Held answers with text deltas, blocks on gate, then completes.
func Held(gate string, deltas ...string) Reply {
	steps := []Step{}
	if len(deltas) > 0 {
		steps = append(steps, Text(deltas...))
	}
	steps = append(steps, Hold(gate), Done())
	return Turn(steps...)
}

// Text emits its deltas as consecutive assistant text chunks.
func Text(deltas ...string) Step {
	return Step{kind: stepText, deltas: deltas}
}

// Think emits a signed reasoning block.
func Think(text, signature string) Step {
	return Step{kind: stepThink, text: text, signature: signature}
}

// Tool emits a function tool call block.
func Tool(callID, name, args string) Step {
	return Step{kind: stepTool, callID: callID, name: name, args: args}
}

// Hold blocks the reply until OpenGate(gate) or the call's context ends.
func Hold(gate string) Step {
	return Step{kind: stepHold, gate: gate}
}

// Cut ends the stream without a terminal chunk, as a dropped
// connection does.
func Cut() Step {
	return Step{kind: stepCut}
}

// Done emits the completed terminal chunk, with optional usage.
func Done(usage ...schema.TokenUsage) Step {
	s := Step{kind: stepDone}
	if len(usage) > 0 {
		u := usage[0]
		s.usage = &u
	}
	return s
}

// StopIncomplete emits the incomplete terminal chunk with reason.
func StopIncomplete(reason string) Step {
	return Step{kind: stepIncomplete, reason: reason}
}

// StopFailed emits the failed terminal chunk with code and message.
func StopFailed(code, message string) Step {
	return Step{kind: stepFailed, code: code, message: message}
}

type event struct {
	msg  *schema.AgenticMessage
	hold string
	cut  bool
}

func (r Reply) events(cfg backend.ResolvedModel) []event {
	nextIndex, textIdx := 0, -1
	hasTool := false
	var out []event
	for _, s := range r.steps {
		switch s.kind {
		case stepText:
			if textIdx < 0 {
				textIdx = nextIndex
				nextIndex++
			}
			for _, d := range s.deltas {
				out = append(out, event{msg: textChunk(d, textIdx)})
			}
		case stepThink:
			textIdx = -1
			out = append(out, event{msg: thinkChunk(s.text, s.signature, nextIndex)})
			nextIndex++
		case stepTool:
			textIdx = -1
			hasTool = true
			out = append(out, event{msg: toolChunk(s.callID, s.name, s.args, nextIndex)})
			nextIndex++
		case stepHold:
			out = append(out, event{hold: s.gate})
		case stepCut:
			// A dropped stream had opened and never terminated: the
			// terminal status is whatever the stream had so far, which
			// for a real provider is in_progress (OpenAI) or absent
			// (Anthropic).
			out = append(out, event{msg: terminal(cutMeta(cfg)), cut: true})
			return out
		case stepDone:
			out = append(out, event{msg: terminal(doneMeta(cfg, hasTool, s.usage))})
			return out
		case stepIncomplete:
			out = append(out, event{msg: terminal(incompleteMeta(cfg, s.reason))})
			return out
		case stepFailed:
			out = append(out, event{msg: terminal(failedMeta(s.code, s.message))})
			return out
		}
	}
	return out
}

func blockChunk(block *schema.ContentBlock) *schema.AgenticMessage {
	return &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant, ContentBlocks: []*schema.ContentBlock{block}}
}

func textChunk(text string, index int) *schema.AgenticMessage {
	return blockChunk(schema.NewContentBlockChunk(&schema.AssistantGenText{Text: text}, &schema.StreamingMeta{Index: index}))
}

func thinkChunk(text, signature string, index int) *schema.AgenticMessage {
	return blockChunk(schema.NewContentBlockChunk(&schema.Reasoning{Text: text, Signature: signature}, &schema.StreamingMeta{Index: index}))
}

func toolChunk(callID, name, args string, index int) *schema.AgenticMessage {
	return blockChunk(schema.NewContentBlockChunk(&schema.FunctionToolCall{CallID: callID, Name: name, Arguments: args}, &schema.StreamingMeta{Index: index}))
}

func terminal(meta *schema.AgenticResponseMeta) *schema.AgenticMessage {
	return &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant, ResponseMeta: meta}
}

func doneMeta(cfg backend.ResolvedModel, hasTool bool, usage *schema.TokenUsage) *schema.AgenticResponseMeta {
	meta := &schema.AgenticResponseMeta{TokenUsage: usage}
	if cfg.ProviderProtocol == apitypes.ProviderProtocolAnthropic {
		stop := "end_turn"
		if hasTool {
			stop = "tool_use"
		}
		meta.ClaudeExtension = &claude.ResponseMetaExtension{StopReason: stop}
		return meta
	}
	meta.OpenAIExtension = &openai.ResponseMetaExtension{Status: openai.ResponseStatusCompleted}
	return meta
}

func incompleteMeta(cfg backend.ResolvedModel, reason string) *schema.AgenticResponseMeta {
	if cfg.ProviderProtocol == apitypes.ProviderProtocolAnthropic {
		return &schema.AgenticResponseMeta{ClaudeExtension: &claude.ResponseMetaExtension{StopReason: reason}}
	}
	return &schema.AgenticResponseMeta{OpenAIExtension: &openai.ResponseMetaExtension{
		Status:            openai.ResponseStatusIncomplete,
		IncompleteDetails: &openai.IncompleteDetails{Reason: reason},
	}}
}

func cutMeta(cfg backend.ResolvedModel) *schema.AgenticResponseMeta {
	if cfg.ProviderProtocol == apitypes.ProviderProtocolAnthropic {
		return &schema.AgenticResponseMeta{ClaudeExtension: &claude.ResponseMetaExtension{}}
	}
	return &schema.AgenticResponseMeta{OpenAIExtension: &openai.ResponseMetaExtension{Status: openai.ResponseStatusInProgress}}
}

func failedMeta(code, message string) *schema.AgenticResponseMeta {
	return &schema.AgenticResponseMeta{OpenAIExtension: &openai.ResponseMetaExtension{
		Status: openai.ResponseStatusFailed,
		Error:  &openai.ResponseError{Code: openai.ResponseErrorCode(code), Message: message},
	}}
}
