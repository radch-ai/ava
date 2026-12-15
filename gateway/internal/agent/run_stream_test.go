package agent_test

// The answer's transport: one text answer reaches the wire as the
// provider's deltas, in order, and lands once in the thread.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

func TestTextAnswerStreamsDeltasInOrder(t *testing.T) {
	s := testprovidertest.Session(t, testprovider.TextStream("resp-1", "final_answer", "par ", "tial", " answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, s, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools()})

	c, sc := wsPair(t)
	itemID, err := admitItem(t, mgr, "agent-stream", "conn-1", sc, "hello", &entry, "")
	require.NoError(t, err)

	var chunks []string
	var terminal apitypes.LifecycleEvent
	for terminal.Kind == "" {
		ev := readEvent(t, c)
		switch ev.Type {
		case wstypes.EventTypeMessageChunk:
			chunks = append(chunks, eventPayload[wstypes.MessageChunkEvent](t, ev).Delta)
		case wstypes.EventTypeLifecycle:
			for _, lc := range lifecycleBatch(t, ev) {
				if lc.Kind == apitypes.LifecycleItemFinished && lc.ItemID == itemID {
					terminal = lc
				}
			}
		}
	}

	require.Equal(t, []string{"par tial answer"}, chunks,
		"one turn's text reaches the wire as one coalesced chunk")
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, "par tial answer", terminalText(terminal.Rows),
		"the settled message is the concatenated deltas")
	rows := modelRows(storedRows(t, b.sqlDB, "agent-stream"))
	require.Len(t, rows, 1, "one model-written assistant row")
	require.Equal(t, "par tial answer", rows[0].Content)
}

// Every text field of the stored payload is scrubbed at persistence: the
// answer text, the call arguments and the reasoning text.
func TestStoredPayloadCarriesScrubbedCopies(t *testing.T) {
	secret := "sk_live_QX9SLYN1SZV7wxyz0"
	events := []testprovider.Event{testprovider.CreatedEvent("resp-1")}
	events = append(events, testprovider.ReasoningItemEvents(0, "rs-1", "enc-1", "thinking about "+secret)...)
	events = append(events, testprovider.CallItemEvents(1, "fc-1", "call-1", "echo_tool", `{"key":"`+secret+`"}`)...)
	events = append(events, testprovider.MessageItemEvents(2, "msg-1", "final_answer", "the key is "+secret)...)
	events = append(events, testprovider.CompletedEvent("resp-1", testprovider.Usage{Input: 12, Output: 3}))
	s := testprovidertest.Session(t,
		testprovider.Stream(events...),
		testprovider.TextStream("resp-2", "final_answer", "done"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, s, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(&fakeTool{name: "echo_tool", result: "ok"})})

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-scrub-payload", "conn-1", sc, "hello", &entry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "done", p.Content)

	var payloads []string
	for _, row := range modelRows(storedRows(t, b.sqlDB, "agent-scrub-payload")) {
		if strings.Contains(row.Payload, `"function_tool_call"`) {
			payloads = append(payloads, row.Payload)
		}
	}

	var msg schema.AgenticMessage
	require.NoError(t, json.Unmarshal([]byte(payloads[0]), &msg))
	var text, args, reasoning string
	for _, b := range msg.ContentBlocks {
		switch {
		case b.AssistantGenText != nil:
			text = b.AssistantGenText.Text
		case b.FunctionToolCall != nil:
			args = b.FunctionToolCall.Arguments
		case b.Reasoning != nil:
			reasoning = b.Reasoning.Text
		}
	}
	require.Equal(t, "the key is [REDACTED:api_key]", text)
	require.Equal(t, `{"key":"[REDACTED:api_key]"}`, args)
	require.Equal(t, "thinking about [REDACTED:api_key]", reasoning)
}

// modelRows filters stored rows to the model-written assistant rows —
// the ones carrying response metadata. An interrupted run's Ava-written
// partial is an assistant row without any, so it never counts: the
// model's own turns are what replay resends.
func modelRows(rows []threadRow) []threadRow {
	out := make([]threadRow, 0, len(rows))
	for _, r := range rows {
		if r.Role == apitypes.ThreadRoleAssistant && r.Message != nil && r.Message.ResponseMeta != nil {
			out = append(out, r)
		}
	}
	return out
}
