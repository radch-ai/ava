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
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/cloudwego/eino/schema/openai"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
	"github.com/radch-ai/ava/gateway/wstypes"
)

// insertThreadMessage writes one raw stored row — the corruption and
// interruption fixtures a normal write path cannot produce.
func insertThreadMessage(t *testing.T, sqlDB *sql.DB, id, agentID, threadID, runID, payload string) {
	t.Helper()
	_, err := sqlDB.Exec(
		`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, payload)
		 VALUES (?, ?, ?, ?, (SELECT COALESCE(MAX(created_at), 0) + 1 FROM thread_messages), ?)`,
		id, agentID, threadID, runID, payload)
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
	insertThreadMessage(t, sqlDB, agentID+"-orphan", agentID, threadID, "run-orphan", string(raw))
}

// A provider URL pasted as a full operation URL — behind a proxy
// prefix — normalizes once, and the saved base drives both the listing
// probe and the run.
func TestStackOperationURLRegistration(t *testing.T) {
	openai := stackLLM(t, modeldouble.Say("openai answer"))
	claude := anthropicLLM(t, modeldouble.Say("anthropic answer"))
	b := newStackBackend(t)
	openaiEntry := registerAt(t, b, openai.url+"/responses", apitypes.ProviderProtocolOpenAIResponses, "sk-openai")
	anthropicEntry := registerAt(t, b, claude.url+"/v1/messages", apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		ModelFactory: modeldouble.Route(func(cfg backend.ResolvedModel) *modeldouble.Model {
			if cfg.ProviderProtocol == apitypes.ProviderProtocolAnthropic {
				return claude.Model
			}
			return openai.Model
		}),
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-opurl", "conn-1", sc, "hello", &openaiEntry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "openai answer", p.Content)
	require.Len(t, openai.Calls(), 1)
	require.Equal(t, "sk-openai", openai.Calls()[0].Model.APIKey)

	_, err := admitItem(t, mgr, "agent-opurl", "conn-1", sc, "/new", nil, wstypes.QueueItemKindNewThread)
	require.NoError(t, err)
	readUntilCommandCompleted(t, c)
	submitStackEntry(t, mgr, "agent-opurl", "conn-1", sc, "claude hello", &anthropicEntry)
	_, p = readUntilMessage(t, c)
	require.Equal(t, "anthropic answer", p.Content)
	require.Len(t, claude.Calls(), 1)
	require.Equal(t, "sk-anthropic", claude.Calls()[0].Model.APIKey)
}

// An interrupted tool run — a stored call group with no outcome —
// replays through both bridges as the call followed by Ava's record of
// it. Saved rows are untouched, the tool never runs, and no outcome is
// invented.
func TestStackInterruptedCallReplayBothProtocols(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol apitypes.ProviderProtocol
		fixture  func(*testing.T) *double
	}{
		{
			name:     "openai",
			protocol: apitypes.ProviderProtocolOpenAIResponses,
			fixture:  func(t *testing.T) *double { return stackLLM(t, modeldouble.Say("after")) },
		},
		{
			name:     "anthropic",
			protocol: apitypes.ProviderProtocolAnthropic,
			fixture:  func(t *testing.T) *double { return anthropicLLM(t, modeldouble.Say("after")) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := contextStack(t, "agent-orphan")
			threadID := "agent-orphan-t1"
			insertOrphanCall(t, b.sqlDB, "agent-orphan", threadID, "orphan-call")
			before := storedRows(t, b.sqlDB, "agent-orphan")
			d := tc.fixture(t)
			entry := registerLLM(t, b, d, tc.protocol, "sk-test")
			echo := &fakeTool{name: "echo_tool", result: "must not run"}
			mgr := llmManager(t, b, d, &agent.UserAgentManagerOptions{Tools: fixedTools(echo)})

			c, sc := wsPair(t)
			submitStackEntry(t, mgr, "agent-orphan", "conn-1", sc, "continue", &entry)
			_, p := readUntilMessage(t, c)
			require.Equal(t, "after", p.Content)

			// The call left without a result replays it followed by Ava's
			// record of the outcome nobody saw.
			calls := d.Calls()
			require.Len(t, calls, 1)
			var sawCall, sawRecord bool
			var record string
			for _, msg := range calls[0].Input {
				for _, block := range msg.ContentBlocks {
					if block.FunctionToolCall != nil && block.FunctionToolCall.CallID == "orphan-call" {
						sawCall = true
					}
					if block.FunctionToolResult != nil && block.FunctionToolResult.CallID == "orphan-call" {
						sawRecord = true
						record = toolResultText(block.FunctionToolResult)
					}
				}
			}
			require.True(t, sawCall, "the call left without a result must replay")
			require.True(t, sawRecord, "Ava's record must follow it")
			require.Contains(t, record, "[tool call: outcome unknown]")
			require.Contains(t, record, "Ava has no recorded result for this call.")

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
	claude := anthropicLLM(t,
		modeldouble.Turn(
			modeldouble.Think("signed thinking", "sig-1"),
			modeldouble.Tool("toolu-1", "echo_tool", `{"query":"otters"}`),
			modeldouble.Done()),
		modeldouble.Say("first answer"),
		modeldouble.Say("second answer"))
	b := newStackBackend(t)
	entry := registerLLM(t, b, claude, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := llmManager(t, b, claude, &agent.UserAgentManagerOptions{
		Tools: fixedTools(&fakeTool{name: "echo_tool", result: "tool says hi"}),
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-cthink", "conn-1", sc, "use the tool", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "first answer", p.Content)
	submitStackEntry(t, mgr, "agent-cthink", "conn-1", sc, "again", &entry)
	_, p = readUntilMessage(t, c)
	require.Equal(t, "second answer", p.Content)

	calls := claude.Calls()
	require.Len(t, calls, 3, "tool call, tool continuation, replay")
	replayed := calls[2].Input
	require.Len(t, replayed, 5, "prompt, thinking+call, result, answer, second prompt")
	assistant := replayed[1]
	require.Equal(t, schema.AgenticRoleTypeAssistant, assistant.Role)
	require.Len(t, assistant.ContentBlocks, 2)
	require.NotNil(t, assistant.ContentBlocks[0].Reasoning)
	require.Equal(t, "signed thinking", assistant.ContentBlocks[0].Reasoning.Text)
	require.Equal(t, "sig-1", assistant.ContentBlocks[0].Reasoning.Signature)
	require.NotNil(t, assistant.ContentBlocks[1].FunctionToolCall)
	require.Equal(t, "toolu-1", assistant.ContentBlocks[1].FunctionToolCall.CallID)
	result := replayed[2]
	require.Equal(t, schema.AgenticRoleTypeUser, result.Role)
	require.NotNil(t, result.ContentBlocks[0].FunctionToolResult)
	require.Equal(t, "toolu-1", result.ContentBlocks[0].FunctionToolResult.CallID)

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
	claude := anthropicLLM(t,
		modeldouble.Say("first answer"),
		modeldouble.Incomplete("model_context_window_exceeded", "partial summary"))
	b := newStackBackend(t)
	entry := registerLLM(t, b, claude, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := llmManager(t, b, claude, nil)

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
	require.Len(t, claude.Calls(), 2, "the prompt and one summarization request, no retry")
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
	openai := stackLLM(t)
	claude := anthropicLLM(t)
	b := contextStack(t, "agent-cnoop")
	seedBoundSummaryThread(t, b.sqlDB, "agent-cnoop")
	openaiEntry := registerLLM(t, b, openai, apitypes.ProviderProtocolOpenAIResponses, "sk-openai")
	anthropicEntry := registerLLM(t, b, claude, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := stackManager(t, b, &agent.UserAgentManagerOptions{
		ModelFactory: modeldouble.Route(func(cfg backend.ResolvedModel) *modeldouble.Model {
			if cfg.ProviderProtocol == apitypes.ProviderProtocolAnthropic {
				return claude.Model
			}
			return openai.Model
		}),
	})

	c, sc := wsPair(t)
	crossID, err := admitItem(t, mgr, "agent-cnoop", "conn-1", sc, "/compact", &anthropicEntry, wstypes.QueueItemKindCompact)
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, crossID)
	require.Equal(t, apitypes.ItemFailed, terminal.Outcome)
	require.Zero(t, claude.CallCount())
	require.Equal(t, "agent-cnoop-t1", activeThreadID(t, b.sqlDB, "agent-cnoop"))

	sameID, err := admitItem(t, mgr, "agent-cnoop", "conn-1", sc, "/compact", &openaiEntry, wstypes.QueueItemKindCompact)
	require.NoError(t, err)
	terminal, _ = drainToTerminal(t, c, sameID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Zero(t, openai.CallCount(), "the no-op summary-only compact calls no model")
	require.Equal(t, "agent-cnoop-t1", activeThreadID(t, b.sqlDB, "agent-cnoop"),
		"a lone summary re-summarizes itself only as a no-op")
}

// seedBoundSummaryThread turns the agent's initial thread into a
// compact-kind one bound to openai-responses, whose only row is the
// seeded summary.
func seedBoundSummaryThread(t *testing.T, sqlDB *sql.DB, agentID string) {
	t.Helper()
	threadID := agentID + "-t1"
	require.NoError(t, func() error {
		tx, err := sqlDB.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE threads SET kind = 'compact', provider_protocol = 'openai-responses' WHERE id = ? AND agent_id = ?`,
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
			`INSERT INTO thread_messages (id, agent_id, thread_id, run_id, created_at, payload, is_summary)
			 VALUES (?, ?, ?, '', 1, ?, 1)`, agentID+"-summary", agentID, threadID, string(raw)); err != nil {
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
	steps := []modeldouble.Step{}
	for i := range 5 {
		steps = append(steps, modeldouble.Tool(fmt.Sprintf("toolu-%d", i), "echo_tool", `{"query":"x"}`))
	}
	steps = append(steps, modeldouble.Done())
	claude := newDouble(t, apitypes.ProviderProtocolAnthropic,
		[]listingModel{{ID: "test-model", Context: 2000, Output: 1024}},
		modeldouble.Turn(steps...),
		modeldouble.Say("mid summary"),
		modeldouble.Say("the answer"))
	b := contextStack(t, "agent-cml")
	seedConversation(t, b.sqlDB, "agent-cml", []seedRun{
		{runID: "t1", callID: "call-1", rowID: "row-old", name: "fetch", result: "small"},
	})
	entry := registerLLM(t, b, claude, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := llmManager(t, b, claude, &agent.UserAgentManagerOptions{
		Tools: fixedTools(&fakeTool{name: "echo_tool", result: bulk}),
	})

	c, sc := wsPair(t)
	submitStackEntry(t, mgr, "agent-cml", "conn-1", sc, "continue", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "the answer", p.Content)

	calls := claude.Calls()
	require.Len(t, calls, 3, "the tool calls, the summarization, the continuation")
	continuation := calls[2].Input
	require.NotEmpty(t, continuation)
	require.Equal(t, schema.AgenticRoleTypeUser, continuation[0].Role,
		"the mid-loop summary seed must be a user frame")
	require.Len(t, continuation[0].ContentBlocks, 1)
	require.NotNil(t, continuation[0].ContentBlocks[0].UserInputText)
	require.Equal(t, "mid summary", continuation[0].ContentBlocks[0].UserInputText.Text)
}

// A credential hidden behind JSON escapes in model-authored tool
// arguments is scrubbed from storage before it lands: the structured
// walk decodes the spelling the flat scan misses.
func TestStackEscapedToolArgumentScrub(t *testing.T) {
	const escaped = `{"q":"sk_\u006cive_QX9SLYN1SZV7wxyz0"}`
	d := stackLLM(t,
		modeldouble.ToolCall("call-1", "echo_tool", escaped),
		modeldouble.Say("done"))
	b := newStackBackend(t)
	entry := registerLLM(t, b, d, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	mgr := llmManager(t, b, d, &agent.UserAgentManagerOptions{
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
	claude := anthropicLLM(t, modeldouble.Reasoning("clean thinking", secret, "the answer"))
	b := newStackBackend(t)
	entry := registerLLM(t, b, claude, apitypes.ProviderProtocolAnthropic, "sk-anthropic")
	mgr := llmManager(t, b, claude, nil)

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
	d := stackLLM(t,
		modeldouble.ToolCall("call-1", "echo_tool",
			`{"q":"tenant-custom\u003ckey\u003e\u00261"}`),
		modeldouble.Say("done"))
	b := newStackBackend(t)
	entry := registerLLM(t, b, d, apitypes.ProviderProtocolOpenAIResponses, key)
	mgr := llmManager(t, b, d, &agent.UserAgentManagerOptions{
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
