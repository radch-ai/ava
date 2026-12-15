package memories

// The retained payload is the conversation's original input and its
// terminal answer, nothing else. Tool outcomes (user-role messages
// carrying FunctionToolResult blocks), mixed assistant call+text
// preludes, reasoning/signature blocks, journal error rows, seeded
// compaction summaries, and other runs or agents never enter.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/security"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/threadpage"
)

func insertRawRow(t *testing.T, sqlDB *sql.DB, id, agentID, runID, payload string,
	createdAt int64, isSummary int,
) {
	t.Helper()
	if _, err := sqlDB.Exec(
		`INSERT INTO thread_messages
		 (id, agent_id, payload, created_at, run_id, thread_id, is_summary)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, agentID, payload, createdAt, runID, testdb.ThreadID(agentID), isSummary,
	); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
}

// insertErrorRow writes a journal failure row: plain failure text in
// error, no payload.
func insertErrorRow(t *testing.T, sqlDB *sql.DB, id, agentID, runID, text string,
	createdAt int64,
) {
	t.Helper()
	if _, err := sqlDB.Exec(
		`INSERT INTO thread_messages
		 (id, agent_id, error, created_at, run_id, thread_id)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, agentID, text, createdAt, runID, testdb.ThreadID(agentID),
	); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
}

func insertAgenticRow(t *testing.T, sqlDB *sql.DB, id, agentID, runID string,
	createdAt int64, msg *schema.AgenticMessage, isSummary int,
) {
	t.Helper()
	payload, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal %s: %v", id, err)
	}
	insertRawRow(t, sqlDB, id, agentID, runID, string(payload), createdAt, isSummary)
}

func assistantMessage(text string) *schema.AgenticMessage {
	return &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.AssistantGenText{Text: text}),
		},
	}
}

func insertUserRow(t *testing.T, sqlDB *sql.DB, id, agentID, runID, text string, createdAt int64) {
	t.Helper()
	insertAgenticRow(t, sqlDB, id, agentID, runID, createdAt, schema.UserAgenticMessage(text), 0)
}

func insertAssistantRow(t *testing.T, sqlDB *sql.DB, id, agentID, runID, text string, createdAt int64) {
	t.Helper()
	insertAgenticRow(t, sqlDB, id, agentID, runID, createdAt, assistantMessage(text), 0)
}

func TestBuildPayloadKeepsOnlyInputAndFinalAnswer(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	seedAgentRowFor(t, sqlDB, "b")
	ctx := context.Background()

	insertUserRow(t, sqlDB, "u1", "a", "item-1", "hello", 1000)
	// Mixed call+text prelude: an intermediate round, not the answer; its
	// text and call arguments never enter the payload.
	insertAgenticRow(t, sqlDB, "a1", "a", "item-1", 2000, &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.AssistantGenText{Text: "prelude text"}),
			schema.NewContentBlock(&schema.FunctionToolCall{
				CallID: "call-1", Name: "lookup", Arguments: `{"q":"secret tool args"}`,
			}),
		},
	}, 0)
	// Tool results share the user role; they are outcomes, not input.
	insertAgenticRow(t, sqlDB, "t1", "a", "item-1", 3000, &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeUser,
		ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolResult{
			CallID: "call-1",
			Name:   "lookup",
			Content: []*schema.FunctionToolResultContentBlock{{
				Type: schema.FunctionToolResultContentBlockTypeText,
				Text: &schema.UserInputText{Text: "secret tool output"},
			}},
		})},
	}, 0)
	// The terminal answer's visible text excludes its reasoning/signature.
	insertAgenticRow(t, sqlDB, "a2", "a", "item-1", 4000, &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.Reasoning{Text: "hidden reasoning", Signature: "signed-thinking"}),
			schema.NewContentBlock(&schema.AssistantGenText{Text: "final answer"}),
		},
	}, 0)
	// Seeded summary (user-role continuation), journal error row, another
	// run, and another agent are all outside the retained slice.
	insertAgenticRow(t, sqlDB, "s1", "a", "item-1", 4500, schema.UserAgenticMessage("compaction summary"), 1)
	insertErrorRow(t, sqlDB, "e1", "a", "item-1", "boom", 5000)
	insertUserRow(t, sqlDB, "u2", "a", "item-2", "later turn", 6000)
	insertUserRow(t, sqlDB, "u3", "b", "item-1", "other agent", 5500)

	payload, documentID, err := BuildPayload(ctx, db.New(sqlDB),
		security.NewPatternScrubber(), "a", "item-1")
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}

	var msgs []TurnMessage
	if err := json.Unmarshal([]byte(payload), &msgs); err != nil {
		t.Fatalf("payload is not a JSON array: %v", err)
	}
	want := []TurnMessage{
		{ID: "u1", Role: "user", Text: "hello", Timestamp: threadpage.ISOTime(1000)},
		{ID: "a2", Role: "assistant", Text: "final answer", Timestamp: threadpage.ISOTime(4000)},
	}
	if len(msgs) != len(want) {
		t.Fatalf("payload has %d messages (%+v), want %d", len(msgs), msgs, len(want))
	}
	for i := range want {
		if msgs[i] != want[i] {
			t.Errorf("message %d = %+v, want %+v", i, msgs[i], want[i])
		}
	}
	for _, leaked := range []string{
		"prelude text", "secret tool args", "secret tool output",
		"hidden reasoning", "signed-thinking", "compaction summary",
		"boom", "later turn", "other agent",
	} {
		if strings.Contains(payload, leaked) {
			t.Errorf("payload leaks excluded content %q: %s", leaked, payload)
		}
	}
	if documentID != testdb.ThreadID("a") {
		t.Errorf("document id = %q, want the source thread", documentID)
	}
}

func TestBuildPayloadKeepsOnlyTheTerminalAnswer(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	ctx := context.Background()

	insertUserRow(t, sqlDB, "u1", "a", "item-1", "hello", 1000)
	insertAssistantRow(t, sqlDB, "a1", "a", "item-1", "draft answer", 2000)
	insertAssistantRow(t, sqlDB, "a2", "a", "item-1", "final answer", 3000)

	payload, _, err := BuildPayload(ctx, db.New(sqlDB),
		security.NewPatternScrubber(), "a", "item-1")
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	var msgs []TurnMessage
	if err := json.Unmarshal([]byte(payload), &msgs); err != nil {
		t.Fatalf("payload is not a JSON array: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("payload has %d messages (%+v), want the input and terminal answer", len(msgs), msgs)
	}
	if msgs[0].ID != "u1" || msgs[1].ID != "a2" || msgs[1].Text != "final answer" {
		t.Fatalf("payload = %+v, want the input and the terminal answer a2", msgs)
	}
	if strings.Contains(payload, "draft answer") {
		t.Errorf("payload leaks an earlier assistant answer: %s", payload)
	}
}

func TestBuildPayloadScrubsSecrets(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	ctx := context.Background()

	const secret = "hunter2-super-secret"
	insertUserRow(t, sqlDB, "u1", "a", "item-1", "my password is "+secret, 1000)
	insertAssistantRow(t, sqlDB, "a1", "a", "item-1", "noted "+secret, 2000)

	payload, _, err := BuildPayload(ctx, db.New(sqlDB),
		security.NewScrubber([]string{secret}), "a", "item-1")
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	if strings.Contains(payload, secret) {
		t.Errorf("payload contains the known secret: %s", payload)
	}
	var msgs []TurnMessage
	if err := json.Unmarshal([]byte(payload), &msgs); err != nil || len(msgs) != 2 {
		t.Fatalf("payload = %v, want the scrubbed conversation array", payload)
	}
	for _, m := range msgs {
		if strings.TrimSpace(m.Text) == "" {
			t.Errorf("message %s has no visible text after scrubbing: %+v", m.ID, m)
		}
	}
}

func TestBuildPayloadEmptyItemIsAnError(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	ctx := context.Background()

	if _, _, err := BuildPayload(ctx, db.New(sqlDB),
		security.NewPatternScrubber(), "a", "missing-item"); err == nil {
		t.Fatal("build payload for an empty item succeeded, want an error")
	}

	insertUserRow(t, sqlDB, "u1", "a", "input-only", "just input", 1000)
	if _, _, err := BuildPayload(ctx, db.New(sqlDB),
		security.NewPatternScrubber(), "a", "input-only"); !errors.Is(err, ErrNothingToLearn) {
		t.Fatalf("input-only payload error = %v, want ErrNothingToLearn", err)
	}
}

// The document is the logical conversation: automatic compactions
// append compact successors, so the item's physical thread walks back
// to the newest new-kind root. A /new thread is a different document.
func TestBuildPayloadDocumentIsTheConversationRoot(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	ctx := context.Background()
	root := testdb.ThreadID("a")

	for i, id := range []string{"a-compact-1", "a-compact-2"} {
		prev := root
		if i == 1 {
			prev = "a-compact-1"
		}
		if _, err := sqlDB.Exec(
			`INSERT INTO threads (id, agent_id, previous_thread_id, kind, created_at)
			 VALUES (?, 'a', ?, 'compact', ?)`, id, prev, 2000+i); err != nil {
			t.Fatalf("seed thread %s: %v", id, err)
		}
	}
	insertUserRow(t, sqlDB, "u1", "a", "item-1", "hello", 1000)
	insertAssistantRow(t, sqlDB, "a1", "a", "item-1", "answer", 1100)
	if _, err := sqlDB.Exec(
		`UPDATE thread_messages SET thread_id = 'a-compact-2' WHERE run_id = 'item-1'`); err != nil {
		t.Fatalf("move item rows: %v", err)
	}

	payload, documentID, err := BuildPayload(ctx, db.New(sqlDB),
		security.NewPatternScrubber(), "a", "item-1")
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	if documentID != root {
		t.Fatalf("document id = %q, want the conversation root %q", documentID, root)
	}
	var msgs []TurnMessage
	if err := json.Unmarshal([]byte(payload), &msgs); err != nil || len(msgs) != 2 ||
		msgs[0].ID != "u1" || msgs[1].ID != "a1" {
		t.Fatalf("payload = %s, want both source rows after compaction", payload)
	}

	// A plain /new thread starts its own document.
	if _, err := sqlDB.Exec(
		`INSERT INTO threads (id, agent_id, kind, created_at) VALUES ('a-new-2', 'a', 'new', 5000)`); err != nil {
		t.Fatalf("seed new thread: %v", err)
	}
	insertUserRow(t, sqlDB, "u2", "a", "item-2", "later", 6000)
	insertAssistantRow(t, sqlDB, "a2", "a", "item-2", "later answer", 6100)
	if _, err := sqlDB.Exec(
		`UPDATE thread_messages SET thread_id = 'a-new-2' WHERE run_id = 'item-2'`); err != nil {
		t.Fatalf("move second item rows: %v", err)
	}
	_, documentID, err = BuildPayload(ctx, db.New(sqlDB),
		security.NewPatternScrubber(), "a", "item-2")
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	if documentID != "a-new-2" {
		t.Fatalf("document id = %q, want the new thread", documentID)
	}

	// A mid-run compaction can place one run's rows across the predecessor
	// and its compact successor; the document stays the original root.
	insertUserRow(t, sqlDB, "u3", "a", "item-3", "first", 7000)
	insertAssistantRow(t, sqlDB, "a3", "a", "item-3", "second", 7100)
	if _, err := sqlDB.Exec(
		`UPDATE thread_messages SET thread_id = 'a-compact-2' WHERE id = 'a3'`); err != nil {
		t.Fatalf("split item rows across compaction: %v", err)
	}
	if _, documentID, err = BuildPayload(ctx, db.New(sqlDB),
		security.NewPatternScrubber(), "a", "item-3"); err != nil {
		t.Fatalf("build payload: %v", err)
	}
	if documentID != root {
		t.Fatalf("split document id = %q, want the conversation root %q", documentID, root)
	}
}
