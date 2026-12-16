package threadpage_test

// The page projection's call-anchored tool serving: assistant calls
// become structured tool items at the call position, results arrive in
// one batch lookup, duplicates pair positionally by real row order, and
// multi-item messages never split across a page boundary.

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/threadpage"
)

type callSpec struct{ id, name, args string }

func assistantMsg(text string, calls ...callSpec) *schema.AgenticMessage {
	msg := &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant}
	if text != "" {
		msg.ContentBlocks = append(msg.ContentBlocks, schema.NewContentBlock(&schema.AssistantGenText{Text: text}))
	}
	for _, c := range calls {
		msg.ContentBlocks = append(msg.ContentBlocks, schema.NewContentBlock(&schema.FunctionToolCall{
			CallID: c.id, Name: c.name, Arguments: c.args,
		}))
	}
	return msg
}

func outcomeMsg(callID, result, errText string) *schema.AgenticMessage {
	msg := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeUser,
		ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolResult{
			CallID: callID, Name: "fetch",
			Content: []*schema.FunctionToolResultContentBlock{{
				Type: schema.FunctionToolResultContentBlockTypeText,
				Text: &schema.UserInputText{Text: result},
			}},
		})},
	}
	if errText != "" {
		msg.Extra = map[string]any{threadpage.ExtraToolError: errText}
	}
	return msg
}

type seedRow struct {
	id        string
	runID     string
	createdAt int64
	msg       *schema.AgenticMessage
	marker    string
	isSummary bool
}

func seedPage(t *testing.T, sqlDB *sql.DB, agent string, rows ...seedRow) {
	t.Helper()
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: agent, Name: agent, Icon: "globe",
		SoulPersonality: "p", SoulIdentity: "i",
		OperatingInstructions: "o", ToolsContext: "t",
	})
	threadID := testdb.ThreadID(agent)
	for _, r := range rows {
		var payload, marker sql.NullString
		if r.msg != nil {
			raw, err := json.Marshal(r.msg)
			if err != nil {
				t.Fatalf("marshal %s: %v", r.id, err)
			}
			payload = sql.NullString{String: string(raw), Valid: true}
			if r.marker != "" {
				marker = sql.NullString{String: r.marker, Valid: true}
			} else {
				for _, b := range r.msg.ContentBlocks {
					if b != nil && b.FunctionToolResult != nil {
						marker = sql.NullString{String: b.FunctionToolResult.CallID, Valid: true}
						break
					}
				}
			}
		}
		summary := 0
		if r.isSummary {
			summary = 1
		}
		if _, err := sqlDB.Exec(
			`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, payload, function_tool_result_call_id, is_summary)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			r.id, agent, threadID, r.runID, r.createdAt, payload, marker, summary,
		); err != nil {
			t.Fatalf("seed row %s: %v", r.id, err)
		}
	}
}

func TestReadServesCallAnchoredToolItem(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedPage(t, sqlDB, "research",
		seedRow{id: "u1", runID: "t1", createdAt: 1000, msg: schema.UserAgenticMessage("search")},
		seedRow{id: "a1", runID: "t1", createdAt: 1001, msg: assistantMsg("looking", callSpec{"c1", "fetch", `{"q":"a"}`})},
		seedRow{id: "res1", runID: "t1", createdAt: 1002, msg: outcomeMsg("c1", "42", "")},
	)
	q := db.New(sqlDB)
	page, err := threadpage.Read(context.Background(), q, "research", "", 20)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(page.Items) != 3 {
		t.Fatalf("items = %d (%+v), want prompt, assistant text, tool", len(page.Items), page.Items)
	}
	if page.Items[0].Role != apitypes.ThreadRoleUser || page.Items[0].Content != "search" {
		t.Errorf("items[0] = %+v, want the user prompt", page.Items[0])
	}
	if page.Items[1].Role != apitypes.ThreadRoleAssistant || page.Items[1].Content != "looking" {
		t.Errorf("items[1] = %+v, want the assistant text", page.Items[1])
	}
	tool := page.Items[2]
	if tool.ID != "a1:c1" || tool.Role != apitypes.ThreadRoleTool || tool.Content != "" {
		t.Fatalf("tool item = %+v, want a1:c1 tool with empty content", tool)
	}
	if tool.CreatedAt != threadpage.ISOTime(1001) {
		t.Errorf("tool createdAt = %s, want the assistant row timestamp", tool.CreatedAt)
	}
	if tool.Tool == nil {
		t.Fatal("tool item has nil Tool")
	}
	if tool.Tool.CallID != "c1" || tool.Tool.Name != "fetch" ||
		string(tool.Tool.Args) != `{"q":"a"}` || tool.Tool.Result != "42" || tool.Tool.Error != nil {
		t.Errorf("tool payload = %+v, want the paired call and recorded result", *tool.Tool)
	}
	for _, item := range page.Items {
		if item.ID == "res1" {
			t.Fatalf("result row surfaced as a display item: %+v", item)
		}
	}

	// A result row consumes no page slot: paging around the multi-item
	// assistant row still returns every item exactly once.
	limitPage, err := threadpage.Read(context.Background(), q, "research", "", 1)
	if err != nil {
		t.Fatalf("Read limit 1: %v", err)
	}
	ids := []string{}
	for _, it := range limitPage.Items {
		ids = append(ids, it.ID)
	}
	if limitPage.NextCursor != nil {
		next, err := threadpage.Read(context.Background(), q, "research", *limitPage.NextCursor, 1)
		if err != nil {
			t.Fatalf("Read next page: %v", err)
		}
		for _, it := range next.Items {
			ids = append(ids, it.ID)
		}
	}
	if !strings.Contains(strings.Join(ids, ","), "a1:c1") || len(ids) != 3 {
		t.Fatalf("paged ids = %v, want every item once across pages", ids)
	}
}

func TestReadOrdersParallelCallsAtCallPositionAndCarriesError(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedPage(t, sqlDB, "research",
		seedRow{id: "u1", runID: "t1", createdAt: 2000, msg: schema.UserAgenticMessage("search")},
		seedRow{id: "a1", runID: "t1", createdAt: 2001, msg: assistantMsg("calling",
			callSpec{"c1", "fetch", `{"q":"1"}`},
			callSpec{"c2", "fetch", `{"q":"2"}`},
		)},
		// Completion order reversed relative to declaration order.
		seedRow{id: "res2", runID: "t1", createdAt: 2002, msg: outcomeMsg("c2", "", "backend down")},
		seedRow{id: "res1", runID: "t1", createdAt: 2003, msg: outcomeMsg("c1", "ok", "")},
	)
	page, err := threadpage.Read(context.Background(), db.New(sqlDB), "research", "", 20)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(page.Items) != 4 {
		t.Fatalf("items = %d (%+v), want prompt, assistant text, c1, c2", len(page.Items), page.Items)
	}
	if page.Items[2].ID != "a1:c1" || page.Items[3].ID != "a1:c2" {
		t.Fatalf("tool order = %s, %s, want declared order a1:c1 then a1:c2",
			page.Items[2].ID, page.Items[3].ID)
	}
	c1, c2 := page.Items[2].Tool, page.Items[3].Tool
	if c1 == nil || c2 == nil {
		t.Fatalf("nil tool payload: %+v / %+v", c1, c2)
	}
	if c1.Result != "ok" || c1.Error != nil || string(c1.Args) != `{"q":"1"}` {
		t.Errorf("c1 = %+v, want ok result and no error", *c1)
	}
	if c2.Result != "" || c2.Error == nil || *c2.Error != "backend down" || string(c2.Args) != `{"q":"2"}` {
		t.Errorf("c2 = %+v, want empty result and the recorded error", *c2)
	}
}

func TestReadPairsDuplicateCallIDsPositionallyAndMissingResult(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedPage(t, sqlDB, "research",
		seedRow{id: "u1", runID: "t1", createdAt: 3000, msg: schema.UserAgenticMessage("go")},
		seedRow{id: "a1", runID: "t1", createdAt: 3001, msg: assistantMsg("", callSpec{"call-1", "fetch", `{"q":"first"}`})},
		seedRow{id: "r1", runID: "t1", createdAt: 3002, msg: outcomeMsg("call-1", "r1", "")},
		seedRow{id: "a2", runID: "t1", createdAt: 3003, msg: assistantMsg("", callSpec{"call-1", "fetch", `{"q":"second"}`})},
		seedRow{id: "r2", runID: "t1", createdAt: 3004, msg: outcomeMsg("call-1", "r2", "")},
		seedRow{id: "a3", runID: "t1", createdAt: 3005, msg: assistantMsg("", callSpec{"call-2", "fetch", `{"q":"third"}`})},
	)
	page, err := threadpage.Read(context.Background(), db.New(sqlDB), "research", "", 20)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(page.Items) != 4 {
		t.Fatalf("items = %d (%+v), want prompt plus three tool items", len(page.Items), page.Items)
	}
	tools := map[string]*apitypes.ThreadTool{}
	for _, it := range page.Items {
		if it.Role == apitypes.ThreadRoleTool {
			tools[it.ID] = it.Tool
		}
	}
	if got := tools["a1:call-1"]; got == nil || string(got.Args) != `{"q":"first"}` || got.Result != "r1" {
		t.Errorf("a1:call-1 = %+v, want first declaration and r1", got)
	}
	if got := tools["a2:call-1"]; got == nil || string(got.Args) != `{"q":"second"}` || got.Result != "r2" {
		t.Errorf("a2:call-1 = %+v, want second declaration and r2", got)
	}
	if got := tools["a3:call-2"]; got == nil || got.Result != "" || got.Error != nil {
		t.Errorf("a3:call-2 = %+v, want empty result and no error", got)
	}
}

func TestReadPairsDuplicateCallIDsAcrossPageBatches(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedPage(t, sqlDB, "research",
		seedRow{id: "u1", runID: "t1", createdAt: 3500, msg: schema.UserAgenticMessage("go")},
		seedRow{id: "a1", runID: "t1", createdAt: 3501, msg: assistantMsg("", callSpec{"call-1", "fetch", `{"q":"first"}`})},
		seedRow{id: "r1", runID: "t1", createdAt: 3502, msg: outcomeMsg("call-1", "", "first failed")},
		seedRow{id: "a2", runID: "t1", createdAt: 3503, msg: assistantMsg("", callSpec{"call-1", "fetch", `{"q":"second"}`})},
		seedRow{id: "r2", runID: "t1", createdAt: 3504, msg: outcomeMsg("call-1", "r2", "")},
	)
	q := db.New(sqlDB)
	tools := map[string]*apitypes.ThreadTool{}
	cursor := ""
	for i := range 10 {
		page, err := threadpage.Read(context.Background(), q, "research", cursor, 1)
		if err != nil {
			t.Fatalf("page %d: %v", i, err)
		}
		for _, it := range page.Items {
			if it.Role == apitypes.ThreadRoleTool {
				tools[it.ID] = it.Tool
			}
		}
		if page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	if got := tools["a1:call-1"]; got == nil || string(got.Args) != `{"q":"first"}` ||
		got.Result != "" || got.Error == nil || *got.Error != "first failed" {
		t.Errorf("a1:call-1 = %+v, want first declaration and its failed outcome", got)
	}
	if got := tools["a2:call-1"]; got == nil || string(got.Args) != `{"q":"second"}` ||
		got.Result != "r2" || got.Error != nil {
		t.Errorf("a2:call-1 = %+v, want second declaration and its successful outcome", got)
	}
}

func TestReadServesOversizedGroupAfterHiddenNewestRow(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedPage(t, sqlDB, "research",
		seedRow{id: "u1", runID: "t1", createdAt: 3800, msg: schema.UserAgenticMessage("older")},
		seedRow{id: "a1", runID: "t1", createdAt: 3801, msg: assistantMsg("calling",
			callSpec{"c1", "fetch", `{}`}, callSpec{"c2", "fetch", `{}`})},
		seedRow{id: "a2", runID: "t1", createdAt: 3802, msg: assistantMsg("")},
	)
	q := db.New(sqlDB)
	first, err := threadpage.Read(context.Background(), q, "research", "", 1)
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(first.Items) == 0 {
		t.Fatalf("first page is empty; cursor = %v, want the oversized group served whole", first.NextCursor)
	}
	if len(first.Items) != 3 || first.Items[0].ID != "a1" ||
		first.Items[1].ID != "a1:c1" || first.Items[2].ID != "a1:c2" {
		t.Fatalf("first page items = %+v, want the hidden row skipped and the oversized group served whole", first.Items)
	}
	if first.NextCursor == nil {
		t.Fatal("first page has no next cursor, want the older prompt")
	}
	second, err := threadpage.Read(context.Background(), q, "research", *first.NextCursor, 1)
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if len(second.Items) != 1 || second.Items[0].ID != "u1" {
		t.Fatalf("second page items = %+v, want the older prompt", second.Items)
	}
}

func TestReadDoesNotEmitTrailingEmptyPage(t *testing.T) {
	cases := []struct {
		name string
		rows []seedRow
	}{
		{
			name: "hidden row older than oversized group",
			rows: []seedRow{
				seedRow{id: "h1", runID: "t1", createdAt: 7000, msg: assistantMsg("")},
				seedRow{id: "a1", runID: "t1", createdAt: 7001, msg: assistantMsg("calling",
					callSpec{"c1", "fetch", `{}`}, callSpec{"c2", "fetch", `{}`})},
			},
		},
		{
			name: "hidden newest row before oversized group",
			rows: []seedRow{
				seedRow{id: "a1", runID: "t1", createdAt: 7000, msg: assistantMsg("calling",
					callSpec{"c1", "fetch", `{}`}, callSpec{"c2", "fetch", `{}`})},
				seedRow{id: "h1", runID: "t1", createdAt: 7001, msg: assistantMsg("")},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB := testdb.Open(t, true)
			seedPage(t, sqlDB, "research", tc.rows...)
			page, err := threadpage.Read(context.Background(), db.New(sqlDB), "research", "", 1)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if len(page.Items) != 3 || page.Items[0].ID != "a1" ||
				page.Items[1].ID != "a1:c1" || page.Items[2].ID != "a1:c2" {
				t.Fatalf("items = %+v, want the oversized assistant group served whole", page.Items)
			}
			if page.NextCursor != nil {
				t.Fatalf("next cursor = %q, want nil: no older visible rows exist", *page.NextCursor)
			}
		})
	}
}

func TestReadEmitsPredecessorDividerBeforeOversizedTail(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedPage(t, sqlDB, "research",
		seedRow{id: "h1", runID: "t1", createdAt: 7100, msg: assistantMsg("")},
		seedRow{id: "a1", runID: "t1", createdAt: 7101, msg: assistantMsg("calling",
			callSpec{"c1", "fetch", `{}`}, callSpec{"c2", "fetch", `{}`})},
	)
	for _, query := range []string{
		`INSERT INTO threads (id, agent_id, kind, created_at) VALUES ('prev-t1', 'research', 'new', 1)`,
		`UPDATE threads SET previous_thread_id = 'prev-t1' WHERE id = 'research-t1'`,
	} {
		if _, err := sqlDB.Exec(query); err != nil {
			t.Fatalf("seed predecessor %q: %v", query, err)
		}
	}
	page, err := threadpage.Read(context.Background(), db.New(sqlDB), "research", "", 1)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(page.Items) != 4 || page.Items[0].Role != apitypes.ThreadRoleDivider ||
		page.Items[0].Content != "New session" || page.Items[1].ID != "a1" ||
		page.Items[2].ID != "a1:c1" || page.Items[3].ID != "a1:c2" {
		t.Fatalf("items = %+v, want the predecessor divider with the oversized group", page.Items)
	}
	if page.NextCursor == nil || *page.NextCursor != "prev-t1:" {
		t.Fatalf("next cursor = %v, want the predecessor page", page.NextCursor)
	}
}

func TestReadProbesPastHiddenBatchesForOlderVisibleRow(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedPage(t, sqlDB, "research",
		seedRow{id: "u0", runID: "t1", createdAt: 7200, msg: schema.UserAgenticMessage("older")},
		seedRow{id: "h3", runID: "t1", createdAt: 7201, msg: assistantMsg("")},
		seedRow{id: "h2", runID: "t1", createdAt: 7202, msg: assistantMsg("")},
		seedRow{id: "h1", runID: "t1", createdAt: 7203, msg: assistantMsg("")},
		seedRow{id: "a1", runID: "t1", createdAt: 7204, msg: assistantMsg("calling",
			callSpec{"c1", "fetch", `{}`}, callSpec{"c2", "fetch", `{}`})},
	)
	q := db.New(sqlDB)
	first, err := threadpage.Read(context.Background(), q, "research", "", 1)
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(first.Items) != 3 || first.Items[0].ID != "a1" || first.NextCursor == nil {
		t.Fatalf("first page = %+v, cursor = %v, want oversized group with cursor", first.Items, first.NextCursor)
	}
	second, err := threadpage.Read(context.Background(), q, "research", *first.NextCursor, 1)
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if len(second.Items) != 1 || second.Items[0].ID != "u0" || second.NextCursor != nil {
		t.Fatalf("second page = %+v, cursor = %v, want the older visible prompt and end", second.Items, second.NextCursor)
	}
}

func TestReadPageBoundaryDoesNotSplitAssistantGroup(t *testing.T) {
	ctx := context.Background()
	for _, limit := range []int64{1, 2} {
		sqlDB := testdb.Open(t, true)
		seedPage(t, sqlDB, "research",
			seedRow{id: "u0", runID: "t1", createdAt: 4000, msg: schema.UserAgenticMessage("older")},
			seedRow{id: "a1", runID: "t1", createdAt: 4001, msg: assistantMsg("looking",
				callSpec{"c1", "fetch", `{}`}, callSpec{"c2", "fetch", `{}`})},
			seedRow{id: "u2", runID: "t1", createdAt: 4002, msg: schema.UserAgenticMessage("newest")},
		)
		q := db.New(sqlDB)
		var pages [][]apitypes.ThreadMessage
		cursor := ""
		for i := range 10 {
			page, err := threadpage.Read(ctx, q, "research", cursor, limit)
			if err != nil {
				t.Fatalf("limit %d page %d: %v", limit, i, err)
			}
			pages = append(pages, page.Items)
			if page.NextCursor == nil {
				break
			}
			cursor = *page.NextCursor
		}
		var gotIDs []string
		for i := len(pages) - 1; i >= 0; i-- {
			for _, it := range pages[i] {
				gotIDs = append(gotIDs, it.ID)
			}
		}
		want := []string{"u0", "a1", "a1:c1", "a1:c2", "u2"}
		if strings.Join(gotIDs, ",") != strings.Join(want, ",") {
			t.Fatalf("limit %d walk = %v, want %v", limit, gotIDs, want)
		}
	}

	// A single assistant row larger than limit is still served whole,
	// once, with the cursor advancing to strictly older rows.
	sqlDB := testdb.Open(t, true)
	seedPage(t, sqlDB, "research",
		seedRow{id: "u0", runID: "t1", createdAt: 4000, msg: schema.UserAgenticMessage("older")},
		seedRow{id: "a1", runID: "t1", createdAt: 4001, msg: assistantMsg("",
			callSpec{"c1", "fetch", `{}`}, callSpec{"c2", "fetch", `{}`},
			callSpec{"c3", "fetch", `{}`}, callSpec{"c4", "fetch", `{}`},
			callSpec{"c5", "fetch", `{}`})},
		seedRow{id: "u2", runID: "t1", createdAt: 4002, msg: schema.UserAgenticMessage("newest")},
	)
	q := db.New(sqlDB)
	seen := map[string]int{}
	cursor := ""
	for i := range 10 {
		page, err := threadpage.Read(ctx, q, "research", cursor, 2)
		if err != nil {
			t.Fatalf("big group page %d: %v", i, err)
		}
		for _, it := range page.Items {
			seen[it.ID]++
		}
		if page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	if seen["a1:c1"] != 1 || seen["a1:c5"] != 1 || seen["u0"] != 1 || seen["u2"] != 1 {
		t.Fatalf("big group seen = %v, want every item exactly once", seen)
	}
}

type countingDB struct {
	*sql.DB
	mu          sync.Mutex
	toolLookups int
}

func (c *countingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "function_tool_result_call_id") && strings.Contains(query, "json_each") {
		c.mu.Lock()
		c.toolLookups++
		c.mu.Unlock()
	}
	return c.DB.QueryContext(ctx, query, args...)
}

func TestReadIssuesOneToolLookupQueryPerBatch(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedPage(t, sqlDB, "research",
		seedRow{id: "u1", runID: "t1", createdAt: 5000, msg: schema.UserAgenticMessage("search")},
		seedRow{id: "a1", runID: "t1", createdAt: 5001, msg: assistantMsg("",
			callSpec{"c1", "fetch", `{}`}, callSpec{"c2", "fetch", `{}`})},
		seedRow{id: "r1", runID: "t1", createdAt: 5002, msg: outcomeMsg("c1", "one", "")},
		seedRow{id: "r2", runID: "t1", createdAt: 5003, msg: outcomeMsg("c2", "two", "")},
	)
	counter := &countingDB{DB: sqlDB}
	if _, err := threadpage.Read(context.Background(), db.New(counter), "research", "", 20); err != nil {
		t.Fatalf("Read with calls: %v", err)
	}
	if counter.toolLookups != 1 {
		t.Fatalf("tool lookup queries = %d, want 1 for the batch", counter.toolLookups)
	}

	plainDB := testdb.Open(t, true)
	seedPage(t, plainDB, "research",
		seedRow{id: "u1", runID: "t1", createdAt: 5000, msg: schema.UserAgenticMessage("plain")},
	)
	plain := &countingDB{DB: plainDB}
	if _, err := threadpage.Read(context.Background(), db.New(plain), "research", "", 20); err != nil {
		t.Fatalf("Read without calls: %v", err)
	}
	if plain.toolLookups != 0 {
		t.Fatalf("tool lookup queries = %d, want none without calls", plain.toolLookups)
	}
}

func TestReadIgnoresUndecodableRunRowsOutsidePage(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	seedPage(t, sqlDB, "research",
		seedRow{id: "u0", runID: "t1", createdAt: 6000, msg: schema.UserAgenticMessage("old")},
		seedRow{id: "u2", runID: "t1", createdAt: 6001, msg: schema.UserAgenticMessage("next")},
		seedRow{id: "a1", runID: "t1", createdAt: 6002, msg: assistantMsg("", callSpec{"c1", "fetch", `{}`})},
		seedRow{id: "r1", runID: "t1", createdAt: 6003, msg: outcomeMsg("c1", "ok", "")},
	)
	if _, err := sqlDB.Exec(`UPDATE thread_messages SET payload = 'not json' WHERE id = 'u0'`); err != nil {
		t.Fatalf("corrupt outside page row: %v", err)
	}
	page, err := threadpage.Read(context.Background(), db.New(sqlDB), "research", "", 1)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "a1:c1" ||
		page.Items[0].Tool == nil || page.Items[0].Tool.Result != "ok" {
		t.Fatalf("items = %+v, want the call item with its result", page.Items)
	}
}
