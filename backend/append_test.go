package backend_test

// The journal's row writer: message drafts land in the item's execution
// thread with minted ids and strictly rising timestamps — within one
// batch and across the commits a run makes — and the display rows the
// events carry match the page projection, structured tool items included.

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/threadpage"
)

// startedItem admits and starts one prompt, returning the committed user
// row's id — the state every mid-run write requires.
func startedItem(t *testing.T, svc *backend.RunService, agentID, itemID, content string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := svc.AcceptItem(ctx, agentID, itemID, content, "prompt", nil); err != nil {
		t.Fatalf("accept %s: %v", itemID, err)
	}
	start, _, err := svc.StartItem(ctx, agentID, itemID, nil, nil)
	if err != nil {
		t.Fatalf("start %s: %v", itemID, err)
	}
	return start.UserMessageID
}

func TestItemRowsLandInExecutionThread(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "a1", Name: "Thread", Icon: "globe"})
	ctx := context.Background()

	userMsgID := startedItem(t, svc, "a1", "item-1", "hello")
	batch, err := svc.AppendItemMessages(ctx, "a1", "item-1", []backend.ThreadMessageDraft{
		{RunID: "item-1", Message: payloadMessage(t, "hi there")},
	})
	if err != nil {
		t.Fatalf("AppendItemMessages: %v", err)
	}
	// The event's rows carry the same display shape a page read serves.
	if len(batch.Events) != 1 || len(batch.Events[0].Rows) != 1 ||
		batch.Events[0].Rows[0].Role != apitypes.ThreadRoleAssistant ||
		batch.Events[0].Rows[0].Content != "hi there" {
		t.Fatalf("event rows = %+v, want one assistant display row", batch.Events)
	}

	rows := readThread(t, sqlDB, "a1")
	if len(rows) != 2 {
		t.Fatalf("thread rows = %d, want 2", len(rows))
	}
	// Oldest first: the prompt precedes the answer.
	prompt, answer := rows[0], rows[1]
	if prompt.ID != userMsgID || prompt.Role != "user" {
		t.Errorf("older row = %s/%s, want the committed prompt", prompt.ID, prompt.Role)
	}
	if answer.Role != "assistant" {
		t.Errorf("newest row = %s, want assistant", answer.Role)
	}
	if decoded := decodePayloadText(t, answer.Payload); decoded != "hi there" {
		t.Errorf("answer payload text = %q, want %q", decoded, "hi there")
	}
	if rows[1].ID == "" || rows[1].ID == prompt.ID {
		t.Errorf("minted ids = %q/%q, want distinct non-empty", prompt.ID, rows[1].ID)
	}
	// Stamps rise with row order, within one batch and across commits.
	batchStart := stampOf(t, sqlDB, prompt.ID)
	if stampOf(t, sqlDB, answer.ID) <= batchStart {
		t.Errorf("answer created_at %d <= prompt created_at %d, want strictly after",
			stampOf(t, sqlDB, answer.ID), batchStart)
	}
}

// decodePayloadText decodes a stored payload and renders its visible
// text — the read side of a row's message.
func decodePayloadText(t *testing.T, payload string) string {
	t.Helper()
	var msg schema.AgenticMessage
	if err := json.Unmarshal([]byte(payload), &msg); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	switch msg.Role {
	case schema.AgenticRoleTypeAssistant:
		return assistantTextOf(&msg)
	case schema.AgenticRoleTypeUser:
		return userTextOf(&msg)
	}
	return ""
}

// stampOf reads one row's minted timestamp.
func stampOf(t *testing.T, sqlDB *sql.DB, id string) int64 {
	t.Helper()
	var created int64
	if err := sqlDB.QueryRow(
		`SELECT created_at FROM thread_messages WHERE id = ?`, id).Scan(&created); err != nil {
		t.Fatalf("read row %s: %v", id, err)
	}
	return created
}

// A tool outcome commits as its whole user message — the block carrying
// the result, the invocation's call id pairing it to its assistant row
// — and the committed event's display row is the call-anchored tool
// item with the paired call's arguments and result.
func TestToolOutcomeRowRoundTrip(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "a2", Name: "Thread", Icon: "globe"})
	ctx := context.Background()

	startedItem(t, svc, "a2", "item-2", "search for ava")
	callBatch, err := svc.AppendItemMessages(ctx, "a2", "item-2", []backend.ThreadMessageDraft{
		groupDraft(t, "item-2", "", callSpec{ID: "call-1", Name: "web_search", Args: `{"query":"ava superagent"}`}),
	})
	if err != nil {
		t.Fatalf("append call group: %v", err)
	}
	if len(callBatch.Events) != 1 || len(callBatch.Events[0].Rows) != 1 {
		t.Fatalf("call events = %+v, want one tool item row", callBatch.Events)
	}
	callItem := callBatch.Events[0].Rows[0]
	if callItem.Role != apitypes.ThreadRoleTool || callItem.Tool == nil ||
		callItem.Tool.CallID != "call-1" || callItem.Tool.Name != "web_search" ||
		callItem.Tool.Result != "" || string(callItem.Tool.Args) != `{"query":"ava superagent"}` {
		t.Fatalf("call item = %+v, want the call-anchored tool item with empty result", callItem)
	}
	if _, err := svc.RecordToolStarted(ctx, "a2", "item-2", "inv-1", "call-1", "web_search",
		`{"query":"ava superagent"}`); err != nil {
		t.Fatalf("record tool start: %v", err)
	}
	finishBatch, err := svc.RecordToolFinished(ctx, "a2", "item-2", "inv-1", `{"hits":2}`, nil)
	if err != nil {
		t.Fatalf("record tool finish: %v", err)
	}
	if len(finishBatch.Events) != 1 || len(finishBatch.Events[0].Rows) != 1 {
		t.Fatalf("finish events = %+v, want one row-carrying event", finishBatch.Events)
	}
	row := finishBatch.Events[0].Rows[0]
	if row.Role != apitypes.ThreadRoleTool || row.ID != callItem.ID {
		t.Fatalf("display row = %+v, want the call item %s updated in place", row, callItem.ID)
	}
	if row.Tool == nil || row.Tool.Name != "web_search" || row.Tool.CallID != "call-1" ||
		row.Tool.Result != `{"hits":2}` || row.Tool.Error != nil {
		t.Fatalf("tool item = %+v, want the recorded invocation result", row.Tool)
	}
	if string(row.Tool.Args) != `{"query":"ava superagent"}` {
		t.Fatalf("tool args = %s, want the paired call's arguments", row.Tool.Args)
	}
	if _, err := svc.FinishItem(ctx, "a2", "item-2", apitypes.ItemCompleted, "",
		[]backend.ThreadMessageDraft{{RunID: "item-2", Message: payloadMessage(t, "found 2 hits")}}); err != nil {
		t.Fatalf("finish: %v", err)
	}

	// Oldest first: user, call group, outcome, answer — the outcome is
	// a user-role row whose message carries the result block.
	rows := readThread(t, sqlDB, "a2")
	want := []string{"user", "assistant", "user", "assistant"}
	if len(rows) != len(want) {
		t.Fatalf("thread rows = %d, want %d", len(rows), len(want))
	}
	for i, role := range want {
		if rows[i].Role != role {
			t.Errorf("rows[%d].Role = %s, want %s", i, rows[i].Role, role)
		}
	}
	thread, err := svc.GetAgentThread(ctx, "a2", activeThreadOf(t, sqlDB, "a2"))
	if err != nil {
		t.Fatalf("GetAgentThread: %v", err)
	}
	if got := resultText(toolOutcome(t, thread.Messages, "call-1")); got != `{"hits":2}` {
		t.Errorf("projected outcome = %q, want the paired result", got)
	}
	if got := assistantTextOf(thread.Messages[3]); got != "found 2 hits" {
		t.Errorf("terminal text = %q, want the answer", got)
	}
}

func TestRowTimestampsRiseAcrossCommits(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "a1", Name: "Thread", Icon: "globe"})
	ctx := context.Background()

	// A run can complete within one millisecond; the writer owns
	// ordering, not luck.
	userMsgID := startedItem(t, svc, "a1", "item-1", "first")
	if _, err := svc.FinishItem(ctx, "a1", "item-1", apitypes.ItemCompleted, "",
		[]backend.ThreadMessageDraft{{RunID: "item-1", Message: payloadMessage(t, "answer")}}); err != nil {
		t.Fatalf("finish: %v", err)
	}

	rows := readThread(t, sqlDB, "a1")
	if len(rows) != 2 {
		t.Fatalf("thread rows = %d, want 2", len(rows))
	}
	if stampOf(t, sqlDB, rows[1].ID) <= stampOf(t, sqlDB, userMsgID) {
		t.Errorf("second commit created_at %d <= first commit %d, want strictly after",
			stampOf(t, sqlDB, rows[1].ID), stampOf(t, sqlDB, userMsgID))
	}
}

// Admission is the gate: an unknown agent has no item to accept, so no
// row or event can ever name one.
func TestAcceptItemRejectsUnknownAgent(t *testing.T) {
	_, _, svc := resolverDB(t, nil)
	_, err := svc.AcceptItem(context.Background(), "ghost", "item-1", "hello", "prompt", nil)
	if err == nil {
		t.Fatal("accept for an unknown agent succeeded, want a foreign key rejection")
	}
}

// Terminal rows name themselves: a failure's stored row id is the one the
// event carries, so live and reloaded state converge.
func TestFinishItemUsesSuppliedID(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "a3", Name: "Thread", Icon: "globe"})
	ctx := context.Background()

	startedItem(t, svc, "a3", "item-3", "hello")
	batch, err := svc.FinishItem(ctx, "a3", "item-3", apitypes.ItemFailed, "",
		[]backend.ThreadMessageDraft{{
			ID: "err-row-1", RunID: "item-3", ErrorText: "no default model set",
		}})
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if rows := batch.Events[0].Rows; len(rows) != 1 || rows[0].ID != "err-row-1" ||
		rows[0].Role != apitypes.ThreadRoleError || rows[0].Content != "no default model set" {
		t.Fatalf("event rows = %+v, want the supplied id's error row", rows)
	}

	var id string
	var errText, payload sql.NullString
	if err := sqlDB.QueryRow(
		`SELECT id, error, payload FROM thread_messages WHERE agent_id = 'a3' AND error IS NOT NULL`).
		Scan(&id, &errText, &payload); err != nil {
		t.Fatalf("read error row: %v", err)
	}
	if id != "err-row-1" || !errText.Valid || errText.String != "no default model set" || payload.Valid {
		t.Errorf("row = %s/%q/%+v, want err-row-1/\"no default model set\"/NULL payload", id, errText.String, payload)
	}
}

// One batch is one transaction: a failing row leaves no earlier row
// visible, and the next read returns only what committed.
func TestItemMessageBatchIsAtomic(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "atomic", Name: "Thread", Icon: "globe"})
	ctx := context.Background()
	startedItem(t, svc, "atomic", "item-1", "prompt")

	// A pre-existing id makes the batch's second row fail.
	if _, err := sqlDB.Exec(
		`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, error)
		 VALUES ('taken', 'atomic', ?, '', 1, 'existing')`, testdb.ThreadID("atomic")); err != nil {
		t.Fatalf("seed row: %v", err)
	}

	_, err := svc.AppendItemMessages(ctx, "atomic", "item-1",
		[]backend.ThreadMessageDraft{
			{RunID: "item-1", Message: payloadMessage(t, "first")},
			{ID: "taken", RunID: "item-1", Message: payloadMessage(t, "boom")},
			{RunID: "item-1", Message: payloadMessage(t, "third")},
		})
	if err == nil {
		t.Fatal("batch with a duplicate id succeeded, want a failure")
	}

	rows := readThread(t, sqlDB, "atomic")
	// The committed prompt plus the pre-existing duplicate row, nothing
	// from the failed batch.
	if len(rows) != 2 {
		t.Fatalf("rows after failed batch = %d, want 2", len(rows))
	}
	for _, row := range rows {
		if row.Role == "error" {
			continue // the seeded duplicate: a plain-text error row
		}
		if decoded := decodePayloadText(t, row.Payload); decoded == "first" || decoded == "boom" || decoded == "third" {
			t.Fatalf("failed batch left a row: %+v", row)
		}
	}
}

func TestWatermarkSeededFromStore(t *testing.T) {
	sqlDB, _, _ := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "future", Name: "Thread", Icon: "globe"})

	// A row minted an hour ahead — a restart into a corrected clock
	// must never write behind it.
	ahead := time.Now().Add(time.Hour).UnixMilli()
	if _, err := sqlDB.Exec(
		`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, payload)
		 VALUES ('ahead', 'future', ?, 't0', ?, ?)`,
		testdb.ThreadID("future"), ahead, string(mustPayload(t, schema.UserAgenticMessage("from the future")))); err != nil {
		t.Fatalf("seed future row: %v", err)
	}

	// A fresh service over the same store — the boot-time seed.
	_, _, svc, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	startedItem(t, svc, "future", "item-1", "after all")

	rows := readThread(t, sqlDB, "future")
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if rows[0].ID != "ahead" || stampOf(t, sqlDB, rows[1].ID) <= ahead {
		t.Fatalf("order = %+v, want the future row first and the write strictly after", rows)
	}
}

// A call id declared again later in the same run belongs to its later
// declaration: each tool outcome keeps the arguments of the declaration
// before it — on the live event and after reload from the page read.
func TestToolOutcomeArgsPairWithThePrecedingDeclaration(t *testing.T) {
	sqlDB, _, svc := resolverDB(t, nil)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "a3", Name: "Thread", Icon: "globe"})
	ctx := context.Background()
	startedItem(t, svc, "a3", "item-3", "go")

	record := func(args, result, inv string) apitypes.ThreadMessage {
		t.Helper()
		if _, err := svc.AppendItemMessages(ctx, "a3", "item-3", []backend.ThreadMessageDraft{
			groupDraft(t, "item-3", "", callSpec{ID: "call-1", Name: "web_search", Args: args}),
		}); err != nil {
			t.Fatalf("append call group: %v", err)
		}
		if _, err := svc.RecordToolStarted(ctx, "a3", "item-3", inv, "call-1", "web_search", args); err != nil {
			t.Fatalf("record tool start: %v", err)
		}
		batch, err := svc.RecordToolFinished(ctx, "a3", "item-3", inv, result, nil)
		if err != nil {
			t.Fatalf("record tool finish: %v", err)
		}
		return batch.Events[0].Rows[0]
	}
	liveFirst := record(`{"q":"first"}`, "r1", "inv-1")
	liveSecond := record(`{"q":"second"}`, "r2", "inv-2")

	if liveFirst.Tool == nil || string(liveFirst.Tool.Args) != `{"q":"first"}` || liveFirst.Tool.Result != "r1" {
		t.Fatalf("first live outcome = %+v, want the first declaration's args and r1", liveFirst)
	}
	if liveSecond.Tool == nil || string(liveSecond.Tool.Args) != `{"q":"second"}` || liveSecond.Tool.Result != "r2" {
		t.Fatalf("second live outcome = %+v, want its own declaration's args and r2", liveSecond)
	}
	if liveFirst.ID == liveSecond.ID {
		t.Fatalf("live tool ids = %q, want distinct call-anchored ids", liveFirst.ID)
	}

	page, err := threadpage.Read(ctx, db.New(sqlDB), "a3", "", 20)
	if err != nil {
		t.Fatalf("read page: %v", err)
	}
	var tools []apitypes.ThreadMessage
	for _, item := range page.Items {
		if item.Role == apitypes.ThreadRoleTool {
			tools = append(tools, item)
		}
	}
	if len(tools) != 2 {
		t.Fatalf("page tool rows = %d, want 2", len(tools))
	}
	if tools[0].ID != liveFirst.ID || tools[1].ID != liveSecond.ID {
		t.Fatalf("page tool ids = %s, %s, want live ids %s, %s",
			tools[0].ID, tools[1].ID, liveFirst.ID, liveSecond.ID)
	}
	if tools[0].Tool == nil || string(tools[0].Tool.Args) != `{"q":"first"}` || tools[0].Tool.Result != "r1" {
		t.Fatalf("reloaded first outcome = %+v, want the first declaration's args and r1", tools[0])
	}
	if tools[1].Tool == nil || string(tools[1].Tool.Args) != `{"q":"second"}` || tools[1].Tool.Result != "r2" {
		t.Fatalf("reloaded second outcome = %+v, want its own declaration's args and r2", tools[1])
	}
}
