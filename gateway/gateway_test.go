package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/sqlstore"
	"github.com/radch-ai/ava/gateway"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// Frame plumbing: every read and write runs on its own deadline, so a
// stalled frame fails its step instead of the whole connection.

// readEvent reads the next server event.
func readEvent(t *testing.T, conn *coderws.Conn) wstypes.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var ev wstypes.Event
	if err := wsjson.Read(ctx, conn, &ev); err != nil {
		t.Fatalf("reading event failed: %v", err)
	}
	return ev
}

// writeFrame writes one client frame.
func writeFrame(t *testing.T, conn *coderws.Conn, frame any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, conn, frame); err != nil {
		t.Fatalf("writing frame failed: %v", err)
	}
}

// payload decodes one event's Data into T.
func payload[T any](t *testing.T, ev wstypes.Event) T {
	t.Helper()
	raw, err := json.Marshal(ev.Data)
	if err != nil {
		t.Fatalf("re-marshaling %s payload failed: %v", ev.Type, err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decoding %s payload failed: %v", ev.Type, err)
	}
	return out
}

// syncAnswer sends one sync frame (cursor "" starts fresh) and returns
// the handshake answer that follows it.
func syncAnswer(t *testing.T, conn *coderws.Conn, agentID, cursor string) wstypes.Event {
	t.Helper()
	writeFrame(t, conn, map[string]any{
		"type": "sync", "agent_id": agentID,
		"data": map[string]any{"cursor": cursor},
	})
	for {
		ev := readEvent(t, conn)
		switch ev.Type {
		case wstypes.EventTypeSyncSnapshot, wstypes.EventTypeSyncBatch, wstypes.EventTypeSyncReady:
			return ev
		}
	}
}

// syncHandshake drives the client protocol from cursor until
// sync_ready: a snapshot or batch advances the checkpoint, the ready
// frame ends the handshake. The answer sequence is returned for
// ordering assertions.
func syncHandshake(t *testing.T, conn *coderws.Conn, agentID, cursor string) (wstypes.SyncReadyEvent, []wstypes.EventType) {
	t.Helper()
	var seq []wstypes.EventType
	for {
		ev := syncAnswer(t, conn, agentID, cursor)
		seq = append(seq, ev.Type)
		switch ev.Type {
		case wstypes.EventTypeSyncSnapshot:
			cursor = payload[wstypes.SyncSnapshotEvent](t, ev).Cursor
		case wstypes.EventTypeSyncBatch:
			cursor = payload[wstypes.LifecycleBatchEvent](t, ev).Cursor
		case wstypes.EventTypeSyncReady:
			return payload[wstypes.SyncReadyEvent](t, ev), seq
		}
	}
}

// syncConn synchronizes a fresh connection from scratch and returns
// the ready payload.
func syncConn(t *testing.T, conn *coderws.Conn, agentID string) wstypes.SyncReadyEvent {
	t.Helper()
	ready, _ := syncHandshake(t, conn, agentID, "")
	return ready
}

// lifecycleEvents decodes one lifecycle frame's committed events.
func lifecycleEvents(t *testing.T, ev wstypes.Event) []apitypes.LifecycleEvent {
	t.Helper()
	if ev.Type != wstypes.EventTypeLifecycle {
		t.Fatalf("expected a lifecycle event, got %v", ev.Type)
	}
	batch := payload[wstypes.LifecycleBatchEvent](t, ev)
	return decodeEvents(t, batch.Events)
}

// decodeEvents decodes one batch's raw lifecycle events.
func decodeEvents(t *testing.T, raws []json.RawMessage) []apitypes.LifecycleEvent {
	t.Helper()
	out := make([]apitypes.LifecycleEvent, 0, len(raws))
	for _, raw := range raws {
		var lc apitypes.LifecycleEvent
		if err := json.Unmarshal(raw, &lc); err != nil {
			t.Fatalf("decoding lifecycle event failed: %v", err)
		}
		out = append(out, lc)
	}
	return out
}

// readTerminal drains frames until the item's terminal lifecycle event.
func readTerminal(t *testing.T, conn *coderws.Conn, itemID string) apitypes.LifecycleEvent {
	t.Helper()
	for {
		ev := readEvent(t, conn)
		if ev.Type != wstypes.EventTypeLifecycle {
			continue
		}
		for _, lc := range lifecycleEvents(t, ev) {
			if lc.Kind == apitypes.LifecycleItemFinished && lc.ItemID == itemID {
				return lc
			}
		}
	}
}

// newItemID mints one canonical client item id.
func newItemID() string { return uuid.NewString() }

// readAdmission answers one mutating frame's queue_result, collecting
// the queue snapshots passed on the way. A rejected frame must change
// no queue state, so allowQueueState fails the read on any snapshot.
func readAdmission(t *testing.T, conn *coderws.Conn, itemID string, allowQueueState bool) (wstypes.QueueResultEvent, []wstypes.QueueStateEvent) {
	t.Helper()
	var snapshots []wstypes.QueueStateEvent
	for {
		ev := readEvent(t, conn)
		switch ev.Type {
		case wstypes.EventTypeQueueState:
			if !allowQueueState {
				t.Fatalf("rejected item %s changed queue state: %+v", itemID, ev.Data)
			}
			snapshots = append(snapshots, payload[wstypes.QueueStateEvent](t, ev))
		case wstypes.EventTypeQueueResult:
			res := payload[wstypes.QueueResultEvent](t, ev)
			if res.ItemID == itemID {
				return res, snapshots
			}
		}
	}
}

// queueItemIn looks for one entry in the collected queue snapshots.
func queueItemIn(snapshots []wstypes.QueueStateEvent, itemID string, want func(wstypes.QueueItem) bool) (wstypes.QueueItem, wstypes.QueueStateEvent, bool) {
	for _, snapshot := range snapshots {
		for _, item := range snapshot.Items {
			if item.ID == itemID && want(item) {
				return item, snapshot, true
			}
		}
	}
	return wstypes.QueueItem{}, wstypes.QueueStateEvent{}, false
}

// waitQueueItem drains queue snapshots until the named entry satisfies
// want and returns it with the snapshot that carried it.
func waitQueueItem(t *testing.T, conn *coderws.Conn, itemID string, want func(wstypes.QueueItem) bool) (wstypes.QueueItem, wstypes.QueueStateEvent) {
	t.Helper()
	for {
		ev := readEvent(t, conn)
		if ev.Type != wstypes.EventTypeQueueState {
			continue
		}
		snapshot := payload[wstypes.QueueStateEvent](t, ev)
		for _, item := range snapshot.Items {
			if item.ID == itemID && want(item) {
				return item, snapshot
			}
		}
	}
}

// expectQueueItem returns the named entry from the snapshots already
// collected or waits for a later queue snapshot carrying it.
func expectQueueItem(t *testing.T, conn *coderws.Conn, snapshots []wstypes.QueueStateEvent, itemID string, want func(wstypes.QueueItem) bool) (wstypes.QueueItem, wstypes.QueueStateEvent) {
	t.Helper()
	if item, snapshot, ok := queueItemIn(snapshots, itemID, want); ok {
		return item, snapshot
	}
	return waitQueueItem(t, conn, itemID, want)
}

// sendPrompt submits one prompt on a synchronized connection under a
// fresh client-minted UUID and returns that item id. A nil model follows
// default routing.
func sendPrompt(t *testing.T, conn *coderws.Conn, agentID, label, content string, model map[string]string) string {
	t.Helper()
	itemID := newItemID()
	data := map[string]any{"item_id": itemID, "content": content}
	if model != nil {
		data["model"] = model
	}
	writeFrame(t, conn, map[string]any{
		"type": "prompt", "agent_id": agentID, "data": data,
	})
	res, _ := readAdmission(t, conn, itemID, true)
	if !res.Accepted || res.ItemID != itemID {
		t.Fatalf("prompt %s was not admitted under %s: %+v", label, itemID, res)
	}
	return itemID
}

// driveRun submits one prompt on a synchronized connection — the
// registered selection carries it — and waits for its committed answer.
func driveRun(t *testing.T, conn *coderws.Conn, agentID, requestID, content string, model map[string]string) apitypes.LifecycleEvent {
	t.Helper()
	itemID := sendPrompt(t, conn, agentID, requestID, content, model)
	terminal := readTerminal(t, conn, itemID)
	if terminal.Outcome != apitypes.ItemCompleted {
		t.Fatalf("run %s did not complete: outcome %q, rows %+v", requestID, terminal.Outcome, terminal.Rows)
	}
	return terminal
}

// drainSilent asserts nothing arrives within the window — the "feed
// went quiet" check.
func drainSilent(t *testing.T, conn *coderws.Conn, wait time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var ev wstypes.Event
	if err := wsjson.Read(ctx, conn, &ev); err == nil {
		t.Fatalf("unexpected event after the feed went quiet: %v", ev.Type)
	}
}

// dialServer serves handler over HTTP and dials it once, consuming the
// connected event.
func dialServer(t *testing.T, url string) (*coderws.Conn, context.Context) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(url, "http"), nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })

	var connected map[string]any
	if err := wsjson.Read(ctx, conn, &connected); err != nil {
		t.Fatalf("reading connected event failed: %v", err)
	}
	if connected["type"] != "connected" {
		t.Fatalf("expected connected event, got %v", connected["type"])
	}
	data, ok := connected["data"].(map[string]any)
	if !ok {
		t.Fatalf("connected event data is not a map: %+v", connected["data"])
	}
	if _, exists := data["conn_id"]; !exists {
		t.Fatal("connected event should include conn_id")
	}
	return conn, ctx
}

// testMasterKey mirrors the binary's key shape for backend.New.
var testMasterKey = []byte("0123456789abcdef0123456789abcdef")

// journalStack is one booted backend for the gateway tests: the store,
// the control-plane API a provider registration posts to, and the run
// service the gateway's seams bind.
type journalStack struct {
	sqlDB *sql.DB
	api   http.Handler
	runs  *backend.RunService
}

// newJournalStack opens a migrated in-memory store, builds the real
// backend over it keeping the control-plane handler, and seeds the named
// agents — the shape of the lane tests' contextStack. The store's foreign
// keys require the agent and thread rows before anything commits.
func newJournalStack(t *testing.T, agentIDs ...string) *journalStack {
	t.Helper()
	sqlDB, err := sqlstore.OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("opening store failed: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	api, _, runs, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("building backend failed: %v", err)
	}
	for _, agentID := range agentIDs {
		seedAgent(t, sqlDB, agentID)
	}
	return &journalStack{sqlDB: sqlDB, api: api, runs: runs}
}

// seedAgent inserts one agent with an active thread — the minimum the
// journal's foreign keys need. The system agents are seeded by
// migration already, so both inserts are idempotent and the agent's
// actual active thread is read back: it may be the migration's own.
func seedAgent(t *testing.T, sqlDB *sql.DB, agentID string) string {
	t.Helper()
	threadID := agentID + "-t1"
	tx, err := sqlDB.Begin()
	if err != nil {
		t.Fatalf("beginning seed transaction failed: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(
		`INSERT INTO agents (id, name, icon, soul_personality, soul_identity, operating_instructions, tools_context, active_thread_id)
		 VALUES (?, ?, 'globe', '', '', '', '', ?) ON CONFLICT(id) DO NOTHING`, agentID, agentID, threadID); err != nil {
		t.Fatalf("seeding agent %s failed: %v", agentID, err)
	}
	if _, err := tx.Exec(
		`INSERT INTO threads (id, agent_id) VALUES (?, ?) ON CONFLICT(id) DO NOTHING`, threadID, agentID); err != nil {
		t.Fatalf("seeding thread for %s failed: %v", agentID, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("committing seed failed: %v", err)
	}
	var active string
	if err := sqlDB.QueryRow(`SELECT active_thread_id FROM agents WHERE id = ?`, agentID).Scan(&active); err != nil {
		t.Fatalf("reading active thread for %s failed: %v", agentID, err)
	}
	return active
}

// activeThreadID reads the agent's stored thread pointer — the
// execution thread a started item resolves to.
func activeThreadID(t *testing.T, sqlDB *sql.DB, agentID string) string {
	t.Helper()
	var active string
	if err := sqlDB.QueryRow(`SELECT active_thread_id FROM agents WHERE id = ?`, agentID).Scan(&active); err != nil {
		t.Fatalf("reading active thread for %s failed: %v", agentID, err)
	}
	return active
}

// journalGateway is one gateway server over a real in-memory backend:
// admission, runs, and recovery all run through the durable journal
// the shipped protocol requires.
type journalGateway struct {
	url   string
	sqlDB *sql.DB
	runs  *backend.RunService
}

// dialGatewayOver builds and serves one gateway over a pre-booted
// backend stack: cfg gets Journal and ActiveThreadID injected unless it
// already carries them (tests may wrap the service); the model and
// thread seams stay the caller's — a test that wants the missing-seam
// failure binds neither.
func dialGatewayOver(t *testing.T, s *journalStack, cfg *gateway.Config) *journalGateway {
	t.Helper()
	if cfg == nil {
		cfg = &gateway.Config{}
	}
	if cfg.Journal == nil {
		cfg.Journal = s.runs
	}
	if cfg.ActiveThreadID == nil {
		cfg.ActiveThreadID = s.runs.ActiveThreadID
	}
	handler, err := gateway.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &journalGateway{url: server.URL, sqlDB: s.sqlDB, runs: s.runs}
}

// dialJournalGateway is dialGatewayOver over a fresh backend stack with
// the named agents seeded.
func dialJournalGateway(t *testing.T, cfg *gateway.Config, agentIDs ...string) *journalGateway {
	t.Helper()
	return dialGatewayOver(t, newJournalStack(t, agentIDs...), cfg)
}

// dial opens one more client connection to the gateway.
func (g *journalGateway) dial(t *testing.T) *coderws.Conn {
	t.Helper()
	conn, _ := dialServer(t, g.url)
	return conn
}

// cursorAt renders the wire cursor for one journal position of the
// agent.
func cursorAt(t *testing.T, runs *backend.RunService, agentID string, pos int64) string {
	t.Helper()
	historyID, _, _, err := runs.JournalStatus(context.Background(), agentID)
	if err != nil {
		t.Fatalf("journal status failed: %v", err)
	}
	return backend.FormatCursor(historyID, pos)
}

// headCursor renders the agent's committed head as the cursor the
// wire carries.
func headCursor(t *testing.T, runs *backend.RunService, agentID string) string {
	t.Helper()
	_, head, _, err := runs.JournalStatus(context.Background(), agentID)
	if err != nil {
		t.Fatalf("journal status failed: %v", err)
	}
	return cursorAt(t, runs, agentID, head)
}

// historyOf reads the database's history identity for replay requests.
func historyOf(t *testing.T, runs *backend.RunService, agentID string) string {
	t.Helper()
	historyID, _, _, err := runs.JournalStatus(context.Background(), agentID)
	if err != nil {
		t.Fatalf("journal status failed: %v", err)
	}
	return historyID
}

// journalEvents reads the retained events after pos straight from the
// journal, decoded — the committed history replay answers are compared
// against.
func journalEvents(t *testing.T, runs *backend.RunService, agentID string, after int64) []apitypes.LifecycleEvent {
	t.Helper()
	page, err := runs.ReplayAfter(context.Background(), agentID, historyOf(t, runs, agentID), after, 1000)
	if err != nil {
		t.Fatalf("replaying journal after %d failed: %v", after, err)
	}
	events := make([]apitypes.LifecycleEvent, 0, len(page.Events))
	for _, raw := range page.Events {
		var ev apitypes.LifecycleEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatalf("decoding replay event after %d: %v", after, err)
		}
		events = append(events, ev)
	}
	return events
}

// scriptedModel is one fake provider session on the fixture: its base URL,
// the model calls it recorded, and its gates.
type scriptedModel struct {
	*testprovidertest.Provider
}

// newScriptedModel starts a fixture session and loads its script.
func newScriptedModel(t *testing.T, replies ...testprovider.Reply) scriptedModel {
	t.Helper()
	return scriptedModel{Provider: testprovidertest.Session(t, replies...)}
}

// bodies returns the recorded model-call bodies.
func (s scriptedModel) bodies() []string {
	calls := s.ModelCalls()
	out := make([]string, 0, len(calls))
	for _, r := range calls {
		out = append(out, r.Body)
	}
	return out
}

// scriptedLLM serves one scripted text answer per request, in order, holding
// the last answer for a few further calls.
func scriptedLLM(t *testing.T, answers ...string) scriptedModel {
	t.Helper()
	replies := make([]testprovider.Reply, 0, len(answers)+3)
	for _, answer := range answers {
		replies = append(replies, testprovider.TextStream("resp", "final_answer", answer))
	}
	last := answers[len(answers)-1]
	for range 3 {
		replies = append(replies, testprovider.TextStream("resp-held", "final_answer", last))
	}
	return newScriptedModel(t, replies...)
}

// registerGatewayProvider adds one fixture through the backend's own
// control-plane API — the same POST /providers the stack harness uses —
// and returns the selection a prompt submits.
func registerGatewayProvider(t *testing.T, api http.Handler, baseURL string) apitypes.ModelEntry {
	t.Helper()
	body, err := json.Marshal(apitypes.CreateProviderRequest{
		Name:     "gateway-stack-openai",
		BaseURL:  baseURL,
		Protocol: string(apitypes.ProviderProtocolOpenAI),
		APIKey:   "sk-test",
	})
	if err != nil {
		t.Fatalf("marshal provider failed: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/providers", bytes.NewReader(body))
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("provider registration failed: %d %s", rec.Code, rec.Body.String())
	}
	var created apitypes.CreateProviderResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decoding provider failed: %v", err)
	}
	if created.ID == "" {
		t.Fatal("registration must mint a provider id")
	}
	return apitypes.ModelEntry{ProviderID: created.ID, ID: "test-model"}
}

// readErrorEvent drains frames until the transient error frame and
// returns its payload — the report shape pre-start failures take.
func readErrorEvent(t *testing.T, conn *coderws.Conn) wstypes.ErrorEvent {
	t.Helper()
	for {
		ev := readEvent(t, conn)
		if ev.Type != wstypes.EventTypeError {
			continue
		}
		return payload[wstypes.ErrorEvent](t, ev)
	}
}

// With no model resolver bound, prep fails at message level. The
// failure precedes the durable start, so no row can carry it: the
// transient error frame is the report, and the entry stays accepted and
// paused in the queue.
func TestPromptWithoutResolverEmitsError(t *testing.T) {
	s := newJournalStack(t, "_superagent")
	// The real thread seam is bound so the missing resolver is the one
	// failing seam.
	g := dialGatewayOver(t, s, &gateway.Config{GetAgentThread: s.runs.GetAgentThread})
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")

	itemID := sendPrompt(t, conn, "_superagent", "r1", "hello", nil)

	errEv := readErrorEvent(t, conn)
	if errEv.RunID != itemID {
		t.Fatalf("error frame run id = %q, want the submitted item %q", errEv.RunID, itemID)
	}
	if errEv.Message != "no model resolver configured" {
		t.Fatalf("error frame should name the missing resolver, got %q", errEv.Message)
	}

	item, snapshot := waitQueueItem(t, conn, itemID, func(it wstypes.QueueItem) bool {
		return it.Status == "paused"
	})
	if item.PauseReason != "model failed" {
		t.Fatalf("pause reason = %q, want model failed", item.PauseReason)
	}
	if snapshot.Held {
		t.Fatal("a failure never sets the hold")
	}

	// Nothing was written to the thread; the item stays accepted.
	var rows int
	if err := g.sqlDB.QueryRow(
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = '_superagent'`).Scan(&rows); err != nil {
		t.Fatalf("count thread rows: %v", err)
	}
	if rows != 0 {
		t.Fatalf("stored rows = %d, want none before the start", rows)
	}
	var state string
	if err := g.sqlDB.QueryRow(
		`SELECT state FROM queue_items WHERE id = ?`, itemID).Scan(&state); err != nil {
		t.Fatalf("read item state: %v", err)
	}
	if state != "accepted" {
		t.Fatalf("item state = %q, want accepted", state)
	}
}

// The thread source is required, like the resolver: with no
// GetAgentThread bound there is no working context to run on, the entry
// stays accepted and paused, and the cause rides the wire.
func TestPromptWithoutThreadSourceFailsRun(t *testing.T) {
	// The real resolver is bound so the thread source is the one missing
	// seam; no provider is registered and the run fails before the model.
	s := newJournalStack(t, "_superagent")
	g := dialGatewayOver(t, s, &gateway.Config{ResolveModel: s.runs.ResolveModel})
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")

	itemID := sendPrompt(t, conn, "_superagent", "r1", "hello", nil)

	errEv := readErrorEvent(t, conn)
	if errEv.RunID != itemID {
		t.Fatalf("error frame run id = %q, want the submitted item %q", errEv.RunID, itemID)
	}
	if !strings.Contains(errEv.Message, "no thread source configured") {
		t.Fatalf("error frame should name the missing thread source, got %q", errEv.Message)
	}
	item, snapshot := waitQueueItem(t, conn, itemID, func(it wstypes.QueueItem) bool {
		return it.Status == "paused"
	})
	if item.PauseReason != "model failed" {
		t.Fatalf("pause reason = %q, want model failed", item.PauseReason)
	}
	if snapshot.Held {
		t.Fatal("a failure never sets the hold")
	}
	var rows int
	if err := g.sqlDB.QueryRow(
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = '_superagent'`).Scan(&rows); err != nil {
		t.Fatalf("count thread rows: %v", err)
	}
	if rows != 0 {
		t.Fatalf("stored rows = %d, want none before the start", rows)
	}
	var state string
	if err := g.sqlDB.QueryRow(
		`SELECT state FROM queue_items WHERE id = ?`, itemID).Scan(&state); err != nil {
		t.Fatalf("read item state: %v", err)
	}
	if state != "accepted" {
		t.Fatalf("item state = %q, want accepted", state)
	}
}

func TestPromptResolverErrorReachesWire(t *testing.T) {
	// The real resolver over a store with no provider row: the
	// resolution failure itself is the scenario under test.
	s := newJournalStack(t, "_superagent")
	g := dialGatewayOver(t, s, &gateway.Config{
		ResolveModel:   s.runs.ResolveModel,
		GetAgentThread: s.runs.GetAgentThread,
	})
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")

	itemID := sendPrompt(t, conn, "_superagent", "r1", "hello",
		map[string]string{"id": "test-model", "provider_id": "p-1"})

	// A resolver failure — provider missing from the store — reaches
	// the submitting connection as the run's transient error frame.
	errEv := readErrorEvent(t, conn)
	if errEv.RunID != itemID {
		t.Fatalf("error frame run id = %q, want the submitted item %q", errEv.RunID, itemID)
	}
	if !strings.Contains(errEv.Message, "read provider p-1") {
		t.Fatalf("error frame should carry the resolver failure, got %q", errEv.Message)
	}

	// The failure precedes the durable start: nothing was written to the
	// thread and the item stays accepted and paused in the queue.
	item, snapshot := waitQueueItem(t, conn, itemID, func(it wstypes.QueueItem) bool {
		return it.Status == "paused"
	})
	if item.PauseReason != "model failed" {
		t.Fatalf("pause reason = %q, want model failed", item.PauseReason)
	}
	if snapshot.Held {
		t.Fatal("a failure never sets the hold")
	}
	var rows int
	if err := g.sqlDB.QueryRow(
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = '_superagent'`).Scan(&rows); err != nil {
		t.Fatalf("count thread rows: %v", err)
	}
	if rows != 0 {
		t.Fatalf("stored rows = %d, want none before the start", rows)
	}
	var state string
	if err := g.sqlDB.QueryRow(
		`SELECT state FROM queue_items WHERE id = ?`, itemID).Scan(&state); err != nil {
		t.Fatalf("read item state: %v", err)
	}
	if state != "accepted" {
		t.Fatalf("item state = %q, want accepted", state)
	}
}

// Client-minted item ids are canonical UUIDs: a malformed id is
// rejected and changes nothing, and a duplicate id cannot admit a
// second item.
func TestPromptRequiresCanonicalItemID(t *testing.T) {
	s := newJournalStack(t, "_superagent")
	g := dialGatewayOver(t, s, &gateway.Config{})
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")

	writeFrame(t, conn, map[string]any{
		"type": "prompt", "agent_id": "_superagent",
		"data": map[string]any{"item_id": "not-a-uuid", "content": "hello"},
	})
	res, _ := readAdmission(t, conn, "not-a-uuid", false)
	if res.Accepted || res.ItemID != "not-a-uuid" || res.Error != "item_id must be a UUID" {
		t.Fatalf("bad item_id = %+v, want rejection echoing the received id", res)
	}
	var count int
	if err := g.sqlDB.QueryRow(`SELECT COUNT(*) FROM queue_items WHERE id = 'not-a-uuid'`).Scan(&count); err != nil {
		t.Fatalf("count queue items: %v", err)
	}
	if count != 0 {
		t.Fatalf("bad item_id wrote %d queue rows, want 0", count)
	}

	itemID := newItemID()
	write := func(content string) {
		t.Helper()
		writeFrame(t, conn, map[string]any{
			"type": "prompt", "agent_id": "_superagent",
			"data": map[string]any{"item_id": itemID, "content": content},
		})
	}
	write("first")
	res, _ = readAdmission(t, conn, itemID, true)
	if !res.Accepted || res.ItemID != itemID {
		t.Fatalf("first admission = %+v, want accepted under %s", res, itemID)
	}
	write("second")
	res, snapshots := readAdmission(t, conn, itemID, true)
	if res.Accepted || res.Error != "item id is already in use" || res.ItemID != itemID {
		t.Fatalf("duplicate item_id = %+v, want duplicate rejection", res)
	}
	for _, snapshot := range snapshots {
		for _, item := range snapshot.Items {
			if item.ID == itemID && item.Content == "second" {
				t.Fatalf("duplicate id replaced the first item: %+v", item)
			}
		}
	}
	if err := g.sqlDB.QueryRow(`SELECT COUNT(*) FROM queue_items WHERE id = ?`, itemID).Scan(&count); err != nil {
		t.Fatalf("count duplicate rows: %v", err)
	}
	if count != 1 {
		t.Fatalf("duplicate admission wrote %d rows, want 1", count)
	}
	var content string
	if err := g.sqlDB.QueryRow(`SELECT content FROM queue_items WHERE id = ?`, itemID).Scan(&content); err != nil {
		t.Fatalf("read accepted content: %v", err)
	}
	if content != "first" {
		t.Fatalf("accepted content = %q, want first", content)
	}
}

// A duplicate item id that is no longer in this agent's pending list
// still fails through the durable primary key, with the clean user-facing
// rejection rather than the raw SQLite constraint text.
func TestPromptRejectsDurableDuplicateIDCleanly(t *testing.T) {
	s := newJournalStack(t, "_superagent", "other-agent")
	itemID := newItemID()
	if _, err := s.runs.AcceptItem(context.Background(), "other-agent", itemID,
		"existing", wstypes.QueueItemKindPrompt, nil); err != nil {
		t.Fatalf("seed other-agent item: %v", err)
	}
	g := dialGatewayOver(t, s, &gateway.Config{})
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")

	writeFrame(t, conn, map[string]any{
		"type": "prompt", "agent_id": "_superagent",
		"data": map[string]any{"item_id": itemID, "content": "duplicate"},
	})
	res, _ := readAdmission(t, conn, itemID, false)
	if res.Accepted || res.ItemID != itemID || res.Error != "item id is already in use" {
		t.Fatalf("durable duplicate = %+v, want clean duplicate rejection", res)
	}
	var count int
	var content string
	if err := g.sqlDB.QueryRow(`SELECT COUNT(*) FROM queue_items WHERE id = ?`, itemID).Scan(&count); err != nil {
		t.Fatalf("count queue items: %v", err)
	}
	if count != 1 {
		t.Fatalf("duplicate admission wrote %d rows, want 1", count)
	}
	if err := g.sqlDB.QueryRow(`SELECT content FROM queue_items WHERE id = ?`, itemID).Scan(&content); err != nil {
		t.Fatalf("read existing item: %v", err)
	}
	if content != "existing" {
		t.Fatalf("existing item content = %q, want existing", content)
	}
}

// Edit frames and Send now address one item id: edit_begin pauses a
// queued entry, edit_update validates and reclassifies it in place, and
// send_now moves it to the front without carrying a model.
func TestEditFramesAndSendNowWire(t *testing.T) {
	model := newScriptedModel(t, testprovider.Gate("hold"))
	s := newJournalStack(t, "_superagent")
	entry := registerGatewayProvider(t, s.api, model.URL())
	g := dialGatewayOver(t, s, &gateway.Config{
		ResolveModel:   s.runs.ResolveModel,
		GetAgentThread: s.runs.GetAgentThread,
	})
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")
	modelMap := map[string]string{"id": entry.ID, "provider_id": entry.ProviderID}

	// A parks in the model so B stays queued while the edit frames land.
	aID := sendPrompt(t, conn, "_superagent", "a", "slow", modelMap)
	deadline := time.Now().Add(5 * time.Second)
	for model.ModelCallCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the blocking run never reached the model")
		}
		time.Sleep(10 * time.Millisecond)
	}
	bID := sendPrompt(t, conn, "_superagent", "b", "edit me", modelMap)

	writeFrame(t, conn, map[string]any{
		"type": "edit_begin", "agent_id": "_superagent",
		"data": map[string]any{"item_id": bID},
	})
	res, snapshots := readAdmission(t, conn, bID, true)
	if !res.Accepted || res.ItemID != bID {
		t.Fatalf("edit_begin = %+v, want accepted under %s", res, bID)
	}
	item, snap, ordered := queueItemIn(snapshots, bID, func(it wstypes.QueueItem) bool {
		return it.Status == "paused"
	})
	if !ordered {
		t.Fatalf("edit_begin queue_result arrived before its paused queue_state snapshot: %+v", snapshots)
	}
	if item.PauseReason != "editing" {
		t.Fatalf("pause reason = %q, want editing", item.PauseReason)
	}
	if item.Model == nil || item.Model.ID != entry.ID || item.Model.ProviderID != entry.ProviderID {
		t.Fatalf("paused item model = %+v, want the admitted selection", item.Model)
	}
	if snap.Held {
		t.Fatal("edit_begin must not set the hold")
	}

	// Send now on a paused entry is rejected without state change.
	writeFrame(t, conn, map[string]any{
		"type": "send_now", "agent_id": "_superagent",
		"data": map[string]any{"item_id": bID},
	})
	res, _ = readAdmission(t, conn, bID, false)
	if res.Accepted || res.Error != "item is not queued" || res.ItemID != bID {
		t.Fatalf("send_now on paused entry = %+v, want item is not queued", res)
	}

	// Empty content and bad command arguments are rejected by the same
	// prompt validation as a prompt; the entry stays paused editing.
	for _, tc := range []struct{ content, want string }{
		{"", "prompt is empty"},
		{"/shake extra", "/shake takes no arguments; submit /shake alone"},
	} {
		writeFrame(t, conn, map[string]any{
			"type": "edit_update", "agent_id": "_superagent",
			"data": map[string]any{"item_id": bID, "content": tc.content, "model": nil},
		})
		res, _ = readAdmission(t, conn, bID, false)
		if res.Accepted || res.Error != tc.want || res.ItemID != bID {
			t.Fatalf("edit_update %q = %+v, want %q", tc.content, res, tc.want)
		}
	}
	writeFrame(t, conn, map[string]any{
		"type": "edit_begin", "agent_id": "_superagent",
		"data": map[string]any{"item_id": bID},
	})
	res, snapshots = readAdmission(t, conn, bID, true)
	if !res.Accepted {
		t.Fatalf("edit_begin after rejected updates = %+v, want accepted no-op", res)
	}
	item, _ = expectQueueItem(t, conn, snapshots, bID, func(it wstypes.QueueItem) bool {
		return it.Status == "paused"
	})
	if item.PauseReason != "editing" {
		t.Fatalf("rejected edit_update changed the pause reason to %q", item.PauseReason)
	}

	// A non-null model edit persists on the accepted item before the
	// final default-routing command edit overwrites it.
	writeFrame(t, conn, map[string]any{
		"type": "edit_update", "agent_id": "_superagent",
		"data": map[string]any{
			"item_id": bID, "content": "edited prompt",
			"model": map[string]any{"id": "edited-model", "provider_id": "p-edit"},
		},
	})
	res, snapshots = readAdmission(t, conn, bID, true)
	if !res.Accepted || res.ItemID != bID {
		t.Fatalf("edit_update model = %+v, want accepted", res)
	}
	item, _ = expectQueueItem(t, conn, snapshots, bID, func(it wstypes.QueueItem) bool {
		return it.Status == "queued"
	})
	if item.Content != "edited prompt" || item.Kind != wstypes.QueueItemKindPrompt ||
		item.Model == nil || item.Model.ID != "edited-model" || item.Model.ProviderID != "p-edit" {
		t.Fatalf("model edit queued item = %+v, want edited prompt with edited model", item)
	}
	var editedModelJSON sql.NullString
	if err := g.sqlDB.QueryRow(
		`SELECT model FROM queue_items WHERE id = ?`, bID,
	).Scan(&editedModelJSON); err != nil {
		t.Fatalf("read edited model: %v", err)
	}
	if !editedModelJSON.Valid || !strings.Contains(editedModelJSON.String, `"edited-model"`) ||
		!strings.Contains(editedModelJSON.String, `"p-edit"`) {
		t.Fatalf("edited durable model = %+v, want edited-model/p-edit", editedModelJSON)
	}

	writeFrame(t, conn, map[string]any{
		"type": "edit_begin", "agent_id": "_superagent",
		"data": map[string]any{"item_id": bID},
	})
	res, _ = readAdmission(t, conn, bID, true)
	if !res.Accepted {
		t.Fatalf("edit_begin before command edit = %+v, want accepted", res)
	}

	// A valid edit reclassifies the entry as a command and clears the
	// model to default routing.
	writeFrame(t, conn, map[string]any{
		"type": "edit_update", "agent_id": "_superagent",
		"data": map[string]any{"item_id": bID, "content": "/shake", "model": nil},
	})
	res, snapshots = readAdmission(t, conn, bID, true)
	if !res.Accepted || res.ItemID != bID {
		t.Fatalf("edit_update /shake = %+v, want accepted", res)
	}
	item, _ = expectQueueItem(t, conn, snapshots, bID, func(it wstypes.QueueItem) bool {
		return it.Status == "queued"
	})
	if item.Content != "/shake" || item.Kind != wstypes.QueueItemKindShake || item.Model != nil {
		t.Fatalf("edited queued item = %+v, want /shake command with null model", item)
	}

	// Send now moves the edited entry, interrupts A, and runs it.
	writeFrame(t, conn, map[string]any{
		"type": "send_now", "agent_id": "_superagent",
		"data": map[string]any{"item_id": bID},
	})
	res, _ = readAdmission(t, conn, bID, true)
	if !res.Accepted || res.ItemID != bID {
		t.Fatalf("send_now = %+v, want accepted under %s", res, bID)
	}
	model.OpenGate("hold")
	aTerm := readTerminal(t, conn, aID)
	if aTerm.Outcome != apitypes.ItemStopped {
		t.Fatalf("interrupted run outcome = %q, want stopped", aTerm.Outcome)
	}
	bTerm := readTerminal(t, conn, bID)
	if bTerm.Outcome != apitypes.ItemCompleted || bTerm.ItemKind != wstypes.QueueItemKindShake {
		t.Fatalf("edited command outcome = %q kind %q, want completed shake", bTerm.Outcome, bTerm.ItemKind)
	}

	var content, kind, state string
	var modelJSON sql.NullString
	if err := g.sqlDB.QueryRow(
		`SELECT content, kind, model, state FROM queue_items WHERE id = ?`, bID,
	).Scan(&content, &kind, &modelJSON, &state); err != nil {
		t.Fatalf("read edited item: %v", err)
	}
	if content != "/shake" || kind != wstypes.QueueItemKindShake || modelJSON.Valid || state != "completed" {
		t.Fatalf("edited item row = content %q kind %q model %+v state %q", content, kind, modelJSON, state)
	}
}

// failingUpdateJournal makes the durable edit update fail like a sick
// store; every other journal operation delegates to the real service.
type failingUpdateJournal struct {
	*backend.RunService
	err error
}

func (j *failingUpdateJournal) UpdateAcceptedItem(context.Context, string, string, string, string, *apitypes.ModelEntry) error {
	return j.err
}

// edit_update maps an unexpected journal failure to a stable
// user-facing rejection instead of leaking storage diagnostics, and
// leaves the paused entry and its stored row unchanged.
func TestEditUpdateHidesStorageFailure(t *testing.T) {
	s := newJournalStack(t, "_superagent")
	g := dialGatewayOver(t, s, &gateway.Config{
		// No resolver: the prompt pauses before its start, leaving a
		// paused entry the edit frames can target.
		GetAgentThread: s.runs.GetAgentThread,
		Journal: &failingUpdateJournal{
			RunService: s.runs,
			err:        errors.New("sql: database is locked (detail: secret-table)"),
		},
	})
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")

	itemID := sendPrompt(t, conn, "_superagent", "r1", "hello", nil)
	if errEv := readErrorEvent(t, conn); errEv.RunID != itemID {
		t.Fatalf("error frame run id = %q, want %q", errEv.RunID, itemID)
	}
	_, _ = waitQueueItem(t, conn, itemID, func(it wstypes.QueueItem) bool {
		return it.Status == "paused"
	})

	writeFrame(t, conn, map[string]any{
		"type": "edit_begin", "agent_id": "_superagent",
		"data": map[string]any{"item_id": itemID},
	})
	res, _ := readAdmission(t, conn, itemID, true)
	if !res.Accepted || res.ItemID != itemID {
		t.Fatalf("edit_begin = %+v, want accepted under %s", res, itemID)
	}

	writeFrame(t, conn, map[string]any{
		"type": "edit_update", "agent_id": "_superagent",
		"data": map[string]any{"item_id": itemID, "content": "edited", "model": nil},
	})
	res, _ = readAdmission(t, conn, itemID, false)
	if res.Accepted || res.ItemID != itemID {
		t.Fatalf("edit_update = %+v, want rejection under %s", res, itemID)
	}
	if res.Error != "could not save the edit; try again" {
		t.Fatalf("edit_update error = %q, want stable user-facing rejection", res.Error)
	}
	if strings.Contains(res.Error, "database") || strings.Contains(res.Error, "secret") {
		t.Fatalf("edit_update leaked storage detail: %q", res.Error)
	}

	var content string
	if err := g.sqlDB.QueryRow(`SELECT content FROM queue_items WHERE id = ?`, itemID).Scan(&content); err != nil {
		t.Fatalf("read item content: %v", err)
	}
	if content != "hello" {
		t.Fatalf("failed edit changed stored content to %q, want hello", content)
	}
}

// The sync handshake's ready frame reports the lane: an agent with no
// worker and no work is inactive, not reasoning, and counts only the
// connections registered before this one (the frame is captured before
// the synchronizing connection itself joins).
func TestSyncReadyReportsIdleLane(t *testing.T) {
	g := dialJournalGateway(t, nil, "_superagent")
	conn := g.dial(t)
	ready := syncConn(t, conn, "_superagent")

	if ready.Cursor != headCursor(t, g.runs, "_superagent") {
		t.Fatalf("ready cursor %q is not the committed head", ready.Cursor)
	}
	lane := ready.Lane
	if lane.Active || lane.Working || lane.Reasoning {
		t.Errorf("idle lane must be inactive: %+v", lane)
	}
	if lane.Model != "" {
		t.Errorf("idle lane should report no model, got %q", lane.Model)
	}
	if len(ready.Queue.Items) != 0 || ready.Queue.Held {
		t.Errorf("ready queue should be empty: %+v", ready.Queue)
	}
}

// A sync frame binds the socket to one agent exactly like a prompt: a
// cross-agent frame afterwards is rejected, not a silent re-bind.
func TestSyncBindsAgentLikePrompt(t *testing.T) {
	g := dialJournalGateway(t, nil, "agent-a", "agent-b")
	conn := g.dial(t)
	if ready := syncConn(t, conn, "agent-a"); ready.Cursor == "" {
		t.Fatal("sync_ready should carry a cursor")
	}

	// A prompt for agent B on the same socket is dropped; then a prompt
	// for the bound agent is admitted. The first queue_result to arrive
	// must answer the bound prompt — cross-agent frames, valid or
	// malformed, are never answered and never close the socket.
	foreignID, invalidPromptID, invalidUpdateID := newItemID(), newItemID(), newItemID()
	boundID := newItemID()
	foreign := map[string]bool{
		foreignID:       true,
		invalidPromptID: true,
		invalidUpdateID: true,
		"bad-send-now":  true,
		"bad-edit":      true,
	}
	writeFrame(t, conn, map[string]any{
		"type": "prompt", "agent_id": "agent-b",
		"data": map[string]any{"item_id": foreignID, "content": "hi"},
	})
	writeFrame(t, conn, map[string]any{
		"type": "prompt", "agent_id": "agent-b",
		"data": map[string]any{"item_id": invalidPromptID, "content": "   "},
	})
	writeFrame(t, conn, map[string]any{
		"type": "send_now", "agent_id": "agent-b",
		"data": map[string]any{"item_id": "bad-send-now"},
	})
	writeFrame(t, conn, map[string]any{
		"type": "edit_begin", "agent_id": "agent-b",
		"data": map[string]any{"item_id": "bad-edit"},
	})
	writeFrame(t, conn, map[string]any{
		"type": "edit_update", "agent_id": "agent-b",
		"data": map[string]any{"item_id": invalidUpdateID, "content": "   "},
	})
	writeFrame(t, conn, map[string]any{
		"type": "prompt", "agent_id": "agent-a",
		"data": map[string]any{"item_id": boundID, "content": "hi"},
	})
	for {
		ev := readEvent(t, conn)
		if ev.Type != wstypes.EventTypeQueueResult {
			continue
		}
		res := payload[wstypes.QueueResultEvent](t, ev)
		if foreign[res.ItemID] {
			t.Fatalf("cross-agent frame must not be answered: %+v", res)
		}
		if res.ItemID != boundID {
			continue
		}
		if !res.Accepted {
			t.Fatalf("bound-agent prompt must be accepted, got %+v", res)
		}
		return
	}
}

// The stop frame binds the socket to one agent like every other frame:
// a connection joined to agent B must not stop agent A's active run.
// The pin holds the model mid-stream, sends the cross-agent interrupt,
// and requires A's answer to settle normally.
func TestInterruptBindsAgentLikePrompt(t *testing.T) {
	// The model call is held at the mock until the gate opens: the
	// cross-agent interrupt travels while the model is in flight.
	model := newScriptedModel(t,
		testprovider.Gate("go"),
		testprovider.TextStream("resp", "final_answer", "unstopped"))

	// One registered provider behind the real resolver: the model call
	// runs the registered endpoint, so the interrupt's timing is real.
	s := newJournalStack(t, "agent-a", "agent-b")
	entry := registerGatewayProvider(t, s.api, model.URL())
	g := dialGatewayOver(t, s, &gateway.Config{
		ResolveModel:   s.runs.ResolveModel,
		GetAgentThread: s.runs.GetAgentThread,
	})
	// One gateway, two sockets: connA drives agent A's run, connB is
	// bound to agent B — the cross-agent frame travels one manager.
	connA := g.dial(t)
	connB := g.dial(t)
	syncConn(t, connA, "agent-a")
	syncConn(t, connB, "agent-b")

	// Start agent A's run on connA and wait for the model call.
	itemID := sendPrompt(t, connA, "agent-a", "r1", "hi",
		map[string]string{"id": entry.ID, "provider_id": entry.ProviderID})
	deadline := time.Now().Add(5 * time.Second)
	for model.ModelCallCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("model call never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// connB is bound to agent B: its interrupt for agent A is a
	// cross-agent frame and must be dropped, not forwarded.
	writeFrame(t, connB, map[string]string{"type": "interrupt", "agent_id": "agent-a"})
	model.OpenGate("go")

	// A's run settles normally: the terminal event is a completion
	// carrying the reply, not a stop and not a failure.
	terminal := readTerminal(t, connA, itemID)
	if terminal.Outcome != apitypes.ItemCompleted {
		t.Fatalf("run must settle as completed, got %q (%+v)", terminal.Outcome, terminal.Rows)
	}
	if len(terminal.Rows) == 0 || terminal.Rows[len(terminal.Rows)-1].Content != "unstopped" {
		t.Fatalf("expected the unstopped reply, got %+v", terminal.Rows)
	}
}

// Prompt content is validated at admission: whitespace-only and
// over-length prompts are rejected through queue_result with no queue
// state change, and admitted content is trimmed.
func TestPromptContentValidated(t *testing.T) {
	g := dialJournalGateway(t, nil, "_superagent")
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")

	write := func(itemID, content string) {
		t.Helper()
		writeFrame(t, conn, map[string]any{
			"type": "prompt", "agent_id": "_superagent",
			"data": map[string]any{"item_id": itemID, "content": content},
		})
	}

	wsID := newItemID()
	write(wsID, "   ")
	if res, _ := readAdmission(t, conn, wsID, false); res.Accepted {
		t.Fatalf("whitespace prompt must be rejected, got %+v", res)
	} else if res.Error == "" {
		t.Fatal("rejection must carry a reason")
	}

	longID := newItemID()
	write(longID, strings.Repeat("x", 64<<10+1))
	if res, _ := readAdmission(t, conn, longID, false); res.Accepted {
		t.Fatalf("over-length prompt must be rejected, got %+v", res)
	}

	trimID := newItemID()
	write(trimID, "  hi  ")
	res, snapshots := readAdmission(t, conn, trimID, true)
	if !res.Accepted || res.ItemID != trimID {
		t.Fatalf("trimmable prompt must be accepted under %s, got %+v", trimID, res)
	}
	item, _ := expectQueueItem(t, conn, snapshots, trimID, func(it wstypes.QueueItem) bool {
		return it.Content == "hi"
	})
	if item.Content != "hi" {
		t.Fatalf("admitted content = %q, want trimmed hi", item.Content)
	}
}

// A device arriving mid-run synchronizes into the live conversation:
// the snapshot baseline, then the ready frame with the queue's active
// item and the in-flight prefix, before the chunks still to come. The
// prefix's sequence is what the next chunk continues.
func TestSyncHandshakeMidRunJoinsPrefix(t *testing.T) {
	// One answer in two deltas; the second waits on a gate, so the
	// device below joins while "par " is the whole streamed prefix.
	events := testprovider.MessageItemEvents(0, "msg_1", "final_answer", "par ", "tial")
	events[3].Hold = "mid" // the second delta
	model := newScriptedModel(t, testprovider.Stream(
		append(append([]testprovider.Event{testprovider.CreatedEvent("resp")}, events...),
			testprovider.CompletedEvent("resp", testprovider.Usage{Input: 12, Output: 3}))...))

	// One registered provider behind the real resolver: the run's model
	// call is the registered endpoint's.
	s := newJournalStack(t, "_superagent")
	entry := registerGatewayProvider(t, s.api, model.URL())
	g := dialGatewayOver(t, s, &gateway.Config{
		ResolveModel:   s.runs.ResolveModel,
		GetAgentThread: s.runs.GetAgentThread,
	})
	conn1 := g.dial(t)
	syncConn(t, conn1, "_superagent")

	itemID := sendPrompt(t, conn1, "_superagent", "r1", "hello",
		map[string]string{"id": entry.ID, "provider_id": entry.ProviderID})

	// conn1 confirms the first chunk is on the wire; the prefix is now
	// replayable state.
	var first wstypes.MessageChunkEvent
	for {
		ev := readEvent(t, conn1)
		if ev.Type != wstypes.EventTypeMessageChunk {
			continue
		}
		first = payload[wstypes.MessageChunkEvent](t, ev)
		break
	}
	if first.Delta != "par " || first.Seq != 1 || first.ID != itemID {
		t.Fatalf("unexpected first chunk: %+v", first)
	}

	// conn2 arrives mid-run: the snapshot carries the committed user
	// row at the committed head.
	conn2 := g.dial(t)
	snapEv := syncAnswer(t, conn2, "_superagent", "")
	if snapEv.Type != wstypes.EventTypeSyncSnapshot {
		t.Fatalf("fresh cursor must answer sync_snapshot, got %v", snapEv.Type)
	}
	snap := payload[wstypes.SyncSnapshotEvent](t, snapEv)
	if snap.Cursor != headCursor(t, g.runs, "_superagent") {
		t.Fatalf("snapshot cursor %q is not the committed head", snap.Cursor)
	}
	var page apitypes.ThreadPage
	if err := json.Unmarshal(snap.Page, &page); err != nil {
		t.Fatalf("decoding snapshot page failed: %v", err)
	}
	if page.ThreadID != activeThreadID(t, g.sqlDB, "_superagent") {
		t.Fatalf("snapshot page thread = %q, want the agent's active thread", page.ThreadID)
	}
	if len(page.Items) != 1 || page.Items[0].Role != apitypes.ThreadRoleUser || page.Items[0].Content != "hello" {
		t.Fatalf("snapshot page should carry the committed user row, got %+v", page.Items)
	}

	// The caught-up step ends the handshake with the runtime snapshot:
	// no pending work, and the prefix carries the streamed text, the
	// persisted prompt row identity, and its content.
	readyEv := syncAnswer(t, conn2, "_superagent", snap.Cursor)
	if readyEv.Type != wstypes.EventTypeSyncReady {
		t.Fatalf("caught-up cursor must answer sync_ready, got %v", readyEv.Type)
	}
	ready := payload[wstypes.SyncReadyEvent](t, readyEv)
	if len(ready.Queue.Items) != 0 || ready.Queue.Held {
		t.Fatalf("ready queue should hold no waiting entries: %+v", ready.Queue)
	}
	if ready.Prefix == nil {
		t.Fatal("mid-run ready must carry the in-flight prefix")
	}
	if ready.Prefix.ItemID != itemID || ready.Prefix.Text != "par " || ready.Prefix.LastSeq != 1 {
		t.Fatalf("ready prefix = %+v, want the streamed prefix of %s", ready.Prefix, itemID)
	}
	if ready.Prefix.UserMessageID != page.Items[0].ID {
		t.Fatalf("ready prefix user row %q is not the row the snapshot showed (%q)",
			ready.Prefix.UserMessageID, page.Items[0].ID)
	}
	if ready.Prefix.Content != "hello" {
		t.Fatalf("ready prefix content = %q, want hello", ready.Prefix.Content)
	}
	if !ready.Lane.Working {
		t.Fatalf("ready lane must report the active run: %+v", ready.Lane)
	}

	model.OpenGate("mid")

	// The live remainder follows the prefix: one more chunk continuing
	// the sequence, then the settled answer.
	for {
		ev := readEvent(t, conn2)
		if ev.Type != wstypes.EventTypeMessageChunk {
			continue
		}
		chunk := payload[wstypes.MessageChunkEvent](t, ev)
		if chunk.Delta != "tial" {
			t.Fatalf("expected the streamed remainder, got %q", chunk.Delta)
		}
		if chunk.Seq != 2 {
			t.Fatalf("the live chunk must continue the prefix's sequence, got %d", chunk.Seq)
		}
		break
	}
	terminal := readTerminal(t, conn2, itemID)
	if terminal.Outcome != apitypes.ItemCompleted || len(terminal.Rows) == 0 ||
		terminal.Rows[len(terminal.Rows)-1].Content != "par tial" {
		t.Fatalf("expected the settled answer %q, got %q %+v", "par tial", terminal.Outcome, terminal.Rows)
	}
}

// Server shutdown closes live connections with a GoingAway frame —
// the polite goodbye that tells clients not to reconnect instantly.
// The request context is cancelled mid-connection, exactly what a
// draining server does to its long-lived handlers.
func TestShutdownClosesConnectionsGoingAway(t *testing.T) {
	gw, err := gateway.New(&gateway.Config{}, zerolog.Nop())
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		time.AfterFunc(50*time.Millisecond, cancel)
		gw.ServeHTTP(w, r.WithContext(ctx))
	})
	server := httptest.NewServer(wrapped)
	defer server.Close()

	conn, ctx := dialServer(t, server.URL)

	// The handler's read loop unblocks on the cancelled context and
	// closes with GoingAway; the client sees the close frame.
	var event map[string]any
	err = wsjson.Read(ctx, conn, &event)
	if err == nil {
		t.Fatal("expected a close, got an event")
	}
	if got := coderws.CloseStatus(err); got != coderws.StatusGoingAway {
		t.Fatalf("expected GoingAway close, got status %v (%v)", got, err)
	}
}

// The live lane reports the submitted model while a run is in progress: the
// working broadcast carries it.
func TestLiveLaneReportsModel(t *testing.T) {
	g := dialJournalGateway(t, nil, "_superagent")
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")

	itemID := sendPrompt(t, conn, "_superagent", "r1", "hello", map[string]string{"id": "gpt-4o", "provider_id": "p-1"})
	if itemID == "" {
		t.Fatal("prompt must be admitted")
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		ev := readEvent(t, conn)
		if ev.Type != wstypes.EventTypeLaneStatus {
			continue
		}
		lane := payload[wstypes.LaneStatus](t, ev)
		if lane.Active && lane.Working && lane.Model == "gpt-4o" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("live lane never reported the submitted model: %+v", lane)
		}
	}
}

// TestIdleConnectionSurvivesKeepalive proves the pre-keepalive failure
// mode is gone: a connection that sends nothing stays fully usable far
// past the old 60s read-idle drop, while the ping ticker runs against
// it the whole time (the client auto-pongs; a missed pong closes us).
func TestIdleConnectionSurvivesKeepalive(t *testing.T) {
	interval := 50 * time.Millisecond
	g := dialJournalGateway(t, &gateway.Config{PingInterval: interval}, "_superagent")
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")

	// Idle for many ping cycles — hundreds of pings with no inbound
	// frames from this side.
	time.Sleep(300 * time.Millisecond)

	// Still fully usable: a mutation admits after the idle stretch.
	if itemID := sendPrompt(t, conn, "_superagent", "after-idle", "hi", nil); itemID == "" {
		t.Fatal("prompt after idle was not admitted")
	}
}

// TestDeadPeerReaped proves a peer that stops answering pings without a
// TCP close (half-open: sleep, NAT drop) is closed by the gateway
// within one ping cycle + pong wait.
func TestDeadPeerReaped(t *testing.T) {
	interval := 50 * time.Millisecond
	cfg := &gateway.Config{PingInterval: interval}
	handler, err := gateway.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	// Raw TCP + by-hand upgrade: a real client library would answer the
	// server's pings itself; this peer never reads a byte.
	nc, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatalf("tcp dial failed: %v", err)
	}
	t.Cleanup(func() { _ = nc.Close() })

	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	req := "GET /ws HTTP/1.1\r\n" +
		"Host: " + nc.RemoteAddr().String() + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := nc.Write([]byte(req)); err != nil {
		t.Fatalf("upgrade write failed: %v", err)
	}

	// Read the 101 handshake response, then consume the connected-event
	// frame the handler writes right after accept. From here on this
	// peer never reads a byte — no pongs.
	reader := bufio.NewReader(nc)
	statusLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("handshake read failed: %v", err)
	}
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 upgrade, got %q", statusLine)
	}

	// Server frames are unmasked: 2-byte header + ~66-byte payload.
	if err := nc.SetReadDeadline(time.Now().Add(1 * time.Second)); err != nil {
		t.Fatalf("setting drain deadline failed: %v", err)
	}
	if _, err := io.ReadFull(reader, make([]byte, 96)); err != nil {
		t.Fatalf("draining connected event failed: %v", err)
	}

	// The gateway must reap this silent peer within interval (first
	// ping) + pong wait (interval*10) + slack. The wire meanwhile
	// carries ping frames (opcode 0x9) — only a close frame (0x8) or
	// a FIN counts as reaped.
	reap := interval*12 + time.Second
	if err := nc.SetReadDeadline(time.Now().Add(reap)); err != nil {
		t.Fatalf("setting reap deadline failed: %v", err)
	}
	buf := make([]byte, 64)
	for {
		n, rerr := nc.Read(buf)
		if rerr != nil {
			if errors.Is(rerr, os.ErrDeadlineExceeded) {
				t.Fatal("dead peer not reaped in time")
			}
			break // EOF counts as reaped
		}
		if n == 0 {
			continue
		}
		if opcode := buf[0] & 0x0f; opcode == 0x8 {
			break // close frame: reaped
		}
	}
}

// Submission classification at the wire boundary: a recognized
// command with arguments is rejected and changes no queue state, an
// exact command admits as a command, and slash text that names no
// command is an ordinary prompt.
func TestCommandAdmission(t *testing.T) {
	g := dialJournalGateway(t, nil, "_superagent")
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")

	write := func(content string) string {
		t.Helper()
		itemID := newItemID()
		writeFrame(t, conn, map[string]any{
			"type": "prompt", "agent_id": "_superagent",
			"data": map[string]any{"item_id": itemID, "content": content},
		})
		return itemID
	}
	// kindOf reports the kind of the item carrying content in one queue
	// snapshot's waiting list.
	kindOf := func(snapshot wstypes.QueueStateEvent, content string) (string, bool) {
		for _, item := range snapshot.Items {
			if item.Content == content {
				return item.Kind, true
			}
		}
		return "", false
	}
	// admittedKind admits one prompt and reads its snapshot kind.
	// Every item carries one — there is no zero-value spelling.
	admittedKind := func(content string) string {
		t.Helper()
		itemID := write(content)
		res, snapshots := readAdmission(t, conn, itemID, true)
		if !res.Accepted || res.ItemID != itemID {
			t.Fatalf("prompt %q must be accepted under %s, got %+v", content, itemID, res)
		}
		for {
			for _, snapshot := range snapshots {
				kind, found := kindOf(snapshot, content)
				if !found {
					continue
				}
				if kind == "" {
					t.Fatalf("item %q carries no kind", content)
				}
				return kind
			}
			snapshots = nil
			ev := readEvent(t, conn)
			if ev.Type != wstypes.EventTypeQueueState {
				continue
			}
			snapshots = append(snapshots, payload[wstypes.QueueStateEvent](t, ev))
		}
	}

	// Arguments — after a space or a newline — reject the command: it
	// is a bare switch, never a switch with a prompt.
	for _, tc := range []struct{ content, want string }{
		{"/new now", "/new takes no arguments; submit /new alone"},
		{"/reset extra", "/reset takes no arguments; submit /reset alone"},
		{"/new\nnow", "/new takes no arguments; submit /new alone"},
	} {
		itemID := write(tc.content)
		res, _ := readAdmission(t, conn, itemID, false)
		if res.Accepted {
			t.Fatalf("%q must be rejected, got %+v", tc.content, res)
		}
		if res.Error != tc.want {
			t.Fatalf("%q rejection reason = %q, want %q", tc.content, res.Error, tc.want)
		}
	}

	// /shake and /compact carry the same no-argument contract, spelled
	// with their own names in the rejection.
	shakeArgs := write("/shake now")
	if res, _ := readAdmission(t, conn, shakeArgs, false); res.Accepted ||
		res.Error != "/shake takes no arguments; submit /shake alone" {
		t.Fatalf("/shake now = %+v, want its own command-argument rejection", res)
	}
	compactArgs := write("/compact now")
	if res, _ := readAdmission(t, conn, compactArgs, false); res.Accepted ||
		res.Error != "/compact takes no arguments; submit /compact alone" {
		t.Fatalf("/compact now = %+v, want its own command-argument rejection", res)
	}

	// Only the exact spellings are commands: unknown slash text, a
	// case variant, a longer word, and embedded text are prompts.
	for _, content := range []string{"/n", "/New", "/newer", "hi I want /new", "/compaction"} {
		if kind := admittedKind(content); kind != wstypes.QueueItemKindPrompt {
			t.Fatalf("%q kind = %q, want prompt", content, kind)
		}
	}

	// The exact spelling admits as a command item.
	if kind := admittedKind("/new"); kind != wstypes.QueueItemKindNewThread {
		t.Fatalf("/new kind = %q, want new_thread", kind)
	}
	if kind := admittedKind("/shake"); kind != wstypes.QueueItemKindShake {
		t.Fatalf("/shake kind = %q, want shake", kind)
	}
	if kind := admittedKind("/compact"); kind != wstypes.QueueItemKindCompact {
		t.Fatalf("/compact kind = %q, want compact", kind)
	}
}

// The handshake's full ordering: a fresh connection with no cursor
// receives the snapshot baseline at the committed head; a reconnecting
// cursor receives one batch per request — only what it missed, in
// position order, byte-equal with the journal's own replay — and the
// caught-up request ends in sync_ready at the head.
func TestSyncHandshakeSnapshotThenBatchesThenReady(t *testing.T) {
	llm := scriptedLLM(t, "answer-1", "answer-2", "answer-3")
	s := newJournalStack(t, "_superagent")
	entry := registerGatewayProvider(t, s.api, llm.URL())
	g := dialGatewayOver(t, s, &gateway.Config{
		ResolveModel:   s.runs.ResolveModel,
		GetAgentThread: s.runs.GetAgentThread,
	})
	conn1 := g.dial(t)
	syncConn(t, conn1, "_superagent")

	// Three committed runs; the checkpoint after the first is the
	// reconnecting client's stored cursor.
	driveRun(t, conn1, "_superagent", "t1", "one",
		map[string]string{"id": entry.ID, "provider_id": entry.ProviderID})
	midCursor := headCursor(t, g.runs, "_superagent")
	driveRun(t, conn1, "_superagent", "t2", "two",
		map[string]string{"id": entry.ID, "provider_id": entry.ProviderID})

	// A fresh device with no cursor: the snapshot names the committed
	// head and carries the newest display page.
	conn2 := g.dial(t)
	snapEv := syncAnswer(t, conn2, "_superagent", "")
	if snapEv.Type != wstypes.EventTypeSyncSnapshot {
		t.Fatalf("fresh cursor must answer sync_snapshot, got %v", snapEv.Type)
	}
	snap := payload[wstypes.SyncSnapshotEvent](t, snapEv)
	if snap.Cursor != headCursor(t, g.runs, "_superagent") {
		t.Fatalf("snapshot cursor %q is not the committed head", snap.Cursor)
	}
	var page apitypes.ThreadPage
	if err := json.Unmarshal(snap.Page, &page); err != nil {
		t.Fatalf("decoding snapshot page failed: %v", err)
	}
	if len(page.Items) != 4 {
		t.Fatalf("snapshot page should carry both runs' rows, got %+v", page.Items)
	}
	for i, want := range []struct {
		role    apitypes.ThreadRole
		content string
	}{
		{apitypes.ThreadRoleUser, "one"},
		{apitypes.ThreadRoleAssistant, "answer-1"},
		{apitypes.ThreadRoleUser, "two"},
		{apitypes.ThreadRoleAssistant, "answer-2"},
	} {
		if page.Items[i].Role != want.role || page.Items[i].Content != want.content {
			t.Fatalf("snapshot row %d = %s %q, want %s %q", i, page.Items[i].Role, page.Items[i].Content, want.role, want.content)
		}
	}

	// The reconnecting client at midCursor receives only what it
	// missed: run two's batch, equal with the journal's replay.
	batchEv := syncAnswer(t, conn2, "_superagent", midCursor)
	if batchEv.Type != wstypes.EventTypeSyncBatch {
		t.Fatalf("stale cursor must answer sync_batch, got %v", batchEv.Type)
	}
	batch := payload[wstypes.LifecycleBatchEvent](t, batchEv)
	// One batch answers the whole retained remainder: the comparison
	// below is against every event after the cursor.
	replayed := decodeEvents(t, batch.Events)
	if !reflect.DeepEqual(replayed, journalEvents(t, g.runs, "_superagent", 3)) {
		t.Fatalf("replayed batch %+v is not the journal's committed history after position 3", replayed)
	}

	// Another run commits while the device is between requests: the
	// next sync answers another batch, still only what is missing.
	driveRun(t, conn1, "_superagent", "t3", "three",
		map[string]string{"id": entry.ID, "provider_id": entry.ProviderID})
	batchEv2 := syncAnswer(t, conn2, "_superagent", batch.Cursor)
	if batchEv2.Type != wstypes.EventTypeSyncBatch {
		t.Fatalf("cursor behind the head must answer sync_batch, got %v", batchEv2.Type)
	}
	batch2 := payload[wstypes.LifecycleBatchEvent](t, batchEv2)
	replayed = append(replayed, decodeEvents(t, batch2.Events)...)

	// The concatenated batches equal the committed history in position
	// order — exactly what the client missed and nothing more.
	if !reflect.DeepEqual(replayed, journalEvents(t, g.runs, "_superagent", 3)) {
		t.Fatalf("concatenated replay %+v is not the committed history after position 3", replayed)
	}
	for i := 1; i < len(replayed); i++ {
		if replayed[i-1].Pos >= replayed[i].Pos {
			t.Fatalf("replayed positions are not strictly increasing: %d then %d", replayed[i-1].Pos, replayed[i].Pos)
		}
	}

	// Caught up: the next request ends the handshake at the head.
	readyEv := syncAnswer(t, conn2, "_superagent", batch2.Cursor)
	if readyEv.Type != wstypes.EventTypeSyncReady {
		t.Fatalf("caught-up cursor must answer sync_ready, got %v", readyEv.Type)
	}
	ready := payload[wstypes.SyncReadyEvent](t, readyEv)
	if ready.Cursor != headCursor(t, g.runs, "_superagent") {
		t.Fatalf("ready cursor %q is not the committed head %q", ready.Cursor, headCursor(t, g.runs, "_superagent"))
	}
}

// A second connection that appears only after a run committed still
// receives that run's events from the journal alone — the
// commit-without-broadcast gap closes on the recovering side.
func TestSecondConnectionReceivesCommittedEventsFromJournal(t *testing.T) {
	llm := scriptedLLM(t, "answer-1")
	s := newJournalStack(t, "_superagent")
	entry := registerGatewayProvider(t, s.api, llm.URL())
	g := dialGatewayOver(t, s, &gateway.Config{
		ResolveModel:   s.runs.ResolveModel,
		GetAgentThread: s.runs.GetAgentThread,
	})
	conn1 := g.dial(t)
	syncConn(t, conn1, "_superagent")
	terminal := driveRun(t, conn1, "_superagent", "t1", "hello",
		map[string]string{"id": entry.ID, "provider_id": entry.ProviderID})
	itemID := terminal.ItemID

	// The device's stored cursor predates the run, so recovery replays
	// the whole transaction history instead of a display snapshot.
	conn2 := g.dial(t)
	batchEv := syncAnswer(t, conn2, "_superagent", cursorAt(t, g.runs, "_superagent", 0))
	if batchEv.Type != wstypes.EventTypeSyncBatch {
		t.Fatalf("cursor behind the head must answer sync_batch, got %v", batchEv.Type)
	}
	batch := payload[wstypes.LifecycleBatchEvent](t, batchEv)
	events := decodeEvents(t, batch.Events)
	if !reflect.DeepEqual(events, journalEvents(t, g.runs, "_superagent", 0)) {
		t.Fatalf("replayed batch %+v is not the journal's committed history", events)
	}
	if len(events) != 3 {
		t.Fatalf("one completed run journals three events, got %d", len(events))
	}
	wantKinds := []string{
		apitypes.LifecycleItemAccepted,
		apitypes.LifecycleItemStarted,
		apitypes.LifecycleItemFinished,
	}
	for i, kind := range wantKinds {
		if events[i].Kind != kind {
			t.Fatalf("event %d is %q, want %q", i, events[i].Kind, kind)
		}
		if events[i].ItemID != itemID {
			t.Fatalf("event %d names item %q, want %q", i, events[i].ItemID, itemID)
		}
	}
	if events[0].Content != "hello" || events[0].ItemKind != wstypes.QueueItemKindPrompt {
		t.Fatalf("acceptance event = %+v, want the submitted prompt", events[0])
	}
	if events[1].UserMessageID == "" || len(events[1].Rows) != 1 ||
		events[1].Rows[0].Role != apitypes.ThreadRoleUser || events[1].Rows[0].Content != "hello" {
		t.Fatalf("start event = %+v, want the committed user row", events[1])
	}
	if events[2].Outcome != apitypes.ItemCompleted || len(events[2].Rows) != 1 ||
		events[2].Rows[0].Content != "answer-1" {
		t.Fatalf("terminal event = %+v, want the committed answer", events[2])
	}

	// Recovery then reaches the live state at the committed head, and
	// the feed stays quiet — nothing else was missed.
	ready, _ := syncHandshake(t, conn2, "_superagent", batch.Cursor)
	if ready.Cursor != headCursor(t, g.runs, "_superagent") {
		t.Fatalf("ready cursor %q is not the committed head", ready.Cursor)
	}
	drainSilent(t, conn2, 150*time.Millisecond)
}

// Mutations before sync_ready are rejected: a peer that has not
// finished recovery cannot act on a conversation it has not yet seen.
// Prompts and send_now answers carry the not-synchronized rejection;
// an interrupt is dropped; after the handshake the same mutations are
// admitted.
func TestMutationsBeforeSyncRejected(t *testing.T) {
	g := dialJournalGateway(t, nil, "_superagent")
	conn := g.dial(t)

	promptID := newItemID()
	writeFrame(t, conn, map[string]any{
		"type": "prompt", "agent_id": "_superagent",
		"data": map[string]any{"item_id": promptID, "content": "hi"},
	})
	res, _ := readAdmission(t, conn, promptID, false)
	if res.Accepted {
		t.Fatalf("prompt before sync_ready must be rejected, got %+v", res)
	}
	if res.Error != "not synchronized; retry once the connection is live" {
		t.Fatalf("rejection reason = %q, want the not-synchronized message", res.Error)
	}

	sendID := newItemID()
	writeFrame(t, conn, map[string]any{
		"type": "send_now", "agent_id": "_superagent",
		"data": map[string]any{"item_id": sendID},
	})
	res, _ = readAdmission(t, conn, sendID, false)
	if res.Accepted || res.Error != "not synchronized; retry once the connection is live" {
		t.Fatalf("send_now before sync_ready must be rejected, got %+v", res)
	}

	// The interrupt is dropped entirely — no reply, no effect.
	writeFrame(t, conn, map[string]string{"type": "interrupt", "agent_id": "_superagent"})

	// The connection remains usable: the handshake completes and the
	// same mutation is admitted afterwards. The run fails for the
	// missing resolver — a failure, not a stop, proving the dropped
	// interrupt never armed: the transient error frame names the cause.
	syncConn(t, conn, "_superagent")
	itemID := sendPrompt(t, conn, "_superagent", "r3", "hi", nil)
	errEv := readErrorEvent(t, conn)
	if errEv.RunID != itemID {
		t.Fatalf("post-sync run id = %q, want %q", errEv.RunID, itemID)
	}
	if errEv.Message != "no model resolver configured" {
		t.Fatalf("post-sync failure = %q, want the missing resolver named", errEv.Message)
	}
}

// An unusable cursor — malformed, from a foreign history, or ahead of
// the committed head — answers the authoritative snapshot instead of a
// replay, never disclosing this database's positions.
func TestSyncUnusableCursorAnswersSnapshot(t *testing.T) {
	llm := scriptedLLM(t, "answer-1")
	s := newJournalStack(t, "_superagent")
	entry := registerGatewayProvider(t, s.api, llm.URL())
	g := dialGatewayOver(t, s, &gateway.Config{
		ResolveModel:   s.runs.ResolveModel,
		GetAgentThread: s.runs.GetAgentThread,
	})
	conn1 := g.dial(t)
	syncConn(t, conn1, "_superagent")
	driveRun(t, conn1, "_superagent", "t1", "hello",
		map[string]string{"id": entry.ID, "provider_id": entry.ProviderID})
	head := headCursor(t, g.runs, "_superagent")

	conn2 := g.dial(t)
	ask := func(cursor string) wstypes.SyncSnapshotEvent {
		t.Helper()
		writeFrame(t, conn2, map[string]any{
			"type": "sync", "agent_id": "_superagent",
			"data": map[string]any{"cursor": cursor},
		})
		ev := readEvent(t, conn2)
		if ev.Type != wstypes.EventTypeSyncSnapshot {
			t.Fatalf("cursor %q must answer sync_snapshot, got %v", cursor, ev.Type)
		}
		return payload[wstypes.SyncSnapshotEvent](t, ev)
	}
	for _, tc := range []struct {
		name   string
		cursor string
	}{
		{"malformed", "not-a-cursor"},
		{"foreign history", backend.FormatCursor("0f3b1e68-0000-4000-8000-000000000000", 1)},
		{"ahead of head", cursorAt(t, g.runs, "_superagent", 1<<20)},
	} {
		snap := ask(tc.cursor)
		if snap.Cursor != head {
			t.Fatalf("%s: snapshot cursor %q is not the committed head %q", tc.name, snap.Cursor, head)
		}
	}
}

// racingJournal injects one journal commit between the client's last
// replay batch and the hand-off — exactly the window the ready gap
// must close. Everything else delegates to the real service.
type racingJournal struct {
	*backend.RunService
	agentID string
	// atPos arms the race; -1 keeps it disarmed (journal positions are
	// never negative).
	atPos int64
	fired bool
}

func (j *racingJournal) ReplayAfter(ctx context.Context, agentID, historyID string, afterPos int64, limit int) (*backend.JournalPage, error) {
	if agentID == j.agentID && !j.fired && afterPos == j.atPos {
		j.fired = true
		// An event commits after the client's last batch but before
		// the hand-off could claim readiness at that position.
		if _, err := j.AcceptItem(ctx, agentID, "race-item", "raced", wstypes.QueueItemKindPrompt, nil); err != nil {
			return nil, err
		}
	}
	return j.RunService.ReplayAfter(ctx, agentID, historyID, afterPos, limit)
}

// Gap-free hand-off: an event committed between the reconnecting
// client's last batch and its readiness claim is delivered as another
// batch — never skipped by a ready frame that would leave the client
// behind the head. The race is driven deterministically by committing
// inside the replay step the hand-off follows.
func TestSyncHandOffClosesCommitGap(t *testing.T) {
	llm := scriptedLLM(t, "answer-1", "answer-2", "answer-3")
	s := newJournalStack(t, "_superagent")
	entry := registerGatewayProvider(t, s.api, llm.URL())
	race := &racingJournal{RunService: s.runs, agentID: "_superagent", atPos: -1}
	g := dialGatewayOver(t, s, &gateway.Config{
		Journal:        race,
		ResolveModel:   s.runs.ResolveModel,
		GetAgentThread: s.runs.GetAgentThread,
	})

	conn1 := g.dial(t)
	syncConn(t, conn1, "_superagent")
	driveRun(t, conn1, "_superagent", "t1", "one",
		map[string]string{"id": entry.ID, "provider_id": entry.ProviderID})
	driveRun(t, conn1, "_superagent", "t2", "two",
		map[string]string{"id": entry.ID, "provider_id": entry.ProviderID})
	driveRun(t, conn1, "_superagent", "t3", "three",
		map[string]string{"id": entry.ID, "provider_id": entry.ProviderID})

	// The client reconnects from zero; the next caught-up probe races a
	// fresh commit.
	_, head, _, err := s.runs.JournalStatus(context.Background(), "_superagent")
	if err != nil {
		t.Fatalf("journal status failed: %v", err)
	}
	race.atPos = head

	conn2 := g.dial(t)
	batchEv := syncAnswer(t, conn2, "_superagent", cursorAt(t, s.runs, "_superagent", 0))
	if batchEv.Type != wstypes.EventTypeSyncBatch {
		t.Fatalf("cursor behind the head must answer sync_batch, got %v", batchEv.Type)
	}
	batch := payload[wstypes.LifecycleBatchEvent](t, batchEv)
	replayed := decodeEvents(t, batch.Events)

	// The caught-up step would hand off — but an event just committed,
	// so the answer is another batch carrying it, not a ready frame.
	racedEv := syncAnswer(t, conn2, "_superagent", batch.Cursor)
	if racedEv.Type != wstypes.EventTypeSyncBatch {
		t.Fatalf("a commit racing the hand-off must answer sync_batch, got %v", racedEv.Type)
	}
	raced := payload[wstypes.LifecycleBatchEvent](t, racedEv)
	racedEvents := decodeEvents(t, raced.Events)
	if len(racedEvents) != 1 || racedEvents[0].Kind != apitypes.LifecycleItemAccepted || racedEvents[0].ItemID != "race-item" {
		t.Fatalf("the racing batch should carry exactly the raced acceptance, got %+v", racedEvents)
	}
	replayed = append(replayed, racedEvents...)

	// Nothing was lost: the concatenated batches are the committed
	// history in position order.
	if !reflect.DeepEqual(replayed, journalEvents(t, s.runs, "_superagent", 0)) {
		t.Fatalf("concatenated replay %+v is not the committed history", replayed)
	}

	// The next step is genuinely caught up and ends at the head.
	readyEv := syncAnswer(t, conn2, "_superagent", raced.Cursor)
	if readyEv.Type != wstypes.EventTypeSyncReady {
		t.Fatalf("caught-up cursor must answer sync_ready, got %v", readyEv.Type)
	}
	ready := payload[wstypes.SyncReadyEvent](t, readyEv)
	if ready.Cursor != headCursor(t, s.runs, "_superagent") {
		t.Fatalf("ready cursor %q is not the committed head %q", ready.Cursor, headCursor(t, s.runs, "_superagent"))
	}
}

// failingReplay wraps the real journal with a ReplayAfter that always
// errors — an unexpected store failure, not a classified cursor.
type failingReplay struct {
	*backend.RunService
	err error
}

func (j *failingReplay) ReplayAfter(context.Context, string, string, int64, int) (*backend.JournalPage, error) {
	return nil, j.err
}

// An unexpected replay failure is answered and the connection closes:
// never a socket left open in 'syncing', silently stuck.
func TestSyncReplayFailureAnswersAndCloses(t *testing.T) {
	s := newJournalStack(t, "_superagent")
	history, _, _, err := s.runs.JournalStatus(context.Background(), "_superagent")
	if err != nil {
		t.Fatalf("journal status: %v", err)
	}
	g := dialGatewayOver(t, s, &gateway.Config{
		Journal: &failingReplay{RunService: s.runs, err: errors.New("disk on fire")},
	})
	conn := g.dial(t)
	writeFrame(t, conn, map[string]any{
		"type": "sync", "agent_id": "_superagent",
		"data": map[string]any{"cursor": backend.FormatCursor(history, 0)},
	})
	ev := readEvent(t, conn)
	if ev.Type != wstypes.EventTypeError {
		t.Fatalf("replay failure must answer an error frame, got %v", ev.Type)
	}
	if got := payload[wstypes.ErrorEvent](t, ev).Message; got != "sync failed: disk on fire" {
		t.Fatalf("error message = %q, want the failure surfaced", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var dead wstypes.Event
	if err := wsjson.Read(ctx, conn, &dead); err == nil {
		t.Fatal("the connection must close after a sync failure")
	}
}

// TestStopSubagentTaskFrameKeepsTheSocketOpen: a synchronized socket's
// stop_subagent_task frame for an unknown execution id — or a malformed
// payload — is answered by nothing and closes nothing; the socket goes
// on serving its own frames.
func TestStopSubagentTaskFrameKeepsTheSocketOpen(t *testing.T) {
	s := newJournalStack(t, "_superagent")
	g := dialGatewayOver(t, s, &gateway.Config{GetAgentThread: s.runs.GetAgentThread})
	conn := g.dial(t)
	syncConn(t, conn, "_superagent")

	writeFrame(t, conn, map[string]any{
		"type": "stop_subagent_task", "agent_id": "_superagent",
		"data": map[string]any{"execution_id": "nope"},
	})
	writeFrame(t, conn, map[string]any{
		"type": "stop_subagent_task", "agent_id": "_superagent",
		"data": map[string]any{"execution_id": 7},
	})

	itemID := sendPrompt(t, conn, "_superagent", "r1", "hello", nil)
	errEv := readErrorEvent(t, conn)
	if errEv.RunID != itemID {
		t.Fatalf("error frame run id = %q, want the submitted item %q", errEv.RunID, itemID)
	}
}
