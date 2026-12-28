package agent

// Recorder mechanics under the native hook: complete assistant groups
// commit once with their payload — declared order, verbatim arguments,
// status included — unfinished or malformed groups error before dispatch,
// required-write failures surface as the sentinel, terminal settlement
// keeps the payload, a closed recorder refuses late writes, and the
// invocation registry feeds the prefix snapshot.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/cloudwego/eino/schema/claude"
	"github.com/cloudwego/eino/schema/openai"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

func newTestRecorder(journal LifecycleJournal) *runRecorder {
	// The recorder writes through the user lane's sink, which commits
	// through the lane's journal and state: the harness carries a bare
	// worker — no subscribers, no claim loop.
	lane := &UserAgent{
		state:   newAgentState("agent-1", context.Background(), &sync.WaitGroup{}, zerolog.Nop()),
		logger:  zerolog.Nop(),
		journal: journal,
	}
	return newRunRecorder(laneRunSink{lane: lane}, "run-1", context.Background(),
		lane.scrubCopy, lane.scrubArguments, lane.hasSecret, apitypes.ProviderProtocolOpenAIResponses,
		lane.logger, lane.state.agentID)
}

// laneOf returns the bare worker behind the harness's sink, so a test
// can arm the run scrubber and key the recorder reads through its
// captured method values.
func laneOf(rec *runRecorder) *UserAgent {
	return rec.sink.(laneRunSink).lane
}

func assistantState(msgs ...*schema.AgenticMessage) *adk.TypedChatModelAgentState[*schema.AgenticMessage] {
	return &adk.TypedChatModelAgentState[*schema.AgenticMessage]{Messages: msgs}
}

// recCall is one declared call a recorder fixture writes.
type recCall struct{ ID, Name, Args string }

// assistantMsg builds one completed model message: its text and one
// function call block per entry.
func assistantMsg(content string, calls ...recCall) *schema.AgenticMessage {
	msg := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ResponseMeta: &schema.AgenticResponseMeta{
			OpenAIExtension: &openai.ResponseMetaExtension{ID: "resp-1", Status: openai.ResponseStatusCompleted},
		},
	}
	if content != "" {
		msg.ContentBlocks = append(msg.ContentBlocks, schema.NewContentBlock(&schema.AssistantGenText{Text: content}))
	}
	for _, c := range calls {
		msg.ContentBlocks = append(msg.ContentBlocks, schema.NewContentBlock(&schema.FunctionToolCall{
			CallID: c.ID, Name: c.Name, Arguments: c.Args,
		}))
	}
	return msg
}

// payloadOf returns one draft's stored payload message; a draft without
// one is a journal error row, not a model message.
func payloadOf(t *testing.T, draft backend.ThreadMessageDraft) *schema.AgenticMessage {
	t.Helper()
	if draft.Message == nil {
		t.Fatal("draft carries no message payload")
	}
	return draft.Message
}

func TestRunRecorderCapturesNativeGroup(t *testing.T) {
	journal := newFakeJournal()
	rec := newTestRecorder(journal)

	msg := assistantMsg("looking",
		recCall{ID: "call-a", Name: "web_search", Args: `{"q":"a"}`},
		recCall{ID: "call-b", Name: "web_search", Args: `{"q":"b"}`})
	if _, _, err := rec.AfterModelRewriteState(context.Background(), assistantState(msg), nil); err != nil {
		t.Fatalf("hook: %v", err)
	}
	writes := journal.writesFor("run-1")
	if len(writes) != 1 || len(writes[0].Drafts) != 1 {
		t.Fatalf("writes = %+v, want one assistant draft", writes)
	}
	draft := writes[0].Drafts[0]
	if draft.Message == nil || draft.Message.Role != schema.AgenticRoleTypeAssistant ||
		assistantText(draft.Message) != "looking" || draft.RunID != "run-1" {
		t.Fatalf("draft = %+v", draft)
	}
	payload := payloadOf(t, draft)
	if got := assistantText(payload); got != "looking" {
		t.Errorf("payload text = %q, want the group's text", got)
	}
	calls := functionToolCalls(payload)
	if len(calls) != 2 || calls[0].CallID != "call-a" || calls[1].CallID != "call-b" {
		t.Fatalf("calls = %+v, want declared order", calls)
	}
	if calls[0].Arguments != `{"q":"a"}` {
		t.Errorf("arguments = %q, want verbatim", calls[0].Arguments)
	}
	if payload.ResponseMeta == nil || payload.ResponseMeta.OpenAIExtension == nil {
		t.Error("payload lost its response metadata, want it kept")
	}

	// The terminal answer is settlement's row, not the recorder's — and
	// its draft carries the payload too.
	final := assistantMsg("done")
	if _, _, err := rec.AfterModelRewriteState(context.Background(), assistantState(final), nil); err != nil {
		t.Fatalf("hook: %v", err)
	}
	if got := journal.writesFor("run-1"); len(got) != 1 {
		t.Fatalf("terminal message persisted by the hook: %+v", got)
	}
	terminal, err := rec.terminalDraft("fallback")
	if err != nil {
		t.Fatalf("terminalDraft: %v", err)
	}
	if terminal.Message == nil {
		t.Fatal("terminalDraft carries no message")
	}
	if text := assistantText(terminal.Message); text != "done" {
		t.Errorf("terminalDraft message text = %q, want the terminal turn", text)
	}
	if terminal.Message.ResponseMeta == nil {
		t.Error("terminalDraft lost the model's response metadata, want it kept")
	}
}

func TestRunRecorderRejectsMalformedGroup(t *testing.T) {
	rec := newTestRecorder(newFakeJournal())

	noID := assistantMsg("", recCall{Name: "x"})
	if _, _, err := rec.AfterModelRewriteState(context.Background(), assistantState(noID), nil); err == nil {
		t.Fatal("empty call id accepted")
	}

	dup := assistantMsg("", recCall{ID: "same", Name: "a"}, recCall{ID: "same", Name: "b"})
	if _, _, err := rec.AfterModelRewriteState(context.Background(), assistantState(dup), nil); err == nil {
		t.Fatal("duplicate call id accepted")
	}
}

func TestRunRecorderRefusesUnfinishedStatus(t *testing.T) {
	journal := newFakeJournal()
	rec := newTestRecorder(journal)

	unfinished := assistantMsg("", recCall{ID: "c1", Name: "x"})
	unfinished.ResponseMeta.OpenAIExtension.Status = openai.ResponseStatusIncomplete
	unfinished.ResponseMeta.OpenAIExtension.IncompleteDetails = &openai.IncompleteDetails{Reason: "max_output_tokens"}
	_, _, err := rec.AfterModelRewriteState(context.Background(), assistantState(unfinished), nil)
	if err == nil || !strings.Contains(err.Error(), "incomplete") || !strings.Contains(err.Error(), "max_output_tokens") {
		t.Fatalf("hook error = %v, want the status and its reason", err)
	}
	if got := journal.writesFor("run-1"); len(got) != 0 {
		t.Fatalf("unfinished group persisted: %+v", got)
	}

	noStatus := assistantMsg("", recCall{ID: "c1", Name: "x"})
	noStatus.ResponseMeta = nil
	if _, _, err := rec.AfterModelRewriteState(context.Background(), assistantState(noStatus), nil); err == nil {
		t.Fatal("message without a status accepted")
	}
}

func TestRunRecorderTerminalFallbackCarriesAvaText(t *testing.T) {
	rec := newTestRecorder(newFakeJournal())
	draft, err := rec.terminalDraft("stopped here")
	if err != nil {
		t.Fatalf("terminalDraft: %v", err)
	}
	// The fallback is the Ava-written partial: an assistant text
	// message with no response metadata — never a model-authored row,
	// but still a whole message so replay sends it as plain text.
	if draft.Message == nil || draft.Message.ResponseMeta != nil {
		t.Fatalf("fallback draft = %+v, want an Ava-written assistant message", draft)
	}
	if got := assistantText(draft.Message); got != "stopped here" {
		t.Fatalf("fallback text = %q, want the accumulated partial", got)
	}
	if calls := functionToolCalls(draft.Message); len(calls) != 0 {
		t.Fatalf("fallback message declares calls: %+v", calls)
	}
}

func TestRunRecorderRequiredWriteError(t *testing.T) {
	journal := newFakeJournal()
	journal.failAppend = errors.New("disk full")
	rec := newTestRecorder(journal)

	msg := assistantMsg("", recCall{ID: "c1", Name: "x"})
	_, _, err := rec.AfterModelRewriteState(context.Background(), assistantState(msg), nil)
	var rwe *requiredWriteError
	if !errors.As(err, &rwe) {
		t.Fatalf("hook error = %v, want requiredWriteError", err)
	}
}

func TestRunRecorderRefusesWritesAfterClose(t *testing.T) {
	journal := newFakeJournal()
	rec := newTestRecorder(journal)
	rec.close()
	if err := rec.persist([]backend.ThreadMessageDraft{{RunID: "run-1", Message: assistantMsg("late")}}); err != nil {
		t.Fatalf("late persist: %v", err)
	}
	if err := rec.recordStart("inv-1", "call-1", "tool", "{}"); err != nil {
		t.Fatalf("late recordStart: %v", err)
	}
	if err := rec.recordOutcome("inv-1", "done", nil); err != nil {
		t.Fatalf("late recordOutcome: %v", err)
	}
	if writes := journal.writesFor("run-1"); len(writes) != 0 {
		t.Fatalf("closed recorder wrote %+v, want nothing", writes)
	}
}

func TestRunRecorderOutcomeCarriesHandOverTasks(t *testing.T) {
	t.Run("tasks ride the outcome write", func(t *testing.T) {
		journal := newFakeJournal()
		rec := newTestRecorder(journal)
		tasks := []backend.SubagentTask{{ExecutionID: "exec-1", RunNo: 1}}
		rec.outcomeTasks = func(invocationID string) []backend.SubagentTask {
			require.Equal(t, "inv-1", invocationID)
			return tasks
		}
		var after []string
		rec.afterOutcome = func(invocationID string) { after = append(after, invocationID) }

		require.NoError(t, rec.recordStart("inv-1", "call-1", "wait", `{}`))
		require.NoError(t, rec.recordOutcome("inv-1", "done", nil))
		require.Equal(t, [][]backend.SubagentTask{tasks}, journal.handOverFinishes())
		require.Equal(t, []string{"inv-1"}, after)
	})
	t.Run("failing journal keeps the callback out", func(t *testing.T) {
		journal := newFakeJournal()
		rec := newTestRecorder(journal)
		rec.outcomeTasks = func(string) []backend.SubagentTask {
			return []backend.SubagentTask{{ExecutionID: "exec-1", RunNo: 1}}
		}
		afterCalls := 0
		rec.afterOutcome = func(string) { afterCalls++ }

		require.NoError(t, rec.recordStart("inv-1", "call-1", "wait", `{}`))
		journal.failTool = errors.New("disk full")
		err := rec.recordOutcome("inv-1", "done", nil)
		var rwe *requiredWriteError
		require.ErrorAs(t, err, &rwe)
		require.Zero(t, afterCalls)
	})
}

// A tool's intent commits before the external call and its outcome after;
// the prefix snapshot reports only what is not yet durable — a committed
// outcome rides the journal as a tool row, so the snapshot drops it
// instead of repeating it.
func TestRunRecorderTracksInvocations(t *testing.T) {
	journal := newFakeJournal()
	rec := newTestRecorder(journal)

	if err := rec.recordStart("inv-1", "call-1", "web_search", `{"q":"a"}`); err != nil {
		t.Fatalf("recordStart: %v", err)
	}
	pending := rec.snapshotInvocations()
	if len(pending) != 1 || !pending[0].Pending || pending[0].InvocationID != "inv-1" ||
		pending[0].CallID != "call-1" ||
		pending[0].Name != "web_search" || pending[0].Args != `{"q":"a"}` {
		t.Fatalf("pending invocation = %+v, want the recorded intent", pending)
	}

	errText := "boom"
	if err := rec.recordOutcome("inv-1", "partial", errors.New(errText)); err != nil {
		t.Fatalf("recordOutcome: %v", err)
	}
	if got := rec.snapshotInvocations(); len(got) != 0 {
		t.Fatalf("snapshot after commit = %+v, want the committed invocation dropped", got)
	}
	finished := 0
	for _, w := range journal.writesFor("run-1") {
		if w.Kind == apitypes.LifecycleToolFinished {
			finished++
		}
	}
	if finished != 1 {
		t.Fatalf("tool_finished writes = %d, want the committed outcome", finished)
	}
	// Repeated provider call ids never collide: identity is the
	// invocation id.
	if err := rec.recordStart("inv-2", "call-1", "web_search", `{"q":"b"}`); err != nil {
		t.Fatalf("recordStart second turn: %v", err)
	}
	got := rec.snapshotInvocations()
	if len(got) != 1 || got[0].InvocationID != "inv-2" || got[0].CallID != "call-1" || !got[0].Pending {
		t.Fatalf("invocations = %+v, want only the new pending identity", got)
	}
}

func TestRunRecorderStartFailureIsRequiredWrite(t *testing.T) {
	journal := newFakeJournal()
	journal.failTool = errors.New("journal down")
	rec := newTestRecorder(journal)

	err := rec.recordStart("inv-1", "call-1", "tool", "{}")
	var rwe *requiredWriteError
	if !errors.As(err, &rwe) {
		t.Fatalf("recordStart error = %v, want requiredWriteError", err)
	}
	if got := rec.snapshotInvocations(); len(got) != 0 {
		t.Fatalf("invocations = %+v, want none after a failed start", got)
	}
}

// firstRunes never splits a multi-byte rune in the failure hint.
func TestFirstRunesKeepsRunes(t *testing.T) {
	got := firstRunes(strings.Repeat("é", 13))
	if !utf8.ValidString(got) {
		t.Fatalf("firstRunes produced an invalid UTF-8 prefix: %q", got)
	}
	if n := utf8.RuneCountInString(got); n != 12 {
		t.Fatalf("firstRunes runes = %d, want 12", n)
	}
}

// The stored-copy guard fails only on high-confidence secrets: a short
// known value (an MCP DEBUG=1) matching call ids or signed thinking text
// is a coincidence, while a long known value or a pattern-shaped secret
// still refuses the write.
func TestStoredCopySecretGuardIgnoresShortKnownValues(t *testing.T) {
	rec := newTestRecorder(newFakeJournal())
	rec.protocol = apitypes.ProviderProtocolAnthropic
	laneOf(rec).setRunScrubber(backend.NewScrubber([]string{"1"}), "")

	msg := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ResponseMeta: &schema.AgenticResponseMeta{
			ClaudeExtension: &claude.ResponseMetaExtension{StopReason: "end_turn"},
		},
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.Reasoning{
				Text: "thinking about 1 tool", Signature: "sig-q83v1Q0x-1",
			}),
			schema.NewContentBlock(&schema.AssistantGenText{Text: "answer 1"}),
		},
	}
	if _, err := rec.storedCopy(msg); err != nil {
		t.Fatalf("short known value refused the write: %v", err)
	}

	// A long known value in the signature is a real opaque secret.
	sigBlock := msg.ContentBlocks[0]
	sigBlock.Reasoning.Signature = "sig-q83v1Q0x-long-1"
	laneOf(rec).setRunScrubber(backend.NewScrubber([]string{"sig-q83v1Q0x-long-1"}), "")
	if _, err := rec.storedCopy(msg); err == nil || !strings.Contains(err.Error(), "must stay unchanged") {
		t.Fatalf("long known value in the signature = %v, want the opaque-field refusal", err)
	}

	// A recognized shape in signed thinking passes the guard's bar.
	laneOf(rec).setRunScrubber(backend.NewScrubber(nil), "sk_live_QX9SLYN1SZV7wxyz0")
	sigBlock.Reasoning.Signature = "sk_live_QX9SLYN1SZV7wxyz0"
	if _, err := rec.storedCopy(msg); err == nil || !strings.Contains(err.Error(), "must stay unchanged") {
		t.Fatalf("provider key in the signature = %v, want the opaque-field refusal", err)
	}
}

// No seam scrubber was installed, and the key still cannot reach
// storage in an escaped spelling.
func TestNilRunScrubberRedactsEscapedKeyFromArguments(t *testing.T) {
	const key = "tenant-custom<key>&1"
	rec := newTestRecorder(newFakeJournal())
	laneOf(rec).runAPIKey = key
	msg := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.FunctionToolCall{
				CallID: "call-1", Name: "echo_tool",
				Arguments: `{"q":"tenant-custom\u003ckey\u003e\u00261"}`,
			}),
		},
	}
	copy, err := rec.storedCopy(msg)
	if err != nil {
		t.Fatalf("storedCopy: %v", err)
	}
	if got := copy.ContentBlocks[0].FunctionToolCall.Arguments; strings.Contains(got, "tenant-custom") {
		t.Fatalf("escaped provider key reached storage: %q", got)
	}
}

// A provider key that is a substring of the redaction marker never
// fails a write: not on the marker, and not on the key itself.
func TestStoredCopyGuardIgnoresMarkerSubstringKey(t *testing.T) {
	const key = "REDACTED:secret]" // 16 runes
	rec := newTestRecorder(newFakeJournal())
	rec.protocol = apitypes.ProviderProtocolAnthropic
	laneOf(rec).setRunScrubber(backend.NewPatternScrubber(), key)
	msg := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.Reasoning{Text: "clean thinking", Signature: "sig-q83v1Q0x"}),
			schema.NewContentBlock(&schema.AssistantGenText{Text: "the copy said [REDACTED:secret]"}),
		},
	}
	if _, err := rec.storedCopy(msg); err != nil {
		t.Fatalf("the redaction marker failed its own write: %v", err)
	}
	msg.ContentBlocks[0].Reasoning.Signature = key
	if _, err := rec.storedCopy(msg); err != nil {
		t.Fatalf("marker-substring key refused the write: %v", err)
	}
}

// A tool result's text is flat, and a JSON document inside it carries
// the escaped spelling of a known value: it must not reach storage.
func TestStoredCopyScrubsEscapedSpellingInResultText(t *testing.T) {
	rec := newTestRecorder(newFakeJournal())
	laneOf(rec).setRunScrubber(backend.NewScrubber([]string{"tenant-custom<key>&1"}), "")
	msg := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.FunctionToolResult{
				CallID: "call-1", Name: "fetch",
				Content: []*schema.FunctionToolResultContentBlock{{
					Type: schema.FunctionToolResultContentBlockTypeText,
					Text: &schema.UserInputText{Text: `{"q":"tenant-custom\u003ckey\u003e\u00261"}`},
				}},
			}),
		},
	}
	copy, err := rec.storedCopy(msg)
	if err != nil {
		t.Fatalf("storedCopy: %v", err)
	}
	if got := copy.ContentBlocks[0].FunctionToolResult.Content[0].Text.Text; strings.Contains(got, "tenant-custom") {
		t.Fatalf("escaped known value reached storage: %q", got)
	}
}

// A malformed argument string still scrubs an escaped spelling of the
// run's key: the flat fallback decodes \uXXXX before matching.
func TestStoredCopyScrubsEscapedSpellingInMalformedArguments(t *testing.T) {
	rec := newTestRecorder(newFakeJournal())
	laneOf(rec).setRunAPIKey("tenant-custom-key-7f2c9")
	msg := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ResponseMeta: &schema.AgenticResponseMeta{
			OpenAIExtension: &openai.ResponseMetaExtension{ID: "resp-1", Status: openai.ResponseStatusCompleted},
		},
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.FunctionToolCall{
				CallID: "call-1", Name: "fetch",
				Arguments: `{"q":"tenant-custom-key-7f2c\u0039`,
			}),
		},
	}
	copy, err := rec.storedCopy(msg)
	if err != nil {
		t.Fatalf("storedCopy: %v", err)
	}
	if got := copy.ContentBlocks[0].FunctionToolCall.Arguments; strings.Contains(got, "7f2c") {
		t.Fatalf("escaped key reached storage: %q", got)
	}
}

// The provider-key path of the guard has tests that can fail: a key
// the pattern battery does not recognize is refused in opaque fields,
// and a key under the 16-rune floor is not.
func TestStoredCopySecretGuardProviderKey(t *testing.T) {
	const key = "tenant-custom-key-7f2c9" // 23 runes, no pattern
	newRec := func(k string) *runRecorder {
		rec := newTestRecorder(newFakeJournal())
		rec.protocol = apitypes.ProviderProtocolAnthropic
		laneOf(rec).setRunAPIKey(k)
		laneOf(rec).setRunScrubber(nil, k)
		return rec
	}
	msg := func(text, signature string) *schema.AgenticMessage {
		return &schema.AgenticMessage{
			Role: schema.AgenticRoleTypeAssistant,
			ResponseMeta: &schema.AgenticResponseMeta{
				ClaudeExtension: &claude.ResponseMetaExtension{StopReason: "end_turn"},
			},
			ContentBlocks: []*schema.ContentBlock{
				schema.NewContentBlock(&schema.Reasoning{Text: text, Signature: signature}),
				schema.NewContentBlock(&schema.AssistantGenText{Text: "answer"}),
			},
		}
	}

	rec := newRec(key)
	if _, err := rec.storedCopy(msg("clean thinking", key)); err == nil || !strings.Contains(err.Error(), "must stay unchanged") {
		t.Fatalf("provider key in the signature = %v, want the opaque-field refusal", err)
	}

	rec = newRec(key)
	if _, err := rec.storedCopy(msg(key, "sig-q83v1Q0x")); err == nil || !strings.Contains(err.Error(), "scrub would alter signed thinking text") {
		t.Fatalf("provider key in signed thinking = %v, want the signed-thinking refusal", err)
	}

	rec = newRec("tenant-key-7f2c") // 15 runes
	if _, err := rec.storedCopy(msg("tenant-key-7f2c", "tenant-key-7f2c")); err != nil {
		t.Fatalf("short provider key refused the write: %v", err)
	}
}
