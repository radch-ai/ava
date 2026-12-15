package testprovider

import (
	"encoding/json"
	"strings"
	"testing"
)

func eventTypes(reply Reply) []string {
	out := make([]string, len(reply.Events))
	for i, ev := range reply.Events {
		out[i] = ev.Type
	}
	return out
}

func eventData(t *testing.T, reply Reply, i int) string {
	t.Helper()
	return string(reply.Events[i].Data)
}

func TestTextStreamEncodesEightEvents(t *testing.T) {
	reply := TextStream("resp_1", "final_answer", "Hel", "lo")

	if reply.Kind != ReplyStream {
		t.Fatalf("kind = %q, want %q", reply.Kind, ReplyStream)
	}
	wantTypes := []string{
		"response.created",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.delta",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	}
	got := eventTypes(reply)
	if strings.Join(got, ",") != strings.Join(wantTypes, ",") {
		t.Fatalf("events = %v, want %v", got, wantTypes)
	}
	for i, want := range []string{`"delta":"Hel"`, `"delta":"lo"`} {
		if data := eventData(t, reply, 3+i); !strings.Contains(data, want) {
			t.Errorf("delta event %d = %s, want it to contain %s", i, data, want)
		}
	}
	for _, i := range []int{1, 6} {
		if data := eventData(t, reply, i); !strings.Contains(data, `"phase":"final_answer"`) {
			t.Errorf("event %d = %s, want phase final_answer", i, data)
		}
	}
	if data := eventData(t, reply, 7); !strings.Contains(data, `"status":"completed"`) {
		t.Errorf("completed event = %s, want status completed", data)
	}
	if data := eventData(t, reply, 0); !strings.Contains(data, `"id":"resp_1"`) {
		t.Errorf("created event = %s, want response id resp_1", data)
	}
	if data := eventData(t, reply, 5); !strings.Contains(data, `"text":"Hello"`) {
		t.Errorf("part done event = %s, want the joined text Hello", data)
	}
}

func TestToolStreamEncodesCallItem(t *testing.T) {
	reply := ToolStream("resp_1", "fc_1", "call_a", "search", `{"query":"plush otters"}`)

	wantTypes := []string{
		"response.created",
		"response.output_item.added",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.delta",
		"response.output_item.done",
		"response.completed",
	}
	got := eventTypes(reply)
	if strings.Join(got, ",") != strings.Join(wantTypes, ",") {
		t.Fatalf("events = %v, want %v", got, wantTypes)
	}
	added := eventData(t, reply, 1)
	for _, want := range []string{`"type":"function_call"`, `"call_id":"call_a"`, `"name":"search"`, `"arguments":""`} {
		if !strings.Contains(added, want) {
			t.Errorf("added event = %s, want %s", added, want)
		}
	}
	first := eventData(t, reply, 2)
	second := eventData(t, reply, 3)
	if !strings.Contains(first, `"delta":"{\"query\":`) {
		t.Errorf("first delta = %s, want the first half of the arguments", first)
	}
	if !strings.Contains(second, `otters`) {
		t.Errorf("second delta = %s, want the rest of the arguments", second)
	}
	done := eventData(t, reply, 4)
	for _, want := range []string{`"status":"completed"`, `"call_id":"call_a"`, `"arguments":"{\"query\":\"plush otters\"}"`} {
		if !strings.Contains(done, want) {
			t.Errorf("done event = %s, want %s", done, want)
		}
	}
}

func TestReasoningStreamEncodesReasoningThenText(t *testing.T) {
	reply := ReasoningStream("resp_1", "rs_1", "enc-1", "Thinking", "Answer")

	wantTypes := []string{
		"response.created",
		"response.output_item.added",
		"response.reasoning_summary_text.delta",
		"response.output_item.done",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	}
	got := eventTypes(reply)
	if strings.Join(got, ",") != strings.Join(wantTypes, ",") {
		t.Fatalf("events = %v, want %v", got, wantTypes)
	}
	if data := eventData(t, reply, 1); !strings.Contains(data, `"type":"reasoning"`) || !strings.Contains(data, `"encrypted_content":"enc-1"`) {
		t.Errorf("reasoning added = %s, want the reasoning item with its signature", data)
	}
	if data := eventData(t, reply, 2); !strings.Contains(data, `"delta":"Thinking"`) {
		t.Errorf("summary delta = %s, want the summary text", data)
	}
	if data := eventData(t, reply, 4); !strings.Contains(data, `"phase":"final_answer"`) {
		t.Errorf("text added = %s, want the text item", data)
	}
}

func TestIncompleteStreamEndsIncomplete(t *testing.T) {
	reply := IncompleteStream("resp_1", "max_output_tokens", "partial")

	types := eventTypes(reply)
	if last := types[len(types)-1]; last != "response.incomplete" {
		t.Fatalf("last event = %q, want response.incomplete", last)
	}
	tail := eventData(t, reply, len(reply.Events)-1)
	for _, want := range []string{`"status":"incomplete"`, `"reason":"max_output_tokens"`} {
		if !strings.Contains(tail, want) {
			t.Errorf("incomplete event = %s, want %s", tail, want)
		}
	}
	if data := eventData(t, reply, 3); !strings.Contains(data, `"delta":"partial"`) {
		t.Errorf("delta event = %s, want the partial text", data)
	}
}

func TestFailedStreamCarriesError(t *testing.T) {
	reply := FailedStream("resp_1", "server_error", "boom")

	types := eventTypes(reply)
	if last := types[len(types)-1]; last != "response.failed" {
		t.Fatalf("last event = %q, want response.failed", last)
	}
	tail := eventData(t, reply, len(reply.Events)-1)
	for _, want := range []string{`"status":"failed"`, `"code":"server_error"`, `"message":"boom"`} {
		if !strings.Contains(tail, want) {
			t.Errorf("failed event = %s, want %s", tail, want)
		}
	}
}

func TestCutStreamEndsWithoutTerminalEvent(t *testing.T) {
	reply := CutStream("resp_1", "final_answer", "half")

	types := eventTypes(reply)
	if last := types[len(types)-1]; last != "response.output_text.delta" {
		t.Fatalf("last event = %q, want a delta with no terminal event", last)
	}
	for _, typ := range types {
		if typ == "response.completed" || typ == "response.incomplete" || typ == "response.failed" {
			t.Fatalf("cut stream carries a terminal event %q", typ)
		}
	}
}

func TestErrorEventIsOneErrorFrame(t *testing.T) {
	reply := ErrorEvent("server_error", "boom")

	if reply.Kind != ReplyStream || len(reply.Events) != 1 {
		t.Fatalf("reply = %+v, want one streamed event", reply)
	}
	data := eventData(t, reply, 0)
	for _, want := range []string{`"type":"error"`, `"code":"server_error"`, `"message":"boom"`} {
		if !strings.Contains(data, want) {
			t.Errorf("error event = %s, want %s", data, want)
		}
	}
}

func TestSequenceNumbersIncrement(t *testing.T) {
	reply := TextStream("resp_1", "final_answer", "Hel", "lo")

	for i, ev := range reply.Events {
		var frame struct {
			SequenceNumber int `json:"sequence_number"`
		}
		if err := json.Unmarshal(ev.Data, &frame); err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
		if frame.SequenceNumber != i {
			t.Errorf("event %d sequence_number = %d, want %d", i, frame.SequenceNumber, i)
		}
	}
}

func TestWithUsageRewritesTerminalUsage(t *testing.T) {
	reply := WithUsage(TextStream("resp_1", "final_answer", "Hel"), Usage{Input: 40, Output: 20})

	completed := eventData(t, reply, len(reply.Events)-1)
	for _, want := range []string{`"input_tokens":40`, `"output_tokens":20`, `"total_tokens":60`} {
		if !strings.Contains(completed, want) {
			t.Errorf("completed event = %s, want %s", completed, want)
		}
	}
}
