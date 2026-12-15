package agent_test

// The provider stack acceptance pins: full operation URLs
// drive both listing and a run, an interrupted tool call replays with
// Ava's record through both bridges, Claude's signed thinking survives a
// reload, a truncated Anthropic summary commits nothing, /compact
// checks the bound protocol before its no-op, the mid-loop seed is a
// user frame, escaped credentials in tool arguments scrub before
// storage, and a secret in a field that must stay opaque fails the
// write.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/cloudwego/eino/schema/openai"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// insertThreadMessage writes one raw stored row — the corruption and
// interruption fixtures a normal write path cannot produce.
func insertThreadMessage(t *testing.T, sqlDB *sql.DB, id, agentID, threadID, runID, role, payload string) {
	t.Helper()
	_, err := sqlDB.Exec(
		`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, role, payload)
		 VALUES (?, ?, ?, ?, (SELECT COALESCE(MAX(created_at), 0) + 1 FROM thread_messages), ?, ?)`,
		id, agentID, threadID, runID, role, payload)
	require.NoError(t, err)
}

// insertOrphanCall stores an assistant call group whose outcome never
// landed — the interrupted-tool shape replay keeps with Ava's record.
func insertOrphanCall(t *testing.T, sqlDB *sql.DB, agentID, threadID, callID string) {
	t.Helper()
	msg := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolCall{
			CallID: callID, Name: "echo_tool", Arguments: `{"query":"x"}`,
		})},
		ResponseMeta: &schema.AgenticResponseMeta{
			OpenAIExtension: &openai.ResponseMetaExtension{ID: "resp-orphan", Status: openai.ResponseStatusCompleted},
		},
	}
	raw, err := json.Marshal(msg)
	require.NoError(t, err)
	insertThreadMessage(t, sqlDB, agentID+"-orphan", agentID, threadID, "run-orphan", "assistant", string(raw))
}

// A provider URL pasted as a full operation URL — behind a proxy
// prefix — normalizes once, and the saved base drives both the listing
// probe and the run.
func TestStackOperationURLRegistration(t *testing.T) {
	openaiSess := testprovidertest.Session(t, testprovider.TextStream("resp-1", "final_answer", "openai answer"))
	anthropicSess := anthropicSession(t, testprovider.ClaudeTextStream("resp-a1", "anthropic answer"))
	b := newStackBackend(t)
	openaiEntry := registerProviderAt(t, b, openaiSess.URL()+"/responses", apitypes.ProviderProtocolOpenAI, "sk-openai")
	anthropicEntry := registerProviderAt(t, b, anthropicSess.URL()+"/v1/messages", apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-opurl", "conn-1", sc, "hello", &openaiEntry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "openai answer", p.Content)
	require.Len(t, stackRequests(t, openaiSess, http.MethodPost, "/responses"), 1)
	require.NotEmpty(t, stackRequests(t, openaiSess, http.MethodGet, "/models"),
		"the registration probe listed models on the saved base")

	_, err := admitItem(t, mgr, "agent-opurl", "conn-1", sc, "/new", nil, wstypes.QueueItemKindNewThread)
	require.NoError(t, err)
	readUntilCommandCompleted(t, c)
	submitStackEntry(t, mgr, "agent-opurl", "conn-1", sc, "claude hello", &anthropicEntry)
	_, p = readUntilMessage(t, c)
	require.Equal(t, "anthropic answer", p.Content)
	require.Len(t, stackRequests(t, anthropicSess, http.MethodPost, "/v1/messages"), 1)
	require.NotEmpty(t, stackRequests(t, anthropicSess, http.MethodGet, "/v1/models"),
		"the registration probe listed models on the saved base")
}

// An interrupted tool run — a stored call group with no outcome —
// replays through both bridges as the call followed by Ava's record of
// it. Saved rows are untouched, the tool never runs, and no outcome is
// invented.
func TestStackInterruptedCallReplayBothProtocols(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol apitypes.ProviderProtocol
		session  func(*testing.T) *testprovidertest.Provider
		check    func(*testing.T, *testprovidertest.Provider)
	}{
		{
			name:     "openai",
			protocol: apitypes.ProviderProtocolOpenAI,
			session: func(t *testing.T) *testprovidertest.Provider {
				return testprovidertest.Session(t, testprovider.TextStream("resp-1", "final_answer", "after"))
			},
			check: func(t *testing.T, sess *testprovidertest.Provider) {
				posts := stackRequests(t, sess, http.MethodPost, "/responses")
				require.Len(t, posts, 1)
				require.Contains(t, posts[0].Body, "orphan-call",
					"the call left without a result must replay")
				require.Contains(t, posts[0].Body, "[tool call: outcome unknown]",
					"followed by Ava's record")
				require.Contains(t, posts[0].Body, "Ava has no recorded result for this call.")
			},
		},
		{
			name:     "anthropic",
			protocol: apitypes.ProviderProtocolAnthropic,
			session: func(t *testing.T) *testprovidertest.Provider {
				return anthropicSession(t, testprovider.ClaudeTextStream("resp-a1", "after"))
			},
			check: func(t *testing.T, sess *testprovidertest.Provider) {
				reqs := stackClaudeRequests(t, sess)
				require.Len(t, reqs, 1)
				var sawCall, sawRecord bool
				for _, msg := range reqs[0].Messages {
					for _, block := range msg.Content {
						if block.Type == "tool_use" && block.ID == "orphan-call" {
							sawCall = true
						}
						if block.Type == "tool_result" && block.ToolUseID == "orphan-call" {
							sawRecord = true
						}
					}
				}
				require.True(t, sawCall, "the call left without a result must replay")
				require.True(t, sawRecord, "Ava's record must follow it")
				body := stackRequests(t, sess, http.MethodPost, "/v1/messages")[0].Body
				require.Contains(t, body, "[tool call: outcome unknown]")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := contextStack(t, "agent-orphan")
			threadID := "agent-orphan-t1"
			insertOrphanCall(t, b.sqlDB, "agent-orphan", threadID, "orphan-call")
			before := storedRows(t, b.sqlDB, "agent-orphan")
			sess := tc.session(t)
			entry := registerProvider(t, b, sess, tc.protocol, "sk-test")
			echo := &fakeTool{name: "echo_tool", result: "must not run"}
			mgr := stackManager(t, b, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

			c, sc := wsPair(t)
			submitStackEntry(t, mgr, "agent-orphan", "conn-1", sc, "continue", &entry)
			_, p := readUntilMessage(t, c)
			require.Equal(t, "after", p.Content)
			tc.check(t, sess)

			require.Empty(t, echo.ranWith(), "an unanswered call must never be rerun")
			after := storedRows(t, b.sqlDB, "agent-orphan")
			payloadByID := make(map[string]string, len(after))
			for _, row := range after {
				payloadByID[row.ID] = row.Payload
				require.NotEqual(t, "orphan-call", toolResultCallID(row))
			}
			for _, row := range before {
				require.Equal(t, row.Payload, payloadByID[row.ID],
					"an interrupted row must stay untouched")
			}
		})
	}
}

// toolResultCallID reads a row's tool-result call id, "" when it is not
// an outcome row.
func toolResultCallID(row threadRow) string {
	if result := toolResultOf(row); result != nil {
		return result.CallID
	}
	return ""
}

// Claude's signed thinking + tool turn survives storage and reload: the
// second prompt's Messages request carries the thinking block with its
// text and signature, then the call and its result.
func TestStackClaudeSignedThinkingReload(t *testing.T) {
	turn := append([]testprovider.Event{testprovider.ClaudeMessageStart("msg-1")},
		testprovider.ClaudeThinkingBlock(0, "signed thinking", "sig-1")...)
	turn = append(turn, testprovider.ClaudeToolUseBlock(1, "toolu-1", "echo_tool", `{"query":"otters"}`)...)
	turn = append(turn, testprovider.ClaudeStop("tool_use")...)
	sess := anthropicSession(t,
		testprovider.ClaudeStream(turn...),
		testprovider.ClaudeTextStream("msg-2", "first answer"),
		testprovider.ClaudeTextStream("msg-3", "second answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		Tools: fixedTools(&fakeTool{name: "echo_tool", result: "tool says hi"}),
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-cthink", "conn-1", sc, "use the tool", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "first answer", p.Content)
	submitStackEntry(t, mgr, "agent-cthink", "conn-1", sc, "again", &entry)
	_, p = readUntilMessage(t, c)
	require.Equal(t, "second answer", p.Content)

	reqs := stackClaudeRequests(t, sess)
	require.Len(t, reqs, 3, "tool call, tool continuation, replay")
	replayed := reqs[2].Messages
	require.Len(t, replayed, 5, "prompt, thinking+call, result, answer, second prompt")
	assistant := replayed[1]
	require.Equal(t, "assistant", assistant.Role)
	require.Len(t, assistant.Content, 2)
	require.Equal(t, "thinking", assistant.Content[0].Type)
	require.Equal(t, "signed thinking", assistant.Content[0].Thinking)
	require.Equal(t, "sig-1", assistant.Content[0].Signature)
	require.Equal(t, "tool_use", assistant.Content[1].Type)
	require.Equal(t, "toolu-1", assistant.Content[1].ID)
	result := replayed[2]
	require.Equal(t, "user", result.Role)
	require.Equal(t, "tool_result", result.Content[0].Type)
	require.Equal(t, "toolu-1", result.Content[0].ToolUseID)

	// The stored payload kept the signed block byte-identical.
	found := false
	for _, row := range storedRows(t, b.sqlDB, "agent-cthink") {
		if row.Message == nil {
			continue
		}
		for _, block := range row.Message.ContentBlocks {
			if block.Reasoning != nil && block.Reasoning.Signature == "sig-1" &&
				block.Reasoning.Text == "signed thinking" {
				found = true
			}
		}
	}
	require.True(t, found, "the stored row must carry the signed thinking unchanged")
}

// A summary truncated by the provider is incomplete: the compact fails,
// nothing rotates, and the old history stays byte-identical — one
// request, no retry, no commit.
func TestStackAnthropicSummaryTruncated(t *testing.T) {
	sess := anthropicSession(t,
		testprovider.ClaudeTextStream("msg-1", "first answer"),
		testprovider.ClaudeJSONReply("msg-cut", "partial summary", "model_context_window_exceeded"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-ctrunc", "conn-1", sc, "run one", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "first answer", p.Content)
	oldThread := activeThreadID(t, b.sqlDB, "agent-ctrunc")
	rowsBefore := storedRows(t, b.sqlDB, "agent-ctrunc")

	compactID, err := admitItem(t, mgr, "agent-ctrunc", "conn-1", sc, "/compact", &entry, wstypes.QueueItemKindCompact)
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, compactID)
	require.Equal(t, apitypes.ItemFailed, terminal.Outcome)
	require.Equal(t, oldThread, activeThreadID(t, b.sqlDB, "agent-ctrunc"),
		"a truncated summary must not rotate")
	posts := stackRequests(t, sess, http.MethodPost, "/v1/messages")
	require.Len(t, posts, 2, "the prompt and one summarization request, no retry")
	rowsAfter := storedRows(t, b.sqlDB, "agent-ctrunc")
	require.Equal(t, rowsBefore, rowsAfter[:len(rowsBefore)],
		"a failed compact leaves the old history byte-identical")
	for _, row := range rowsAfter[len(rowsBefore):] {
		require.Equal(t, apitypes.ThreadRoleError, row.Role)
	}
}

// /compact on a summary-only successor inherits its binding: a
// mismatched model fails the pinned protocol check instead of
// completing as a silent no-op; the matching model still no-ops.
func TestStackCompactChecksProtocolBeforeNoOp(t *testing.T) {
	openaiSess := testprovidertest.Session(t)
	anthropicSess := anthropicSession(t)
	b := contextStack(t, "agent-cnoop")
	seedBoundSummaryThread(t, b.sqlDB, "agent-cnoop")
	openaiEntry := registerProvider(t, b, openaiSess, apitypes.ProviderProtocolOpenAI, "sk-openai")
	anthropicEntry := registerProvider(t, b, anthropicSess, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	crossID, err := admitItem(t, mgr, "agent-cnoop", "conn-1", sc, "/compact", &anthropicEntry, wstypes.QueueItemKindCompact)
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, crossID)
	require.Equal(t, apitypes.ItemFailed, terminal.Outcome)
	require.Empty(t, stackRequests(t, anthropicSess, http.MethodPost, "/v1/messages"))
	require.Equal(t, "agent-cnoop-t1", activeThreadID(t, b.sqlDB, "agent-cnoop"))

	sameID, err := admitItem(t, mgr, "agent-cnoop", "conn-1", sc, "/compact", &openaiEntry, wstypes.QueueItemKindCompact)
	require.NoError(t, err)
	terminal, _ = drainToTerminal(t, c, sameID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, "agent-cnoop-t1", activeThreadID(t, b.sqlDB, "agent-cnoop"),
		"a lone summary re-summarizes itself only as a no-op")
}

// seedBoundSummaryThread turns the agent's initial thread into a
// compact-kind one bound to openai, whose only row is the seeded
// summary.
func seedBoundSummaryThread(t *testing.T, sqlDB *sql.DB, agentID string) {
	t.Helper()
	threadID := agentID + "-t1"
	require.NoError(t, func() error {
		tx, err := sqlDB.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE threads SET kind = 'compact', provider_protocol = 'openai' WHERE id = ? AND agent_id = ?`,
			threadID, agentID); err != nil {
			_ = tx.Rollback()
			return err
		}
		seed := &schema.AgenticMessage{
			Role:          schema.AgenticRoleTypeUser,
			ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.UserInputText{Text: "prior summary"})},
		}
		seed.Extra = map[string]any{"ava_is_summary": true}
		raw, err := json.Marshal(seed)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if _, err := tx.Exec(
			`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, role, payload, is_summary)
			 VALUES (?, ?, ?, '', 1, 'user', ?, 1)`, agentID+"-summary", agentID, threadID, string(raw)); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit()
	}())
}

// An ordinary mid-loop rotation seeds the continuation with a user-role
// summary frame: the next Messages request starts at messages[0].role
// "user", matching the durable row.
func TestStackAnthropicMidLoopSeedIsUserFrame(t *testing.T) {
	// One batch of parallel tool calls, each outcome small enough to
	// stay inside one client frame; the batch's total still crosses the
	// checkpoint threshold.
	bulk := strings.Repeat("measurement observation record ", 140) // ~4k chars, ~1k chars/frame-safe
	turn := []testprovider.Event{testprovider.ClaudeMessageStart("msg-1")}
	for i := range 5 {
		turn = append(turn, testprovider.ClaudeToolUseBlock(i, fmt.Sprintf("toolu-%d", i), "echo_tool", `{"query":"x"}`)...)
	}
	turn = append(turn, testprovider.ClaudeStop("tool_use")...)
	sess := testprovidertest.StartSession(t, testprovider.SessionConfig{
		Protocol: testprovider.ProtocolAnthropic,
		Models:   []testprovider.ModelSpec{{ID: "test-model", Context: 2000, Output: 1024}},
		Replies: []testprovider.Reply{
			testprovider.ClaudeStream(turn...),
			testprovider.ClaudeJSONReply("msg-sum", "mid summary", "end_turn"),
			testprovider.ClaudeTextStream("msg-2", "the answer"),
		},
	})
	b := contextStack(t, "agent-cml")
	seedConversation(t, b.sqlDB, "agent-cml", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		Tools: fixedTools(&fakeTool{name: "echo_tool", result: bulk}),
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-cml", "conn-1", sc, "continue", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "the answer", p.Content)

	reqs := stackClaudeRequests(t, sess)
	require.Len(t, reqs, 3, "the tool calls, the summarization, the continuation")
	continuation := reqs[2].Messages
	require.NotEmpty(t, continuation)
	require.Equal(t, "user", continuation[0].Role,
		"the mid-loop summary seed must be a user frame")
	require.Len(t, continuation[0].Content, 1)
	require.Equal(t, "mid summary", continuation[0].Content[0].Text)
}

// A credential hidden behind JSON escapes in model-authored tool
// arguments is scrubbed from storage before it lands: the structured
// walk decodes the spelling the flat scan misses.
func TestStackEscapedToolArgumentScrub(t *testing.T) {
	const escaped = `{"q":"sk_\u006cive_QX9SLYN1SZV7wxyz0"}`
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", escaped),
		testprovider.TextStream("resp-2", "final_answer", "done"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		Tools: fixedTools(&fakeTool{name: "echo_tool", result: "ok"}),
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-escaped", "conn-1", sc, "go", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "done", p.Content)

	rows := storedRows(t, b.sqlDB, "agent-escaped")
	for _, row := range rows {
		require.NotContains(t, row.Payload, `\u006c`,
			"an escaped credential must not reach the stored payload: "+row.Payload)
		require.NotContains(t, row.Payload, "sk_live_")
	}
	var args string
	require.NoError(t, b.sqlDB.QueryRow(
		`SELECT args FROM tool_invocations WHERE agent_id = ? ORDER BY started_ms DESC, id DESC LIMIT 1`,
		"agent-escaped").Scan(&args))
	require.NotContains(t, args, `\u006c`, "the invocation row must carry the scrubbed arguments")
}

// A secret inside a field that must stay opaque — Claude's signature —
// is detected after the mutable fields were scrubbed, and the write
// fails instead of storing it or invalidating the signature.
func TestStackSecretInSignatureFailsWrite(t *testing.T) {
	const secret = "sk_live_QX9SLYN1SZV7wxyz0"
	sess := anthropicSession(t,
		testprovider.ClaudeThinkingStream("msg-1", "clean thinking", secret, "the answer"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, nil)

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-signature", "conn-1", sc, "hi", &entry)

	failure := readRunError(t, c)
	require.Contains(t, failure.Message, "must stay unchanged")
	rows := storedRows(t, b.sqlDB, "agent-signature")
	for _, row := range rows {
		require.NotContains(t, row.Payload, secret)
		require.NotEqual(t, apitypes.ThreadRoleAssistant, row.Role,
			"the failed write must not settle an assistant row")
	}
}

// A provider key carrying JSON-special characters is still a known value
// for the structured walk: a fixture that echoes it escaped in
// model-authored arguments leaves no recoverable spelling in storage.
func TestStackEscapedProviderKeyScrubsFromToolArguments(t *testing.T) {
	const key = "tenant-custom<key>&1"
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool",
			`{"q":"tenant-custom\u003ckey\u003e\u00261"}`),
		testprovider.TextStream("resp-2", "final_answer", "done"))
	b := newStackBackend(t)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, key)
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		Tools: fixedTools(&fakeTool{name: "echo_tool", result: "ok"}),
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-keyesc", "conn-1", sc, "go", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "done", p.Content)

	for _, row := range storedRows(t, b.sqlDB, "agent-keyesc") {
		require.NotContains(t, row.Payload, "tenant-custom",
			"an escaped provider credential must not reach the stored payload: "+row.Payload)
		require.NotContains(t, row.Payload, `\u003c`, "the escape survived: "+row.Payload)
	}
	var args string
	require.NoError(t, b.sqlDB.QueryRow(
		`SELECT args FROM tool_invocations WHERE agent_id = ? ORDER BY started_ms DESC, id DESC LIMIT 1`,
		"agent-keyesc").Scan(&args))
	require.NotContains(t, args, "tenant-custom", "the invocation row must carry the scrubbed arguments")
}
