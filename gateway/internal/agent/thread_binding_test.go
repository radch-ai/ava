package agent_test

// The thread-protocol binding, end to end over the real lane and store:
// the first prompt binds its thread to the resolved model's protocol,
// a same-protocol prompt keeps running on the bound thread, a
// cross-protocol prompt fails with the one pinned message before
// anything leaves the host, /new and a manual /compact start their
// successors unbound, an automatic pre-prompt compaction inherits the
// predecessor's binding, and the backend's SQL guard turns a stale
// bind attempt into a silent no-op.

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// protocolOf reads one thread's stored binding; NULL reads as invalid.
func protocolOf(t *testing.T, sqlDB *sql.DB, agentID, threadID string) sql.NullString {
	t.Helper()
	var bound sql.NullString
	require.NoError(t, sqlDB.QueryRow(
		`SELECT provider_protocol FROM threads WHERE agent_id = ? AND id = ?`,
		agentID, threadID).Scan(&bound))
	return bound
}

// The first prompt binds its thread's protocol; a same-protocol prompt
// keeps answering on the bound thread; a cross-protocol prompt fails
// with the pinned message, sends nothing, writes no history row, and
// keeps the binding.
func TestFirstPromptBindsThreadProtocol(t *testing.T) {
	openaiLLM := testprovidertest.Session(t,
		testprovider.TextStream("resp-1", "final_answer", "first answer"),
		testprovider.TextStream("resp-2", "final_answer", "second answer"))
	b := newStackBackend(t)
	openaiEntry := registerProvider(t, b, openaiLLM, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	first, err := admitItem(t, mgr, "agent-bind", "conn-1", sc, "first", &openaiEntry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "first answer", p.Content)

	bound := protocolOf(t, b.sqlDB, "agent-bind", "agent-bind-t1")
	require.True(t, bound.Valid, "the first prompt left the thread unbound")
	require.Equal(t, "openai", bound.String)

	// A same-protocol prompt answers on the bound thread — the binding
	// is the thread's, not the item's.
	second, err := admitItem(t, mgr, "agent-bind", "conn-1", sc, "second", &openaiEntry, "")
	require.NoError(t, err)
	_, p = readUntilMessage(t, c)
	require.Equal(t, "second answer", p.Content)
	require.Len(t, stackRequests(t, openaiLLM, http.MethodPost, "/responses"), 2)

	// A cross-protocol prompt never reaches a model: the check fails
	// before any history leaves and nothing is written — not even an
	// error row, because the failure settles exactly like a failed
	// start.
	anthropicLLM := anthropicSession(t, testprovider.ClaudeTextStream("resp-a", "never reached"))
	anthropicEntry := registerProvider(t, b, anthropicLLM, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	c2, sc2 := wsPair(t)
	cross, err := admitItem(t, mgr, "agent-bind", "conn-2", sc2, "cross protocol", &anthropicEntry, "")
	require.NoError(t, err)

	wantMsg := `this thread's history is bound to openai; model "test-model" uses anthropic — use /new or /compact to switch providers`
	failure := readRunError(t, c2)
	require.Equal(t, cross, failure.RunID)
	require.Equal(t, wantMsg, failure.Message)

	require.Empty(t, stackRequests(t, anthropicLLM, http.MethodPost, "/v1/messages"),
		"no generation request may leave the host on a mismatch")
	rows := storedRows(t, b.sqlDB, "agent-bind")
	require.Len(t, rows, 4, describe(rows)) // the two successful runs' rows only
	for _, row := range rows {
		require.NotEqual(t, cross, row.RunID, "the rejected prompt left a row: "+describe(rows))
	}
	require.Equal(t, "openai", protocolOf(t, b.sqlDB, "agent-bind", "agent-bind-t1").String,
		"the mismatch must keep the binding")
	_ = first
	_ = second
}

// /new starts an unbound thread: the successor's first prompt binds to
// whatever protocol the user selects then.
func TestNewThreadStartsUnboundAndRebinds(t *testing.T) {
	openaiLLM := testprovidertest.Session(t, testprovider.TextStream("resp-1", "final_answer", "one"))
	anthropicLLM := anthropicSession(t, testprovider.ClaudeTextStream("resp-2", "two"))
	b := newStackBackend(t)
	openaiEntry := registerProvider(t, b, openaiLLM, apitypes.ProviderProtocolOpenAI, "sk-test")
	anthropicEntry := registerProvider(t, b, anthropicLLM, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-rebind", "conn-1", sc, "first", &openaiEntry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "one", p.Content)
	require.Equal(t, "openai", protocolOf(t, b.sqlDB, "agent-rebind", "agent-rebind-t1").String)

	// The switch itself binds nothing; the new thread starts NULL.
	cmdID := newItemID()
	require.NoError(t, mgr.Submit("agent-rebind", cmdID, "/new", nil, wstypes.QueueItemKindNewThread))
	switched := readUntilCommandCompleted(t, c)
	require.NotNil(t, switched)
	fresh := switched.ThreadID
	require.Equal(t, "agent-rebind-t1", switched.PreviousThreadID)
	require.False(t, protocolOf(t, b.sqlDB, "agent-rebind", fresh).Valid,
		"a /new successor must start unbound")

	// Its first prompt binds the new selection — the opposite protocol.
	c2, sc2 := wsPair(t)
	_, err = admitItem(t, mgr, "agent-rebind", "conn-2", sc2, "fresh protocol", &anthropicEntry, "")
	require.NoError(t, err)
	_, p2 := readUntilMessage(t, c2)
	require.Equal(t, "two", p2.Content)
	require.Equal(t, "anthropic", protocolOf(t, b.sqlDB, "agent-rebind", fresh).String)
}

// A manual /compact successor is unbound: the user asked for a reset,
// so its first prompt binds to whatever protocol is selected then,
// even the opposite one.
func TestManualCompactSuccessorIsUnbound(t *testing.T) {
	openaiLLM := testprovidertest.Session(t,
		testprovider.TextStream("resp-1", "final_answer", "first answer"),
		testprovider.CompletedResponse("resp-summary", "the summary"),
		testprovider.TextStream("resp-2", "final_answer", "after answer"))
	anthropicLLM := anthropicSession(t, testprovider.ClaudeTextStream("resp-3", "bound fresh"))
	b := newStackBackend(t)
	openaiEntry := registerProvider(t, b, openaiLLM, apitypes.ProviderProtocolOpenAI, "sk-test")
	anthropicEntry := registerProvider(t, b, anthropicLLM, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-cbind", "conn-1", sc, "run one", &openaiEntry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "first answer", p.Content)
	oldThread := activeThreadID(t, b.sqlDB, "agent-cbind")
	require.Equal(t, "openai", protocolOf(t, b.sqlDB, "agent-cbind", oldThread).String)

	compactID, err := admitItem(t, mgr, "agent-cbind", "conn-1", sc, "/compact", &openaiEntry, wstypes.QueueItemKindCompact)
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, compactID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	successor := activeThreadID(t, b.sqlDB, "agent-cbind")
	require.NotEqual(t, oldThread, successor)
	require.False(t, protocolOf(t, b.sqlDB, "agent-cbind", successor).Valid,
		"a manual compaction successor must start unbound")

	// The successor's first prompt binds the new selection — here the
	// opposite protocol, proving the reset.
	c2, sc2 := wsPair(t)
	_, err = admitItem(t, mgr, "agent-cbind", "conn-2", sc2, "continue", &anthropicEntry, "")
	require.NoError(t, err)
	_, p2 := readUntilMessage(t, c2)
	require.Equal(t, "bound fresh", p2.Content)
	require.Equal(t, "anthropic", protocolOf(t, b.sqlDB, "agent-cbind", successor).String)
}

// An automatic pre-prompt compaction is continuation, not reset: the
// successor inherits the predecessor's binding, so the very prompt
// that triggered it runs on without a protocol change.
func TestAutomaticCompactionInheritsBinding(t *testing.T) {
	bulk := strings.Repeat("measurement observation record ", 400)
	openaiLLM := windowedSession(t, 1500,
		testprovider.CompletedResponse("resp-sum", "auto summary"),
		testprovider.TextStream("resp-run", "final_answer", "the answer"))
	b := contextStack(t, "agent-abind")
	openaiEntry := registerProvider(t, b, openaiLLM, apitypes.ProviderProtocolOpenAI, "sk-test")
	seedConversation(t, b.sqlDB, "agent-abind", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: bulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: bulk},
	})
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-abind", "conn-1", sc, "continue", &openaiEntry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "the answer", p.Content)

	successor := activeThreadID(t, b.sqlDB, "agent-abind")
	require.NotEqual(t, "agent-abind-t1", successor, "the history pressure must have rotated")
	require.Equal(t, "openai", protocolOf(t, b.sqlDB, "agent-abind", successor).String,
		"an automatic compaction keeps the thread's binding")
}

// The backend's binding guard: a bind attempt on a thread that already
// holds history — the stale or raced case — silently matches nothing,
// and the binding stands.
func TestStartItemBindOnHistoriedThreadIsSilentNoOp(t *testing.T) {
	sqlDB, svc := contextBackend(t, "agent-bindevent")
	_, err := svc.AcceptItem(context.Background(), "agent-bindevent", "p1", "hello", "prompt", nil)
	require.NoError(t, err)
	openai := apitypes.ProviderProtocolOpenAI
	_, _, err = svc.StartItem(context.Background(), "agent-bindevent", "p1", &openai, nil)
	require.NoError(t, err)
	require.Equal(t, "openai", protocolOf(t, sqlDB, "agent-bindevent", "agent-bindevent-t1").String)

	// A second item started with a different bind: the guard sees the
	// thread's rows — the first prompt's included — and matches nothing.
	_, err = svc.AcceptItem(context.Background(), "agent-bindevent", "p2", "again", "prompt", nil)
	require.NoError(t, err)
	anthropic := apitypes.ProviderProtocolAnthropic
	start, _, err := svc.StartItem(context.Background(), "agent-bindevent", "p2", &anthropic, nil)
	require.NoError(t, err, "a stale bind is a silent skip, never a failure")
	require.NotEmpty(t, start.UserMessageID, "the prompt still commits its user row")
	require.Equal(t, "openai", protocolOf(t, sqlDB, "agent-bindevent", "agent-bindevent-t1").String,
		"a raced bind must not move the binding")
}
