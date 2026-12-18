package memories

// The durable delivery queue: enqueue once per destination bank,
// ordered append submissions, coalescing of unsent rows, and recovery
// that never duplicates or redirects work.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/memory"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

func delivererForTest(t *testing.T, baseURL string, mode apitypes.MemoryMode) (*Deliverer, *sql.DB, *Banks) {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	conn := func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return baseURL, "", mode, nil
	}
	d := NewDeliverer(sqlDB, conn, zerolog.Nop())
	return d, sqlDB, NewBanks(sqlDB)
}

func countRows(t *testing.T, sqlDB *sql.DB, where string, args ...any) int {
	t.Helper()
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM memory_deliveries WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func messages(ids ...string) string {
	var out []TurnMessage
	for _, id := range ids {
		out = append(out, TurnMessage{ID: id, Role: "user", Text: "text " + id, Timestamp: "2026-12-01T00:00:00Z"})
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// messagesWithText builds a one-message conversation array with the
// given text, for submission-size tests.
func messagesWithText(id, text string) string {
	b, _ := json.Marshal([]TurnMessage{{ID: id, Role: "user", Text: text, Timestamp: "2026-12-01T00:00:00Z"}})
	return string(b)
}

// frontWithBankHook serves target behind a new URL and runs hook once,
// on the first bank create a pass makes: the moment between a pass's
// destination lookup and its merge.
func frontWithBankHook(t *testing.T, target *fakeHindsight, hook func()) string {
	t.Helper()
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			once.Do(hook)
		}
		body, _ := io.ReadAll(r.Body)
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target.url()+r.URL.Path, bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		for k, vs := range r.Header {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// retainedTexts lists the message texts a server's retain bodies
// carried, one per line.
func retainedTexts(t *testing.T, f *fakeHindsight) string {
	t.Helper()
	var out []string
	for _, body := range f.retainBodies(t) {
		items, _ := body["items"].([]any)
		for _, it := range items {
			content, _ := it.(map[string]any)["content"].(string)
			var msgs []TurnMessage
			if err := json.Unmarshal([]byte(content), &msgs); err != nil {
				t.Fatalf("decode retained content: %v", err)
			}
			for _, m := range msgs {
				out = append(out, m.Text)
			}
		}
	}
	return strings.Join(out, "\n")
}

func enqueue(t *testing.T, d *Deliverer, itemID, trigger, docID string, ids ...string) {
	t.Helper()
	if err := d.Enqueue(context.Background(), EnqueueRequest{
		AgentID: "a", Trigger: trigger, ItemID: itemID, Source: SourceConversation,
		DocumentID: docID, Messages: messages(ids...),
	}); err != nil {
		t.Fatalf("enqueue %s: %v", itemID, err)
	}
}

// One enqueue reads the setup once: the caller's read is the
// operation's read.
func TestEnqueueReadsTheSetupOnce(t *testing.T) {
	fake := newFakeHindsight(t)
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	var reads atomic.Int32
	conn := func(context.Context) (string, string, apitypes.MemoryMode, error) {
		reads.Add(1)
		return fake.url(), "", apitypes.MemoryModeExternal, nil
	}
	d := NewDeliverer(sqlDB, conn, zerolog.Nop())
	insertUserRow(t, sqlDB, "u1", "a", "item-1", "just input", 1000)
	insertAssistantRow(t, sqlDB, "a1", "a", "item-1", "final answer", 1100)

	if err := d.EnqueueConversation(context.Background(), "a", TriggerAgent, "item-1", "doc-1"); err != nil {
		t.Fatalf("enqueue conversation: %v", err)
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("conversation setup reads = %d, want 1", got)
	}

	reads.Store(0)
	if _, err := d.EnqueueSave(context.Background(), "a", TriggerAgent, "fact", "", ""); err != nil {
		t.Fatalf("enqueue save: %v", err)
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("save setup reads = %d, want 1", got)
	}
	if n := countRows(t, sqlDB, "1 = 1"); n != 2 {
		t.Fatalf("rows = %d, want one conversation row and one save row", n)
	}
}

func TestEnqueueIsIdempotentPerBank(t *testing.T) {
	d, sqlDB, _ := delivererForTest(t, "http://unused", apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerUser, "doc-1", "u1", "a1")
	enqueue(t, d, "item-1", TriggerUser, "doc-1", "u1", "a1")
	if n := countRows(t, sqlDB, "item_id = 'item-1'"); n != 2 {
		t.Fatalf("rows = %d, want 2 (one per bank, repeat ignored)", n)
	}
}

func TestEnqueueRoutesByTrigger(t *testing.T) {
	d, sqlDB, _ := delivererForTest(t, "http://unused", apitypes.MemoryModeExternal)
	enqueue(t, d, "u-item", TriggerUser, "doc-u", "u1")
	enqueue(t, d, "a-item", TriggerAgent, "doc-a", "a1")
	enqueue(t, d, "r-item", TriggerRun, "doc-r", "r1")

	if n := countRows(t, sqlDB, "item_id = 'u-item'"); n != 2 {
		t.Errorf("user trigger rows = %d, want user + agent bank", n)
	}
	if n := countRows(t, sqlDB, "item_id = 'a-item'"); n != 1 {
		t.Errorf("agent trigger rows = %d, want agent bank only", n)
	}
	if n := countRows(t, sqlDB, "item_id = 'r-item'"); n != 1 {
		t.Errorf("run trigger rows = %d, want agent bank only", n)
	}
}

func TestEnqueueOffIsNoop(t *testing.T) {
	d, sqlDB, _ := delivererForTest(t, "", apitypes.MemoryModeOff)
	enqueue(t, d, "item-1", TriggerUser, "doc-1", "u1")
	if n := countRows(t, sqlDB, "1 = 1"); n != 0 {
		t.Fatalf("rows = %d, want none while memory is off", n)
	}
}

func TestSubmitSendsOneAppendItemPerBankWithOperationID(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerUser, "doc-1", "u1", "a1")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	bodies := fake.retainBodies(t)
	if len(bodies) != 2 {
		t.Fatalf("retains = %d, want one per bank", len(bodies))
	}
	for _, body := range bodies {
		if body["async"] != true {
			t.Errorf("async = %v, want true", body["async"])
		}
		opID, _ := body["operation_id"].(string)
		if _, err := uuid.Parse(opID); err != nil {
			t.Errorf("operation_id %q is not a UUID", opID)
		}
		items, _ := body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("items = %d, want exactly one", len(items))
		}
		item, _ := items[0].(map[string]any)
		if item["update_mode"] != "append" {
			t.Errorf("update_mode = %v, want append", item["update_mode"])
		}
		if item["document_id"] != "doc-1" {
			t.Errorf("document_id = %v, want doc-1", item["document_id"])
		}
		encoded, ok := item["content"].(string)
		if !ok {
			t.Fatalf("content = %T, want a JSON string", item["content"])
		}
		var content []TurnMessage
		if err := json.Unmarshal([]byte(encoded), &content); err != nil || len(content) != 2 {
			t.Errorf("content = %v, want the conversation array with two messages", encoded)
		}
	}
	if n := countRows(t, sqlDB, "state = 'accepted'"); n != 2 {
		t.Fatalf("accepted rows = %d, want 2", n)
	}
}

func TestCoalescesUnsentRowsIntoOneAppend(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	bodies := fake.retainBodies(t)
	if len(bodies) != 1 {
		t.Fatalf("retains = %d, want one coalesced submit", len(bodies))
	}
	items, _ := bodies[0]["items"].([]any)
	item, _ := items[0].(map[string]any)
	encoded, _ := item["content"].(string)
	var content []map[string]any
	if err := json.Unmarshal([]byte(encoded), &content); err != nil || len(content) != 2 {
		t.Fatalf("coalesced content has %d messages, want 2: %v", len(content), item["content"])
	}
	first, second := content[0], content[1]
	if first["id"] != "u1" || second["id"] != "u2" {
		t.Errorf("coalesced order = %v, %v; want u1 then u2", first["id"], second["id"])
	}
	var coalesced int
	if err := sqlDB.QueryRow(
		`SELECT COUNT(*) FROM memory_deliveries WHERE coalesced_into IS NOT NULL AND state = 'done'`,
	).Scan(&coalesced); err != nil {
		t.Fatalf("count coalesced: %v", err)
	}
	if coalesced != 1 {
		t.Fatalf("coalesced rows = %d, want 1 retained as done", coalesced)
	}
}

func TestLostAckReplaysSameOperationWithoutNewWork(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")

	fake.mu.Lock()
	fake.loseAckNext = true
	fake.mu.Unlock()
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("first cycle: %v", err)
	}
	// The acknowledgement was lost; the row must still be pending under
	// its original operation id.
	if n := countRows(t, sqlDB, "state = 'pending'"); n != 1 {
		t.Fatalf("pending rows after lost ack = %d, want 1", n)
	}

	var opID string
	if err := sqlDB.QueryRow(`SELECT operation_id FROM memory_deliveries`).Scan(&opID); err != nil {
		t.Fatalf("read op id: %v", err)
	}
	// Make backoff immediate, then replay.
	if err := d.retryNow(context.Background()); err != nil {
		t.Fatalf("retry now: %v", err)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("second cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'accepted'"); n != 1 {
		t.Fatalf("accepted rows = %d, want 1 after replay", n)
	}
	fake.mu.Lock()
	ops := len(fake.ops)
	fake.mu.Unlock()
	if ops != 1 {
		t.Fatalf("provider operations = %d, want 1 (same id reused)", ops)
	}
}

func TestConflictMarksFailed(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	fake.mu.Lock()
	fake.conflictNext = true
	fake.mu.Unlock()

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'failed'"); n != 1 {
		t.Fatalf("failed rows = %d, want 1 (never guess on 409)", n)
	}
}

func TestFailedOperationRetriesThenCompletes(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("submit cycle: %v", err)
	}

	var opID string
	if err := sqlDB.QueryRow(`SELECT operation_id FROM memory_deliveries`).Scan(&opID); err != nil {
		t.Fatalf("read op: %v", err)
	}
	fake.setOpStatus("", opID, "failed")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("poll cycle: %v", err)
	}
	if fake.retryCount() != 1 {
		t.Fatalf("retry calls = %d, want 1", fake.retryCount())
	}
	if n := countRows(t, sqlDB, "state = 'accepted'"); n != 1 {
		t.Fatalf("row left accepted while retry runs")
	}

	fake.setOpStatus("", opID, "completed")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("final poll: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'done'"); n != 1 {
		t.Fatalf("done rows = %d, want 1", n)
	}
}

func TestRestartReconcilesBeforeSubmitting(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("submit: %v", err)
	}
	var opID string
	if err := sqlDB.QueryRow(`SELECT operation_id FROM memory_deliveries`).Scan(&opID); err != nil {
		t.Fatalf("read op: %v", err)
	}
	fake.setOpStatus("", opID, "completed")

	// A fresh deliverer (restart) reconciles the accepted row to done
	// without resubmitting it.
	d2 := NewDeliverer(sqlDB, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return fake.url(), "", apitypes.MemoryModeExternal, nil
	}, zerolog.Nop())
	if err := d2.reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'done'"); n != 1 {
		t.Fatalf("done rows = %d, want 1", n)
	}
	if got := len(fake.retainBodies(t)); got != 1 {
		t.Fatalf("retains = %d, want no resubmission on reconcile", got)
	}
}

// An unknown outcome is not a permanent park: the frozen payload is
// scheduled for replay under its original operation id.
func TestLostAckWithMissingOperationReplaysSameID(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	if _, err := sqlDB.Exec(`UPDATE memory_deliveries SET submit_attempts = 1`); err != nil {
		t.Fatalf("mark attempted: %v", err)
	}
	fake.mu.Lock()
	fake.opMissing = true
	fake.mu.Unlock()

	if err := d.reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// The unknown outcome is scheduled for replay with a backoff — it
	// is never parked in a state with no exit.
	if n := countRows(t, sqlDB, "state = 'pending' AND submit_attempts = 2 AND next_attempt_ms IS NOT NULL"); n != 1 {
		t.Fatalf("replay-scheduled rows = %d, want the frozen payload queued for another submit", n)
	}
	if got := len(fake.retainBodies(t)); got != 0 {
		t.Fatalf("retains = %d, want none during the backoff", got)
	}

	fake.mu.Lock()
	fake.opMissing = false
	fake.mu.Unlock()
	if err := d.retryNow(context.Background()); err != nil {
		t.Fatalf("retry now: %v", err)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	bodies := fake.retainBodies(t)
	if len(bodies) != 1 {
		t.Fatalf("retains = %d, want the replay", len(bodies))
	}
	var stored string
	if err := sqlDB.QueryRow(`SELECT operation_id FROM memory_deliveries`).Scan(&stored); err != nil {
		t.Fatalf("read op id: %v", err)
	}
	if bodies[0]["operation_id"] != stored {
		t.Fatalf("operation_id = %v, want the frozen id %s", bodies[0]["operation_id"], stored)
	}
	if n := countRows(t, sqlDB, "state = 'accepted'"); n != 1 {
		t.Fatalf("accepted rows = %d, want the replayed submission", n)
	}
}

func TestOffPausesAndSwitchFollowsActiveSetup(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")

	// Park the deliverer while off; nothing submits.
	off := NewDeliverer(sqlDB, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return fake.url(), "", apitypes.MemoryModeOff, nil
	}, zerolog.Nop())
	if err := off.runCycle(context.Background()); err != nil {
		t.Fatalf("off cycle: %v", err)
	}
	if got := len(fake.retainBodies(t)); got != 0 {
		t.Fatalf("retains while off = %d, want 0", got)
	}
	if n := countRows(t, sqlDB, "state = 'pending'"); n != 1 {
		t.Fatalf("pending rows = %d, want the work kept", n)
	}

	// Re-enabled against a different setup: the pending work is delivered
	// there, not failed.
	elsewhere := newFakeHindsight(t)
	moved := NewDeliverer(sqlDB, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return elsewhere.url(), "", apitypes.MemoryModeExternal, nil
	}, zerolog.Nop())
	if err := moved.runCycle(context.Background()); err != nil {
		t.Fatalf("moved cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
		t.Fatalf("failed rows = %d, want none", n)
	}
	if n := countRows(t, sqlDB, "state = 'accepted'"); n != 1 {
		t.Fatalf("accepted rows = %d, want the queued work delivered", n)
	}
	if bodies := elsewhere.retainBodies(t); len(bodies) != 1 {
		t.Fatalf("retains at the moved setup = %d, want 1", len(bodies))
	}

	// Same destination after Off resumes.
	d2, sqlDB2, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d2, "item-2", TriggerAgent, "doc-2", "u2")
	off2 := NewDeliverer(sqlDB2, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return "", "", apitypes.MemoryModeOff, nil
	}, zerolog.Nop())
	if err := off2.runCycle(context.Background()); err != nil {
		t.Fatalf("off2: %v", err)
	}
	back := NewDeliverer(sqlDB2, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return fake.url(), "", apitypes.MemoryModeExternal, nil
	}, zerolog.Nop())
	if err := back.runCycle(context.Background()); err != nil {
		t.Fatalf("back: %v", err)
	}
	if n := countRows(t, sqlDB2, "state = 'accepted'"); n != 1 {
		t.Fatalf("resumed accepted rows = %d, want 1", n)
	}
}

// Every submission resolves the setup at its own call: a switch made
// during a pass sends the later rows to the new setup, and nothing
// fails.
func TestEachSubmissionResolvesTheSetup(t *testing.T) {
	before, after := newFakeHindsight(t), newFakeHindsight(t)
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	var current atomic.Value
	current.Store(frontWithBankHook(t, before, func() { current.Store(after.url()) }))
	conn := func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return current.Load().(string), "", apitypes.MemoryModeExternal, nil
	}
	d := NewDeliverer(sqlDB, conn, zerolog.Nop())
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	enqueue(t, d, "item-2", TriggerAgent, "doc-2", "u2")

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if got := retainedTexts(t, before); got != "text u1" {
		t.Fatalf("retains at the first setup = %q, want the first turn alone", got)
	}
	if got := retainedTexts(t, after); got != "text u2" {
		t.Fatalf("retains at the switched setup = %q, want the second turn", got)
	}
	if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
		t.Fatalf("failed rows = %d, want none", n)
	}
}

// A setup lookup that fails between two rows ends the pass without
// failing any row: the row waits for the runtime and goes out later.
func TestPassEndsWhenTheRuntimeStopsMidPass(t *testing.T) {
	up := newFakeHindsight(t)
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	var current atomic.Value
	current.Store(frontWithBankHook(t, up, func() { current.Store("") }))
	conn := func(context.Context) (string, string, apitypes.MemoryMode, error) {
		base := current.Load().(string)
		if base == "" {
			return "", "", apitypes.MemoryModeLocal, memory.ErrRuntimeUnavailable
		}
		return base, "token", apitypes.MemoryModeLocal, nil
	}
	d := NewDeliverer(sqlDB, conn, zerolog.Nop())
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	enqueue(t, d, "item-2", TriggerAgent, "doc-2", "u2")

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-1' AND state = 'accepted'"); n != 1 {
		t.Fatalf("first row accepted = %d, want it delivered", n)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'pending' AND submit_attempts = 0"); n != 1 {
		t.Fatalf("second row still queued = %d, want it untouched", n)
	}
	if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
		t.Fatalf("failed rows = %d, want none", n)
	}

	current.Store(up.url())
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle after runtime return: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'accepted'"); n != 1 {
		t.Fatalf("second row accepted = %d, want it delivered once the runtime returns", n)
	}
}

// The wait covers exactly the work that can progress and uses the
// newest eligible batch's original created_ms. Paused heads, backoff,
// blocked successors, other agents, and terminal rows never trigger it.
func TestLatestPendingQueuedAt(t *testing.T) {
	d, sqlDB, _ := delivererForTest(t, "http://unused", apitypes.MemoryModeExternal)
	ctx := context.Background()
	now := int64(1_000_000)
	d.now = func() int64 { return now }
	future := now + 60_000

	setTimes := func(id string, created, updated int64) {
		t.Helper()
		if _, err := sqlDB.Exec(
			`UPDATE memory_deliveries SET created_ms = ?, updated_ms = ?, retry_attempts = 3 WHERE id = ?`,
			created, updated, id); err != nil {
			t.Fatalf("set row %q times: %v", id, err)
		}
	}
	assertLatest := func(agent string, wantMs int64) {
		t.Helper()
		got, err := d.LatestPendingQueuedAt(ctx, agent)
		if err != nil {
			t.Fatalf("%s: latest queued time: %v", agent, err)
		}
		want := time.Time{}
		if wantMs != 0 {
			want = time.UnixMilli(wantMs)
		}
		if !got.Equal(want) {
			t.Errorf("%s: queued time = %v, want %v", agent, got, want)
		}
	}

	// A pending head due now keeps its original created_ms even when
	// updated_ms and retry counters are newer.
	seedAgentRowFor(t, sqlDB, "pending-due")
	seedDeliveryRow(t, sqlDB, "pending-due-row", "pending-due", "ns-pending-due", "doc", "pending", 1, 2, nil)
	setTimes("pending-due-row", 222, 999_999)
	assertLatest("pending-due", 222)

	// Accepted work uses the same original queue time.
	seedAgentRowFor(t, sqlDB, "accepted-row")
	seedDeliveryRow(t, sqlDB, "accepted-row-row", "accepted-row", "ns-accepted-row", "doc", "accepted", 1, 4, nil)
	setTimes("accepted-row-row", 111, 999_999)
	assertLatest("accepted-row", 111)

	// A fresh successor blocked behind an older accepted head is not
	// progressable; the accepted head's time is selected.
	seedAgentRowFor(t, sqlDB, "pending-blocked")
	seedDeliveryRow(t, sqlDB, "pending-blocked-head", "pending-blocked", "ns-pending-blocked", "doc", "accepted", 1, 0, nil)
	seedDeliveryRow(t, sqlDB, "pending-blocked-next", "pending-blocked", "ns-pending-blocked", "doc", "pending", 0, 0, nil)
	setTimes("pending-blocked-head", 300, 999_999)
	setTimes("pending-blocked-next", 999, 999_999)
	assertLatest("pending-blocked", 300)

	// Outage backoff and terminal rows are not progressable.
	seedAgentRowFor(t, sqlDB, "pending-backoff")
	seedDeliveryRow(t, sqlDB, "pending-backoff-row", "pending-backoff", "ns-pending-backoff", "doc", "pending", 1, 0, &future)
	setTimes("pending-backoff-row", 800, 999_999)
	assertLatest("pending-backoff", 0)

	seedAgentRowFor(t, sqlDB, "pending-done")
	seedDeliveryRow(t, sqlDB, "pending-done-row", "pending-done", "ns-pending-done", "doc", "done", 1, 0, nil)
	setTimes("pending-done-row", 900, 999_999)
	assertLatest("pending-done", 0)

	// Another agent's newer work is excluded.
	seedAgentRowFor(t, sqlDB, "pending-other")
	seedDeliveryRow(t, sqlDB, "pending-other-row", "pending-other", "ns-pending-other", "doc", "pending", 0, 0, nil)
	setTimes("pending-other-row", 1_000_000, 1_000_000)
	seedAgentRowFor(t, sqlDB, "pending-mine")
	seedDeliveryRow(t, sqlDB, "pending-mine-row", "pending-mine", "ns-pending-mine", "doc", "pending", 0, 0, nil)
	setTimes("pending-mine-row", 555, 999_999)
	assertLatest("pending-mine", 555)

	// Independently progressable banks select the newest eligible head.
	seedAgentRowFor(t, sqlDB, "pending-banks")
	seedDeliveryRow(t, sqlDB, "pending-banks-a", "pending-banks", "ns-bank-a", "doc-a", "pending", 0, 0, nil)
	setTimes("pending-banks-a", 600, 999_999)
	seedDeliveryRow(t, sqlDB, "pending-banks-b", "pending-banks", "ns-bank-b", "doc-b", "pending", 0, 0, nil)
	setTimes("pending-banks-b", 700, 999_999)
	assertLatest("pending-banks", 700)
}

// seedDeliveryRow inserts one delivery row in the given state; the
// caller owns the agent and bank rows it references.
func seedDeliveryRow(t *testing.T, sqlDB *sql.DB, id, agentID, bankID, documentID, state string,
	submitAttempts, pollAttempts int64, next *int64) {
	t.Helper()
	if _, err := sqlDB.Exec(
		`INSERT INTO memory_deliveries
		 (id, agent_id, bank_id, destination, document_id, trigger_kind, source_kind,
		  item_id, messages, operation_id, state, submit_attempts, poll_attempts,
		  next_attempt_ms, created_ms, updated_ms)
		 VALUES (?, ?, ?, 'external:http://unused', ?, 'agent', 'conversation',
		         ?, ?, ?, ?, ?, ?, ?, 1, 1)`,
		id, agentID, bankID, documentID, id, messages(id), id+"-op", state,
		submitAttempts, pollAttempts, next,
	); err != nil {
		t.Fatalf("seed delivery %q: %v", id, err)
	}
}

// A lost acknowledgement whose operation cannot be found is replayed
// under the same frozen id; successors never overtake it, and order
// holds once it settles.
func TestLostAckReplaysThenResumesOrderedDelivery(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	fake.loseAckNext = true
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'pending' AND submit_attempts = 1"); n != 1 {
		t.Fatalf("lost-ack rows = %d, want the attempted pending head", n)
	}
	enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")

	var opID string
	if err := sqlDB.QueryRow(
		`SELECT operation_id FROM memory_deliveries WHERE item_id = 'item-1'`).Scan(&opID); err != nil {
		t.Fatalf("read operation id: %v", err)
	}

	// Restart while the operation is unknown: schedule the frozen
	// payload for replay under the same id; the successor stays queued
	// behind it and is never merged into the attempted head.
	fake.mu.Lock()
	fake.opMissing = true
	fake.mu.Unlock()
	d2 := NewDeliverer(sqlDB, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return fake.url(), "", apitypes.MemoryModeExternal, nil
	}, zerolog.Nop())
	if err := d2.reconcile(context.Background()); err != nil {
		t.Fatalf("startup reconcile: %v", err)
	}
	if n := countRows(t, sqlDB,
		"state = 'pending' AND submit_attempts = 2 AND operation_id = '"+opID+"'"); n != 1 {
		t.Fatalf("replay-scheduled rows = %d, want the frozen head", n)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'pending' AND coalesced_into IS NULL"); n != 1 {
		t.Fatalf("successor rows = %d, want it still queued behind the head", n)
	}
	if n := len(fake.retainBodies(t)); n != 1 {
		t.Fatalf("retains = %d, want no replay during the backoff", n)
	}

	// The destination recovers: the head replays under its original id,
	// completes, and only then does the successor deliver.
	fake.mu.Lock()
	fake.opMissing = false
	fake.mu.Unlock()
	if err := d2.retryNow(context.Background()); err != nil {
		t.Fatalf("clear backoff: %v", err)
	}
	if err := d2.runCycle(context.Background()); err != nil {
		t.Fatalf("replay cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-1' AND state = 'accepted'"); n != 1 {
		t.Fatalf("head rows accepted = %d, want the replayed submission", n)
	}
	fake.setOpStatus("", opID, "completed")
	if err := d2.runCycle(context.Background()); err != nil {
		t.Fatalf("completion cycle: %v", err)
	}
	if err := d2.runCycle(context.Background()); err != nil {
		t.Fatalf("successor cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-1' AND state = 'done'"); n != 1 {
		t.Fatalf("head rows done = %d, want the resolved head", n)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'accepted'"); n != 1 {
		t.Fatalf("successor rows accepted = %d, want ordered delivery", n)
	}
	bodies := fake.retainBodies(t)
	if len(bodies) != 3 {
		t.Fatalf("retains = %d, want the lost ack, its replay, and the successor", len(bodies))
	}
	if bodies[1]["operation_id"] != opID {
		t.Fatalf("replay operation_id = %v, want the frozen id %s", bodies[1]["operation_id"], opID)
	}
	if bodies[2]["operation_id"] == opID {
		t.Fatal("successor reused the head's operation id")
	}
	fake.mu.Lock()
	ops := len(fake.ops)
	fake.mu.Unlock()
	if ops != 2 {
		t.Fatalf("provider operations = %d, want one per document revision", ops)
	}
}

// An unknown-outcome row is retried in the background without blocking
// other documents or the other bank.
func TestUnknownOutcomeDoesNotBlockOtherDocuments(t *testing.T) {
	fake := newFakeHindsight(t)
	_, sqlDB, banks := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	agentBank, err := banks.AgentBankID(context.Background(), "a")
	if err != nil {
		t.Fatalf("agent bank: %v", err)
	}
	seedDeliveryRow(t, sqlDB, "lost-row", "a", agentBank, "doc-lost", "pending", 1, 0, nil)
	fake.mu.Lock()
	fake.opMissing = true
	fake.mu.Unlock()

	d2 := NewDeliverer(sqlDB, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return fake.url(), "", apitypes.MemoryModeExternal, nil
	}, zerolog.Nop())
	if err := d2.reconcile(context.Background()); err != nil {
		t.Fatalf("startup reconcile: %v", err)
	}
	fake.mu.Lock()
	fake.opMissing = false
	fake.mu.Unlock()
	enqueue(t, d2, "item-2", TriggerAgent, "doc-free", "u2")
	enqueue(t, d2, "item-3", TriggerUser, "doc-user", "u3")
	if err := d2.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if err := d2.runCycle(context.Background()); err != nil {
		t.Fatalf("second cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "id = 'lost-row' AND state = 'pending' AND submit_attempts = 2"); n != 1 {
		t.Fatalf("lost rows = %d, want the frozen payload scheduled for replay", n)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'accepted'"); n != 1 {
		t.Fatalf("free document rows accepted = %d, want it to keep delivering", n)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-3' AND state = 'accepted'"); n != 2 {
		t.Fatalf("user-trigger rows accepted = %d, want both banks", n)
	}
}

func TestStartStopAreBounded(t *testing.T) {
	fake := newFakeHindsight(t)
	d, _, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	d.pollEvery = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	d.Start(ctx)
	cancel()
	done := make(chan struct{})
	go func() { d.Close(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not stop the deliverer")
	}
}

// Local downtime captures instead of dropping: rows are queued without
// a destination and delivered once the runtime returns. Explicit saves
// behave the same.
func TestLocalDowntimeCapturesInsteadOfDropping(t *testing.T) {
	fake := newFakeHindsight(t)
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	down := func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return "", "", apitypes.MemoryModeLocal, memory.ErrRuntimeUnavailable
	}
	d := NewDeliverer(sqlDB, down, zerolog.Nop())
	enqueue(t, d, "item-1", TriggerUser, "doc-1", "u1", "a1")
	if _, err := d.EnqueueSave(context.Background(), "a", TriggerUser, "prefers Go examples", "", ""); err != nil {
		t.Fatalf("enqueue save during local downtime: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'pending'"); n != 4 {
		t.Fatalf("rows = %d, want both conversation banks and both save banks captured", n)
	}

	// The runtime returns on a new port: the same pass delivers all.
	up := func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return fake.url(), "token", apitypes.MemoryModeLocal, nil
	}
	d2 := NewDeliverer(sqlDB, up, zerolog.Nop())
	if err := d2.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle after runtime start: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'accepted'"); n != 4 {
		t.Fatalf("accepted rows = %d, want every captured delivery", n)
	}
	if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
		t.Fatalf("failed rows = %d, want none", n)
	}
}

// An explicit save rides Hindsight's content field as the plain fact:
// no fabricated conversation turn, and no invented timestamp.
func TestExplicitSaveIsPlainString(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)

	statuses, err := d.EnqueueSave(context.Background(), "a", TriggerUser, "prefers Go examples", "", "2026-12-01T10:00:00Z")
	if err != nil {
		t.Fatalf("enqueue save: %v", err)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses = %d, want one per bank", len(statuses))
	}
	for _, s := range statuses {
		if s.State != "queued locally" {
			t.Errorf("status = %+v, want queued locally", s)
		}
	}

	var messages, document, source string
	if err := sqlDB.QueryRow(
		`SELECT messages, document_id, source_kind FROM memory_deliveries LIMIT 1`,
	).Scan(&messages, &document, &source); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if messages != "prefers Go examples" {
		t.Errorf("stored messages = %q, want the plain fact", messages)
	}
	if !strings.HasPrefix(document, "save-") {
		t.Errorf("document = %q, want a save-event identity", document)
	}
	if source != SourceSave {
		t.Errorf("source = %q, want save", source)
	}

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	bodies := fake.retainBodies(t)
	if len(bodies) != 2 {
		t.Fatalf("retains = %d, want one per bank", len(bodies))
	}
	items, _ := bodies[0]["items"].([]any)
	item, _ := items[0].(map[string]any)
	if item["content"] != "prefers Go examples" {
		t.Errorf("content = %v, want the fact string verbatim", item["content"])
	}
	if item["timestamp"] != "2026-12-01T10:00:00Z" {
		t.Errorf("timestamp = %v, want the supplied event time", item["timestamp"])
	}
	if item["context"] != "general" {
		t.Errorf("context = %v, want the default category general", item["context"])
	}

	// No supplied timestamp: the field is omitted, not fabricated.
	if _, err := d.EnqueueSave(context.Background(), "a", TriggerAgent,
		"prefers table-driven tests", "preferences", ""); err != nil {
		t.Fatalf("enqueue untimed save: %v", err)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	found := false
	for _, body := range fake.retainBodies(t)[2:] {
		items, _ := body["items"].([]any)
		item, _ := items[0].(map[string]any)
		found = true
		if _, ok := item["timestamp"]; ok {
			t.Errorf("timestamp = %v, want it omitted when unsupplied", item["timestamp"])
		}
	}
	if !found {
		t.Fatal("the untimed save never reached Hindsight")
	}
}

func TestEnqueueSaveUsesTheSuppliedCategory(t *testing.T) {
	fake := newFakeHindsight(t)
	d, _, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	if _, err := d.EnqueueSave(context.Background(), "a", TriggerUser,
		"prefers table-driven tests", "preferences", ""); err != nil {
		t.Fatalf("enqueue save: %v", err)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	for _, body := range fake.retainBodies(t) {
		items, _ := body["items"].([]any)
		item, _ := items[0].(map[string]any)
		if item["context"] != "preferences" {
			t.Errorf("context = %v, want preferences", item["context"])
		}
	}
}

// A local runtime that restarts on a new port delivers the queued rows:
// they are not bound to a destination.
func TestLocalRestartOnNewPortResumesQueue(t *testing.T) {
	first := newFakeHindsight(t)
	second := newFakeHindsight(t)
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	localConn := func(baseURL, token string) ConnFunc {
		return func(context.Context) (string, string, apitypes.MemoryMode, error) {
			return baseURL, token, apitypes.MemoryModeLocal, nil
		}
	}
	d := NewDeliverer(sqlDB, localConn(first.url(), "token-a"), zerolog.Nop())
	enqueue(t, d, "item-1", TriggerUser, "doc-1", "u1", "a1")

	// Restart: a new process on a new port serves the same document.
	d2 := NewDeliverer(sqlDB, localConn(second.url(), "token-b"), zerolog.Nop())
	if err := d2.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle after restart: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
		t.Fatalf("failed rows = %d, want the queue to resume", n)
	}
	if bodies := second.retainBodies(t); len(bodies) != 2 {
		t.Fatalf("retains at the new port = %d, want one per bank", len(bodies))
	}
}

// A key rotation at the same endpoint changes nothing for the queue.
func TestKeyChangeAtSameURLLeavesQueue(t *testing.T) {
	fake := newFakeHindsight(t)
	sqlDB := testdb.Open(t, true)
	seedAgentRowFor(t, sqlDB, "a")
	keyConn := func(key string) ConnFunc {
		return func(context.Context) (string, string, apitypes.MemoryMode, error) {
			return fake.url(), key, apitypes.MemoryModeExternal, nil
		}
	}
	d := NewDeliverer(sqlDB, keyConn("key-1"), zerolog.Nop())
	enqueue(t, d, "item-1", TriggerUser, "doc-1", "u1")

	d2 := NewDeliverer(sqlDB, keyConn("key-2"), zerolog.Nop())
	if err := d2.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle after key rotation: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
		t.Fatalf("failed rows = %d, want the queue untouched by a key change", n)
	}
	if n := countRows(t, sqlDB, "state = 'accepted'"); n != 2 {
		t.Fatalf("accepted rows = %d, want both banks delivered", n)
	}
	for _, r := range fake.requestsLog() {
		if r.Method != "POST" || !strings.HasSuffix(r.Path, "/memories") {
			continue
		}
		if got := r.Header.Get("Authorization"); got != "Bearer key-2" {
			t.Fatalf("retain authorization = %q, want the rotated key", got)
		}
	}
}

// A mode or URL switch never fails or parks queued work: the next pass
// resolves the new setup and delivers it there.
func TestModeOrURLSwitchMovesOpenRows(t *testing.T) {
	t.Run("mode switch at the same URL", func(t *testing.T) {
		fake := newFakeHindsight(t)
		sqlDB := testdb.Open(t, true)
		seedAgentRowFor(t, sqlDB, "a")
		local := func(context.Context) (string, string, apitypes.MemoryMode, error) {
			return fake.url(), "token", apitypes.MemoryModeLocal, nil
		}
		d := NewDeliverer(sqlDB, local, zerolog.Nop())
		enqueue(t, d, "item-1", TriggerUser, "doc-1", "u1")

		external := func(context.Context) (string, string, apitypes.MemoryMode, error) {
			return fake.url(), "key", apitypes.MemoryModeExternal, nil
		}
		d2 := NewDeliverer(sqlDB, external, zerolog.Nop())
		if err := d2.runCycle(context.Background()); err != nil {
			t.Fatalf("cycle after mode switch: %v", err)
		}
		if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
			t.Fatalf("failed rows = %d, want none", n)
		}
		if n := countRows(t, sqlDB, "state = 'accepted'"); n != 2 {
			t.Fatalf("accepted rows = %d, want both banks delivered", n)
		}
		if bodies := fake.retainBodies(t); len(bodies) != 2 {
			t.Fatalf("retains = %d, want one per bank", len(bodies))
		}
	})

	t.Run("URL switch", func(t *testing.T) {
		foreign := newFakeHindsight(t)
		other := newFakeHindsight(t)
		sqlDB := testdb.Open(t, true)
		seedAgentRowFor(t, sqlDB, "a")
		conn := func(baseURL string) ConnFunc {
			return func(context.Context) (string, string, apitypes.MemoryMode, error) {
				return baseURL, "key", apitypes.MemoryModeExternal, nil
			}
		}
		d := NewDeliverer(sqlDB, conn(foreign.url()), zerolog.Nop())
		enqueue(t, d, "item-1", TriggerUser, "doc-1", "u1")

		d2 := NewDeliverer(sqlDB, conn(other.url()), zerolog.Nop())
		if err := d2.runCycle(context.Background()); err != nil {
			t.Fatalf("cycle after URL switch: %v", err)
		}
		if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
			t.Fatalf("failed rows = %d, want none", n)
		}
		if n := countRows(t, sqlDB, "state = 'accepted'"); n != 2 {
			t.Fatalf("accepted rows = %d, want both banks delivered", n)
		}
		if bodies := other.retainBodies(t); len(bodies) != 2 {
			t.Fatalf("retains at the new endpoint = %d, want one per bank", len(bodies))
		}
	})
}

func TestEnqueueConversationStoresTheGivenDocument(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	insertUserRow(t, sqlDB, "u1", "a", "item-1", "hello", 1000)
	insertAssistantRow(t, sqlDB, "a1", "a", "item-1", "answer", 1100)

	if err := d.EnqueueConversation(context.Background(), "a", TriggerAgent, "item-1", "thread-final"); err != nil {
		t.Fatalf("enqueue conversation: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-1' AND document_id = 'thread-final'"); n != 1 {
		t.Fatalf("rows with the supplied document = %d, want 1", n)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	items, _ := fake.retainBodies(t)[0]["items"].([]any)
	item, _ := items[0].(map[string]any)
	if item["document_id"] != "thread-final" {
		t.Fatalf("document_id = %v, want thread-final", item["document_id"])
	}
}

func TestEnqueueConversationRejectsEmptyDocument(t *testing.T) {
	d, sqlDB, _ := delivererForTest(t, "http://unused", apitypes.MemoryModeExternal)
	if err := d.EnqueueConversation(context.Background(), "a", TriggerAgent, "item-1", ""); err == nil {
		t.Fatal("enqueue conversation with no document succeeded, want an error")
	}
	if n := countRows(t, sqlDB, "1 = 1"); n != 0 {
		t.Fatalf("rows = %d, want none", n)
	}
}

func TestEachSubmissionEnsuresMission(t *testing.T) {
	fake := newFakeHindsight(t)
	d, _, banks := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	enqueue(t, d, "item-2", TriggerAgent, "doc-2", "u2")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	agentBank, _ := banks.AgentBankID(context.Background(), "a")
	if n := fake.bankCreatesCount()[agentBank]; n != 2 {
		t.Fatalf("bank creates = %d, want 2 (one before each submission)", n)
	}
}

func TestEnsureFailureLeavesDeliveryQueued(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, banks := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	agentBank, _ := banks.AgentBankID(context.Background(), "a")
	fake.mu.Lock()
	fake.bankCreateFail = map[string]int{agentBank: http.StatusServiceUnavailable}
	fake.mu.Unlock()
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-1' AND state = 'pending' AND submit_attempts = 0"); n != 1 {
		t.Fatalf("pending rows = %d, want the row queued and unattempted", n)
	}
	if bodies := fake.retainBodies(t); len(bodies) != 0 {
		t.Fatalf("retains = %d, want none while ensure fails", len(bodies))
	}
	fake.mu.Lock()
	_, created := fake.banks[agentBank]
	fake.mu.Unlock()
	if created {
		t.Fatal("failed ensure allowed a blank bank to be created by retain")
	}

	fake.mu.Lock()
	delete(fake.bankCreateFail, agentBank)
	fake.mu.Unlock()
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle after recovery: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-1' AND state = 'accepted'"); n != 1 {
		t.Fatalf("accepted rows = %d, want delivery after ensure succeeds", n)
	}
	if got := fake.createdBanks()[agentBank]; got != PrivateAgentRetainMission {
		t.Fatalf("agent bank mission = %q, want the private mission", got)
	}
}

// A first retain ensures the destination bank's mission before the
// append lands, so a bank first touched by retention is configured too.
func TestFirstRetainEnsuresMission(t *testing.T) {
	fake := newFakeHindsight(t)
	d, _, banks := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	agentBank, err := banks.AgentBankID(context.Background(), "a")
	if err != nil {
		t.Fatalf("agent bank: %v", err)
	}
	created := fake.createdBanks()
	if created[agentBank] != PrivateAgentRetainMission {
		t.Fatalf("agent bank mission = %q, want the private mission", created[agentBank])
	}

	createAt, retainAt := -1, -1
	fake.mu.Lock()
	for i, req := range fake.requests {
		switch {
		case (req.Method == http.MethodPut || req.Method == http.MethodPost) &&
			req.Path == "/v1/default/banks/"+agentBank && createAt < 0:
			createAt = i
		case req.Method == http.MethodPost &&
			req.Path == "/v1/default/banks/"+agentBank+"/memories" && retainAt < 0:
			retainAt = i
		}
	}
	fake.mu.Unlock()
	if createAt < 0 || retainAt < 0 || createAt > retainAt {
		t.Fatalf("bank create at %d, retain at %d — the mission must be ensured first", createAt, retainAt)
	}
}

// A crash between marking successors and freezing the head payload
// must leave the successors queued: both writes share one transaction.
func TestCoalesceIsAtomic(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")

	// Reject the head's payload write after the successor marking ran.
	if _, err := sqlDB.Exec(`CREATE TRIGGER fail_head_merge BEFORE UPDATE OF messages ON memory_deliveries
		BEGIN SELECT RAISE(ABORT, 'injected head merge failure'); END`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	if err := d.runCycle(context.Background()); err == nil {
		t.Fatal("cycle succeeded despite the injected head-merge failure")
	}
	if n := countRows(t, sqlDB, "state = 'pending'"); n != 2 {
		t.Fatalf("pending rows = %d, want both still queued after the rollback", n)
	}
	if _, err := sqlDB.Exec(`DROP TRIGGER fail_head_merge`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	// The rollback left nothing behind: the next cycle coalesces.
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle after rollback: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'done' AND coalesced_into IS NOT NULL"); n != 1 {
		t.Fatalf("coalesced rows = %d, want the successor merged", n)
	}
}

// A head that was already attempted is never merged into: its payload
// is frozen for replay under the original operation id.
func TestCoalesceSkipsAttemptedHead(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")
	if _, err := sqlDB.Exec(
		`UPDATE memory_deliveries SET submit_attempts = 1 WHERE item_id = 'item-1'`); err != nil {
		t.Fatalf("mark head attempted: %v", err)
	}

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'pending' AND coalesced_into IS NULL"); n != 1 {
		t.Fatalf("successor rows = %d, want it still queued, not merged into the attempted head", n)
	}

	bodies := fake.retainBodies(t)
	if len(bodies) != 1 {
		t.Fatalf("retains = %d, want the head alone", len(bodies))
	}
	items, _ := bodies[0]["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %d, want the head's frozen payload only", len(items))
	}
	item, _ := items[0].(map[string]any)
	encoded, _ := item["content"].(string)
	var content []TurnMessage
	if err := json.Unmarshal([]byte(encoded), &content); err != nil || len(content) != 1 {
		t.Fatalf("content = %v, want one message, no merged successor", item["content"])
	}
}

// Coalescing is bounded: a batch stops before the frozen payload grows
// past the submission bound, and the successors that did not fit wait
// for the next batch. A single oversized turn still travels alone —
// Hindsight splits an oversized document server-side.
func TestCoalesceStopsAtSubmissionBound(t *testing.T) {
	t.Run("successor that would overflow waits", func(t *testing.T) {
		fake := newFakeHindsight(t)
		d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
		head := messagesWithText("u1", strings.Repeat("x", maxSubmissionBytes-500))
		if err := d.Enqueue(context.Background(), EnqueueRequest{
			AgentID: "a", Trigger: TriggerAgent, ItemID: "item-1", Source: SourceConversation,
			DocumentID: "doc-1", Messages: head,
		}); err != nil {
			t.Fatalf("enqueue head: %v", err)
		}
		successor := messagesWithText("u2", strings.Repeat("y", 600))
		if err := d.Enqueue(context.Background(), EnqueueRequest{
			AgentID: "a", Trigger: TriggerAgent, ItemID: "item-2", Source: SourceConversation,
			DocumentID: "doc-1", Messages: successor,
		}); err != nil {
			t.Fatalf("enqueue successor: %v", err)
		}
		if len(head)+len(successor)-1 <= maxSubmissionBytes {
			t.Fatalf("fixture too small: combined = %d, bound = %d",
				len(head)+len(successor)-1, maxSubmissionBytes)
		}

		if err := d.runCycle(context.Background()); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		bodies := fake.retainBodies(t)
		if len(bodies) != 1 {
			t.Fatalf("retains = %d, want the head alone", len(bodies))
		}
		items, _ := bodies[0]["items"].([]any)
		item, _ := items[0].(map[string]any)
		var content []TurnMessage
		if err := json.Unmarshal([]byte(item["content"].(string)), &content); err != nil || len(content) != 1 {
			t.Fatalf("content = %d messages, want the head only", len(content))
		}
		if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'pending' AND coalesced_into IS NULL"); n != 1 {
			t.Fatalf("successor rows = %d, want it waiting for the next batch", n)
		}
	})

	t.Run("oversized turn travels alone", func(t *testing.T) {
		fake := newFakeHindsight(t)
		d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
		head := messagesWithText("u1", strings.Repeat("x", maxSubmissionBytes+1))
		if err := d.Enqueue(context.Background(), EnqueueRequest{
			AgentID: "a", Trigger: TriggerAgent, ItemID: "item-1", Source: SourceConversation,
			DocumentID: "doc-1", Messages: head,
		}); err != nil {
			t.Fatalf("enqueue head: %v", err)
		}
		enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")

		if err := d.runCycle(context.Background()); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		if len(fake.retainBodies(t)) != 1 {
			t.Fatalf("retains = %d, want the oversized head submitted alone", len(fake.retainBodies(t)))
		}
		if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'pending' AND coalesced_into IS NULL"); n != 1 {
			t.Fatalf("successor rows = %d, want it waiting behind the oversized head", n)
		}
	})
}

// An outage of any length keeps the row durable: nine transient submit
// failures leave it pending across a restart, and it delivers once the
// destination recovers.
func TestOutageOutlivesSubmitCutoff(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	fake.submitFail = 9

	ctx := context.Background()
	for i := 0; i < 9; i++ {
		if err := d.retryNow(ctx); err != nil {
			t.Fatalf("clear backoff: %v", err)
		}
		if err := d.runCycle(ctx); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
	}
	if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
		t.Fatalf("failed rows = %d, want an outage never to expire work", n)
	}
	if n := countRows(t, sqlDB, "state = 'pending' AND submit_attempts = 9"); n != 1 {
		t.Fatalf("pending rows with nine attempts = %d, want the durable row", n)
	}
	var next sql.NullInt64
	if err := sqlDB.QueryRow(
		`SELECT next_attempt_ms FROM memory_deliveries WHERE item_id = 'item-1'`).Scan(&next); err != nil {
		t.Fatalf("read backoff: %v", err)
	}
	if !next.Valid || next.Int64 <= d.now() {
		t.Fatalf("next_attempt_ms = %v, want a future backoff", next)
	}

	// Restart against the recovered destination: the queue resumes.
	d2 := NewDeliverer(sqlDB, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return fake.url(), "", apitypes.MemoryModeExternal, nil
	}, zerolog.Nop())
	if err := d2.retryNow(ctx); err != nil {
		t.Fatalf("clear backoff after restart: %v", err)
	}
	if err := d2.runCycle(ctx); err != nil {
		t.Fatalf("cycle after restart: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'accepted'"); n != 1 {
		t.Fatalf("accepted rows = %d, want the recovered delivery", n)
	}
}

// A definitive rejection fails the row at once — retrying cannot fix a
// refused payload.
func TestDefinitiveRejectionFailsRow(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	fake.submitFail = 1
	fake.submitStatus = http.StatusUnprocessableEntity

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'failed' AND last_error LIKE '%422%'"); n != 1 {
		t.Fatalf("failed rows = %d, want the definitive rejection recorded", n)
	}
	if n := countRows(t, sqlDB, "state = 'pending'"); n != 0 {
		t.Fatalf("pending rows = %d, want no retry after a rejection", n)
	}
}

// The conversation wire payload is a JSON string carrying the original
// rows — ids, roles, and times — and the item timestamp is the newest
// source time, never the enqueue time.
func TestRetainWirePayloadIsString(t *testing.T) {
	fake := newFakeHindsight(t)
	d, _, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	payload := `[{"id":"row-1","role":"user","text":"hi","timestamp":"2026-12-01T00:00:00Z"},` +
		`{"id":"row-2","role":"assistant","text":"the answer","timestamp":"2026-12-01T00:00:05Z"}]`
	if err := d.Enqueue(context.Background(), EnqueueRequest{
		AgentID: "a", Trigger: TriggerAgent, ItemID: "item-1", Source: SourceConversation,
		DocumentID: "doc-1", Messages: payload,
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	bodies := fake.retainBodies(t)
	if len(bodies) != 1 {
		t.Fatalf("retains = %d, want one", len(bodies))
	}
	items, _ := bodies[0]["items"].([]any)
	item, _ := items[0].(map[string]any)
	encoded, ok := item["content"].(string)
	if !ok {
		t.Fatalf("content = %T, want a JSON string, not a raw block array", item["content"])
	}
	var msgs []TurnMessage
	if err := json.Unmarshal([]byte(encoded), &msgs); err != nil {
		t.Fatalf("content is not the serialized conversation: %v", err)
	}
	if len(msgs) != 2 || msgs[0].ID != "row-1" || msgs[1].ID != "row-2" {
		t.Fatalf("content = %+v, want the original row ids", msgs)
	}
	if item["timestamp"] != "2026-12-01T00:00:05Z" {
		t.Fatalf("timestamp = %v, want the newest source time", item["timestamp"])
	}
}

// A successful turn with an empty answer retains nothing: the input
// alone is not a learnable event.
func TestEmptyAnswerRetainsNothing(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	insertUserRow(t, sqlDB, "u1", "a", "item-1", "just input", 1000)
	insertAssistantRow(t, sqlDB, "a1", "a", "item-1", "   ", 1100)

	if err := d.EnqueueConversation(context.Background(), "a", TriggerAgent, "item-1", "doc-1"); err != nil {
		t.Fatalf("enqueue conversation: %v", err)
	}
	if n := countRows(t, sqlDB, "1 = 1"); n != 0 {
		t.Fatalf("rows = %d, want nothing retained for an empty answer", n)
	}
}

// Hindsight reports an absent operation as HTTP 200 with status
// "not_found"; that is an unknown outcome, not proof the append was
// received. The frozen payload is scheduled for replay.
func TestNotFoundStatusSchedulesReplay(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	if _, err := sqlDB.Exec(`UPDATE memory_deliveries SET submit_attempts = 1`); err != nil {
		t.Fatalf("mark attempted: %v", err)
	}
	fake.mu.Lock()
	fake.opNotFound = true
	fake.mu.Unlock()

	if err := d.reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'pending' AND submit_attempts = 2 AND next_attempt_ms IS NOT NULL"); n != 1 {
		t.Fatalf("replay-scheduled rows = %d, want the unknown outcome queued for replay", n)
	}
	if n := countRows(t, sqlDB, "state = 'accepted'"); n != 0 {
		t.Fatalf("accepted rows = %d, want not_found treated as unknown", n)
	}
}

// A 2xx whose local acknowledgement write fails must not leave the head
// looking never-attempted: a successor queued afterwards must not be
// merged into a payload the server already holds under the frozen
// operation id.
func TestAckWriteFailureFreezesTheBatch(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")

	// Fail the accepted-state write once, after the HTTP 2xx.
	if _, err := sqlDB.Exec(`CREATE TRIGGER fail_accept BEFORE UPDATE OF state ON memory_deliveries
		WHEN NEW.state = 'accepted' BEGIN SELECT RAISE(ABORT, 'injected ack failure'); END`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	if err := d.runCycle(context.Background()); err == nil {
		t.Fatal("cycle succeeded despite the injected ack failure")
	}
	if _, err := sqlDB.Exec(`DROP TRIGGER fail_accept`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if n := countRows(t, sqlDB, "state = 'pending' AND submit_attempts >= 1"); n != 1 {
		t.Fatalf("attempted rows = %d, want the head marked before the send", n)
	}

	// The successor waits behind the frozen head; it is neither merged
	// into it nor marked done.
	enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle after lost ack: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'pending' AND coalesced_into IS NULL"); n != 1 {
		t.Fatalf("successor rows = %d, want it still queued behind the frozen head", n)
	}
	bodies := fake.retainBodies(t)
	if len(bodies) != 2 {
		t.Fatalf("retains = %d, want the original and its replay", len(bodies))
	}
	items, _ := bodies[1]["items"].([]any)
	item, _ := items[0].(map[string]any)
	encoded, _ := item["content"].(string)
	var content []TurnMessage
	if err := json.Unmarshal([]byte(encoded), &content); err != nil || len(content) != 1 {
		t.Fatalf("replayed content = %v, want the frozen head alone", item["content"])
	}
}

// A lost-ack head whose operation reports failed was received
// upstream: the provider retry must still count itself and move the row
// to accepted instead of leaving it pending.
func TestLostAckHeadRetryIsCounted(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	seedDeliveryRow(t, sqlDB, "row-1", "a", "ns-a", "doc", "pending", 1, 0, nil)
	fake.setOpStatus("ns-a", "row-1-op", "failed")
	if err := d.reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if fake.retryCount() != 1 {
		t.Fatalf("retry calls = %d, want 1", fake.retryCount())
	}
	if n := countRows(t, sqlDB, "state = 'accepted' AND retry_attempts = 1"); n != 1 {
		t.Fatalf("counted retries = %d, want the lost-ack head moved to accepted", n)
	}
}

// A stalled operation keeps its id and stays accepted, but after the
// fast observations its polls back off. Its successors stay ordered,
// other streams continue, a transient status failure adds no
// observation, and the slowdown is logged once. No replay occurs.
func TestStalledOperationSlowsPollingWithoutReplay(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	var logs bytes.Buffer
	d.log = zerolog.New(&logs)
	now := int64(1_000_000)
	d.now = func() int64 { return now }
	ctx := context.Background()

	seedDeliveryRow(t, sqlDB, "head", "a", "ns-a", "doc", "accepted", 1, 5, nil)
	seedDeliveryRow(t, sqlDB, "successor", "a", "ns-a", "doc", "pending", 0, 0, nil)
	seedDeliveryRow(t, sqlDB, "same-bank", "a", "ns-a", "doc-2", "pending", 0, 0, nil)
	seedDeliveryRow(t, sqlDB, "other-bank", "a", "ns-b", "doc", "pending", 0, 0, nil)
	fake.setOpStatus("ns-a", "head-op", "processing")

	polls := func() int {
		n := 0
		for _, req := range fake.requestsLog() {
			if req.Method == http.MethodGet && strings.HasSuffix(req.Path, "/operations/head-op") {
				n++
			}
		}
		return n
	}
	const warning = "memory operation still running; polling less often"
	headRow := func() (state, opID string, polls, retries, submits int64, next sql.NullInt64) {
		t.Helper()
		err := sqlDB.QueryRow(
			`SELECT state, operation_id, poll_attempts, retry_attempts, submit_attempts, next_attempt_ms
			 FROM memory_deliveries WHERE id = 'head'`).Scan(
			&state, &opID, &polls, &retries, &submits, &next)
		if err != nil {
			t.Fatalf("read head: %v", err)
		}
		return
	}

	if err := d.runCycle(ctx); err != nil {
		t.Fatalf("initial cycle: %v", err)
	}
	state, opID, headPolls, retries, submits, next := headRow()
	if state != "accepted" || opID != "head-op" || retries != 0 || headPolls != 6 ||
		submits != 1 || !next.Valid || next.Int64 != now+4000 {
		t.Fatalf("head after sixth observation = (%s, %s, polls %d, retries %d, submits %d, next %+v); want accepted, original id, no retry, next +4s",
			state, opID, headPolls, retries, submits, next)
	}
	if n := countRows(t, sqlDB, "id = 'successor' AND state = 'pending' AND submit_attempts = 0 AND coalesced_into IS NULL"); n != 1 {
		t.Fatalf("blocked successor rows = %d, want it still pending behind the stalled head", n)
	}
	if n := len(fake.retainBodies(t)); n != 2 {
		t.Fatalf("retains = %d, want the two independent rows submitted while the head stalls", n)
	}
	var sameOp, otherOp string
	if err := sqlDB.QueryRow(`SELECT operation_id FROM memory_deliveries WHERE id = 'same-bank'`).Scan(&sameOp); err != nil {
		t.Fatalf("read same-bank op: %v", err)
	}
	if err := sqlDB.QueryRow(`SELECT operation_id FROM memory_deliveries WHERE id = 'other-bank'`).Scan(&otherOp); err != nil {
		t.Fatalf("read other-bank op: %v", err)
	}
	fake.setOpStatus("ns-a", sameOp, "completed")
	fake.setOpStatus("ns-b", otherOp, "completed")
	if err := d.runCycle(ctx); err != nil {
		t.Fatalf("complete independent streams: %v", err)
	}
	if n := countRows(t, sqlDB, "id IN ('same-bank', 'other-bank') AND state = 'done'"); n != 2 {
		t.Fatalf("done independent rows = %d, want both completed", n)
	}
	if got := strings.Count(logs.String(), warning); got != 1 {
		t.Fatalf("slowdown warnings = %d, want one; logs: %s", got, logs.String())
	}
	if got := polls(); got != 1 {
		t.Fatalf("head status polls = %d, want one so far", got)
	}

	// A restart and cycles before the due time neither poll early nor
	// log the slowdown again.
	now += 4000 - 1
	d2 := NewDeliverer(sqlDB, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return fake.url(), "", apitypes.MemoryModeExternal, nil
	}, zerolog.New(&logs))
	d2.now = func() int64 { return now }
	if err := d2.reconcile(ctx); err != nil {
		t.Fatalf("reconcile before due: %v", err)
	}
	if err := d2.runCycle(ctx); err != nil {
		t.Fatalf("cycle before due: %v", err)
	}
	if got := polls(); got != 1 {
		t.Fatalf("head status polls before due = %d, want one", got)
	}
	if got := strings.Count(logs.String(), warning); got != 1 {
		t.Fatalf("slowdown warnings before due = %d, want one; logs: %s", got, logs.String())
	}
	if n := len(fake.retainBodies(t)); n != 2 {
		t.Fatalf("retains before due = %d, want no replay", n)
	}

	// At the first due poll, a transient status failure reschedules the
	// same interval without adding an observation or replaying.
	now++
	fake.mu.Lock()
	fake.failPollFor = "head-op"
	fake.mu.Unlock()
	if err := d2.runCycle(ctx); err != nil {
		t.Fatalf("503 cycle: %v", err)
	}
	state, opID, headPolls, retries, submits, next = headRow()
	if state != "accepted" || opID != "head-op" || headPolls != 6 || retries != 0 || submits != 1 ||
		!next.Valid || next.Int64 != now+4000 {
		t.Fatalf("head after status 503 = (%s, %s, polls %d, retries %d, submits %d, next %+v); want same observation, next +4s",
			state, opID, headPolls, retries, submits, next)
	}
	if got := polls(); got != 2 {
		t.Fatalf("head status polls after due point = %d, want two", got)
	}
	if got := strings.Count(logs.String(), warning); got != 1 {
		t.Fatalf("slowdown warnings after status 503 = %d, want one; logs: %s", got, logs.String())
	}

	// Continued non-terminal answers double the wait to the 128s cap;
	// due times are exact and the operation id never changes.
	due := next.Int64
	for i, wait := range []int64{8000, 16000, 32000, 64000, 128000, 128000} {
		now = due - 1
		before := polls()
		if err := d2.runCycle(ctx); err != nil {
			t.Fatalf("early cycle %d: %v", i, err)
		}
		if got := polls(); got != before {
			t.Fatalf("head polled before due at step %d: %d -> %d", i, before, got)
		}
		now = due
		if err := d2.runCycle(ctx); err != nil {
			t.Fatalf("due cycle %d: %v", i, err)
		}
		if got := polls(); got != before+1 {
			t.Fatalf("head polls at due step %d = %d, want %d", i, got, before+1)
		}
		state, opID, headPolls, retries, submits, next = headRow()
		if state != "accepted" || opID != "head-op" || retries != 0 || submits != 1 ||
			headPolls != int64(7+i) || !next.Valid || next.Int64 != now+wait {
			t.Fatalf("step %d head = (%s, %s, polls %d, retries %d, submits %d, next %+v); want next +%dms",
				i, state, opID, headPolls, retries, submits, next, wait)
		}
		if n := len(fake.retainBodies(t)); n != 2 {
			t.Fatalf("retains at step %d = %d, want no replay", i, n)
		}
		if n := countRows(t, sqlDB, "id = 'successor' AND state = 'pending' AND submit_attempts = 0"); n != 1 {
			t.Fatalf("successor overtook stalled head at step %d", i)
		}
		due = now + wait
	}
	if fake.retryCount() != 0 {
		t.Fatalf("retry calls = %d, want none for a non-terminal operation", fake.retryCount())
	}
	if got := strings.Count(logs.String(), warning); got != 1 {
		t.Fatalf("slowdown warnings over episode = %d, want one; logs: %s", got, logs.String())
	}
}

// Slowed operations still honor every terminal and unknown answer:
// completion releases the successor, missing operations replay the
// same frozen batch and id, and failed/cancelled use the retry path.
func TestSlowedOperationStillHandlesStatus(t *testing.T) {
	ctx := context.Background()
	now := int64(1_000_000)

	t.Run("completed releases successor", func(t *testing.T) {
		fake := newFakeHindsight(t)
		d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
		d.now = func() int64 { return now }
		seedDeliveryRow(t, sqlDB, "head", "a", "ns-a", "doc", "accepted", 1, 6, nil)
		seedDeliveryRow(t, sqlDB, "successor", "a", "ns-a", "doc", "pending", 0, 0, nil)
		fake.setOpStatus("ns-a", "head-op", "completed")
		if err := d.runCycle(ctx); err != nil {
			t.Fatalf("complete cycle: %v", err)
		}
		if n := countRows(t, sqlDB, "id = 'head' AND state = 'done'"); n != 1 {
			t.Fatalf("completed head rows = %d, want done", n)
		}
		if n := countRows(t, sqlDB, "id = 'successor' AND state = 'pending' AND submit_attempts = 0"); n != 1 {
			t.Fatalf("successor should still wait until the head completes")
		}
		if err := d.runCycle(ctx); err != nil {
			t.Fatalf("successor cycle: %v", err)
		}
		if n := countRows(t, sqlDB, "id = 'successor' AND state = 'accepted' AND submit_attempts = 1"); n != 1 {
			t.Fatalf("successor rows after head completion = %d, want it submitted", n)
		}
		if n := len(fake.retainBodies(t)); n != 1 {
			t.Fatalf("retains = %d, want one for the released successor", n)
		}
	})

	for _, tc := range []struct {
		name  string
		flag  func(*fakeHindsight)
		clear func(*fakeHindsight)
	}{
		{"not_found status replays same operation", func(f *fakeHindsight) { f.opNotFound = true }, func(f *fakeHindsight) { f.opNotFound = false }},
		{"missing operation 404 replays same operation", func(f *fakeHindsight) { f.opMissing = true }, func(f *fakeHindsight) { f.opMissing = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeHindsight(t)
			d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
			clock := now
			d.now = func() int64 { return clock }
			seedDeliveryRow(t, sqlDB, "row-1", "a", "ns-a", "doc", "accepted", 1, 6, nil)
			fake.mu.Lock()
			tc.flag(fake)
			fake.mu.Unlock()
			if err := d.runCycle(ctx); err != nil {
				t.Fatalf("missing cycle: %v", err)
			}
			var state, opID string
			var polls, submits int64
			var next sql.NullInt64
			if err := sqlDB.QueryRow(
				`SELECT state, operation_id, poll_attempts, submit_attempts, next_attempt_ms
				 FROM memory_deliveries WHERE id = 'row-1'`).Scan(
				&state, &opID, &polls, &submits, &next); err != nil {
				t.Fatalf("read replayed row: %v", err)
			}
			if state != "pending" || opID != "row-1-op" || polls != 0 || submits != 2 ||
				!next.Valid || next.Int64 <= clock {
				t.Fatalf("row after missing status = (%s, %s, polls %d, submits %d, next %+v); want pending, same id, reset polls, future schedule",
					state, opID, polls, submits, next)
			}
			fake.mu.Lock()
			tc.clear(fake)
			fake.mu.Unlock()
			clock = next.Int64
			if err := d.runCycle(ctx); err != nil {
				t.Fatalf("replay cycle: %v", err)
			}
			bodies := fake.retainBodies(t)
			if len(bodies) != 1 {
				t.Fatalf("retains = %d, want one replay", len(bodies))
			}
			if got := bodies[0]["operation_id"]; got != "row-1-op" {
				t.Fatalf("replayed operation_id = %v, want row-1-op", got)
			}
			items, _ := bodies[0]["items"].([]any)
			item, _ := items[0].(map[string]any)
			if got := item["content"]; got != messages("row-1") {
				t.Fatalf("replayed content = %v, want the frozen payload %s", got, messages("row-1"))
			}
			if n := countRows(t, sqlDB, "id = 'row-1' AND state = 'accepted' AND operation_id = 'row-1-op'"); n != 1 {
				t.Fatalf("row after replay = %d, want accepted under the original id", n)
			}
		})
	}

	for _, status := range []string{"failed", "cancelled"} {
		t.Run(status+" retries and resumes fast polling", func(t *testing.T) {
			fake := newFakeHindsight(t)
			d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
			clock := now
			d.now = func() int64 { return clock }
			due := clock - 1000
			seedDeliveryRow(t, sqlDB, "row-1", "a", "ns-a", "doc", "accepted", 1, 6, &due)
			fake.setOpStatus("ns-a", "row-1-op", status)
			if err := d.runCycle(ctx); err != nil {
				t.Fatalf("retry cycle: %v", err)
			}
			if got := fake.retryCount(); got != 1 {
				t.Fatalf("retry calls = %d, want one", got)
			}
			var state, opID string
			var polls, retries int64
			var next sql.NullInt64
			if err := sqlDB.QueryRow(
				`SELECT state, operation_id, poll_attempts, retry_attempts, next_attempt_ms
				 FROM memory_deliveries WHERE id = 'row-1'`).Scan(
				&state, &opID, &polls, &retries, &next); err != nil {
				t.Fatalf("read retried row: %v", err)
			}
			if state != "accepted" || opID != "row-1-op" || polls != 0 || retries != 1 || next.Valid {
				t.Fatalf("row after retry = (%s, %s, polls %d, retries %d, next %+v); want accepted, reset fast polling, slow schedule cleared",
					state, opID, polls, retries, next)
			}
			if err := d.runCycle(ctx); err != nil {
				t.Fatalf("post-retry poll cycle: %v", err)
			}
			if err := sqlDB.QueryRow(
				`SELECT state, operation_id, poll_attempts, retry_attempts
				 FROM memory_deliveries WHERE id = 'row-1'`).Scan(
				&state, &opID, &polls, &retries); err != nil {
				t.Fatalf("read resumed row: %v", err)
			}
			if state != "accepted" || opID != "row-1-op" || polls != 1 || retries != 1 {
				t.Fatalf("row after resumed poll = (%s, %s, polls %d, retries %d); want fast polling under the same id",
					state, opID, polls, retries)
			}
			if n := len(fake.retainBodies(t)); n != 0 {
				t.Fatalf("retains = %d, want no resubmission after a provider retry", n)
			}
		})
	}
}

// A provider retry restarts the poll counter: the next non-terminal
// answer is one observation, not a replay of the operation just retried.
func TestRetryRestartsThePollCounter(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	seedDeliveryRow(t, sqlDB, "row-1", "a", "ns-a", "doc", "accepted", 1, 5, nil)
	fake.setOpStatus("", "row-1-op", "failed")

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("retry cycle: %v", err)
	}
	var state string
	var polls, retries int64
	if err := sqlDB.QueryRow(`SELECT state, poll_attempts, retry_attempts FROM memory_deliveries WHERE id = 'row-1'`).Scan(&state, &polls, &retries); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if state != "accepted" || polls != 0 || retries != 1 {
		t.Fatalf("row = (%s, polls %d, retries %d), want (accepted, 0, 1)", state, polls, retries)
	}

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("poll cycle: %v", err)
	}
	var submits int64
	if err := sqlDB.QueryRow(`SELECT state, poll_attempts, submit_attempts FROM memory_deliveries WHERE id = 'row-1'`).Scan(&state, &polls, &submits); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if state != "accepted" || polls != 1 || submits != 1 {
		t.Fatalf("row = (%s, polls %d, submits %d), want (accepted, 1, 1)", state, polls, submits)
	}
}

// A retry Hindsight refuses closes the operation for good: the frozen
// payload goes out again as a new operation instead of looping.
func TestRefusedRetryResubmitsAsNewOperation(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("first cycle: %v", err)
	}
	var first string
	if err := sqlDB.QueryRow(`SELECT operation_id FROM memory_deliveries`).Scan(&first); err != nil {
		t.Fatalf("read op: %v", err)
	}
	fake.setOpStatus("", first, "failed")
	fake.mu.Lock()
	fake.retryRefuse = true
	fake.mu.Unlock()

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("refused cycle: %v", err)
	}
	var next string
	var retries int64
	if err := sqlDB.QueryRow(`SELECT operation_id, retry_attempts FROM memory_deliveries`).Scan(&next, &retries); err != nil {
		t.Fatalf("read resubmission: %v", err)
	}
	if next == first || retries != 1 {
		t.Fatalf("row = (%s, retries %d), want a new operation id and one retry spent", next, retries)
	}
	if n := countRows(t, sqlDB, "state = 'pending'"); n != 1 {
		t.Fatalf("pending rows = %d, want the frozen payload queued for the new operation", n)
	}

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("submit cycle: %v", err)
	}
	bodies := fake.retainBodies(t)
	if len(bodies) != 2 {
		t.Fatalf("retains = %d, want the original and the resubmission", len(bodies))
	}
	if secondOp, _ := bodies[1]["operation_id"].(string); secondOp != next {
		t.Fatalf("second retain operation = %q, want the persisted new id", secondOp)
	}
	firstItems, _ := bodies[0]["items"].([]any)
	secondItems, _ := bodies[1]["items"].([]any)
	if len(firstItems) != 1 || len(secondItems) != 1 {
		t.Fatalf("items = %d/%d, want one each", len(firstItems), len(secondItems))
	}
	firstContent, _ := firstItems[0].(map[string]any)["content"].(string)
	secondContent, _ := secondItems[0].(map[string]any)["content"].(string)
	if firstContent != secondContent {
		t.Fatalf("resubmitted payload differs from the frozen one")
	}
	if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
		t.Fatalf("failed rows = %d, want none", n)
	}
}

// Every refused retry spends one of the row's retries; the last refusal
// fails the row and later cycles send nothing.
func TestRefusedRetryFailsWhenRetriesAreSpent(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("first cycle: %v", err)
	}
	fake.mu.Lock()
	fake.opStatus = "failed"
	fake.retryRefuse = true
	fake.mu.Unlock()

	for i := range d.maxOperationRetries {
		if err := d.runCycle(context.Background()); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
	}
	if n := countRows(t, sqlDB, "state = 'failed' AND last_error = 'Hindsight closed the operation and refused its retries'"); n != 1 {
		t.Fatalf("failed rows = %d, want the spent retries recorded", n)
	}
	sent := len(fake.retainBodies(t))
	if sent != d.maxOperationRetries {
		t.Fatalf("retains = %d, want one per attempt", sent)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("late cycle: %v", err)
	}
	if n := len(fake.retainBodies(t)); n != sent {
		t.Fatalf("retains after the row failed = %d, want no more sends", n)
	}
}

// A retry that finds no operation is an unknown outcome, not a failure:
// the frozen payload replays under its original id.
func TestMissingOperationOnRetryReplaysSameID(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("first cycle: %v", err)
	}
	var first string
	if err := sqlDB.QueryRow(`SELECT operation_id FROM memory_deliveries`).Scan(&first); err != nil {
		t.Fatalf("read op: %v", err)
	}
	fake.mu.Lock()
	fake.opStatus = "failed"
	fake.retryMissing = true
	fake.mu.Unlock()

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("missing cycle: %v", err)
	}
	var op string
	var submitAttempts, retries int64
	if err := sqlDB.QueryRow(`SELECT operation_id, submit_attempts, retry_attempts FROM memory_deliveries`).Scan(&op, &submitAttempts, &retries); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if op != first || submitAttempts != 2 || retries != 0 {
		t.Fatalf("row = (%s, submit %d, retries %d), want a replay under the original id", op, submitAttempts, retries)
	}
	if n := countRows(t, sqlDB, "state = 'pending'"); n != 1 {
		t.Fatalf("pending rows = %d, want the replay scheduled", n)
	}
}

// A resubmitted batch is never merged into: its payload is frozen.
func TestResubmittedBatchIsNotMergedInto(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("first cycle: %v", err)
	}
	var first string
	if err := sqlDB.QueryRow(`SELECT operation_id FROM memory_deliveries`).Scan(&first); err != nil {
		t.Fatalf("read op: %v", err)
	}
	enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")
	fake.setOpStatus("", first, "failed")
	fake.mu.Lock()
	fake.retryRefuse = true
	fake.mu.Unlock()

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("refused cycle: %v", err)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("submit cycle: %v", err)
	}
	bodies := fake.retainBodies(t)
	if len(bodies) != 2 {
		t.Fatalf("retains = %d, want the original and the resubmission", len(bodies))
	}
	items, _ := bodies[1]["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("resubmitted items = %d, want one", len(items))
	}
	content, _ := items[0].(map[string]any)["content"].(string)
	if !strings.Contains(content, "text u1") || strings.Contains(content, "text u2") {
		t.Fatalf("resubmitted content = %q, want the frozen turn alone", content)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'pending'"); n != 1 {
		t.Fatalf("successor rows = %d, want it still queued", n)
	}
}

// A batch Hindsight rejects puts its merged turns back in the queue, and
// they go out as their own batch.
func TestRejectedBatchRequeuesMergedTurns(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")
	fake.submitFail = 1
	fake.submitStatus = http.StatusUnprocessableEntity

	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-1' AND state = 'failed' AND last_error LIKE '%422'"); n != 1 {
		t.Fatalf("rejected batch rows = %d, want the failure recorded", n)
	}
	bodies := fake.retainBodies(t)
	if len(bodies) != 2 {
		t.Fatalf("retains = %d, want the rejected batch and the requeued turn", len(bodies))
	}
	items, _ := bodies[1]["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("requeued items = %d, want one", len(items))
	}
	content, _ := items[0].(map[string]any)["content"].(string)
	if !strings.Contains(content, "text u2") || strings.Contains(content, "text u1") {
		t.Fatalf("requeued content = %q, want the merged turn alone", content)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'accepted' AND coalesced_into IS NULL"); n != 1 {
		t.Fatalf("merged turns delivered = %d, want the requeued turn", n)
	}
}

// A batch whose retries Hindsight spends also requeues its merged turns.
func TestExhaustedBatchRequeuesMergedTurns(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	fake.mu.Lock()
	fake.opStatus = "failed"
	fake.mu.Unlock()
	for i := range d.maxOperationRetries + 1 {
		if err := d.runCycle(context.Background()); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
	}
	if n := countRows(t, sqlDB, "item_id = 'item-1' AND state = 'failed' AND last_error = 'operation retries exhausted'"); n != 1 {
		t.Fatalf("exhausted batch rows = %d, want the failure recorded", n)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'pending' AND coalesced_into IS NULL"); n != 1 {
		t.Fatalf("merged turns back in the queue = %d, want 1", n)
	}
	fake.mu.Lock()
	fake.opStatus = ""
	fake.mu.Unlock()
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("requeue cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'accepted'"); n != 1 {
		t.Fatalf("requeued rows accepted = %d, want 1", n)
	}
}

// Failing a batch and requeueing its turns is one write: an interrupted
// reopen leaves the batch queued and its merged turns done.
func TestRequeueIsAtomic(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")
	if _, err := sqlDB.Exec(`CREATE TRIGGER block_reopen BEFORE UPDATE OF state ON memory_deliveries
		WHEN OLD.coalesced_into IS NOT NULL
		BEGIN SELECT RAISE(ABORT, 'injected reopen failure'); END`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	fake.submitFail = 1
	fake.submitStatus = http.StatusUnprocessableEntity
	if err := d.runCycle(context.Background()); err == nil {
		t.Fatal("cycle succeeded despite the blocked reopen")
	}
	if n := countRows(t, sqlDB, "item_id = 'item-1' AND state = 'pending'"); n != 1 {
		t.Fatalf("batch rows = %d, want the failed write rolled back", n)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'done' AND coalesced_into IS NOT NULL"); n != 1 {
		t.Fatalf("merged turns = %d, want them untouched", n)
	}
	if _, err := sqlDB.Exec(`DROP TRIGGER block_reopen`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	fake.submitFail = 1
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle after rollback: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-1' AND state = 'failed'"); n != 1 {
		t.Fatalf("batch rows = %d, want the failure committed", n)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'pending' AND coalesced_into IS NULL"); n != 1 {
		t.Fatalf("merged turns back in the queue = %d, want 1", n)
	}
}

// A batch Hindsight confirmed keeps its merged turns done.
func TestConfirmedBatchKeepsMergedTurnsDone(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	fake.mu.Lock()
	fake.opStatus = "completed"
	fake.mu.Unlock()
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("confirming cycle: %v", err)
	}
	var head string
	if err := sqlDB.QueryRow(`SELECT id FROM memory_deliveries WHERE item_id = 'item-1'`).Scan(&head); err != nil {
		t.Fatalf("read head: %v", err)
	}
	if err := d.fail(context.Background(), head, "late"); err != nil {
		t.Fatalf("late fail: %v", err)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-1' AND state = 'done'"); n != 1 {
		t.Fatalf("batch rows = %d, want it still done", n)
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'done' AND coalesced_into IS NOT NULL"); n != 1 {
		t.Fatalf("merged turns = %d, want them still done", n)
	}
}

// A resubmission carries the turns merged into the batch; it is not a
// failure, so they stay merged.
func TestResubmittedBatchCarriesItsMergedTurns(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	enqueue(t, d, "item-2", TriggerAgent, "doc-1", "u2")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	var first string
	if err := sqlDB.QueryRow(`SELECT operation_id FROM memory_deliveries WHERE item_id = 'item-1'`).Scan(&first); err != nil {
		t.Fatalf("read op: %v", err)
	}
	fake.setOpStatus("", first, "failed")
	fake.mu.Lock()
	fake.retryRefuse = true
	fake.mu.Unlock()
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("refused cycle: %v", err)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("submit cycle: %v", err)
	}
	bodies := fake.retainBodies(t)
	if len(bodies) != 2 {
		t.Fatalf("retains = %d, want the original and the resubmission", len(bodies))
	}
	firstItems, _ := bodies[0]["items"].([]any)
	secondItems, _ := bodies[1]["items"].([]any)
	if len(firstItems) != 1 || len(secondItems) != 1 {
		t.Fatalf("items = %d/%d, want one each", len(firstItems), len(secondItems))
	}
	firstContent, _ := firstItems[0].(map[string]any)["content"].(string)
	secondContent, _ := secondItems[0].(map[string]any)["content"].(string)
	if firstContent != secondContent {
		t.Fatalf("resubmitted payload differs from the frozen batch")
	}
	if n := countRows(t, sqlDB, "item_id = 'item-2' AND state = 'done' AND coalesced_into IS NOT NULL"); n != 1 {
		t.Fatalf("merged turns = %d, want them still merged", n)
	}
}

// Startup reconciliation resolves the active setup for each row: an
// operation the current setup does not know is an unknown outcome, so
// the frozen payload is resent there under its original id.
func TestReconcileFollowsActiveSetup(t *testing.T) {
	current := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, current.url(), apitypes.MemoryModeExternal)
	seedDeliveryRow(t, sqlDB, "row-1", "a", "ns-a", "doc", "accepted", 1, 0, nil)

	if err := d.reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n := countRows(t, sqlDB, "id = 'row-1' AND state = 'pending' AND submit_attempts = 2"); n != 1 {
		t.Fatalf("rows = %d, want the frozen payload scheduled for replay on the active setup", n)
	}
	if err := d.retryNow(context.Background()); err != nil {
		t.Fatalf("clear backoff: %v", err)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if bodies := current.retainBodies(t); len(bodies) != 1 {
		t.Fatalf("retains on the active setup = %d, want the frozen payload resent", len(bodies))
	}
	if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
		t.Fatalf("failed rows = %d, want none", n)
	}
}

// The provider-retry budget is separate from the poll counter: an
// operation observed many times while processing must still get its
// retry call when it fails.
func TestFailedOperationGetsRetryAfterManyPolls(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	enqueue(t, d, "item-1", TriggerAgent, "doc-1", "u1")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("submit cycle: %v", err)
	}
	var opID string
	if err := sqlDB.QueryRow(`SELECT operation_id FROM memory_deliveries`).Scan(&opID); err != nil {
		t.Fatalf("read op: %v", err)
	}
	if _, err := sqlDB.Exec(`UPDATE memory_deliveries SET poll_attempts = 5`); err != nil {
		t.Fatalf("seed poll attempts: %v", err)
	}
	fake.setOpStatus("", opID, "failed")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("poll cycle: %v", err)
	}
	if fake.retryCount() != 1 {
		t.Fatalf("retry calls = %d, want the provider retry endpoint", fake.retryCount())
	}
	if n := countRows(t, sqlDB, "state = 'failed'"); n != 0 {
		t.Fatalf("failed rows = %d, want the operation retried", n)
	}
}

// The explicit save scrubs every outbound field, not just the fact:
// the model-authored category is part of the ingestion item.
func TestRetainContextIsScrubbed(t *testing.T) {
	fake := newFakeHindsight(t)
	_, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	d := NewDeliverer(sqlDB, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return fake.url(), "tenant-key", apitypes.MemoryModeExternal, nil
	}, zerolog.Nop())
	if _, err := d.EnqueueSave(context.Background(), "a", TriggerUser,
		"prefers Go", "category tenant-key", ""); err != nil {
		t.Fatalf("enqueue save: %v", err)
	}
	var category string
	if err := sqlDB.QueryRow(`SELECT retain_context FROM memory_deliveries LIMIT 1`).Scan(&category); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if strings.Contains(category, "tenant-key") {
		t.Fatalf("retain_context = %q, want the destination credential scrubbed", category)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	bodies := fake.retainBodies(t)
	if len(bodies) != 2 {
		t.Fatalf("retains = %d, want one per bank", len(bodies))
	}
	for _, body := range bodies {
		items, _ := body["items"].([]any)
		item, _ := items[0].(map[string]any)
		if label, _ := item["context"].(string); strings.Contains(label, "tenant-key") {
			t.Fatalf("wire context = %q, want it scrubbed", label)
		}
	}
}

// An invalid explicit-save timestamp is a call the model must correct,
// not a row that fails later at Hindsight.
func TestRetainRejectsInvalidTimestamp(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	for _, ts := range []string{
		"not-a-time",
		"2024-01-15T09:30:00+24:00",
		"2024-01-15T09:30:00+2400",
		"2024-01-15T09:30:00+24",
		"2024-01-15T09:30:00-24:00",
	} {
		if _, err := d.EnqueueSave(context.Background(), "a", TriggerUser, "fact", "", ts); err == nil {
			t.Fatalf("timestamp %q accepted", ts)
		}
	}
	if n := countRows(t, sqlDB, "1 = 1"); n != 0 {
		t.Fatalf("rows = %d, want none queued", n)
	}
}

// A padded timestamp is the same instant, not an invalid one: trim it
// before validating, and store ava's rendering of it.
func TestRetainTrimsTimestampBeforeValidation(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	if _, err := d.EnqueueSave(context.Background(), "a", TriggerUser, "fact", "", " 2026-12-01 "); err != nil {
		t.Fatalf("padded timestamp rejected: %v", err)
	}
	var stored string
	if err := sqlDB.QueryRow(`SELECT source_timestamp FROM memory_deliveries LIMIT 1`).Scan(&stored); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if stored != "2026-12-01T00:00:00Z" {
		t.Fatalf("source_timestamp = %q, want the trimmed timestamp in ava's rendering", stored)
	}
	if _, err := d.EnqueueSave(context.Background(), "a", TriggerUser, "fact", "", "   "); err != nil {
		t.Fatalf("blank timestamp rejected: %v", err)
	}
}

// The retain wire carries ava's rendering of the timestamp, not the
// raw text the model wrote.
func TestRetainWireTimestampIsAvasRendering(t *testing.T) {
	fake := newFakeHindsight(t)
	d, _, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	if _, err := d.EnqueueSave(context.Background(), "a", TriggerUser, "fact", "", "2024-01-15 9:30:00+00:60"); err != nil {
		t.Fatalf("enqueue save: %v", err)
	}
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	bodies := fake.retainBodies(t)
	if len(bodies) == 0 {
		t.Fatal("no retain sent")
	}
	items, _ := bodies[0]["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	item, _ := items[0].(map[string]any)
	if ts, _ := item["timestamp"].(string); ts != "2024-01-15T09:30:00+01:00" {
		t.Fatalf("wire timestamp = %q, want ava's rendering", ts)
	}
}

// ava sends its own rendering of every timestamp it reads, so Hindsight
// only ever receives a form its parser accepts; it rejects up front only
// the forms Hindsight rejects for good.
func TestParseTimestampRendersWhatHindsightAccepts(t *testing.T) {
	accepted := map[string]string{
		"2024-01-15":                  "2024-01-15T00:00:00Z",
		"2024-01-15T10:30":            "2024-01-15T10:30:00Z",
		"2024-01-15 10:30":            "2024-01-15T10:30:00Z",
		"2024-01-15T10:30:00":         "2024-01-15T10:30:00Z",
		"2024-01-15 10:30:00":         "2024-01-15T10:30:00Z",
		"2024-01-15T10:30:00Z":        "2024-01-15T10:30:00Z",
		"2024-01-15T10:30:00+02:00":   "2024-01-15T10:30:00+02:00",
		"2024-01-15T10:30:00+0200":    "2024-01-15T10:30:00+02:00",
		"2024-01-15T10:30:00+02":      "2024-01-15T10:30:00+02:00",
		"2024-01-15 10:30:00+02:00":   "2024-01-15T10:30:00+02:00",
		"2024-01-15T10:30:00.123456Z": "2024-01-15T10:30:00.123456Z",
		"2024-01-15T10:30:00.5":       "2024-01-15T10:30:00.5Z",
		"2024-01-15T9:30:00Z":         "2024-01-15T09:30:00Z",
		"2024-01-15 9:30:00":          "2024-01-15T09:30:00Z",
		"2024-01-15T09:30:00+23:59":   "2024-01-15T09:30:00+23:59",
		"2024-01-15 9:30:00+00:60":    "2024-01-15T09:30:00+01:00",
		"2024-01-15t10:30:00":         "2024-01-15T10:30:00Z",
		"unset":                       "unset",
		"UNSET":                       "unset",
		"Unset":                       "unset",
	}
	for in, want := range accepted {
		got, ok := parseTimestamp(in)
		if !ok || got != want {
			t.Errorf("parseTimestamp(%q) = %q, %v; want %q, true", in, got, ok, want)
		}
	}
	for _, in := range []string{
		"not-a-time",
		"2024-13-01",
		"2024-01-15T25:00:00",
		"0001-01-01T00:00:00Z",
		"9999-12-31T23:59:59Z",
		"0000-01-01",
		"2024-01-15T10:30:00+2",
		"2024-01-15T09:30:00+24:00",
		"2024-01-15T09:30:00+2400",
		"2024-01-15T09:30:00+24",
		"2024-01-15T09:30:00-24:00",
		"20240115T093000",
		"2024-W03-1",
		"2024-01-15T10",
		"2024-01-15T10:30:00+02:00:30",
	} {
		if got, ok := parseTimestamp(in); ok {
			t.Errorf("parseTimestamp(%q) = %q, true; want false", in, got)
		}
	}
}

// A cycle records one status observation per accepted row.
func TestAcceptedRowPolledOncePerCycle(t *testing.T) {
	fake := newFakeHindsight(t)
	d, sqlDB, _ := delivererForTest(t, fake.url(), apitypes.MemoryModeExternal)
	seedDeliveryRow(t, sqlDB, "row-1", "a", "ns-a", "doc", "accepted", 1, 0, nil)
	fake.setOpStatus("ns-a", "row-1-op", "pending")
	if err := d.runCycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if n := countRows(t, sqlDB, "poll_attempts = 1"); n != 1 {
		t.Fatalf("rows polled once = %d, want one status observation", n)
	}
}
