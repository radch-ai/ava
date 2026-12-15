package testprovider

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// ReplyKind selects what a scripted reply is.
type ReplyKind string

const (
	// ReplyStream is an ordered list of server-sent events.
	ReplyStream ReplyKind = "stream"
	// ReplyJSON is a fixed status and body, for non-streamed calls and rejections.
	ReplyJSON ReplyKind = "json"
	// ReplyGate holds the request until its named gate opens, then serves
	// the next reply.
	ReplyGate ReplyKind = "gate"
)

// Reply is one scripted answer. A script is an ordered list; request N of a
// session receives reply N.
type Reply struct {
	Kind   ReplyKind
	Events []Event
	Status int
	Body   string
	Gate   string
}

// Event is one server-sent event frame: the value of its "type" field and the
// JSON object sent as the frame's data. Hold names a gate that must open
// before this event is written, which pauses a stream mid-answer.
type Event struct {
	Type string
	Data json.RawMessage
	Hold string
}

// Usage is the token accounting a terminal event carries.
type Usage struct{ Input, Output int }

// JSONReply scripts a fixed status and body.
func JSONReply(status int, body string) Reply {
	return Reply{Kind: ReplyJSON, Status: status, Body: body}
}

// Gate scripts a hold: the request waits until the named gate opens (or the
// client goes away), then the next reply is served. A gate already opened
// passes at once, so a hold and its release can be scripted in any order.
func Gate(name string) Reply {
	return Reply{Kind: ReplyGate, Gate: name}
}

// CompletedResponse scripts one non-streamed response carrying a text
// answer — what a Generate call reads.
func CompletedResponse(respID, text string) Reply {
	return JSONReply(200, fmt.Sprintf(
		`{"id":%s,"object":"response","created_at":0,"status":"completed","model":"test-model","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":%s,"annotations":[]}]}],"usage":%s}`,
		jsonString(respID), jsonString(text), usageJSON(Usage{Input: 40, Output: 20})))
}

// IncompleteResponse scripts one non-streamed response the provider
// stopped early — the summarization call's refusal case.
func IncompleteResponse(respID, reason string) Reply {
	return JSONReply(200, fmt.Sprintf(
		`{"id":%s,"object":"response","created_at":0,"status":"incomplete","model":"test-model","output":[],"incomplete_details":{"reason":%s},"usage":%s}`,
		jsonString(respID), jsonString(reason), usageJSON(Usage{Input: 40, Output: 20})))
}

// Stream composes one streamed reply. Every frame's sequence_number is set
// from its position, so builders compose cleanly into multi-item streams.
func Stream(events ...Event) Reply {
	out := make([]Event, len(events))
	for i, ev := range events {
		var frame map[string]json.RawMessage
		if json.Unmarshal(ev.Data, &frame) == nil {
			if _, ok := frame["sequence_number"]; ok {
				frame["sequence_number"] = json.RawMessage(strconv.Itoa(i))
				if raw, err := json.Marshal(frame); err == nil {
					ev.Data = raw
				}
			}
		}
		out[i] = ev
	}
	return Reply{Kind: ReplyStream, Events: out}
}

// CreatedEvent opens a response.
func CreatedEvent(respID string) Event {
	return event("response.created", fmt.Sprintf(
		`{"type":"response.created","sequence_number":0,"response":{"id":%s,"object":"response","created_at":0,"status":"in_progress","model":"test-model","output":[]}}`,
		jsonString(respID)))
}

// MessageItemEvents is one streamed assistant text item: added, part added,
// one delta per entry, part done, item done. The item carries the phase on
// its added and done events.
func MessageItemEvents(outputIndex int, itemID, phase string, deltas ...string) []Event {
	events := []Event{
		event("response.output_item.added", fmt.Sprintf(
			`{"type":"response.output_item.added","sequence_number":0,"output_index":%d,"item":{"id":%s,"type":"message","status":"in_progress","role":"assistant","phase":%s,"content":[]}}`,
			outputIndex, jsonString(itemID), jsonString(phase))),
		event("response.content_part.added", fmt.Sprintf(
			`{"type":"response.content_part.added","sequence_number":0,"item_id":%s,"output_index":%d,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`,
			jsonString(itemID), outputIndex)),
	}

	var text string
	for _, delta := range deltas {
		text += delta
		events = append(events, event("response.output_text.delta", fmt.Sprintf(
			`{"type":"response.output_text.delta","sequence_number":0,"item_id":%s,"output_index":%d,"content_index":0,"delta":%s}`,
			jsonString(itemID), outputIndex, jsonString(delta))))
	}

	events = append(events,
		event("response.content_part.done", fmt.Sprintf(
			`{"type":"response.content_part.done","sequence_number":0,"item_id":%s,"output_index":%d,"content_index":0,"part":{"type":"output_text","text":%s,"annotations":[]}}`,
			jsonString(itemID), outputIndex, jsonString(text))),
		event("response.output_item.done", fmt.Sprintf(
			`{"type":"response.output_item.done","sequence_number":0,"output_index":%d,"item":{"id":%s,"type":"message","status":"completed","role":"assistant","phase":%s,"content":[{"type":"output_text","text":%s,"annotations":[]}]}}`,
			outputIndex, jsonString(itemID), jsonString(phase), jsonString(text))),
	)
	return events
}

// ReasoningItemEvents is one streamed reasoning item: the signature rides its
// added event, the summary text arrives as one delta, and the done event
// closes it.
func ReasoningItemEvents(outputIndex int, itemID, encrypted, summary string) []Event {
	return []Event{
		event("response.output_item.added", fmt.Sprintf(
			`{"type":"response.output_item.added","sequence_number":0,"output_index":%d,"item":{"id":%s,"type":"reasoning","status":"in_progress","summary":[],"encrypted_content":%s}}`,
			outputIndex, jsonString(itemID), jsonString(encrypted))),
		event("response.reasoning_summary_text.delta", fmt.Sprintf(
			`{"type":"response.reasoning_summary_text.delta","sequence_number":0,"item_id":%s,"output_index":%d,"summary_index":0,"delta":%s}`,
			jsonString(itemID), outputIndex, jsonString(summary))),
		event("response.output_item.done", fmt.Sprintf(
			`{"type":"response.output_item.done","sequence_number":0,"output_index":%d,"item":{"id":%s,"type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":%s}],"encrypted_content":%s}}`,
			outputIndex, jsonString(itemID), jsonString(summary), jsonString(encrypted))),
	}
}

// CallItemEvents is one streamed function call item: the arguments arrive
// split across two deltas, and the done event carries the call identity.
func CallItemEvents(outputIndex int, itemID, callID, name, args string) []Event {
	events := []Event{
		event("response.output_item.added", fmt.Sprintf(
			`{"type":"response.output_item.added","sequence_number":0,"output_index":%d,"item":{"id":%s,"type":"function_call","status":"in_progress","call_id":%s,"name":%s,"arguments":""}}`,
			outputIndex, jsonString(itemID), jsonString(callID), jsonString(name))),
	}
	cut := len(args) / 2
	for _, delta := range []string{args[:cut], args[cut:]} {
		if delta == "" {
			continue
		}
		events = append(events, event("response.function_call_arguments.delta", fmt.Sprintf(
			`{"type":"response.function_call_arguments.delta","sequence_number":0,"item_id":%s,"output_index":%d,"delta":%s}`,
			jsonString(itemID), outputIndex, jsonString(delta))))
	}
	events = append(events, event("response.output_item.done", fmt.Sprintf(
		`{"type":"response.output_item.done","sequence_number":0,"output_index":%d,"item":{"id":%s,"type":"function_call","status":"completed","call_id":%s,"name":%s,"arguments":%s}}`,
		outputIndex, jsonString(itemID), jsonString(callID), jsonString(name), jsonString(args))))
	return events
}

// CompletedEvent closes a response with its usage.
func CompletedEvent(respID string, u Usage) Event {
	return event("response.completed", fmt.Sprintf(
		`{"type":"response.completed","sequence_number":0,"response":{"id":%s,"object":"response","created_at":0,"status":"completed","model":"test-model","output":[],"usage":%s}}`,
		jsonString(respID), usageJSON(u)))
}

// IncompleteEvent closes a response the provider stopped early.
func IncompleteEvent(respID, reason string, u Usage) Event {
	return event("response.incomplete", fmt.Sprintf(
		`{"type":"response.incomplete","sequence_number":0,"response":{"id":%s,"object":"response","created_at":0,"status":"incomplete","model":"test-model","output":[],"incomplete_details":{"reason":%s},"usage":%s}}`,
		jsonString(respID), jsonString(reason), usageJSON(u)))
}

// FailedEvent closes a response that failed at the provider.
func FailedEvent(respID, code, message string) Event {
	return event("response.failed", fmt.Sprintf(
		`{"type":"response.failed","sequence_number":0,"response":{"id":%s,"object":"response","created_at":0,"status":"failed","model":"test-model","output":[],"error":{"code":%s,"message":%s}}}`,
		jsonString(respID), jsonString(code), jsonString(message)))
}

// ErrorEvent is a stream whose only frame is an error event; the SDK turns it
// into a Go error.
func ErrorEvent(code, message string) Reply {
	return Stream(event("error", fmt.Sprintf(
		`{"type":"error","code":%s,"message":%s,"param":null,"sequence_number":0}`,
		jsonString(code), jsonString(message))))
}

// TextStream scripts one streamed assistant text answer: a message item whose
// text arrives as one delta event per deltas entry, with the given phase on
// both the item's added and done events, ending completed.
func TextStream(respID, phase string, deltas ...string) Reply {
	events := append([]Event{CreatedEvent(respID)}, MessageItemEvents(0, "msg_1", phase, deltas...)...)
	return Stream(append(events, CompletedEvent(respID, Usage{Input: 12, Output: 3}))...)
}

// ToolStream scripts one streamed function call, ending completed.
func ToolStream(respID, itemID, callID, name, args string) Reply {
	events := append([]Event{CreatedEvent(respID)}, CallItemEvents(0, itemID, callID, name, args)...)
	return Stream(append(events, CompletedEvent(respID, Usage{Input: 12, Output: 3}))...)
}

// ReasoningStream scripts a reasoning item followed by one text answer,
// ending completed.
func ReasoningStream(respID, itemID, encrypted, summary string, deltas ...string) Reply {
	events := append([]Event{CreatedEvent(respID)}, ReasoningItemEvents(0, itemID, encrypted, summary)...)
	events = append(events, MessageItemEvents(1, "msg_1", "final_answer", deltas...)...)
	return Stream(append(events, CompletedEvent(respID, Usage{Input: 12, Output: 3}))...)
}

// IncompleteStream scripts partial text and closes the response incomplete.
func IncompleteStream(respID, reason string, deltas ...string) Reply {
	events := append([]Event{CreatedEvent(respID)}, MessageItemEvents(0, "msg_1", "final_answer", deltas...)...)
	return Stream(append(events, IncompleteEvent(respID, reason, Usage{Input: 12, Output: 3}))...)
}

// FailedStream scripts a response that failed at the provider.
func FailedStream(respID, code, message string) Reply {
	return Stream(CreatedEvent(respID), FailedEvent(respID, code, message))
}

// CutStream scripts a stream that ends after its text deltas, with no
// terminal event: the connection closes mid-response.
func CutStream(respID, phase string, deltas ...string) Reply {
	events := MessageItemEvents(0, "msg_1", phase, deltas...)
	events = events[:2+len(deltas)] // added, part added, the deltas; no done events
	return Stream(append([]Event{CreatedEvent(respID)}, events...)...)
}

// WithUsage rewrites the token accounting of a streamed reply's terminal
// event.
func WithUsage(reply Reply, u Usage) Reply {
	if reply.Kind != ReplyStream {
		return reply
	}
	for i := len(reply.Events) - 1; i >= 0; i-- {
		var frame map[string]any
		if json.Unmarshal(reply.Events[i].Data, &frame) != nil {
			continue
		}
		resp, ok := frame["response"].(map[string]any)
		if !ok {
			continue
		}
		resp["usage"] = map[string]any{
			"input_tokens":         u.Input,
			"input_tokens_details": map[string]any{"cached_tokens": 0},
			"output_tokens":        u.Output,
			"output_tokens_details": map[string]any{
				"reasoning_tokens": 0,
			},
			"total_tokens": u.Input + u.Output,
		}
		raw, err := json.Marshal(frame)
		if err != nil {
			return reply
		}
		reply.Events[i] = Event{Type: reply.Events[i].Type, Data: raw}
		return reply
	}
	return reply
}

func usageJSON(u Usage) string {
	return fmt.Sprintf(
		`{"input_tokens":%d,"input_tokens_details":{"cached_tokens":0},"output_tokens":%d,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":%d}`,
		u.Input, u.Output, u.Input+u.Output)
}

func event(typ, data string) Event {
	return Event{Type: typ, Data: json.RawMessage(data)}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// --- Anthropic Messages fixtures -----------------------------------
//
// The Messages stream names every event on the SSE line; the SDK reads
// the type from the event line and the data body. These builders emit
// exactly the frames the pinned bridge parses.

// ClaudeStream composes one streamed Messages reply.
func ClaudeStream(events ...Event) Reply { return Reply{Kind: ReplyStream, Events: events} }

// ClaudeMessageStart opens a Messages stream.
func ClaudeMessageStart(respID string) Event {
	return event("message_start", fmt.Sprintf(
		`{"type":"message_start","message":{"id":%s,"type":"message","role":"assistant","model":"test-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}`,
		jsonString(respID)))
}

// ClaudeTextBlock is one text block: start, one delta per entry, stop.
func ClaudeTextBlock(index int, deltas ...string) []Event {
	events := []Event{event("content_block_start", fmt.Sprintf(
		`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, index))}
	for _, delta := range deltas {
		events = append(events, event("content_block_delta", fmt.Sprintf(
			`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%s}}`,
			index, jsonString(delta))))
	}
	return append(events, event("content_block_stop", fmt.Sprintf(
		`{"type":"content_block_stop","index":%d}`, index)))
}

// ClaudeThinkingBlock is one signed thinking block: start, the thinking
// delta, the signature delta, stop.
func ClaudeThinkingBlock(index int, thinking, signature string) []Event {
	return []Event{
		event("content_block_start", fmt.Sprintf(
			`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":""}}`, index)),
		event("content_block_delta", fmt.Sprintf(
			`{"type":"content_block_delta","index":%d,"delta":{"type":"thinking_delta","thinking":%s}}`,
			index, jsonString(thinking))),
		event("content_block_delta", fmt.Sprintf(
			`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":%s}}`,
			index, jsonString(signature))),
		event("content_block_stop", fmt.Sprintf(
			`{"type":"content_block_stop","index":%d}`, index)),
	}
}

// ClaudeRedactedThinkingBlock is one opaque redacted-thinking block:
// start and stop, the opaque data riding the start.
func ClaudeRedactedThinkingBlock(index int, data string) []Event {
	return []Event{
		event("content_block_start", fmt.Sprintf(
			`{"type":"content_block_start","index":%d,"content_block":{"type":"redacted_thinking","data":%s}}`,
			index, jsonString(data))),
		event("content_block_stop", fmt.Sprintf(
			`{"type":"content_block_stop","index":%d}`, index)),
	}
}

// ClaudeToolUseBlock is one tool call: start, its input JSON, stop.
func ClaudeToolUseBlock(index int, callID, name, args string) []Event {
	return []Event{
		event("content_block_start", fmt.Sprintf(
			`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":%s,"name":%s,"input":{}}}`,
			index, jsonString(callID), jsonString(name))),
		event("content_block_delta", fmt.Sprintf(
			`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`,
			index, jsonString(args))),
		event("content_block_stop", fmt.Sprintf(
			`{"type":"content_block_stop","index":%d}`, index)),
	}
}

// ClaudeStop closes a Messages stream with its stop reason.
func ClaudeStop(reason string) []Event {
	return []Event{
		event("message_delta", fmt.Sprintf(
			`{"type":"message_delta","delta":{"stop_reason":%s,"stop_sequence":null},"usage":{"output_tokens":9}}`,
			jsonString(reason))),
		event("message_stop", `{"type":"message_stop"}`),
	}
}

// ClaudeTextStream scripts one streamed text answer ending end_turn.
func ClaudeTextStream(respID, text string) Reply {
	events := append([]Event{ClaudeMessageStart(respID)}, ClaudeTextBlock(0, text)...)
	return ClaudeStream(append(events, ClaudeStop("end_turn")...)...)
}

// ClaudeThinkingStream scripts signed thinking followed by one text
// answer ending end_turn.
func ClaudeThinkingStream(respID, thinking, signature, text string) Reply {
	events := append([]Event{ClaudeMessageStart(respID)}, ClaudeThinkingBlock(0, thinking, signature)...)
	events = append(events, ClaudeTextBlock(1, text)...)
	return ClaudeStream(append(events, ClaudeStop("end_turn")...)...)
}

// ClaudeToolUseStream scripts one tool call ending tool_use.
func ClaudeToolUseStream(respID, callID, name, args string) Reply {
	events := append([]Event{ClaudeMessageStart(respID)}, ClaudeToolUseBlock(0, callID, name, args)...)
	return ClaudeStream(append(events, ClaudeStop("tool_use")...)...)
}

// ClaudeJSONReply scripts one non-streamed Messages response.
func ClaudeJSONReply(respID, text, stopReason string) Reply {
	return JSONReply(200, fmt.Sprintf(
		`{"id":%s,"type":"message","role":"assistant","model":"test-model","content":[{"type":"text","text":%s}],"stop_reason":%s,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":5}}`,
		jsonString(respID), jsonString(text), jsonString(stopReason)))
}
