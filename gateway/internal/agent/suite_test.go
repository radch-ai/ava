package agent_test

// Shared harness for the lane's external tests: a real backend journal over
// an in-memory store, the subscription seam, and the frame readers over
// it. Run mechanics are pinned through these; storage behavior itself is
// pinned in the backend's own tests.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/sqlstore"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

var testKey = []byte("0123456789abcdef0123456789abcdef")

// journalFor opens a migrated in-memory store and builds the backend over it
// — the durable half every lane commits through.
func journalFor(t *testing.T) (*sql.DB, *backend.RunService) {
	t.Helper()
	sqlDB, err := sqlstore.OpenSQLite(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	_, _, runs, err := backend.New(sqlDB, zerolog.Nop(), testKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	require.NoError(t, err)
	return sqlDB, runs
}

// subscribe attaches a connection to the lane's feed — the subscription half
// of the synchronization hand-off, without its replay.
func subscribe(mgr *agent.UserAgentManager, agentID, connID string, conn *websocket.Conn) {
	agent.Subscribe(mgr, agentID, connID, conn)
}

// newItemID mints one canonical UUID for a test submission.
func newItemID() string { return uuid.NewString() }

// admitItem subscribes the connection (the hand-off's subscription half) and
// admits one prompt or command under a fresh client-minted item id, returning it.
func admitItem(t *testing.T, mgr *agent.UserAgentManager, agentID, connID string, conn *websocket.Conn, content string, model *apitypes.ModelEntry, kind string) (string, error) {
	t.Helper()
	if conn != nil {
		subscribe(mgr, agentID, connID, conn)
	}
	itemID := newItemID()
	err := mgr.Submit(agentID, itemID, content, model, kind)
	return itemID, err
}

// readLifecycle drains frames until one committed lifecycle event satisfies
// the predicate and returns it.
func readLifecycle(t *testing.T, c *websocket.Conn, match func(apitypes.LifecycleEvent) bool) apitypes.LifecycleEvent {
	t.Helper()
	for {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeLifecycle {
			continue
		}
		batch := eventPayload[wstypes.LifecycleBatchEvent](t, ev)
		for _, raw := range batch.Events {
			var lifecycle apitypes.LifecycleEvent
			require.NoError(t, json.Unmarshal(raw, &lifecycle))
			if match(lifecycle) {
				return lifecycle
			}
		}
	}
}

// readTerminal drains until the item's terminal lifecycle event.
func readTerminal(t *testing.T, c *websocket.Conn, itemID string) apitypes.LifecycleEvent {
	t.Helper()
	return readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleItemFinished && ev.ItemID == itemID
	})
}

// threadRowsFor reads one agent's stored rows in display order — the durable
// half assertions compare against the wire feed. Each row carries the SQL
// discriminator plus the payload decoded into the whole message (nil on
// journal error rows, whose payload is the plain failure text); Content is
// the decoded message's visible text — the error row's failure text on
// error rows.
type threadRow struct {
	ID        string
	Role      apitypes.ThreadRole
	Content   string
	Payload   string
	CreatedAt int64
	RunID     string
	ThreadID  string
	Elided    bool
	IsSummary bool
	Message   *schema.AgenticMessage
}

func storedRows(t *testing.T, sqlDB *sql.DB, agentID string) []threadRow {
	t.Helper()
	rows, err := sqlDB.Query(
		`SELECT id, error, payload, created_at, run_id, thread_id, elided, is_summary
		 FROM thread_messages WHERE agent_id = ? ORDER BY created_at ASC, id ASC`, agentID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []threadRow
	for rows.Next() {
		var row threadRow
		var errText, payload sql.NullString
		var elided, summary int
		require.NoError(t, rows.Scan(&row.ID, &errText, &payload, &row.CreatedAt,
			&row.RunID, &row.ThreadID, &elided, &summary))
		row.Elided, row.IsSummary = elided == 1, summary == 1
		if errText.Valid {
			row.Role = apitypes.ThreadRoleError
			row.Payload = errText.String
			row.Content = row.Payload
			out = append(out, row)
			continue
		}
		row.Payload = payload.String
		var msg schema.AgenticMessage
		require.NoError(t, json.Unmarshal([]byte(row.Payload), &msg))
		row.Message = &msg
		row.Role = apitypes.ThreadRole(msg.Role)
		row.Content = messageText(&msg)
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

// messageText is one stored message's visible text: assistant text
// blocks, user input text, and a tool outcome's model-facing result —
// the display projection's text without its envelope derivation, whose
// wire-row assertions read the committed events instead.
func messageText(msg *schema.AgenticMessage) string {
	var out strings.Builder
	for _, b := range msg.ContentBlocks {
		switch {
		case b.AssistantGenText != nil:
			out.WriteString(b.AssistantGenText.Text)
		case b.UserInputText != nil:
			out.WriteString(b.UserInputText.Text)
		case b.FunctionToolResult != nil:
			for _, c := range b.FunctionToolResult.Content {
				if c != nil && c.Text != nil {
					out.WriteString(c.Text.Text)
				}
			}
		}
	}
	return out.String()
}

// toolResultOf returns a row's function tool result block — the outcome
// rows the old SQL roles named "tool", identified by their payload now.
func toolResultOf(row threadRow) *schema.FunctionToolResult {
	if row.Message == nil {
		return nil
	}
	for _, b := range row.Message.ContentBlocks {
		if b.FunctionToolResult != nil {
			return b.FunctionToolResult
		}
	}
	return nil
}

// itemStates reads one agent's item bookkeeping by id.
func itemStates(t *testing.T, sqlDB *sql.DB, agentID string) map[string]string {
	t.Helper()
	rows, err := sqlDB.Query(`SELECT id, state FROM queue_items WHERE agent_id = ?`, agentID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := make(map[string]string)
	for rows.Next() {
		var id, state string
		require.NoError(t, rows.Scan(&id, &state))
		out[id] = state
	}
	require.NoError(t, rows.Err())
	return out
}

// activeThreadID reads the agent's stored pointer.
func activeThreadID(t *testing.T, sqlDB *sql.DB, agentID string) string {
	t.Helper()
	var id string
	require.NoError(t, sqlDB.QueryRow(
		`SELECT active_thread_id FROM agents WHERE id = ?`, agentID).Scan(&id))
	return id
}

// describe renders stored rows for failure messages.
func describe(rows []threadRow) string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, fmt.Sprintf("%s:%s", row.Role, row.Content))
	}
	return fmt.Sprint(out)
}

// lazyJournal seeds an agent row the first time a test admits work for it, so
// lane tests name their agents freely; storage invariants are pinned in the
// backend's own tests.
type lazyJournal struct {
	*backend.RunService
	sqlDB *sql.DB
	mu    sync.Mutex
	seen  map[string]struct{}
}

// newJournaledManager builds a manager over a real journal that seeds agents
// on first admission.
func newJournaledManager(t *testing.T, opts *agent.UserAgentManagerOptions) *agent.UserAgentManager {
	t.Helper()
	// journaledLane owns the one construction: this is the same manager
	// minus the store handle most tests never read.
	m, _ := journaledLane(t, opts)
	return m
}

func (j *lazyJournal) AcceptItem(ctx context.Context, agentID, itemID, content, kind string, model *apitypes.ModelEntry) (*backend.JournalBatch, error) {
	j.mu.Lock()
	if _, ok := j.seen[agentID]; !ok {
		if err := j.seedAgent(agentID); err != nil {
			j.mu.Unlock()
			return nil, err
		}
		j.seen[agentID] = struct{}{}
	}
	j.mu.Unlock()
	return j.RunService.AcceptItem(ctx, agentID, itemID, content, kind, model)
}

func (j *lazyJournal) seedAgent(agentID string) error {
	threadID := agentID + "-t1"
	tx, err := j.sqlDB.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO agents (id, name, icon, soul_personality, soul_identity, operating_instructions, tools_context, active_thread_id)
		 VALUES (?, ?, 'globe', '', '', '', '', ?) ON CONFLICT(id) DO NOTHING`,
		agentID, agentID, threadID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO threads (id, agent_id) VALUES (?, ?) ON CONFLICT(id) DO NOTHING`,
		threadID, agentID); err != nil {
		_ = tx.Rollback()
		return err
	}
	// Every subagent a fixture seeded is enabled for the new agent: the
	// task save path reads the membership on every write.
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO agent_subagent_memberships (agent_id, subagent_id, enabled)
		 SELECT ?, id, 1 FROM subagents`,
		agentID); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// journalHook replaces selected journal operations for one test while every
// other call runs against the real backend — the seam failure injection and
// mid-operation parking need.
type journalHook struct {
	agent.LifecycleJournal
	switchThread   func(ctx context.Context, agentID, itemID string) (*backend.ActivatedThread, *backend.JournalBatch, error)
	shakeThread    func(ctx context.Context, agentID, itemID string) (int, *backend.JournalBatch, error)
	compactThread  func(ctx context.Context, agentID, itemID, summary string) (*backend.ActivatedThread, *backend.JournalBatch, error)
	appendMessages func(ctx context.Context, agentID, itemID string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error)
	finishItem     func(ctx context.Context, agentID, itemID, outcome, reason string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error)
	startItem      func(ctx context.Context, agentID, itemID string, bind *apitypes.ProviderProtocol) (*backend.ItemStart, *backend.JournalBatch, error)
	toolFinished   func(ctx context.Context, agentID, itemID, invocationID, result string, errText *string) (*backend.JournalBatch, error)
	shakeAgent     func(ctx context.Context, agentID string) (int, error)
}

func (h *journalHook) StartItem(ctx context.Context, agentID, itemID string, bind *apitypes.ProviderProtocol,
	resolvedModel *apitypes.ModelEntry) (*backend.ItemStart, *backend.JournalBatch, error) {
	if h.startItem != nil {
		return h.startItem(ctx, agentID, itemID, bind)
	}
	return h.LifecycleJournal.StartItem(ctx, agentID, itemID, bind, resolvedModel)
}

func (h *journalHook) AppendItemMessages(ctx context.Context, agentID, itemID string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error) {
	if h.appendMessages != nil {
		return h.appendMessages(ctx, agentID, itemID, msgs)
	}
	return h.LifecycleJournal.AppendItemMessages(ctx, agentID, itemID, msgs)
}

func (h *journalHook) FinishItem(ctx context.Context, agentID, itemID, outcome, reason string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error) {
	if h.finishItem != nil {
		return h.finishItem(ctx, agentID, itemID, outcome, reason, msgs)
	}
	return h.LifecycleJournal.FinishItem(ctx, agentID, itemID, outcome, reason, msgs)
}

func (h *journalHook) RecordToolFinished(ctx context.Context, agentID, itemID, invocationID, result string, errText *string) (*backend.JournalBatch, error) {
	if h.toolFinished != nil {
		return h.toolFinished(ctx, agentID, itemID, invocationID, result, errText)
	}
	return h.LifecycleJournal.RecordToolFinished(ctx, agentID, itemID, invocationID, result, errText)
}

func (h *journalHook) RecordToolFinishedWithHandOver(ctx context.Context, agentID, itemID, invocationID, result string,
	errText *string, tasks []backend.SubagentTask) (*backend.JournalBatch, error) {
	if h.toolFinished != nil {
		return h.toolFinished(ctx, agentID, itemID, invocationID, result, errText)
	}
	return h.LifecycleJournal.RecordToolFinishedWithHandOver(ctx, agentID, itemID, invocationID, result, errText, tasks)
}

func (h *journalHook) ShakeThreadContext(ctx context.Context, agentID, itemID string) (int, *backend.JournalBatch, error) {
	if h.shakeThread != nil {
		return h.shakeThread(ctx, agentID, itemID)
	}
	return h.LifecycleJournal.ShakeThreadContext(ctx, agentID, itemID)
}

func (h *journalHook) ExecuteThreadSwitch(ctx context.Context, agentID, itemID string) (*backend.ActivatedThread, *backend.JournalBatch, error) {
	if h.switchThread != nil {
		return h.switchThread(ctx, agentID, itemID)
	}
	return h.LifecycleJournal.ExecuteThreadSwitch(ctx, agentID, itemID)
}

func (h *journalHook) ExecuteCompaction(ctx context.Context, agentID, itemID, summary string) (*backend.ActivatedThread, *backend.JournalBatch, error) {
	if h.compactThread != nil {
		return h.compactThread(ctx, agentID, itemID, summary)
	}
	return h.LifecycleJournal.ExecuteCompaction(ctx, agentID, itemID, summary)
}

func (h *journalHook) ShakeAgentContext(ctx context.Context, agentID string) (int, error) {
	if h.shakeAgent != nil {
		return h.shakeAgent(ctx, agentID)
	}
	return h.LifecycleJournal.ShakeAgentContext(ctx, agentID)
}

// RotateThreadCompacted needs no hook: no test parks or fails it —
// prep rotations exercise through the real journal.
func (h *journalHook) RotateThreadCompacted(ctx context.Context, agentID, tagItemID, summary string) (*backend.ActivatedThread, *backend.JournalBatch, error) {
	return h.LifecycleJournal.RotateThreadCompacted(ctx, agentID, tagItemID, summary)
}

// hookedManager builds a manager whose lane commits through hook.
func hookedManager(t *testing.T, opts *agent.UserAgentManagerOptions, hook *journalHook) *agent.UserAgentManager {
	t.Helper()
	if opts == nil {
		opts = &agent.UserAgentManagerOptions{}
	}
	opts.Journal = hook
	return agent.NewUserAgentManager(zerolog.Nop(), opts)
}

// journaledLane builds a manager over a real journal (agents seeded on
// first admission) and returns the store its rows land in, for tests
// that assert the durable half alongside the wire feed.
func journaledLane(t *testing.T, opts *agent.UserAgentManagerOptions) (*agent.UserAgentManager, *sql.DB) {
	t.Helper()
	sqlDB, runs := journalFor(t)
	if opts == nil {
		opts = &agent.UserAgentManagerOptions{}
	}
	opts.Journal = &lazyJournal{RunService: runs, sqlDB: sqlDB, seen: make(map[string]struct{})}
	return agent.NewUserAgentManager(zerolog.Nop(), opts), sqlDB
}

// mockLLM is one fake provider session on the fixture: the scripted replies
// serve the lane's requests in order, and received reports every model-call
// body — the assertion surface for what left the host.
type mockLLM struct {
	*testprovidertest.Provider
	t *testing.T
}

func (s *mockLLM) received() []string {
	calls := s.ModelCalls()
	out := make([]string, 0, len(calls))
	for _, r := range calls {
		out = append(out, r.Body)
	}
	return out
}

// recorded parses every received body into the input it replayed.
func (s *mockLLM) recorded() []responsesRequest {
	raw := s.received()
	out := make([]responsesRequest, 0, len(raw))
	for _, body := range raw {
		var req responsesRequest
		require.NoError(s.t, json.Unmarshal([]byte(body), &req))
		out = append(out, req)
	}
	return out
}

// waitForRequests blocks until the session has recorded n model calls.
func waitForRequests(t *testing.T, llm *mockLLM, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for llm.ModelCallCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("the model received %d requests, want %d", llm.ModelCallCount(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// heldText is one text answer whose stream pauses before closing, after its
// deltas, until the named gate opens — the prefix reaches the client, then
// the run waits.
func heldText(gate string, deltas ...string) testprovider.Reply {
	events := append([]testprovider.Event{testprovider.CreatedEvent("resp-hold")},
		testprovider.MessageItemEvents(0, "msg_1", "final_answer", deltas...)...)
	events = append(events, testprovider.CompletedEvent("resp-hold", testprovider.Usage{Input: 12, Output: 3}))
	events[3+len(deltas)].Hold = gate // the part-done event
	return testprovider.Stream(events...)
}

// parkedText is one text answer whose stream never finishes: its last event
// waits on a gate no test opens, so the stream ends only when the client
// goes away.
func parkedText(delta string) testprovider.Reply { return heldText("never", delta) }
