package agent

// Unit pins for the replay view the run path builds from a thread's
// whole messages: a call with a recorded result stays as stored, a call
// left without a result stays with Ava's record right after it, a call
// id declared again before any result is the later declaration's, and
// the stored messages are never rewritten.

import (
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
)

func callMsg(callIDs ...string) *schema.AgenticMessage {
	msg := &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant}
	for _, id := range callIDs {
		msg.ContentBlocks = append(msg.ContentBlocks, schema.NewContentBlock(&schema.FunctionToolCall{
			CallID: id, Name: "fetch", Arguments: `{"q":"x"}`,
		}))
	}
	return msg
}

func outcomeMsg(callID string) *schema.AgenticMessage {
	return &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeUser,
		ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolResult{
			CallID: callID, Name: "fetch",
			Content: []*schema.FunctionToolResultContentBlock{{
				Type: schema.FunctionToolResultContentBlockTypeText,
				Text: &schema.UserInputText{Text: "done"},
			}},
		})},
	}
}

// An answered call and its outcome pass through unchanged, and nothing
// stored is rewritten.
func TestReplayViewKeepsAnsweredCalls(t *testing.T) {
	msgs := []*schema.AgenticMessage{
		schema.UserAgenticMessage("search"),
		callMsg("call-1"),
		outcomeMsg("call-1"),
		schema.UserAgenticMessage("next"),
	}
	out := replayView(msgs)

	if len(out) != 4 {
		t.Fatalf("view length = %d, want every message\n%+v", len(out), out)
	}
	if out[1] != msgs[1] || out[2] != msgs[2] {
		t.Fatal("answered messages must pass through as stored")
	}
}

// A call left without a result stays, and one user message right after
// it carries Ava's record. The sibling call with its result is not
// touched, and the stored messages are not rewritten.
func TestReplayViewStatesTheRecordOfAnUnansweredCall(t *testing.T) {
	msgs := []*schema.AgenticMessage{
		schema.UserAgenticMessage("send the mail"),
		callMsg("call-1", "call-2"),
		outcomeMsg("call-1"),
		schema.UserAgenticMessage("next"),
	}
	out := replayView(msgs)

	if len(out) != 5 {
		t.Fatalf("view length = %d, want the four messages and one record\n%+v", len(out), out)
	}
	if calls := functionToolCalls(out[1]); len(calls) != 2 {
		t.Fatalf("call blocks = %+v, want both declarations kept", calls)
	}
	results := functionToolResults(out[2])
	if len(results) != 1 || results[0].CallID != "call-2" ||
		toolResultText(results[0]) != backend.CallFactUnknown.Notice("") {
		t.Fatalf("record message = %+v, want one result for call-2 carrying Ava's record", out[2])
	}
	if results := functionToolResults(out[3]); len(results) != 1 || results[0].CallID != "call-1" {
		t.Fatalf("outcome = %+v, want the stored result for call-1 untouched", out[3])
	}
	if len(msgs) != 4 || len(functionToolResults(msgs[2])) != 1 {
		t.Fatal("input mutated")
	}
}

// A call with no result is unknown: Ava states that it has no record.
func TestReplayViewGivesACallWithoutAResultItsRecord(t *testing.T) {
	out := replayView([]*schema.AgenticMessage{callMsg("call-gone")})

	if len(out) != 2 {
		t.Fatalf("view length = %d, want the call and its record\n%+v", len(out), out)
	}
	if calls := functionToolCalls(out[0]); len(calls) != 1 || calls[0].CallID != "call-gone" {
		t.Fatalf("call = %+v, want it kept", calls)
	}
	results := functionToolResults(out[1])
	if out[1].Role != schema.AgenticRoleTypeUser || len(results) != 1 ||
		results[0].CallID != "call-gone" || results[0].Name != "fetch" ||
		toolResultText(results[0]) != backend.CallFactUnknown.Notice("") {
		t.Fatalf("record message = %+v, want one result for call-gone carrying Ava's record", out[1])
	}
}

// An assistant message that carries text keeps the text and its
// unanswered call, and the record follows it.
func TestReplayViewKeepsTextWithItsUnansweredCall(t *testing.T) {
	texty := callMsg("call-also-gone")
	texty.ContentBlocks = append(texty.ContentBlocks[:0],
		append([]*schema.ContentBlock{schema.NewContentBlock(&schema.AssistantGenText{Text: "meanwhile"})},
			texty.ContentBlocks...)...)
	out := replayView([]*schema.AgenticMessage{texty})

	if len(out) != 2 {
		t.Fatalf("view length = %d, want the message and its record\n%+v", len(out), out)
	}
	if got := assistantText(out[0]); got != "meanwhile" {
		t.Fatalf("text = %q, want the visible text kept", got)
	}
	if calls := functionToolCalls(out[0]); len(calls) != 1 || calls[0].CallID != "call-also-gone" {
		t.Fatalf("call blocks = %+v, want the unanswered call kept", calls)
	}
	if results := functionToolResults(out[1]); len(results) != 1 || results[0].CallID != "call-also-gone" {
		t.Fatalf("record message = %+v, want one result for call-also-gone", out[1])
	}
}

// A call id declared again before any result is the later declaration's:
// the earlier one is dropped and gets no record, because its outcome is
// not this call's to state.
func TestReplayViewDropsASupersededDeclaration(t *testing.T) {
	msgs := []*schema.AgenticMessage{
		schema.UserAgenticMessage("first"),
		callMsg("call-1"), // no result ever lands for this declaration
		schema.UserAgenticMessage("second"),
		callMsg("call-1"),    // the redeclaration
		outcomeMsg("call-1"), // its outcome
	}
	out := replayView(msgs)

	if len(out) != 4 {
		t.Fatalf("view length = %d, want four messages and no record\n%+v", len(out), out)
	}
	if calls := functionToolCalls(out[1]); len(calls) != 0 {
		t.Fatalf("message after the first prompt = %+v, want the superseded declaration dropped", calls)
	}
	if calls := functionToolCalls(out[2]); len(calls) != 1 || calls[0].CallID != "call-1" {
		t.Fatalf("redeclaration = %+v, want it kept", calls)
	}
	for i, msg := range out {
		for _, r := range functionToolResults(msg) {
			if toolResultText(r) != "done" {
				t.Fatalf("message %d carries a record, want only stored outcomes", i)
			}
		}
	}
}

// Two declarations of one id that each have their own outcome both
// survive, in order, with no record.
func TestReplayViewKeepsEachAnsweredDeclaration(t *testing.T) {
	msgs := []*schema.AgenticMessage{
		callMsg("call-1"),
		outcomeMsg("call-1"),
		callMsg("call-1"),
		outcomeMsg("call-1"),
		schema.UserAgenticMessage("after"),
	}
	out := replayView(msgs)

	if len(out) != 5 {
		t.Fatalf("view length = %d, want every message\n%+v", len(out), out)
	}
	for _, i := range []int{0, 2} {
		if calls := functionToolCalls(out[i]); len(calls) != 1 || calls[0].CallID != "call-1" {
			t.Fatalf("declaration at %d = %+v, want it kept", i, calls)
		}
	}
}
