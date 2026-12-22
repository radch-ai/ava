package agent_test

// The mid-loop compaction lane end to end, over a real backend, real
// WS pairs, and a scripted provider: the accounting matrix (reported
// usage, estimator fallback, thresholds, unknown window), ordinary and
// rolling ranges, one operation per checkpoint, the degrades (summary
// and rotation), stops before and after commit, the provider-rejection
// backstop, the compacting status, and the reconnect hand-off after a
// committed rotation — ordinary and rolling both.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
)

// mlSummarizerCalls counts the summarization requests the mock received.
func mlSummarizerCalls(llm *mockLLM) int {
	n := 0
	for _, body := range llm.received() {
		if strings.Contains(body, "compressing an agent conversation") {
			n++
		}
	}
	return n
}

// mlStreamCalls counts the streamed requests the mock received.
func mlStreamCalls(llm *mockLLM) int {
	n := 0
	for _, body := range llm.received() {
		if strings.Contains(body, `"stream":true`) {
			n++
		}
	}
	return n
}

// midLoopRequest is one model request as the test reads it back.
type midLoopRequest struct {
	roles []string
	tools []string
	first string // the first input item's text when its role is system
}

// streamingRequests snapshots every model request's roles, tools, and
// its leading system text, so a test can prove the instruction survived
// a rotation.
func (s *mockLLM) streamingRequests(t *testing.T) []midLoopRequest {
	t.Helper()
	var out []midLoopRequest
	for _, req := range s.recorded() {
		entry := midLoopRequest{roles: make([]string, 0, len(req.Input))}
		for _, in := range req.Input {
			entry.roles = append(entry.roles, in.Role)
		}
		for _, tool := range req.Tools {
			entry.tools = append(entry.tools, tool.Name)
		}
		if len(req.Input) > 0 && req.Input[0].Role == "system" && len(req.Input[0].Content) > 0 {
			entry.first = contentText(t, req.Input[0].Content)
		}
		out = append(out, entry)
	}
	return out
}

// requireInstructionOnRequests proves a lane's instruction survived
// every rotation: each request carrying the lane's own tool must open
// with the system prompt. tools filters the lane's requests;
// instruction is the text that prompt must carry.
func requireInstructionOnRequests(t *testing.T, llm *mockLLM, tool, instruction string) {
	t.Helper()
	matched := 0
	for i, req := range llm.streamingRequests(t) {
		if !slices.Contains(req.tools, tool) {
			continue
		}
		require.NotEmpty(t, req.roles, "request %d has no messages", i)
		require.Equal(t, "system", req.roles[0], "request %d lost its instruction: %v", i, req.roles)
		require.Contains(t, req.first, instruction)
		matched++
	}
	require.GreaterOrEqual(t, matched, 2, "the instruction must ride at least the pre- and post-rotation requests")
}

// --- reply builders: turns carry their tool calls and the reported
// usage on the completed event; the summarizer gets a non-streamed
// completion. ---

// mlTurnUsage splits a reported turn total the way the lane accounts it.
func mlTurnUsage(usage int) testprovider.Usage {
	if usage == 0 {
		return testprovider.Usage{}
	}
	return testprovider.Usage{Input: usage - 10, Output: 10}
}

// mlToolTurn is one streamed turn: a tool call per id, ending completed
// with the reported usage; usage 0 reports none.
func mlToolTurn(name string, callIDs []string, usage int) testprovider.Reply {
	events := []testprovider.Event{testprovider.CreatedEvent("resp-ml")}
	for i, id := range callIDs {
		events = append(events, testprovider.CallItemEvents(i, "fc-"+id, id, name, `{"query":"run it"}`)...)
	}
	events = append(events, testprovider.CompletedEvent("resp-ml", mlTurnUsage(usage)))
	return testprovider.Stream(events...)
}

// mlToolTurnArgs is mlToolTurn with model-authored arguments large
// enough to move the estimator — the fallback path's fuel.
func mlToolTurnArgs(name, callID, arguments string, usage int) testprovider.Reply {
	events := append([]testprovider.Event{testprovider.CreatedEvent("resp-ml")},
		testprovider.CallItemEvents(0, "fc-"+callID, callID, name, arguments)...)
	events = append(events, testprovider.CompletedEvent("resp-ml", mlTurnUsage(usage)))
	return testprovider.Stream(events...)
}

// mlToolTurnContent is mlToolTurn with assistant content riding the
// same response — user-visible bulk the in-range reduction cannot shrink.
func mlToolTurnContent(name string, callIDs []string, content string, usage int) testprovider.Reply {
	events := []testprovider.Event{testprovider.CreatedEvent("resp-ml")}
	for i, id := range callIDs {
		events = append(events, testprovider.CallItemEvents(i, "fc-"+id, id, name, `{"query":"run it"}`)...)
	}
	events = append(events, testprovider.MessageItemEvents(len(callIDs), "msg-ml", "final_answer", content)...)
	events = append(events, testprovider.CompletedEvent("resp-ml", mlTurnUsage(usage)))
	return testprovider.Stream(events...)
}

// mlFinal is the terminal answer, with optional reported usage.
func mlFinal(content string, usage int) testprovider.Reply {
	reply := testprovider.TextStream("resp-ml", "final_answer", content)
	if usage > 0 {
		reply = testprovider.WithUsage(reply, testprovider.Usage{Input: usage - 5, Output: 5})
	}
	return reply
}

// mlSummary is one non-streamed summarizer completion.
func mlSummary(text string) testprovider.Reply {
	return testprovider.CompletedResponse("resp-sum", text)
}

// midLoopManager wires the lane over the real backend — resolution
// through the registered provider row, the window its listing names —
// and one counting fake tool.
func midLoopManager(t *testing.T, svc *backend.RunService, echo *fakeTool, reads *atomic.Int32) *agent.UserAgentManager {
	t.Helper()
	hook := &journalHook{}
	hook.LifecycleJournal = svc
	opts := &agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		ActiveThreadID: svc.ActiveThreadID,
	}
	if reads != nil {
		opts.GetAgentThread = countingThreadSource(svc, reads)
	} else {
		opts.GetAgentThread = svc.GetAgentThread
	}
	if echo != nil {
		opts.Tools = fixedTools(echo)
	}
	return hookedManager(t, opts, hook)
}

func threadRefs(t *testing.T, sqlDB *sql.DB, agent, thread string) []string {
	t.Helper()
	rows, err := sqlDB.Query(
		`SELECT message_id FROM thread_context_refs WHERE agent_id = ? AND thread_id = ? ORDER BY position`,
		agent, thread)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		out = append(out, id)
	}
	return out
}

func seedSummaryOnlyThread(t *testing.T, sqlDB *sql.DB, agent, summary string) {
	t.Helper()
	thread := agent + "-sum"
	base := time.Now().Add(-time.Hour).UnixMilli()
	seed := &schema.AgenticMessage{
		Role:          schema.AgenticRoleTypeUser,
		ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.UserInputText{Text: summary})},
	}
	seed.Extra = map[string]any{backend.ExtraIsSummary: true}
	payload, err := json.Marshal(seed)
	require.NoError(t, err)
	tx, err := sqlDB.Begin()
	require.NoError(t, err)
	_, err = tx.Exec(
		`INSERT INTO threads (id, agent_id, previous_thread_id, kind, created_at)
		 VALUES (?, ?, ?, 'compact', ?)`, thread, agent, agent+"-t1", base)
	require.NoError(t, err)
	_, err = tx.Exec(
		`INSERT INTO thread_messages (id, agent_id, payload, created_at, run_id, thread_id, is_summary)
		 VALUES (?, ?, ?, ?, '', ?, 1)`, agent+"-summary", agent, string(payload), base+1, thread)
	require.NoError(t, err)
	_, err = tx.Exec(`UPDATE agents SET active_thread_id = ? WHERE id = ?`, thread, agent)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
}

func userRowID(t *testing.T, sqlDB *sql.DB, agent, item string) string {
	t.Helper()
	rows, err := sqlDB.Query(
		`SELECT id, payload FROM thread_messages WHERE agent_id = ? AND run_id = ?
		   AND function_tool_result_call_id IS NULL AND error IS NULL
		 ORDER BY created_at ASC, id ASC`,
		agent, item)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var payload sql.NullString
		require.NoError(t, rows.Scan(&id, &payload))
		var msg schema.AgenticMessage
		require.NoError(t, json.Unmarshal([]byte(payload.String), &msg))
		if msg.Role == schema.AgenticRoleTypeUser {
			return id
		}
	}
	t.Fatalf("no prompt user row for run %s", item)
	return ""
}

// 1. Below threshold, usage present: no rotation, no extra thread read,
// the run completes normally.
func TestMidLoopBelowThresholdNoRotation(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "moderate outcome"}
	b := contextStack(t, "agent-mlbelow")
	sess := windowedSession(t, 100000, mlToolTurn("echo_tool", []string{"call-1"}, 300), mlFinal("the answer", 0))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlbelow", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	var reads atomic.Int32
	mgr := midLoopManager(t, b.runs, echo, &reads)
	before := activeThreadID(t, sqlDB, "agent-mlbelow")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlbelow", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.NotContains(t, kinds, apitypes.LifecycleConversationRefresh)
	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-mlbelow"))
	require.Equal(t, int32(1), reads.Load(), "the prompt prep's single read; the checkpoint adds none")
}

// 2. Reported usage at exactly 80% of the window triggers.
func TestMidLoopExactThresholdTriggers(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "small outcome"}
	b := contextStack(t, "agent-mlexact")
	sess := windowedSession(t, 2000, mlToolTurn("echo_tool", []string{"call-1"}, 1600), mlSummary("mid summary"), mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlexact", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)
	before := activeThreadID(t, sqlDB, "agent-mlexact")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlexact", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	refresh := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleConversationRefresh && ev.ItemID == prompt
	})
	require.NotNil(t, refresh.Page)
	_, _ = drainToTerminal(t, c, prompt)
	require.NotEqual(t, before, activeThreadID(t, sqlDB, "agent-mlexact"))
	require.Equal(t, 1, mlSummarizerCalls(llm))
}

// 3. Reported 78% plus the new tool results crossing 80%: ordinary
// rotation — successor summary and references to the prompt and its
// turns, the item rebound and still running, the refresh event with
// the page, one user row, no tool rerun, queued prompts untouched.
func TestMidLoopReportedUsagePlusToolDeltaRotates(t *testing.T) {
	big := strings.Repeat("measurement observation record ", 40) // ~180 tokens
	echo := &fakeTool{name: "echo_tool", result: big}
	b := contextStack(t, "agent-mlrotate")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1", "call-2"}, 1560), // 78% + delta crosses
		mlSummary("mid summary"), mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlrotate", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)
	source := activeThreadID(t, sqlDB, "agent-mlrotate")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlrotate", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	// A second prompt waits behind the active run the whole time.
	queued, err := admitItem(t, mgr, "agent-mlrotate", "conn-1", sc, "behind", &entry, "")
	require.NoError(t, err)

	refresh := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleConversationRefresh && ev.ItemID == prompt
	})
	successor := refresh.ThreadID
	require.Equal(t, source, refresh.PreviousThreadID)
	require.NotNil(t, refresh.Page)
	require.NotEmpty(t, refresh.Page.Items)
	require.Equal(t, apitypes.ThreadRoleDivider, refresh.Page.Items[0].Role)

	// The queued prompt has not advanced; the running item is started,
	// its writes rebound.
	require.Equal(t, "accepted", itemStates(t, sqlDB, "agent-mlrotate")[queued])
	require.Equal(t, successor, itemThreadOfLane(t, sqlDB, "agent-mlrotate", prompt))
	require.Equal(t, "started", itemStates(t, sqlDB, "agent-mlrotate")[prompt])

	// Ordinary retention: the successor references the prompt row and
	// the turn's group and both parallel outcomes.
	refs := threadRefs(t, sqlDB, "agent-mlrotate", successor)
	require.Len(t, refs, 4)
	require.Equal(t, userRowID(t, sqlDB, "agent-mlrotate", prompt), refs[0])

	// The run finishes in the successor; one user row, no tool rerun.
	terminal, _ := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, successor, terminal.ThreadID)
	var ids []string
	userRows, err := sqlDB.Query(
		`SELECT id FROM thread_messages WHERE agent_id = 'agent-mlrotate' AND run_id = ? AND is_summary = 0`, prompt)
	require.NoError(t, err)
	for userRows.Next() {
		var id string
		require.NoError(t, userRows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, userRows.Err())
	require.NoError(t, userRows.Close())
	var users int
	for _, id := range ids {
		if storedKind(t, sqlDB, id) == "user" {
			users++
		}
	}
	require.Equal(t, 1, users)
	require.Len(t, echo.ranWith(), 2, "each scripted call ran exactly once")

	// The summarizer saw the older prefix, not the live turn.
	require.Equal(t, 1, mlSummarizerCalls(llm))

	// The queued prompt claims next and writes its user row into the
	// same successor — the queue continues in the rotated thread. The
	// claim races this test's own queries, so wait for the row instead
	// of trusting the scheduler.
	require.Eventually(t, func() bool {
		for _, r := range compactRows(t, sqlDB, "agent-mlrotate", successor) {
			if r[0] == "user" && r[1] == "behind" {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)

	// The next model request ran in the successor: its summary and
	// answer rows lead the successor's context; the queued prompt's
	// row follows once its own turn starts.
	rows := compactRows(t, sqlDB, "agent-mlrotate", successor)
	require.GreaterOrEqual(t, len(rows), 3)
	require.Equal(t, [2]string{"user", "mid summary"}, rows[0])
	require.Equal(t, [2]string{"assistant", "the answer"}, rows[1])
}

// 4. Usage absent: the estimator over the last request and response
// triggers the same rotation — a small window and a heavy call group.
func TestMidLoopEstimatorFallbackRotates(t *testing.T) {
	blob := strings.Repeat("measurement observation record ", 300) // ~900 BPE tokens
	echo := &fakeTool{name: "echo_tool", result: "small"}
	b := contextStack(t, "agent-mlfallback")
	sess := windowedSession(t, 1000, mlToolTurnArgs("echo_tool", "call-1", `{"query":"`+blob+`"}`, 0), mlSummary("fallback summary"), mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlfallback", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)
	before := activeThreadID(t, sqlDB, "agent-mlfallback")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlfallback", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.NotEqual(t, before, activeThreadID(t, sqlDB, "agent-mlfallback"))
	require.Equal(t, 1, mlSummarizerCalls(llm))
}

// 5. A summary-only older prefix takes rolling fallback: only the
// latest complete batch is referenced; the prompt row stays in its
// physical thread.
// storedKind names a stored row for assertions: journal errors are
// "error", function_tool_result rows are "tool", otherwise the message
// role.
func storedKind(t *testing.T, sqlDB *sql.DB, id string) string {
	t.Helper()
	var errText, payload sql.NullString
	require.NoError(t, sqlDB.QueryRow(
		`SELECT error, payload FROM thread_messages WHERE id = ?`, id).Scan(&errText, &payload))
	if errText.Valid {
		return string(apitypes.ThreadRoleError)
	}
	var msg schema.AgenticMessage
	require.NoError(t, json.Unmarshal([]byte(payload.String), &msg))
	for _, b := range msg.ContentBlocks {
		if b.FunctionToolResult != nil {
			return "tool"
		}
	}
	return string(msg.Role)
}

func TestMidLoopRollingRetainsLatestBatch(t *testing.T) {
	big := strings.Repeat("measurement observation record ", 40)
	echo := &fakeTool{name: "echo_tool", result: big}
	b := contextStack(t, "agent-mlrolling")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1000), // 50%: no trigger
		mlToolTurn("echo_tool", []string{"call-2"}, 1700), // 85%: trigger
		mlSummary("rolling summary"),
		mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedSummaryOnlyThread(t, sqlDB, "agent-mlrolling", "prior summary")
	mgr := midLoopManager(t, b.runs, echo, nil)
	source := activeThreadID(t, sqlDB, "agent-mlrolling")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlrolling", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	refresh := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleConversationRefresh && ev.ItemID == prompt
	})
	successor := refresh.ThreadID
	require.Equal(t, source, refresh.PreviousThreadID)

	// Rolling: exactly the trailing group and its outcome.
	refs := threadRefs(t, sqlDB, "agent-mlrolling", successor)
	require.Len(t, refs, 2)
	var roles []string
	for _, r := range refs {
		roles = append(roles, storedKind(t, sqlDB, r))
	}
	require.Equal(t, []string{"assistant", "tool"}, roles)

	// The prompt row stays physically in the source thread.
	require.Equal(t, source, rowThreadOf(t, sqlDB, userRowID(t, sqlDB, "agent-mlrolling", prompt)))

	// The refresh page shows divider, summary, then the batch.
	var pageRoles []string
	for _, it := range refresh.Page.Items {
		pageRoles = append(pageRoles, string(it.Role))
	}
	require.Equal(t, []string{"divider", "assistant", "tool"}, pageRoles[:3])

	_, _ = drainToTerminal(t, c, prompt)
	require.Equal(t, 1, mlSummarizerCalls(llm))
}

// 6. One operation per checkpoint: usage stays over the threshold
// after the rotation, and the run finishes with exactly one
// summarization — no same-checkpoint second pass.
func TestMidLoopOneOperationPerCheckpoint(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "small"}
	b := contextStack(t, "agent-mlone")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1900), // 95%: trigger at checkpoint one
		mlSummary("first summary"),
		mlToolTurn("echo_tool", []string{"call-2"}, 1900), // still 95%: a later turn
		mlSummary("second summary"),
		mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlone", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlone", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	rotations := 0
	for _, k := range kinds {
		if k == apitypes.LifecycleConversationRefresh {
			rotations++
		}
	}
	require.Equal(t, 2, rotations, "one rotation per completed turn, none extra")
	require.Equal(t, 2, mlSummarizerCalls(llm))
}

// 7. An unknown window skips the percentage policy — no invented
// capacity, no rotation.
func TestMidLoopUnknownWindowSkips(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "small"}
	b := contextStack(t, "agent-mlzero")
	sess := windowedSession(t, 0, mlToolTurn("echo_tool", []string{"call-1"}, 999999), mlFinal("the answer", 0))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlzero", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)
	before := activeThreadID(t, sqlDB, "agent-mlzero")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlzero", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.NotContains(t, kinds, apitypes.LifecycleConversationRefresh)
	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-mlzero"))
}

// 8. A summarization failure degrades: no successor, no refresh, the
// run completes uncompacted in the original thread.
func TestMidLoopSummarizerFailureDegrades(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "small"}
	b := contextStack(t, "agent-mldegrade")
	sess := windowedSession(t, 2000, mlToolTurn("echo_tool", []string{"call-1"}, 1900), mlSummary(""), mlFinal("the answer", 0)) // empty summary: the engine's no-content failure
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mldegrade", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)
	before := activeThreadID(t, sqlDB, "agent-mldegrade")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mldegrade", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.NotContains(t, kinds, apitypes.LifecycleConversationRefresh)
	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-mldegrade"))
	require.Equal(t, before, terminal.ThreadID, "the answer settles in the unchanged thread")
}

// 8b. A rotation the commit's guards reject — here a forged open
// invocation, the boundary the rotation must never cross — degrades
// like a summarization failure: no successor, no refresh, and the
// run completes in the unchanged thread.
func TestMidLoopRotationFailureDegrades(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "small"}
	b := contextStack(t, "agent-mlrotfail")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1900),
		testprovider.Gate("parked"),
		mlSummary("mid summary"),
		mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlrotfail", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)
	before := activeThreadID(t, sqlDB, "agent-mlrotfail")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlrotfail", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	waitForRequests(t, llm, 2)
	// The rotation is parked behind its summarization: forge an open
	// invocation for the running item, so the commit's between-turns
	// guard rejects the attempt instead of crossing it.
	_, err = sqlDB.Exec(`INSERT INTO tool_invocations
		(id, agent_id, item_id, call_id, name, args, started_ms, state)
		VALUES ('ghost', 'agent-mlrotfail', ?, 'call-x', 'echo_tool', '{}', 0, 'open')`, prompt)
	require.NoError(t, err)
	llm.OpenGate("parked")

	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.NotContains(t, kinds, apitypes.LifecycleConversationRefresh)
	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-mlrotfail"))
	require.Equal(t, before, terminal.ThreadID, "the answer settles in the unchanged thread")
	require.Equal(t, 1, mlSummarizerCalls(llm))
}

// 8c. No fit gate: an oversized successor the provider rejects fails
// through the ordinary run-error path — no second rotation, no retry,
// no truncation — and the committed transition stays real.
func TestMidLoopProviderRejectionAfterRotation(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "small"}
	b := contextStack(t, "agent-mlrej")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1900), // 95%: rotate
		mlSummary("mid summary"),
		testprovider.JSONReply(http.StatusBadRequest, `{"error":{"message":"maximum context length exceeded","type":"invalid_request_error"}}`))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlrej", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlrej", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemFailed, terminal.Outcome)
	require.Contains(t, kinds, apitypes.LifecycleConversationRefresh)
	require.Equal(t, 1, mlSummarizerCalls(llm), "no retry: exactly the one rotation's summarization")
	require.Equal(t, 2, mlStreamCalls(llm), "the rejected request was sent, not retried")
	successor := activeThreadID(t, sqlDB, "agent-mlrej")
	require.Equal(t, successor, terminal.ThreadID, "settlement anchors to the committed successor")
	require.Equal(t, successor, itemThreadOfLane(t, sqlDB, "agent-mlrej", prompt))
}

// 9. A stop while the summarization is in flight cancels the run: no
// successor, no refresh, and the queue's stop semantics hold.
func TestMidLoopStopDuringSummarizeCancels(t *testing.T) {
	big := strings.Repeat("measurement observation record ", 40)
	echo := &fakeTool{name: "echo_tool", result: big}
	b := contextStack(t, "agent-mlstop1")
	sess := windowedSession(t, 2000, mlToolTurn("echo_tool", []string{"call-1"}, 1560), testprovider.Gate("parked"), mlSummary("mid summary"), mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlstop1", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)
	before := activeThreadID(t, sqlDB, "agent-mlstop1")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlstop1", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	behind, err := admitItem(t, mgr, "agent-mlstop1", "conn-1", sc, "behind", &entry, "")
	require.NoError(t, err)
	waitForRequests(t, llm, 2)
	mgr.Interrupt("agent-mlstop1")
	llm.OpenGate("parked")

	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemStopped, terminal.Outcome)
	require.NotContains(t, kinds, apitypes.LifecycleConversationRefresh)
	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-mlstop1"))
	// Waiting work means the stop sets the hold: the queued prompt
	// stays queued and does not run on its own.
	require.Equal(t, "accepted", itemStates(t, sqlDB, "agent-mlstop1")[behind])
	final := queueStateUntil(t, c, func(q wstypes.QueueStateEvent) bool {
		return len(q.Items) == 1 && q.Items[0].ID == behind
	})
	require.True(t, final.Held, "a stop with waiting work sets the hold")
	require.Equal(t, "queued", final.Items[0].Status)
}

// 10. A stop after the rotation committed keeps the transition: the
// item settles stopped in the successor, and the refresh was
// delivered.
func TestMidLoopStopAfterCommitKeepsSuccessor(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "small"}
	b := contextStack(t, "agent-mlstop2")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1900),
		mlSummary("mid summary"),
		testprovider.Gate("second"), // park the second model request
		mlToolTurn("echo_tool", []string{"call-2"}, 1900))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlstop2", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlstop2", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	refresh := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleConversationRefresh && ev.ItemID == prompt
	})
	successor := refresh.ThreadID
	require.NotNil(t, refresh.Page)

	// The second request is parked mid-flight: the stop lands here.
	mgr.Interrupt("agent-mlstop2")
	llm.OpenGate("second")
	terminal, _ := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemStopped, terminal.Outcome)
	require.Equal(t, successor, activeThreadID(t, sqlDB, "agent-mlstop2"))
	require.Equal(t, successor, itemThreadOfLane(t, sqlDB, "agent-mlstop2", prompt))
	require.Equal(t, successor, terminal.ThreadID, "settlement anchors to the committed successor")
}

// 11. The Compacting flag rides lane_status through the mid-loop
// summarization while the item stays Working.
func TestMidLoopCompactingStatusWhileWorking(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "small"}
	b := contextStack(t, "agent-mlstatus")
	sess := windowedSession(t, 2000, mlToolTurn("echo_tool", []string{"call-1"}, 1900), testprovider.Gate("parked"), mlSummary("mid summary"), mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlstatus", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-mlstatus", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	waitForRequests(t, llm, 2)

	var during []wstypes.LaneStatus
	compacting := laneStatusUntil(t, c, func(s wstypes.LaneStatus) bool { return s.Compacting }, &during)
	require.True(t, compacting.Working, "the item keeps working while mid-loop compaction runs")

	llm.OpenGate("parked")
	var after []wstypes.LaneStatus
	cleared := laneStatusUntil(t, c, func(s wstypes.LaneStatus) bool { return !s.Compacting && s.Working }, &after)
	require.True(t, cleared.Active)
	laneStatusUntil(t, c, func(s wstypes.LaneStatus) bool { return !s.Compacting && !s.Working }, nil)
}

// 12. A connection joining after a committed rotation gets the
// authoritative snapshot: the successor's page, and a live prefix that
// does not re-insert the original user row at the tail.
func TestMidLoopReconnectAfterRotation(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "small"}
	b := contextStack(t, "agent-mljoin")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1900),
		mlSummary("mid summary"),
		testprovider.Gate("second"),
		mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs
	seedConversation(t, sqlDB, "agent-mljoin", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)

	c1, sc1 := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mljoin", "conn-1", sc1, "continue", &entry, "")
	require.NoError(t, err)
	refresh := readLifecycle(t, c1, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleConversationRefresh && ev.ItemID == prompt
	})
	successor := refresh.ThreadID

	// A device joins while the post-rotation request is parked: the
	// authoritative snapshot is the successor's projection, and the
	// restored live prefix does not re-insert the original user row.
	snap, err := svc.SyncSnapshot(context.Background(), "agent-mljoin", 20)
	require.NoError(t, err)
	require.Equal(t, successor, snap.Page.ThreadID)
	require.NotEmpty(t, snap.Page.Items)
	require.Equal(t, apitypes.ThreadRoleDivider, snap.Page.Items[0].Role)
	found := false
	for _, it := range snap.Page.Items {
		if it.ID == userRowID(t, sqlDB, "agent-mljoin", prompt) {
			found = true
		}
	}
	require.True(t, found, "the successor page carries the referenced prompt row")

	c2, sc2 := wsPair(t)
	ready := readSyncReady(t, mgr, "agent-mljoin", "conn-2", sc2, c2)
	require.Empty(t, ready.Queue.Items)
	require.False(t, ready.Queue.Held)
	require.NotNil(t, ready.Prefix)
	require.Equal(t, prompt, ready.Prefix.ItemID)
	require.Empty(t, ready.Prefix.UserMessageID,
		"the live tail must not re-insert the user row the projection already places")
	require.Empty(t, ready.Prefix.Content,
		"the live tail must not re-insert the prompt after rotation")

	llm.OpenGate("second")
	terminal, _ := drainToTerminal(t, c1, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, successor, terminal.ThreadID)
}

// 12b. Reconnect after a ROLLING rotation: the prompt row stays in its
// earlier segment, so the successor's snapshot page must not carry it,
// and the restored live prefix must not re-insert it at the tail.
func TestMidLoopReconnectAfterRollingRotation(t *testing.T) {
	big := strings.Repeat("measurement observation record ", 40)
	echo := &fakeTool{name: "echo_tool", result: big}
	b := contextStack(t, "agent-mljoinroll")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1000), // 50%: no trigger
		mlToolTurn("echo_tool", []string{"call-2"}, 1700), // 85%: rolling rotation
		mlSummary("rolling summary"),
		testprovider.Gate("post"), // park the post-rotation request
		mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs
	seedSummaryOnlyThread(t, sqlDB, "agent-mljoinroll", "prior summary")
	mgr := midLoopManager(t, b.runs, echo, nil)

	c1, sc1 := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mljoinroll", "conn-1", sc1, "continue", &entry, "")
	require.NoError(t, err)
	refresh := readLifecycle(t, c1, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleConversationRefresh && ev.ItemID == prompt
	})
	successor := refresh.ThreadID

	// A device joins while the post-rotation request is parked: the
	// authoritative snapshot is the successor's page, which carries the
	// summary and the referenced batch but not the prompt row.
	snap, err := svc.SyncSnapshot(context.Background(), "agent-mljoinroll", 20)
	require.NoError(t, err)
	require.Equal(t, successor, snap.Page.ThreadID)
	userID := userRowID(t, sqlDB, "agent-mljoinroll", prompt)
	for _, it := range snap.Page.Items {
		require.NotEqual(t, userID, it.ID,
			"rolling: the prompt row stays in its earlier display segment")
	}

	c2, sc2 := wsPair(t)
	ready := readSyncReady(t, mgr, "agent-mljoinroll", "conn-2", sc2, c2)
	require.Empty(t, ready.Queue.Items)
	require.False(t, ready.Queue.Held)
	require.NotNil(t, ready.Prefix)
	require.Equal(t, prompt, ready.Prefix.ItemID)
	require.Empty(t, ready.Prefix.UserMessageID,
		"the live tail must not re-insert the user row the earlier segment already shows")
	require.Empty(t, ready.Prefix.Content,
		"the live tail must not re-insert the prompt after rotation")

	llm.OpenGate("post")
	terminal, _ := drainToTerminal(t, c1, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, successor, terminal.ThreadID)
}

// 12c. A rolling summary input that overflows preflight is reduced in
// memory: the big first-turn result inside the selected range becomes
// the neutral omission note — never a restore placeholder — and the
// rotation still commits so the run completes in the successor.
func TestMidLoopRollingReductionUsesNeutralOmission(t *testing.T) {
	big := strings.Repeat("measurement observation record ", 300)
	echo := &fakeTool{name: "echo_tool", result: big}
	b := contextStack(t, "agent-mlnote")
	sess := windowedSession(t, 1300,
		// reported usage below the trigger; the estimated delta over
		// the big turn-1 result still trips the first rotation
		mlToolTurn("echo_tool", []string{"call-1"}, 1000),
		mlSummary("rolling one"),
		// crossing it: the second rolling rotation
		mlToolTurn("echo_tool", []string{"call-2"}, 1700),
		mlSummary("rolling two"),
		mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedSummaryOnlyThread(t, sqlDB, "agent-mlnote", "prior summary")
	mgr := midLoopManager(t, b.runs, echo, nil)

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlnote", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	refreshes := 0
	for _, k := range kinds {
		if k == apitypes.LifecycleConversationRefresh {
			refreshes++
		}
	}
	require.Equal(t, 2, refreshes,
		"two rolling rotations: the second one's summary input carries the big result")

	// The second rotation's summarization is the reduced one: its
	// selected range reaches the big first-turn result, which the
	// preflight overflows on and the reduction replaces.
	var noted int
	nonStreaming := 0
	for _, b := range llm.received() {
		if strings.Contains(b, `"stream":true`) {
			continue
		}
		nonStreaming++
		if strings.Contains(b, "[tool output omitted from this summarization request:") {
			noted++
		}
		require.NotContains(t, b, "[elided tool output:",
			"a temporary omission is not a restore placeholder")
	}
	require.Equal(t, 2, nonStreaming, "one summarization per rotation")
	require.Equal(t, 1, noted, "exactly the second rotation's input was reduced")
}

// 13. A rolling selection too large to compact usefully — its bulk is
// assistant content, which the in-range reduction cannot shrink —
// degrades silently: no rotation, no summarization wire call (the fit
// check fails first), and the run finishes in the unchanged thread.
// No retry loop: the checkpoint runs once and the run ends.
func TestMidLoopOversizedRangeDegradesWithoutRetry(t *testing.T) {
	big := strings.Repeat("measurement observation record ", 600)
	echo := &fakeTool{name: "echo_tool", result: "small"}
	b := contextStack(t, "agent-mlbig")
	sess := windowedSession(t, 2000,
		mlToolTurnContent("echo_tool", []string{"call-1"}, big, 1000), // 50%: no trigger
		mlToolTurn("echo_tool", []string{"call-2"}, 1700),             // 85%: trigger
		mlSummary("rolling summary"),
		mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedSummaryOnlyThread(t, sqlDB, "agent-mlbig", "prior summary")
	mgr := midLoopManager(t, b.runs, echo, nil)
	before := activeThreadID(t, sqlDB, "agent-mlbig")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlbig", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.NotContains(t, kinds, apitypes.LifecycleConversationRefresh)
	require.Equal(t, before, activeThreadID(t, sqlDB, "agent-mlbig"))
	require.Equal(t, before, terminal.ThreadID, "the answer settles in the unchanged thread")
	require.Equal(t, 0, mlSummarizerCalls(llm), "the fit check fails before any summarization request")
	require.Equal(t, 3, mlStreamCalls(llm), "no retry: exactly the three scripted model requests")
}

// 14. The rolling continuation's replacement context opens with a
// user-side checkpoint frame: its request would otherwise carry no
// user-role message — rolling summarizes the prompt itself — and
// message-shape-strict providers reject such lists outright. The
// ordinary frame keeps the assistant seed beside its retained prompt.
func TestMidLoopRollingContinuationCarriesUserFrame(t *testing.T) {
	big := strings.Repeat("measurement observation record ", 40)
	echo := &fakeTool{name: "echo_tool", result: big}
	b := contextStack(t, "agent-mluserframe")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1000), // 50%: no trigger
		mlToolTurn("echo_tool", []string{"call-2"}, 1700), // 85%: rolling rotation
		mlSummary("rolling summary"),
		mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedSummaryOnlyThread(t, sqlDB, "agent-mluserframe", "prior summary")
	mgr := midLoopManager(t, b.runs, echo, nil)

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mluserframe", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	terminal, kinds := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Contains(t, kinds, apitypes.LifecycleConversationRefresh)

	// The summarizer's requests carry no tools; the three model
	// requests do, so tools mark the model-call spine.
	var modelReqs []responsesRequest
	for _, req := range llm.recorded() {
		if len(req.Tools) == 0 {
			continue // the summarizer's non-streaming request
		}
		modelReqs = append(modelReqs, req)
	}
	require.Len(t, modelReqs, 3, "two tool turns plus the final answer")
	post := modelReqs[2]
	require.Equal(t, "user", post.Input[0].Role,
		"the rolling checkpoint rides as a user-side frame")
	require.Equal(t, "rolling summary", contentText(t, post.Input[0].Content))
	require.Equal(t, "function_call", post.Input[1].Type,
		"the retained batch's call group follows the frame")
}

// 15. A mid-loop rotation stores what it stored before the cutover: one
// summary row in the successor, the source rows referenced in order, and
// the summarizer called without tools.
func TestMidLoopRotationsUnchanged(t *testing.T) {
	big := strings.Repeat("measurement observation record ", 40)
	echo := &fakeTool{name: "echo_tool", result: big}
	b := contextStack(t, "agent-mlv8")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1", "call-2"}, 1560),
		mlSummary("mid summary"),
		mlFinal("the answer", 0))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-mlv8", []seedRun{
		{runID: "t1", callID: "call-seed", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := midLoopManager(t, b.runs, echo, nil)
	source := activeThreadID(t, sqlDB, "agent-mlv8")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlv8", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	refresh := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleConversationRefresh && ev.ItemID == prompt
	})
	successor := refresh.ThreadID
	terminal, _ := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)

	// The rotation writes exactly one summary row; the final answer
	// may land beside it while the run continues.
	rows := compactRows(t, sqlDB, "agent-mlv8", successor)
	require.NotEmpty(t, rows)
	require.Equal(t, [2]string{"user", "mid summary"}, rows[0])
	require.LessOrEqual(t, len(rows), 2, "summary plus at most the final answer")
	var summaries int
	require.NoError(t, sqlDB.QueryRow(
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-mlv8' AND thread_id = ? AND is_summary = 1`,
		successor).Scan(&summaries))
	require.Equal(t, 1, summaries)

	// The live run's rows, referenced in order: the prompt, its call
	// group and both tool results.
	require.Equal(t, source, refresh.PreviousThreadID)
	refs := threadRefs(t, sqlDB, "agent-mlv8", successor)
	var roles []string
	for _, id := range refs {
		roles = append(roles, storedKind(t, sqlDB, id))
	}
	require.Equal(t, []string{"user", "assistant", "tool", "tool"}, roles)

	// The summarizer ran once, without tools.
	require.Equal(t, 1, mlSummarizerCalls(llm))
	var summarizer []responsesRequest
	for _, req := range llm.recorded() {
		if len(req.Tools) == 0 {
			summarizer = append(summarizer, req)
		}
	}
	require.Len(t, summarizer, 1, "exactly the summarization call carries no tools")
}

// 15b. The rolling rotation inside the same check: only the latest batch
// is referenced, and the prompt row stays physical in its earlier thread.
func TestMidLoopRollingRotationsUnchanged(t *testing.T) {
	big := strings.Repeat("measurement observation record ", 40)
	echo := &fakeTool{name: "echo_tool", result: big}
	b := contextStack(t, "agent-mlv8roll")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1000),
		mlToolTurn("echo_tool", []string{"call-2"}, 1700),
		mlSummary("rolling summary"),
		mlFinal("the answer", 0))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedSummaryOnlyThread(t, sqlDB, "agent-mlv8roll", "prior summary")
	mgr := midLoopManager(t, b.runs, echo, nil)
	source := activeThreadID(t, sqlDB, "agent-mlv8roll")

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlv8roll", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	refresh := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleConversationRefresh && ev.ItemID == prompt
	})
	successor := refresh.ThreadID
	_, _ = drainToTerminal(t, c, prompt)

	// The rotation writes exactly one summary row; the final answer
	// may land beside it while the run continues.
	rows := compactRows(t, sqlDB, "agent-mlv8roll", successor)
	require.NotEmpty(t, rows)
	require.Equal(t, [2]string{"user", "rolling summary"}, rows[0])
	require.LessOrEqual(t, len(rows), 2, "summary plus at most the final answer")
	var summaries int
	require.NoError(t, sqlDB.QueryRow(
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-mlv8roll' AND thread_id = ? AND is_summary = 1`,
		successor).Scan(&summaries))
	require.Equal(t, 1, summaries)

	refs := threadRefs(t, sqlDB, "agent-mlv8roll", successor)
	require.Len(t, refs, 2)
	var roles []string
	for _, id := range refs {
		roles = append(roles, storedKind(t, sqlDB, id))
	}
	require.Equal(t, []string{"assistant", "tool"}, roles)
	require.Equal(t, source, rowThreadOf(t, sqlDB, userRowID(t, sqlDB, "agent-mlv8roll", prompt)),
		"the prompt row stays physically in the earlier thread")
}

// --- shared helpers ---

func itemThreadOfLane(t *testing.T, sqlDB *sql.DB, agent, item string) string {
	t.Helper()
	var thread sql.NullString
	require.NoError(t, sqlDB.QueryRow(
		`SELECT thread_id FROM queue_items WHERE agent_id = ? AND id = ?`, agent, item).Scan(&thread))
	return thread.String
}

func rowThreadOf(t *testing.T, sqlDB *sql.DB, rowID string) string {
	t.Helper()
	var thread string
	require.NoError(t, sqlDB.QueryRow(
		`SELECT thread_id FROM thread_messages WHERE id = ?`, rowID).Scan(&thread))
	return thread
}

// A first prompt on an empty thread still compacts mid-loop: the
// compactor is attached on every prompt, and the rolling fallback takes
// the latest native batch.
func TestMidLoopRollingCompactionOnFirstPrompt(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "outcome"}
	b := newStackBackend(t)
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1680),
		mlSummary("mid summary"),
		mlFinal("the answer", 0))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

	c, sc := wsPair(t)
	prompt := submitStackEntry(t, mgr, "agent-mlfirst", "conn-1", sc, "first prompt", &entry)
	refresh := readLifecycle(t, c, func(ev apitypes.LifecycleEvent) bool {
		return ev.Kind == apitypes.LifecycleConversationRefresh && ev.ItemID == prompt
	})
	require.NotNil(t, refresh.Page)
	terminal, _ := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.NotEqual(t, "agent-mlfirst-t1", activeThreadID(t, b.sqlDB, "agent-mlfirst"),
		"a long first run must rotate through the rolling fallback")
	require.Len(t, echo.ranWith(), 1)
}

// The ordinary mid-loop cut keeps the current prompt when the history
// carries a call left without a result: the call replays with Ava's
// record, and the cut counts the view that carries both.
func TestMidLoopOrdinaryCutKeepsPromptAfterFilteredHistory(t *testing.T) {
	cfg := &apitypes.AgentConfig{
		AgentEditableFields: apitypes.AgentEditableFields{
			Soul: &apitypes.SoulConfig{Personality: "You are warm.", Identity: "A research companion."},
		},
	}
	echo := &fakeTool{name: "echo_tool", result: "small outcome"}
	b := contextStack(t, "agent-mlcut")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1700),
		mlSummary("mid summary"),
		mlFinal("the answer", 0))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	seedConversation(t, b.sqlDB, "agent-mlcut", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: "small"},
	})
	// The call left without a result: stored, and replayed with Ava's record.
	insertOrphanCall(t, b.sqlDB, "agent-mlcut", "agent-mlcut-t1", "orphan-call")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		GetAgentConfig: fixedConfig(cfg),
		Tools:          fixedTools(echo),
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-mlcut", "conn-1", sc, "continue", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "the answer", p.Content)

	reqs := stackRecorded(t, sess)
	require.Len(t, reqs, 3, "tool turn, summarization, continuation")
	var texts []string
	for _, in := range reqs[2].Input {
		if len(in.Content) == 0 {
			continue
		}
		texts = append(texts, contentText(t, in.Content))
	}
	require.Contains(t, texts, "continue",
		"the current prompt must survive the mid-loop cut: %v", texts)
	// The seventh row is back in: the first request carries the call and
	// its record, the summary names the record, and the cut over that
	// view still keeps the prompt.
	bodies := stackRequests(t, sess, http.MethodPost, "/responses")
	require.Contains(t, bodies[0].Body, "orphan-call")
	require.Contains(t, bodies[0].Body, "[tool call: outcome unknown]")
	require.Contains(t, bodies[1].Body, "[tool echo_tool] [tool call: outcome unknown]",
		"the summary range carries the record")
	require.GreaterOrEqual(t, len(reqs[2].Input), 3)
	require.Equal(t, "system", reqs[2].Input[0].Role,
		"the continuation must lead with the persona")
	require.Equal(t, agent.BuildSystemPrompt(cfg), contentText(t, reqs[2].Input[0].Content))
	require.Equal(t, "user", reqs[2].Input[1].Role,
		"the summary's user frame follows the persona")
	require.Equal(t, "mid summary", contentText(t, reqs[2].Input[1].Content))
}

// The cut counts the replay view, not the stored rows: a declaration a
// later run supersedes is dropped from the view, and the cut must not
// move past the current prompt.
func TestMidLoopOrdinaryCutCountsTheViewNotStoredRows(t *testing.T) {
	echo := &fakeTool{name: "echo_tool", result: "small outcome"}
	b := contextStack(t, "agent-mlcount")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1700),
		mlSummary("mid summary"),
		mlFinal("the answer", 0))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	// Stored on the empty thread, so it sorts first: it declares call-2
	// before the second run redeclares it with its result.
	insertOrphanCall(t, b.sqlDB, "agent-mlcount", "agent-mlcount-t1", "call-2")
	seedConversation(t, b.sqlDB, "agent-mlcount", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: "small"},
	})
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-mlcount", "conn-1", sc, "continue", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "the answer", p.Content)

	reqs := stackRecorded(t, sess)
	require.Len(t, reqs, 3, "tool turn, summarization, continuation")
	var texts []string
	for _, in := range reqs[2].Input {
		if len(in.Content) == 0 {
			continue
		}
		texts = append(texts, contentText(t, in.Content))
	}
	require.Contains(t, texts, "continue",
		"the current prompt must survive the mid-loop cut: %v", texts)
	require.NotContains(t, fmt.Sprint(texts), "[tool call:",
		"a superseded declaration gets no record")
}

// A mid-loop rotation keeps the persona frame ahead of the seeded
// summary: the continuation request still leads with the system prompt,
// exactly once, and the summary follows as the user frame.
func TestMidLoopRollingKeepsPersonaPrefix(t *testing.T) {
	cfg := &apitypes.AgentConfig{
		AgentEditableFields: apitypes.AgentEditableFields{
			Soul: &apitypes.SoulConfig{Personality: "You are warm.", Identity: "A research companion."},
		},
	}
	echo := &fakeTool{name: "echo_tool", result: "outcome"}
	b := newStackBackend(t)
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1680),
		mlSummary("mid summary"),
		mlFinal("the answer", 0))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		GetAgentConfig: fixedConfig(cfg),
		Tools:          fixedTools(echo),
	})

	c, sc := wsPair(t)
	prompt := submitStackEntry(t, mgr, "agent-mlpersona", "conn-1", sc, "first prompt", &entry)
	terminal, _ := drainToTerminal(t, c, prompt)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.NotEqual(t, "agent-mlpersona-t1", activeThreadID(t, b.sqlDB, "agent-mlpersona"),
		"the long first run must rotate through the rolling fallback")

	reqs := stackRecorded(t, sess)
	require.Len(t, reqs, 3, "tool turn, summarization, continuation")
	continuation := reqs[2].Input
	require.GreaterOrEqual(t, len(continuation), 2)
	require.Equal(t, "system", continuation[0].Role,
		"the continuation must lead with the persona")
	require.Equal(t, agent.BuildSystemPrompt(cfg), contentText(t, continuation[0].Content))
	require.Equal(t, "user", continuation[1].Role)
	require.Equal(t, "mid summary", contentText(t, continuation[1].Content))
	persona := agent.BuildSystemPrompt(cfg)
	count := 0
	for _, in := range continuation {
		if len(in.Content) == 0 {
			continue
		}
		if contentText(t, in.Content) == persona {
			count++
		}
	}
	require.Equal(t, 1, count, "the persona must appear exactly once")
}

// The mid-loop summary knows the run's provider key: a short sealed
// value inside the key must not split it into a recoverable residue.
func TestMidLoopSummaryRedactsProviderKeyAroundShortKnownValue(t *testing.T) {
	const key = "tenant-secret-1-xyz987654"
	echo := &fakeTool{name: "echo_tool", result: "small outcome"}
	b := contextStack(t, "agent-mlkey")
	sess := windowedSession(t, 2000,
		mlToolTurn("echo_tool", []string{"call-1"}, 1600),
		mlSummary("mid summary includes "+key),
		mlFinal("the answer", 0))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, key)
	sqlDB, svc := b.sqlDB, b.runs
	seedConversation(t, sqlDB, "agent-mlkey", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	mgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		ActiveThreadID: svc.ActiveThreadID,
		GetAgentThread: svc.GetAgentThread,
		Tools: func(ctx context.Context, agentID, trigger string, memoryEnabled bool) (backend.RunTools, error) {
			tools, err := fixedTools(echo)(ctx, agentID, trigger, memoryEnabled)
			if err != nil {
				return backend.RunTools{}, err
			}
			tools.Scrubber = backend.NewScrubber([]string{"1"})
			return tools, nil
		},
	}, &journalHook{LifecycleJournal: svc})

	c, sc := wsPair(t)
	prompt, err := admitItem(t, mgr, "agent-mlkey", "conn-1", sc, "continue", &entry, "")
	require.NoError(t, err)
	_, _ = drainToTerminal(t, c, prompt)

	successor := activeThreadID(t, sqlDB, "agent-mlkey")
	rows := compactRows(t, sqlDB, "agent-mlkey", successor)
	require.NotEmpty(t, rows)
	require.Contains(t, rows[0][1], "mid summary")
	require.NotContains(t, rows[0][1], "tenant-secret", "the summary stored part of the provider credential")
	require.NotContains(t, rows[0][1], "xyz987654")
	require.Contains(t, rows[0][1], "[REDACTED:secret]")
}
