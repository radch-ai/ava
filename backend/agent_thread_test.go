package backend_test

// GetAgentThread pins the whole-message storage: a draft's complete
// Eino message — blocks, response metadata, message and block extras —
// round trips through the payload byte-identical; replay reads whole
// messages in order, skips error rows, answers failed outcomes with
// their recorded error text, and projects elided rows as the
// placeholder naming them; the thread's protocol binding travels with
// the read; and the write path rejects structure the replay
// projection would treat as corruption.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/cloudwego/eino/schema/openai"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// callSpec is one declared tool call a payload carries.
type callSpec struct{ ID, Name, Args string }

// payloadMessage builds the model's own assistant message: its text and one
// function tool call block per entry, with the response metadata every
// model-authored row carries.
func payloadMessage(t *testing.T, content string, calls ...callSpec) *schema.AgenticMessage {
	t.Helper()
	msg := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ResponseMeta: &schema.AgenticResponseMeta{
			OpenAIExtension: &openai.ResponseMetaExtension{
				ID: "resp-test", Status: openai.ResponseStatusCompleted,
			},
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

func mustPayload(t *testing.T, msg *schema.AgenticMessage) []byte {
	t.Helper()
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return raw
}

// groupDraft is one model-written assistant row: the whole message is
// the payload.
func groupDraft(t *testing.T, runID, content string, calls ...callSpec) backend.ThreadMessageDraft {
	t.Helper()
	return backend.ThreadMessageDraft{
		RunID:   runID,
		Message: payloadMessage(t, content, calls...),
	}
}

// toolDraft is one tool outcome: a user message carrying the function
// tool result block. The args parameter documents the paired call's
// arguments — the outcome message itself carries none; display reads
// them from the paired assistant row of the same run.
func toolDraft(t *testing.T, runID, callID, name, _, result string, errText *string) backend.ThreadMessageDraft {
	t.Helper()
	msg := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeUser,
		ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolResult{
			CallID: callID, Name: name,
			Content: []*schema.FunctionToolResultContentBlock{{
				Type: schema.FunctionToolResultContentBlockTypeText,
				Text: &schema.UserInputText{Text: result},
			}},
		})},
	}
	if errText != nil {
		msg.Extra = map[string]any{backend.ExtraToolError: *errText}
	}
	return backend.ThreadMessageDraft{RunID: runID, Message: msg}
}

func userDraft(content, runID string) backend.ThreadMessageDraft {
	return backend.ThreadMessageDraft{
		RunID:   runID,
		Message: schema.UserAgenticMessage(content),
	}
}

// payloadCalls reads the function tool call blocks out of a message,
// in declared order.
func payloadCalls(t *testing.T, msg *schema.AgenticMessage) []*schema.FunctionToolCall {
	t.Helper()
	if msg == nil {
		t.Fatal("no message on the projected row")
	}
	var out []*schema.FunctionToolCall
	for _, b := range msg.ContentBlocks {
		if b.FunctionToolCall != nil {
			out = append(out, b.FunctionToolCall)
		}
	}
	return out
}

// toolOutcome finds the replayed outcome message for one call id.
func toolOutcome(t *testing.T, msgs []*schema.AgenticMessage, callID string) *schema.FunctionToolResult {
	t.Helper()
	for _, m := range msgs {
		if m == nil {
			continue
		}
		for _, b := range m.ContentBlocks {
			if b.FunctionToolResult != nil && b.FunctionToolResult.CallID == callID {
				return b.FunctionToolResult
			}
		}
	}
	t.Fatalf("no projected outcome for call %q", callID)
	return nil
}

// seedRows writes the drafts as thread rows directly: the projection
// under test reads storage, and these fixtures pin row shapes the item
// write path never produces (incomplete call groups, misplaced
// outcomes). created_at rises with the draft order, exactly as the
// journal's writer mints it.
func seedRows(t *testing.T, sqlDB *sql.DB, agentID string, drafts []backend.ThreadMessageDraft) {
	t.Helper()
	base := time.Now().UnixMilli()
	threadID := testdb.ThreadID(agentID)
	for i, d := range drafts {
		id := d.ID
		if id == "" {
			id = fmt.Sprintf("%s-row-%d", agentID, i)
		}
		var payload, errText, marker sql.NullString
		if d.Message != nil {
			raw, err := json.Marshal(d.Message)
			if err != nil {
				t.Fatalf("marshal row %d: %v", i, err)
			}
			payload = sql.NullString{String: string(raw), Valid: true}
			for _, b := range d.Message.ContentBlocks {
				if b != nil && b.FunctionToolResult != nil {
					marker = sql.NullString{String: b.FunctionToolResult.CallID, Valid: true}
					break
				}
			}
		} else {
			errText = sql.NullString{String: d.ErrorText, Valid: true}
		}
		if _, err := sqlDB.Exec(
			`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, payload, error, function_tool_result_call_id, is_summary)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, agentID, threadID, d.RunID, base+int64(i), payload, errText, marker, seedFlag(d.IsSummary),
		); err != nil {
			t.Fatalf("seed row %d: %v", i, err)
		}
	}
}

func seedFlag(b bool) int {
	if b {
		return 1
	}
	return 0
}

// activeThreadOf reads the stored pointer.
func activeThreadOf(t *testing.T, sqlDB *sql.DB, agentID string) string {
	t.Helper()
	var id string
	if err := sqlDB.QueryRow(
		`SELECT active_thread_id FROM agents WHERE id = ?`, agentID).Scan(&id); err != nil {
		t.Fatalf("read active thread: %v", err)
	}
	return id
}

// wantReference is the placeholder literal the projection emits — pinned
// here so a wording change is a visible test failure.
func wantReference(rowID string, size int) string {
	return fmt.Sprintf("[elided tool output: %d bytes. Restore it with the read_tool_output tool: {\"reference\":%q}]", size, rowID)
}

// A stored message round trips whole: order, blocks, response
// metadata, and message and block extras come back exactly as they
// were written — the re-marshaled payload is byte-identical.
func TestWholeMessageRoundTrip(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "r-round", Name: "Thread", Icon: "globe"})
	startedItem(t, svc, "r-round", "item-1", "hello")

	reasoning := schema.NewContentBlock(&schema.Reasoning{Text: "thinking", Signature: "enc-1"})
	reasoning.Extra = map[string]any{"openai-item-id": "rs_1", "openai-item-status": "completed"}
	text := schema.NewContentBlock(&schema.AssistantGenText{Text: "hello"})
	text.Extra = map[string]any{"openai-item-id": "msg_1", "openai-item-status": "completed", "openai-item-phase": "final_answer"}
	call := schema.NewContentBlock(&schema.FunctionToolCall{CallID: "call-1", Name: "echo", Arguments: `{"q":"x"}`})
	call.Extra = map[string]any{"openai-item-id": "fc_1", "openai-item-status": "completed"}
	msg := &schema.AgenticMessage{
		Role:          schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{reasoning, text, call},
		ResponseMeta: &schema.AgenticResponseMeta{
			OpenAIExtension: &openai.ResponseMetaExtension{ID: "resp_1", Status: openai.ResponseStatusCompleted},
		},
		Extra: map[string]any{"ava_note": "kept"},
	}
	want := mustPayload(t, msg)
	if _, err := svc.AppendItemMessages(context.Background(), "r-round", "item-1",
		[]backend.ThreadMessageDraft{{RunID: "item-1", Message: msg}}); err != nil {
		t.Fatalf("append payload: %v", err)
	}

	thread, err := svc.GetAgentThread(context.Background(), "r-round", activeThreadOf(t, sqlDB, "r-round"))
	if err != nil {
		t.Fatalf("GetAgentThread: %v", err)
	}
	if len(thread.Messages) != 2 || thread.Messages[1] == nil {
		t.Fatalf("replay = %d messages, want the prompt and the payload row", len(thread.Messages))
	}
	again, err := json.Marshal(thread.Messages[1])
	if err != nil {
		t.Fatalf("marshal replayed message: %v", err)
	}
	if !bytes.Equal(again, want) {
		t.Fatalf("round trip changed the message:\n first: %s\nsecond: %s", want, again)
	}
	if thread.ProviderProtocol != nil {
		t.Errorf("binding = %v, want nil on an unbound thread", *thread.ProviderProtocol)
	}
}

// Replay reads whole messages in order: the user row as its own user
// message, the assistant group as the model's message, the outcome as
// the result block, the terminal answer last.
func TestGetAgentThreadPreservesWholeMessages(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "r1", Name: "Thread", Icon: "globe"})

	seedRows(t, sqlDB, "r1", []backend.ThreadMessageDraft{
		userDraft("search", "t1"),
		groupDraft(t, "t1", "looking",
			callSpec{ID: "call-a", Name: "web_search", Args: `{"q":"a"}`},
			callSpec{ID: "call-b", Name: "web_search", Args: `{"q":"b"}`}),
		toolDraft(t, "t1", "call-b", "web_search", `{"q":"b"}`, "b hits", nil),
		toolDraft(t, "t1", "call-a", "web_search", `{"q":"a"}`, "a hits", nil),
		groupDraft(t, "t1", "done"),
	})

	thread, err := svc.GetAgentThread(context.Background(), "r1", activeThreadOf(t, sqlDB, "r1"))
	if err != nil {
		t.Fatalf("GetAgentThread: %v", err)
	}
	msgs := thread.Messages
	if len(msgs) != 5 {
		t.Fatalf("replay messages = %d, want 5", len(msgs))
	}
	if msgs[0].Role != schema.AgenticRoleTypeUser || userTextOf(msgs[0]) != "search" {
		t.Errorf("msgs[0] = %s/%q, want the stored prompt", msgs[0].Role, userTextOf(msgs[0]))
	}
	if msgs[1].Role != schema.AgenticRoleTypeAssistant {
		t.Fatalf("msgs[1] role = %s, want assistant", msgs[1].Role)
	}
	if got := assistantTextOf(msgs[1]); got != "looking" {
		t.Errorf("group text = %q, want preserved", got)
	}
	calls := payloadCalls(t, msgs[1])
	if len(calls) != 2 || calls[0].CallID != "call-a" || calls[1].CallID != "call-b" {
		t.Fatalf("declared order lost: %+v", calls)
	}
	if calls[0].Arguments != `{"q":"a"}` {
		t.Errorf("arguments = %q, want verbatim", calls[0].Arguments)
	}
	if resultText(toolOutcome(t, msgs, "call-a")) != "a hits" {
		t.Errorf("call-a outcome = %q, want its result", resultText(toolOutcome(t, msgs, "call-a")))
	}
	if resultText(toolOutcome(t, msgs, "call-b")) != "b hits" {
		t.Errorf("call-b outcome = %q, want its result", resultText(toolOutcome(t, msgs, "call-b")))
	}
	if got := assistantTextOf(msgs[4]); got != "done" {
		t.Errorf("msgs[4] text = %q, want the terminal answer", got)
	}
}

// A failed outcome answers with its recorded error text — the same
// model-facing rule the envelope projection always had.
func TestGetAgentThreadAnswersFailedOutcomeWithErrText(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "r5", Name: "Thread", Icon: "globe"})

	errText := "backend down"
	seedRows(t, sqlDB, "r5", []backend.ThreadMessageDraft{
		userDraft("search", "t1"),
		groupDraft(t, "t1", "", callSpec{ID: "call-a", Name: "web_search", Args: `{}`}),
		toolDraft(t, "t1", "call-a", "web_search", `{}`, "partial", &errText),
	})
	thread, err := svc.GetAgentThread(context.Background(), "r5", activeThreadOf(t, sqlDB, "r5"))
	if err != nil {
		t.Fatalf("GetAgentThread: %v", err)
	}
	if got := resultText(toolOutcome(t, thread.Messages, "call-a")); got != "backend down" {
		t.Errorf("outcome text = %q, want the recorded error", got)
	}
}

// An elided row replays as the placeholder naming it, sized by the
// model-facing text; the stored payload is never rewritten.
func TestGetAgentThreadProjectsElidedOutcome(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "r-elide", Name: "Thread", Icon: "globe"})

	seedRows(t, sqlDB, "r-elide", []backend.ThreadMessageDraft{
		userDraft("search", "t1"),
		groupDraft(t, "t1", "", callSpec{ID: "call-a", Name: "web_search", Args: `{"q":"x"}`}),
		toolDraft(t, "t1", "call-a", "web_search", `{"q":"x"}`, "a hits", nil),
	})
	if _, err := sqlDB.Exec(
		`UPDATE thread_messages SET elided = 1 WHERE agent_id = 'r-elide' AND run_id = 't1' AND function_tool_result_call_id IS NOT NULL`); err != nil {
		t.Fatalf("mark elided: %v", err)
	}
	thread, err := svc.GetAgentThread(context.Background(), "r-elide", activeThreadOf(t, sqlDB, "r-elide"))
	if err != nil {
		t.Fatalf("GetAgentThread: %v", err)
	}
	got := resultText(toolOutcome(t, thread.Messages, "call-a"))
	if want := wantReference("r-elide-row-2", len("a hits")); got != want {
		t.Errorf("elided outcome = %q, want %q", got, want)
	}
}

// Error rows are display-only: they never feed the model.
func TestGetAgentThreadExcludesErrorRows(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "r8", Name: "Thread", Icon: "globe"})

	seedRows(t, sqlDB, "r8", []backend.ThreadMessageDraft{
		userDraft("visible", "t1"),
		{RunID: "t1", ErrorText: "failed"},
	})
	thread, err := svc.GetAgentThread(context.Background(), "r8", activeThreadOf(t, sqlDB, "r8"))
	if err != nil {
		t.Fatalf("GetAgentThread: %v", err)
	}
	if len(thread.Messages) != 1 || userTextOf(thread.Messages[0]) != "visible" {
		t.Fatalf("replay = %+v, want only the conversation row", thread.Messages)
	}
}

// The binding is thread metadata: NULL reads as unbound, a stored
// protocol reads back as itself, and an unknown thread fails.
func TestGetAgentThreadCarriesBinding(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "r-bind", Name: "Thread", Icon: "globe"})
	ctx := context.Background()
	threadID := activeThreadOf(t, sqlDB, "r-bind")

	thread, err := svc.GetAgentThread(ctx, "r-bind", threadID)
	if err != nil {
		t.Fatalf("GetAgentThread: %v", err)
	}
	if thread.ProviderProtocol != nil {
		t.Fatalf("binding = %v, want nil", *thread.ProviderProtocol)
	}
	if _, err := sqlDB.Exec(
		`UPDATE threads SET provider_protocol = 'anthropic' WHERE agent_id = 'r-bind' AND id = ?`, threadID); err != nil {
		t.Fatalf("bind thread: %v", err)
	}
	thread, err = svc.GetAgentThread(ctx, "r-bind", threadID)
	if err != nil {
		t.Fatalf("GetAgentThread bound: %v", err)
	}
	if thread.ProviderProtocol == nil || *thread.ProviderProtocol != apitypes.ProviderProtocolAnthropic {
		t.Fatalf("binding = %+v, want anthropic", thread.ProviderProtocol)
	}
	if _, err := svc.GetAgentThread(ctx, "r-bind", "no-such-thread"); err == nil {
		t.Fatal("unknown thread read succeeded, want an error")
	}
}

// The write path rejects, before any row lands, the structures the
// replay projection would treat as corruption.
func TestInsertRowsRejectCorruptDrafts(t *testing.T) {
	cases := []struct {
		name   string
		drafts func(t *testing.T) []backend.ThreadMessageDraft
	}{
		{
			name: "orphan outcome",
			drafts: func(t *testing.T) []backend.ThreadMessageDraft {
				return []backend.ThreadMessageDraft{toolDraft(t, "t1", "call-z", "x", `{}`, "r", nil)}
			},
		},
		{
			name: "duplicate id within one message",
			drafts: func(t *testing.T) []backend.ThreadMessageDraft {
				return []backend.ThreadMessageDraft{groupDraft(t, "t1", "",
					callSpec{ID: "dup", Name: "a", Args: `{}`},
					callSpec{ID: "dup", Name: "b", Args: `{}`})}
			},
		},
		{
			name: "call without a name",
			drafts: func(t *testing.T) []backend.ThreadMessageDraft {
				return []backend.ThreadMessageDraft{groupDraft(t, "t1", "", callSpec{ID: "c1", Name: "", Args: `{}`})}
			},
		},
		{
			name: "call block on a user row without a name",
			drafts: func(t *testing.T) []backend.ThreadMessageDraft {
				return []backend.ThreadMessageDraft{{
					RunID: "t1",
					Message: &schema.AgenticMessage{
						Role: schema.AgenticRoleTypeUser,
						ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolCall{
							CallID: "c1", Name: "", Arguments: `{}`,
						})},
					},
				}}
			},
		},
		{
			name: "outcome without a call id",
			drafts: func(t *testing.T) []backend.ThreadMessageDraft {
				return []backend.ThreadMessageDraft{toolDraft(t, "t1", "", "x", `{}`, "r", nil)}
			},
		},
		{
			name: "two result blocks in one message",
			drafts: func(t *testing.T) []backend.ThreadMessageDraft {
				msg := &schema.AgenticMessage{
					Role: schema.AgenticRoleTypeUser,
					ContentBlocks: []*schema.ContentBlock{
						schema.NewContentBlock(&schema.FunctionToolResult{CallID: "c1", Name: "fetch"}),
						schema.NewContentBlock(&schema.FunctionToolResult{CallID: "c2", Name: "fetch"}),
					},
				}
				return []backend.ThreadMessageDraft{{RunID: "t1", Message: msg}}
			},
		},
		{
			name: "result block on an assistant row",
			drafts: func(t *testing.T) []backend.ThreadMessageDraft {
				return []backend.ThreadMessageDraft{
					groupDraft(t, "t1", "", callSpec{ID: "c1", Name: "fetch", Args: `{}`}),
					{
						RunID: "t1",
						Message: &schema.AgenticMessage{
							Role: schema.AgenticRoleTypeAssistant,
							ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolResult{
								CallID: "c1", Name: "fetch",
							})},
						},
					},
				}
			},
		},
		{
			name: "batch repeating a supplied row id",
			drafts: func(t *testing.T) []backend.ThreadMessageDraft {
				one := groupDraft(t, "t1", "one")
				two := groupDraft(t, "t1", "two")
				one.ID, two.ID = "dup", "dup"
				return []backend.ThreadMessageDraft{one, two}
			},
		},
		{
			name: "summary marker outside a compaction thread",
			drafts: func(t *testing.T) []backend.ThreadMessageDraft {
				d := groupDraft(t, "t1", "fake summary")
				d.IsSummary = true
				return []backend.ThreadMessageDraft{d}
			},
		},
		{
			name: "error row without text",
			drafts: func(t *testing.T) []backend.ThreadMessageDraft {
				return []backend.ThreadMessageDraft{{RunID: "t1"}}
			},
		},
		{
			name: "system message is not storable",
			drafts: func(t *testing.T) []backend.ThreadMessageDraft {
				return []backend.ThreadMessageDraft{{RunID: "t1", Message: schema.SystemAgenticMessage("persona")}}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB, _, svc := resolverDB(t, nil)
			testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "corrupt", Name: "Thread", Icon: "globe"})
			startedItem(t, svc, "corrupt", "item-1", "prompt")
			if _, err := svc.AppendItemMessages(context.Background(), "corrupt", "item-1", tc.drafts(t)); err == nil {
				t.Fatal("AppendItemMessages succeeded, want a structure rejection")
			}
			if rows := readThread(t, sqlDB, "corrupt"); len(rows) != 1 {
				t.Fatalf("rows after rejected draft = %+v, want the prompt only", rows)
			}
		})
	}
}

// The outcome's call must be declared by an EARLIER assistant row of
// the same run — a same-batch draft that declares it later does not
// count, and another run's declaration never does.
func TestInsertRowsRequiresEarlierDeclaration(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "r-decl", Name: "Thread", Icon: "globe"})
	startedItem(t, svc, "r-decl", "item-1", "prompt")

	// Same batch, outcome first: the declaration must precede it.
	if _, err := svc.AppendItemMessages(context.Background(), "r-decl", "item-1", []backend.ThreadMessageDraft{
		toolDraft(t, "item-1", "call-1", "fetch", `{}`, "r", nil),
		groupDraft(t, "item-1", "", callSpec{ID: "call-1", Name: "fetch", Args: `{}`}),
	}); err == nil {
		t.Fatal("outcome before its declaration accepted")
	}
	// The declaration commits; the outcome then lands, and a foreign
	// run's outcome of the same id stays rejected.
	if _, err := svc.AppendItemMessages(context.Background(), "r-decl", "item-1", []backend.ThreadMessageDraft{
		groupDraft(t, "item-1", "", callSpec{ID: "call-1", Name: "fetch", Args: `{}`}),
	}); err != nil {
		t.Fatalf("append declaration: %v", err)
	}
	if _, err := svc.AppendItemMessages(context.Background(), "r-decl", "item-1", []backend.ThreadMessageDraft{
		toolDraft(t, "item-1", "call-1", "fetch", `{}`, "ok", nil),
	}); err != nil {
		t.Fatalf("append answered outcome: %v", err)
	}
	if _, err := svc.AppendItemMessages(context.Background(), "r-decl", "item-1", []backend.ThreadMessageDraft{
		toolDraft(t, "other-run", "call-1", "fetch", `{}`, "r", nil),
	}); err == nil {
		t.Fatal("foreign run's outcome accepted")
	}
}

// summarySeedOf reports whether a message carries the compaction
// summary marker.
func summarySeedOf(msg *schema.AgenticMessage) bool {
	seed, _ := msg.Extra[backend.ExtraIsSummary].(bool)
	return seed
}

// readThread returns one agent's stored rows in replay order, decoded
// into the shapes the assertions read.
type storedRow struct {
	ID      string
	Role    string
	Payload string
	Elided  int64
}

func readThread(t *testing.T, sqlDB *sql.DB, agentID string) []storedRow {
	t.Helper()
	rows, err := db.New(sqlDB).ListActiveThreadRows(context.Background(), db.ListActiveThreadRowsParams{
		ID:       agentID,
		AgentID:  agentID,
		ThreadID: testdb.ThreadID(agentID),
	})
	if err != nil {
		t.Fatalf("read thread: %v", err)
	}
	out := make([]storedRow, 0, len(rows))
	for _, r := range rows {
		role, payload := "", r.Payload.String
		if r.Error.Valid {
			role, payload = "error", r.Error.String
		} else {
			var msg schema.AgenticMessage
			if err := json.Unmarshal([]byte(payload), &msg); err == nil {
				role = string(msg.Role)
			}
		}
		out = append(out, storedRow{ID: r.ID, Role: role, Payload: payload, Elided: r.Elided})
	}
	return out
}

// userTextOf is the visible text of a user message's input blocks.
func userTextOf(msg *schema.AgenticMessage) string {
	var out strings.Builder
	for _, b := range msg.ContentBlocks {
		if b.UserInputText != nil {
			out.WriteString(b.UserInputText.Text)
		}
	}
	return out.String()
}

// assistantTextOf is the visible text of an assistant message's blocks.
func assistantTextOf(msg *schema.AgenticMessage) string {
	var out strings.Builder
	for _, b := range msg.ContentBlocks {
		if b.AssistantGenText != nil {
			out.WriteString(b.AssistantGenText.Text)
		}
	}
	return out.String()
}

// resultText is a function tool result block's model-facing text.
func resultText(r *schema.FunctionToolResult) string {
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

func TestGetAgentThreadUnknownAgentFails(t *testing.T) {
	_, _, svc := resolverDB(t, nil)
	_, err := svc.GetAgentThread(context.Background(), "ghost", "no-thread")
	if !errors.Is(err, backend.ErrUnknownAgent) {
		t.Fatalf("GetAgentThread error = %v, want ErrUnknownAgent", err)
	}
}

// A stored payload shape every consumer would panic on — an empty role
// or a null content block — is named as corruption, never dereferenced;
// the write path rejects the same shape.
func TestThreadMessagesRejectCorruptShapes(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "corrupt", Name: "Corrupt", Icon: "globe"})
	ctx := context.Background()
	threadID, err := svc.ActiveThreadID(ctx, "corrupt")
	if err != nil {
		t.Fatalf("ActiveThreadID: %v", err)
	}
	insert := func(id, payload string) {
		t.Helper()
		if _, err := sqlDB.Exec(
			`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, payload)
			 VALUES (?, 'corrupt', ?, 'run-corrupt',
			   (SELECT COALESCE(MAX(created_at), 0) + 1 FROM thread_messages), ?)`,
			id, threadID, payload); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}

	insert("null-block", `{"role":"assistant","content_blocks":[null]}`)
	if _, err := svc.GetAgentThread(ctx, "corrupt", threadID); err == nil ||
		!strings.Contains(err.Error(), "block 0 is null") {
		t.Fatalf("GetAgentThread null-block err = %v, want the corrupt block named", err)
	}
	if _, err := sqlDB.Exec(`DELETE FROM thread_messages WHERE id = 'null-block'`); err != nil {
		t.Fatalf("delete null-block: %v", err)
	}

	insert("no-role", `{"content_blocks":[]}`)
	if _, err := svc.GetAgentThread(ctx, "corrupt", threadID); err == nil ||
		!strings.Contains(err.Error(), "carries no role") {
		t.Fatalf("GetAgentThread no-role err = %v, want the missing role named", err)
	}
	if _, err := sqlDB.Exec(`DELETE FROM thread_messages WHERE id = 'no-role'`); err != nil {
		t.Fatalf("delete no-role: %v", err)
	}

	insert("bad-json", `{"role":"assistant"`)
	if _, err := svc.GetAgentThread(ctx, "corrupt", threadID); err == nil ||
		!strings.Contains(err.Error(), "bad-json") {
		t.Fatalf("GetAgentThread bad-json err = %v, want the row named", err)
	}
	if _, err := sqlDB.Exec(`DELETE FROM thread_messages WHERE id = 'bad-json'`); err != nil {
		t.Fatalf("delete bad-json: %v", err)
	}

	// The write path rejects the same draft shape before any row lands.
	startedItem(t, svc, "corrupt", "item-corrupt", "hello")
	_, err = svc.AppendItemMessages(ctx, "corrupt", "item-corrupt", []backend.ThreadMessageDraft{{
		RunID: "item-corrupt",
		Message: &schema.AgenticMessage{
			Role:          schema.AgenticRoleTypeUser,
			ContentBlocks: []*schema.ContentBlock{nil},
		},
	}})
	if err == nil || !strings.Contains(err.Error(), "block 0 is null") {
		t.Fatalf("AppendItemMessages nil block err = %v, want the draft rejected", err)
	}
}

// FailUnstartedItem settles an accepted row terminally with no thread
// row; a started row is refused, so a racing settlement never overwrites
// a real start.
func TestFailUnstartedItemSettlesAcceptedOnly(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "unstarted", Name: "Unstarted", Icon: "globe"})
	ctx := context.Background()

	if _, err := svc.AcceptItem(ctx, "unstarted", "item-u", "hello", "prompt", nil); err != nil {
		t.Fatalf("AcceptItem: %v", err)
	}
	batch, err := svc.FailUnstartedItem(ctx, "unstarted", "item-u", "no model")
	if err != nil {
		t.Fatalf("FailUnstartedItem: %v", err)
	}
	if batch == nil || len(batch.Events) != 1 || batch.Events[0].Kind != apitypes.LifecycleItemFinished {
		t.Fatalf("batch = %+v, want one item_finished event", batch)
	}
	event := batch.Events[0]
	if event.Outcome != apitypes.ItemFailed || event.Content != "hello" || event.Reason != "no model" || event.Model != nil {
		t.Fatalf("event = %+v, want failed/hello/no model and no selection", event)
	}
	var state string
	if err := sqlDB.QueryRow(`SELECT state FROM queue_items WHERE id = 'item-u'`).Scan(&state); err != nil {
		t.Fatalf("read state: %v", err)
	}
	if state != apitypes.ItemFailed {
		t.Errorf("state = %q, want failed", state)
	}
	var rows int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'unstarted'`).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 0 {
		t.Errorf("thread rows = %d, want 0 (nothing was written)", rows)
	}

	// A started item is not this method's to settle.
	if _, err := svc.AcceptItem(ctx, "unstarted", "item-s", "again", "prompt", nil); err != nil {
		t.Fatalf("AcceptItem 2: %v", err)
	}
	if _, _, err := svc.StartItem(ctx, "unstarted", "item-s", nil); err != nil {
		t.Fatalf("StartItem: %v", err)
	}
	if _, err := svc.FailUnstartedItem(ctx, "unstarted", "item-s", "late"); err == nil {
		t.Fatal("FailUnstartedItem on a started item = nil error, want refusal")
	}
}
