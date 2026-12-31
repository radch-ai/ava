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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
	"github.com/radch-ai/ava/gateway/wstypes"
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
	openaiD := stackLLM(t,
		modeldouble.Say("first answer"),
		modeldouble.Say("second answer"))
	anthropicD := anthropicLLM(t, modeldouble.Say("never reached"))
	b := newStackBackend(t)
	openaiEntry := registerLLM(t, b, openaiD, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	anthropicEntry := registerLLM(t, b, anthropicD, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		ModelFactory: providerRoute(openaiD, map[string]*double{anthropicEntry.ProviderID: anthropicD}),
	})

	c, sc := wsPair(t)
	first, err := admitItem(t, mgr, "agent-bind", "conn-1", sc, "first", &openaiEntry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "first answer", p.Content)

	bound := protocolOf(t, b.sqlDB, "agent-bind", "agent-bind-t1")
	require.True(t, bound.Valid, "the first prompt left the thread unbound")
	require.Equal(t, "openai-responses", bound.String)

	// A same-protocol prompt answers on the bound thread — the binding
	// is the thread's, not the item's.
	second, err := admitItem(t, mgr, "agent-bind", "conn-1", sc, "second", &openaiEntry, "")
	require.NoError(t, err)
	_, p = readUntilMessage(t, c)
	require.Equal(t, "second answer", p.Content)
	require.Equal(t, 2, openaiD.CallCount())

	// A cross-protocol prompt never reaches a model: the check fails
	// before any history leaves and nothing is written — not even an
	// error row, because the failure settles exactly like a failed
	// start.
	c2, sc2 := wsPair(t)
	cross, err := admitItem(t, mgr, "agent-bind", "conn-2", sc2, "cross protocol", &anthropicEntry, "")
	require.NoError(t, err)

	wantMsg := `this thread's history is bound to openai-responses; model "test-model" uses anthropic — use /new or /compact to switch providers`
	failure := readRunError(t, c2)
	require.Equal(t, cross, failure.RunID)
	require.Equal(t, wantMsg, failure.Message)

	require.Zero(t, anthropicD.CallCount(),
		"no generation request may leave the host on a mismatch")
	rows := storedRows(t, b.sqlDB, "agent-bind")
	require.Len(t, rows, 4, describe(rows)) // the two successful runs' rows only
	for _, row := range rows {
		require.NotEqual(t, cross, row.RunID, "the rejected prompt left a row: "+describe(rows))
	}
	require.Equal(t, "openai-responses", protocolOf(t, b.sqlDB, "agent-bind", "agent-bind-t1").String,
		"the mismatch must keep the binding")
	_ = first
	_ = second
}

// /new starts an unbound thread: the successor's first prompt binds to
// whatever protocol the user selects then.
func TestNewThreadStartsUnboundAndRebinds(t *testing.T) {
	openaiD := stackLLM(t, modeldouble.Say("one"))
	anthropicD := anthropicLLM(t, modeldouble.Say("two"))
	b := newStackBackend(t)
	openaiEntry := registerLLM(t, b, openaiD, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	anthropicEntry := registerLLM(t, b, anthropicD, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		ModelFactory: providerRoute(openaiD, map[string]*double{anthropicEntry.ProviderID: anthropicD}),
	})

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-rebind", "conn-1", sc, "first", &openaiEntry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "one", p.Content)
	require.Equal(t, "openai-responses", protocolOf(t, b.sqlDB, "agent-rebind", "agent-rebind-t1").String)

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
	openaiD := stackLLM(t,
		modeldouble.Say("first answer"),
		modeldouble.Say("the summary"),
		modeldouble.Say("after answer"))
	anthropicD := anthropicLLM(t, modeldouble.Say("bound fresh"))
	b := newStackBackend(t)
	openaiEntry := registerLLM(t, b, openaiD, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	anthropicEntry := registerLLM(t, b, anthropicD, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		ModelFactory: providerRoute(openaiD, map[string]*double{anthropicEntry.ProviderID: anthropicD}),
	})

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-cbind", "conn-1", sc, "run one", &openaiEntry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "first answer", p.Content)
	oldThread := activeThreadID(t, b.sqlDB, "agent-cbind")
	require.Equal(t, "openai-responses", protocolOf(t, b.sqlDB, "agent-cbind", oldThread).String)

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
	openaiD := windowedLLM(t, 1500,
		modeldouble.Say("auto summary"),
		modeldouble.Say("the answer"))
	b := contextStack(t, "agent-abind")
	openaiEntry := registerLLM(t, b, openaiD, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	seedConversation(t, b.sqlDB, "agent-abind", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: bulk},
		{runID: "t2", callID: "call-2", rowID: "row-new", name: "fetch", result: bulk},
	})
	mgr := llmManager(t, b, openaiD, nil)

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-abind", "conn-1", sc, "continue", &openaiEntry, "")
	require.NoError(t, err)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "the answer", p.Content)

	successor := activeThreadID(t, b.sqlDB, "agent-abind")
	require.NotEqual(t, "agent-abind-t1", successor, "the history pressure must have rotated")
	require.Equal(t, "openai-responses", protocolOf(t, b.sqlDB, "agent-abind", successor).String,
		"an automatic compaction keeps the thread's binding")
}

// The backend's binding guard: a bind attempt on a thread that already
// holds history — the stale or raced case — silently matches nothing,
// and the binding stands.
func TestStartItemBindOnHistoriedThreadIsSilentNoOp(t *testing.T) {
	sqlDB, svc := contextBackend(t, "agent-bindevent")
	_, err := svc.AcceptItem(context.Background(), "agent-bindevent", "p1", "hello", "prompt", nil)
	require.NoError(t, err)
	openai := apitypes.ProviderProtocolOpenAIResponses
	_, _, err = svc.StartItem(context.Background(), "agent-bindevent", "p1", &openai, nil)
	require.NoError(t, err)
	require.Equal(t, "openai-responses", protocolOf(t, sqlDB, "agent-bindevent", "agent-bindevent-t1").String)

	// A second item started with a different bind: the guard sees the
	// thread's rows — the first prompt's included — and matches nothing.
	_, err = svc.AcceptItem(context.Background(), "agent-bindevent", "p2", "again", "prompt", nil)
	require.NoError(t, err)
	anthropic := apitypes.ProviderProtocolAnthropic
	start, _, err := svc.StartItem(context.Background(), "agent-bindevent", "p2", &anthropic, nil)
	require.NoError(t, err, "a stale bind is a silent skip, never a failure")
	require.NotEmpty(t, start.UserMessageID, "the prompt still commits its user row")
	require.Equal(t, "openai-responses", protocolOf(t, sqlDB, "agent-bindevent", "agent-bindevent-t1").String,
		"a raced bind must not move the binding")
}
