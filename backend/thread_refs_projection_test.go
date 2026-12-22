package backend_test

// The reference-aware projection: a mid-loop rotation's successor reads
// back summary, then its referenced rows in retained order, then its own
// new rows — in both the model context and the display page — while the
// source thread stops showing the rows a successor carries. Anchors may
// name referenced rows, keyset paging walks the union, and the placement
// survives a restart.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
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

// rotateViaRefs simulates a mid-loop rotation's committed shape with raw
// SQL: a compact successor linked to the active thread, a seeded summary
// row, ordered references to the named source rows, and the pointer
// swap. Returns the source thread and the successor.
func rotateViaRefs(t *testing.T, sqlDB *sql.DB, agent, summary string, refs []string) (source, successor string) {
	t.Helper()
	if err := sqlDB.QueryRow(`SELECT active_thread_id FROM agents WHERE id = ?`, agent).Scan(&source); err != nil {
		t.Fatalf("read active thread: %v", err)
	}
	successor = agent + "-succ"
	base := time.Now().Add(time.Hour).UnixMilli()
	tx, err := sqlDB.Begin()
	if err != nil {
		t.Fatalf("begin rotation: %v", err)
	}
	stmts := []struct {
		q    string
		args []any
	}{
		{`INSERT INTO threads (id, agent_id, previous_thread_id, kind, created_at)
		 VALUES (?, ?, ?, 'compact', ?)`, []any{successor, agent, source, base}},
		{`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, payload, is_summary)
		 VALUES (?, ?, ?, '', ?, ?, 1)`, []any{successor + "-summary", agent, successor, base + 1, string(mustPayload(t, summaryMessage(summary)))}},
		{`UPDATE agents SET active_thread_id = ? WHERE id = ?`, []any{successor, agent}},
	}
	for i, s := range stmts {
		if _, err := tx.Exec(s.q, s.args...); err != nil {
			_ = tx.Rollback()
			t.Fatalf("rotation stmt %d: %v", i, err)
		}
	}
	for i, id := range refs {
		if _, err := tx.Exec(
			`INSERT INTO thread_context_refs (agent_id, thread_id, position, message_id)
			 VALUES (?, ?, ?, ?)`, agent, successor, i, id); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert ref %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit rotation: %v", err)
	}
	return source, successor
}

// seedSuccessorRow writes one more physical row into a thread — the
// continuation prompt the active run writes after the rotation.
func seedSuccessorRow(t *testing.T, sqlDB *sql.DB, agent, threadID, id, content string) {
	t.Helper()
	msg := schema.UserAgenticMessage(content)
	if _, err := sqlDB.Exec(
		`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, payload)
		 VALUES (?, ?, ?, 't2', ?, ?)`,
		id, agent, threadID, time.Now().Add(2*time.Hour).UnixMilli(), string(mustPayload(t, msg))); err != nil {
		t.Fatalf("seed successor row: %v", err)
	}
}

// summaryMessage builds a compaction successor's seeded summary: the
// user-role text plus the summary marker.
func summaryMessage(text string) *schema.AgenticMessage {
	msg := &schema.AgenticMessage{
		Role:          schema.AgenticRoleTypeUser,
		ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.UserInputText{Text: text})},
	}
	msg.Extra = map[string]any{backend.ExtraIsSummary: true}
	return msg
}

func refsProjectionRows(t *testing.T, sqlDB *sql.DB, agent string) []string {
	t.Helper()
	rows, err := sqlDB.Query(
		`SELECT id FROM thread_messages WHERE agent_id = ? ORDER BY created_at ASC, id ASC`, agent)
	if err != nil {
		t.Fatalf("list rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan row: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("walk rows: %v", err)
	}
	return ids
}

// The successor's model context composes summary, referenced rows in
// retained native order, and its own new rows — never by source
// timestamps — with the summary marked IsSummary.
func TestRefProjectionComposesSummaryRefsNewRows(t *testing.T) {
	runs, sqlDB := journalService(t)
	seedRows(t, sqlDB, "research", []backend.ThreadMessageDraft{
		userDraft("search", "t1"),
		groupDraft(t, "t1", "looking",
			callSpec{ID: "call-a", Name: "web_search", Args: `{"q":"a"}`},
			callSpec{ID: "call-b", Name: "web_search", Args: `{"q":"b"}`}),
		toolDraft(t, "t1", "call-b", "web_search", `{"q":"b"}`, "b hits", nil),
		toolDraft(t, "t1", "call-a", "web_search", `{"q":"a"}`, "a hits", nil),
		groupDraft(t, "t1", "done"),
	})
	ids := refsProjectionRows(t, sqlDB, "research")
	_, successor := rotateViaRefs(t, sqlDB, "research", "the summary", ids)
	seedSuccessorRow(t, sqlDB, "research", successor, "research-new", "continue")

	thread, err := runs.GetAgentThread(context.Background(), "research", successor)
	if err != nil {
		t.Fatalf("GetAgentThread: %v", err)
	}
	msgs := thread.Messages
	if len(msgs) != 7 {
		t.Fatalf("projection = %d msgs, want 7: %+v", len(msgs), msgs)
	}
	if msgs[0].Role != schema.AgenticRoleTypeUser || userTextOf(msgs[0]) != "the summary" {
		t.Fatalf("msgs[0] = %+v, want the seeded summary", msgs[0])
	}
	if userTextOf(msgs[1]) != "search" || msgs[1].Role != schema.AgenticRoleTypeUser {
		t.Fatalf("msgs[1] = %+v, want the referenced prompt", msgs[1])
	}
	if assistantTextOf(msgs[2]) != "looking" || len(payloadCalls(t, msgs[2])) != 2 {
		t.Fatalf("msgs[2] = %+v, want the referenced call group", msgs[2])
	}
	// Outcomes replay in stored order, and the summary message leads.
	if resultText(toolOutcome(t, msgs, "call-a")) != "a hits" ||
		resultText(toolOutcome(t, msgs, "call-b")) != "b hits" {
		t.Fatalf("outcomes lost: %+v", msgs)
	}
	if assistantTextOf(msgs[5]) != "done" {
		t.Fatalf("msgs[5] = %+v, want the referenced answer", msgs[5])
	}
	if userTextOf(msgs[6]) != "continue" || summarySeedOf(msgs[6]) {
		t.Fatalf("msgs[6] = %+v, want the successor's own new row", msgs[6])
	}
}

// The result lookup is run-scoped, never thread- or reference-scoped: a
// successor page can join its assistant call item to an outcome row that
// physically stayed in the source thread and was not retained.
func TestRefProjectionJoinsResultAcrossRotation(t *testing.T) {
	_, sqlDB := journalService(t)
	seedRows(t, sqlDB, "research", []backend.ThreadMessageDraft{
		userDraft("search", "t1"),
		groupDraft(t, "t1", "", callDecl("c1", "fetch")),
		toolDraft(t, "t1", "c1", "fetch", `{}`, "hits", nil),
	})
	ids := refsProjectionRows(t, sqlDB, "research")
	if len(ids) != 3 {
		t.Fatalf("seeded ids = %v, want prompt, call, outcome", ids)
	}
	// Retain only the prompt and the call row; the outcome stays in the
	// source thread, unreferenced.
	_, successor := rotateViaRefs(t, sqlDB, "research", "the summary", ids[:2])
	page, err := threadpage.Read(context.Background(), db.New(sqlDB), "research", successor+":", 20)
	if err != nil {
		t.Fatalf("read successor page: %v", err)
	}
	var tool *apitypes.ThreadMessage
	for i := range page.Items {
		if page.Items[i].Role == apitypes.ThreadRoleTool {
			tool = &page.Items[i]
		}
	}
	if tool == nil {
		t.Fatalf("successor page = %+v, want a tool item for the referenced call", page.Items)
	}
	if tool.ID != ids[1]+":c1" || tool.Tool == nil || tool.Tool.Result != "hits" {
		t.Fatalf("tool item = %+v, want result hits from the source thread", tool)
	}
	if len(page.Items) == 0 || page.Items[0].Role != apitypes.ThreadRoleDivider {
		t.Fatalf("successor page head = %+v, want the divider", page.Items)
	}
}

// A carried source row has one display location: the successor's page
// shows it after the divider and summary; the source thread's page
// suppresses it. A call-only referenced group row produces its tool
// item at the call position, with the result joined from the outcome.
func TestRefProjectionSuppressesCarriedRowsInSource(t *testing.T) {
	runs, sqlDB := journalService(t)
	seedRows(t, sqlDB, "research", []backend.ThreadMessageDraft{
		userDraft("search", "t1"),
		groupDraft(t, "t1", "", callDecl("c1", "fetch")),
		toolDraft(t, "t1", "c1", "fetch", `{}`, "hits", nil),
	})
	ids := refsProjectionRows(t, sqlDB, "research")
	source, successor := rotateViaRefs(t, sqlDB, "research", "the summary", ids)
	q := db.New(sqlDB)

	snap, err := runs.SyncSnapshot(context.Background(), "research", 20)
	if err != nil {
		t.Fatalf("SyncSnapshot: %v", err)
	}
	if len(snap.Page.Items) != 4 {
		t.Fatalf("successor page = %+v, want divider, summary, prompt, tool", snap.Page.Items)
	}
	if snap.Page.Items[0].Role != apitypes.ThreadRoleDivider || snap.Page.Items[0].Content != "Compacted" {
		t.Fatalf("page[0] = %+v, want the Compacted divider", snap.Page.Items[0])
	}
	if snap.Page.Items[1].Role != apitypes.ThreadRoleAssistant || snap.Page.Items[1].Content != "the summary" {
		t.Fatalf("page[1] = %+v, want the seeded summary", snap.Page.Items[1])
	}
	if snap.Page.Items[2].Role != apitypes.ThreadRoleUser || snap.Page.Items[2].Content != "search" {
		t.Fatalf("page[2] = %+v, want the referenced prompt", snap.Page.Items[2])
	}
	tool := snap.Page.Items[3]
	if tool.Role != apitypes.ThreadRoleTool || tool.ID != ids[1]+":c1" || tool.Tool == nil ||
		tool.Tool.Name != "fetch" || tool.Tool.Result != "hits" {
		t.Fatalf("page[3] = %+v, want the call-anchored tool item with result hits", tool)
	}
	if snap.Page.ThreadID != successor {
		t.Fatalf("page thread = %s, want successor %s", snap.Page.ThreadID, successor)
	}

	// The source thread no longer displays any carried row: the
	// referenced prompt and call group moved, and result rows are never
	// page rows.
	srcPage, err := threadpage.Read(context.Background(), q, "research", source+":", 20)
	if err != nil {
		t.Fatalf("read source page: %v", err)
	}
	if len(srcPage.Items) != 0 {
		t.Fatalf("source page = %+v, want every carried row suppressed", srcPage.Items)
	}
}

// An anchor may name a referenced row; the keyset walk covers the whole
// union — divider, summary, references, new rows — and crosses into the
// predecessor when the successor is exhausted.
func TestRefProjectionAnchorAndKeysetWalk(t *testing.T) {
	_, sqlDB := journalService(t)
	seedRows(t, sqlDB, "research", []backend.ThreadMessageDraft{
		userDraft("search", "t1"),
		groupDraft(t, "t1", "looking", callDecl("c1", "fetch")),
		toolDraft(t, "t1", "c1", "fetch", `{}`, "hits", nil),
		groupDraft(t, "t1", "done"),
	})
	ids := refsProjectionRows(t, sqlDB, "research")
	_, successor := rotateViaRefs(t, sqlDB, "research", "the summary", ids)
	seedSuccessorRow(t, sqlDB, "research", successor, "research-new", "continue")
	q := db.New(sqlDB)
	ctx := context.Background()

	// The outcome row is referenced, not stored — its anchor still
	// places; rows strictly older include the referenced assistant row
	// whose tool item resolves the outcome's result.
	anchored, err := threadpage.Read(ctx, q, "research", successor+":"+ids[2], 20)
	if err != nil {
		t.Fatalf("anchored read: %v", err)
	}
	var anchoredLabels []string
	for _, it := range anchored.Items {
		if it.Role == apitypes.ThreadRoleTool {
			if it.Tool == nil || it.Tool.Name != "fetch" || it.Tool.Result != "hits" {
				t.Fatalf("anchored tool item = %+v, want fetch with result hits", it)
			}
			anchoredLabels = append(anchoredLabels, "tool/"+it.Tool.Name+"/"+it.Tool.Result)
			continue
		}
		anchoredLabels = append(anchoredLabels, string(it.Role)+"/"+it.Content)
	}
	wantAnchored := []string{
		"divider/Compacted", "assistant/the summary", "user/search",
		"assistant/looking", "tool/fetch/hits",
	}
	if fmt.Sprint(anchoredLabels) != fmt.Sprint(wantAnchored) {
		t.Fatalf("anchored page = %v, want %v", anchoredLabels, wantAnchored)
	}

	// A limit-2 walk covers the whole union and ends at the boundary.
	var walk []string
	cursor := ""
	pages := 0
	for {
		page, err := threadpage.Read(ctx, q, "research", cursor, 2)
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		for _, it := range page.Items {
			if it.Role == apitypes.ThreadRoleTool {
				if it.Tool == nil || it.Tool.Name != "fetch" || it.Tool.Result != "hits" {
					t.Fatalf("page %d tool item = %+v, want fetch with result hits", pages, it)
				}
				walk = append(walk, "tool/"+it.Tool.Name+"/"+it.Tool.Result)
				continue
			}
			walk = append(walk, string(it.Role)+"/"+firstWord(it.Content))
		}
		pages++
		if page.NextCursor == nil || pages > 8 {
			break
		}
		cursor = *page.NextCursor
	}
	want := []string{
		"assistant/done", "user/continue",
		"assistant/looking", "tool/fetch/hits",
		"divider/Compacted", "assistant/the summary", "user/search",
	}
	if fmt.Sprint(walk) != fmt.Sprint(want) {
		t.Fatalf("keyset walk = %v, want %v", walk, want)
	}
}

func firstWord(s string) string {
	if i := strings.IndexAny(s, "{"); i >= 0 {
		return s[:i]
	}
	return s
}

// A repeated rotation references the physical source rows again — the
// middle thread's reference to a row the latest successor also carries
// is suppressed there, so each source id keeps one display location.
func TestRefProjectionSuppressesIntermediateCarriage(t *testing.T) {
	runs, sqlDB := journalService(t)
	seedRows(t, sqlDB, "research", []backend.ThreadMessageDraft{
		userDraft("first prompt", "t1"),
	})
	ids := refsProjectionRows(t, sqlDB, "research")
	_, first := rotateViaRefs(t, sqlDB, "research", "first summary", ids)
	seedSuccessorRow(t, sqlDB, "research", first, "research-mid", "second prompt")

	// Second rotation from the middle thread: re-references the
	// original prompt row (physical, never the middle thread's
	// reference) plus the middle thread's own row.
	second := "research-succ2"
	base := time.Now().Add(3 * time.Hour).UnixMilli()
	tx, err := sqlDB.Begin()
	if err != nil {
		t.Fatalf("begin second rotation: %v", err)
	}
	for _, s := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO threads (id, agent_id, previous_thread_id, kind, created_at)
		 VALUES (?, 'research', ?, 'compact', ?)`, []any{second, first, base}},
		{`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, payload, is_summary)
		 VALUES (?, 'research', ?, '', ?, ?, 1)`, []any{second + "-summary", second, base + 1, string(mustPayload(t, summaryMessage("second summary")))}},
		{`INSERT INTO thread_context_refs (agent_id, thread_id, position, message_id)
		 VALUES ('research', ?, 0, ?)`, []any{second, ids[0]}},
		{`INSERT INTO thread_context_refs (agent_id, thread_id, position, message_id)
		 VALUES ('research', ?, 1, 'research-mid')`, []any{second}},
		{`UPDATE agents SET active_thread_id = ? WHERE id = 'research'`, []any{second}},
	} {
		if _, err := tx.Exec(s.q, s.args...); err != nil {
			_ = tx.Rollback()
			t.Fatalf("second rotation stmt: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit second rotation: %v", err)
	}

	q := db.New(sqlDB)
	// The latest successor shows both referenced rows once.
	snap, err := runs.SyncSnapshot(context.Background(), "research", 20)
	if err != nil {
		t.Fatalf("SyncSnapshot: %v", err)
	}
	var latest []string
	for _, it := range snap.Page.Items {
		latest = append(latest, it.Content)
	}
	if fmt.Sprint(latest) != "[Compacted second summary first prompt second prompt]" {
		t.Fatalf("latest successor page = %v", latest)
	}

	// The middle thread keeps only what the latest successor did not
	// carry: its summary, not its reference to the original prompt.
	mid, err := threadpage.Read(context.Background(), q, "research", first+":", 20)
	if err != nil {
		t.Fatalf("read middle page: %v", err)
	}
	var midContents []string
	for _, it := range mid.Items {
		midContents = append(midContents, it.Content)
	}
	if fmt.Sprint(midContents) != "[Compacted first summary]" {
		t.Fatalf("middle page = %v, want its summary only — the carried reference suppresses", midContents)
	}
}

// The placement the running process computed is the placement a fresh
// process reads back from storage: no gateway state involved.
func TestRefProjectionRestartReplaysSamePlacement(t *testing.T) {
	sqlDB := testdb.Open(t, false)
	_, _, runs, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
		SoulPersonality: "p", SoulIdentity: "i",
		OperatingInstructions: "o", ToolsContext: "t",
	})
	seedRows(t, sqlDB, "research", []backend.ThreadMessageDraft{
		userDraft("search", "t1"),
		groupDraft(t, "t1", "looking", callDecl("c1", "fetch")),
		toolDraft(t, "t1", "c1", "fetch", `{}`, "hits", nil),
	})
	ids := refsProjectionRows(t, sqlDB, "research")
	_, successor := rotateViaRefs(t, sqlDB, "research", "the summary", ids)
	seedSuccessorRow(t, sqlDB, "research", successor, "research-new", "continue")

	warm, err := runs.GetAgentThread(context.Background(), "research", successor)
	if err != nil {
		t.Fatalf("warm GetAgentThread: %v", err)
	}

	_, _, cold, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("reopen backend: %v", err)
	}
	coldThread, err := cold.GetAgentThread(context.Background(), "research", successor)
	if err != nil {
		t.Fatalf("cold GetAgentThread: %v", err)
	}
	coldMsgs := coldThread.Messages
	if len(coldMsgs) != len(warm.Messages) {
		t.Fatalf("cold projection = %d msgs, warm = %d", len(coldMsgs), len(warm.Messages))
	}
	for i := range coldMsgs {
		warmRaw, err := json.Marshal(warm.Messages[i])
		if err != nil {
			t.Fatalf("marshal warm %d: %v", i, err)
		}
		coldRaw, err := json.Marshal(coldMsgs[i])
		if err != nil {
			t.Fatalf("marshal cold %d: %v", i, err)
		}
		if !bytes.Equal(warmRaw, coldRaw) {
			t.Fatalf("cold msg %d = %s, warm = %s", i, coldRaw, warmRaw)
		}
	}
	snap, err := cold.SyncSnapshot(context.Background(), "research", 20)
	if err != nil {
		t.Fatalf("cold SyncSnapshot: %v", err)
	}
	if snap.Page.Items[0].Role != "divider" || snap.Page.Items[1].Content != "the summary" {
		t.Fatalf("cold page head = %+v, want divider then summary", snap.Page.Items[:2])
	}
}
