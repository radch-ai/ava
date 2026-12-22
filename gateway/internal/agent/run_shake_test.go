package agent_test

// /shake over the real lane: the command executes without a model
// call, leaves the active thread alone, elides only old large tool
// results, keeps the queue moving, pauses on failure like any command,
// and makes the placeholder resolvable by the read_tool_output tool the
// next run is offered.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/cloudwego/eino/schema/openai"
	"github.com/coder/websocket"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// seedRun is one conversation run the lane's shake reads: a prompt, an
// assistant call group, and the outcome row.
type seedRun struct {
	runID  string
	callID string
	rowID  string
	name   string
	result string
	err    *string
}

// seedConversation writes the runs directly, oldest first — storage
// shape only; the write path itself is pinned in the backend's tests.
func seedConversation(t *testing.T, sqlDB *sql.DB, agentID string, runs []seedRun) {
	t.Helper()
	threadID := agentID + "-t1"
	// Seeded in the past: the live run mints its own rising stamps, and
	// fixtures stamped at call time could sort inside them.
	base := time.Now().Add(-time.Hour).UnixMilli()
	at := base
	for i, run := range runs {
		at++
		userPayload, err := json.Marshal(schema.UserAgenticMessage("prompt " + run.runID))
		require.NoError(t, err)
		if _, err := sqlDB.Exec(
			`INSERT INTO thread_messages (id, agent_id, payload, created_at, run_id, thread_id)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("%s-user-%d", agentID, i), agentID, string(userPayload), at, run.runID, threadID); err != nil {
			t.Fatalf("seed user row %d: %v", i, err)
		}
		msg := &schema.AgenticMessage{
			Role: schema.AgenticRoleTypeAssistant,
			ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolCall{
				CallID: run.callID, Name: run.name, Arguments: `{"query":"x"}`,
			})},
			ResponseMeta: &schema.AgenticResponseMeta{
				OpenAIExtension: &openai.ResponseMetaExtension{ID: "resp-seed", Status: openai.ResponseStatusCompleted},
			},
		}
		calls, err := json.Marshal(msg)
		require.NoError(t, err)
		at++
		if _, err := sqlDB.Exec(
			`INSERT INTO thread_messages (id, agent_id, payload, created_at, run_id, thread_id)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("%s-group-%d", agentID, i), agentID, string(calls), at, run.runID, threadID); err != nil {
			t.Fatalf("seed group %d: %v", i, err)
		}
		// The outcome is one whole user message whose result block carries
		// the recorded result — the Extra marker the failed invocations
		// stamp rides the message, exactly as the journal writes it.
		outcome := &schema.AgenticMessage{
			Role: schema.AgenticRoleTypeUser,
			ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolResult{
				CallID: run.callID, Name: run.name,
				Content: []*schema.FunctionToolResultContentBlock{{
					Type: schema.FunctionToolResultContentBlockTypeText,
					Text: &schema.UserInputText{Text: run.result},
				}},
			})},
		}
		if run.err != nil && *run.err != "" {
			outcome.Extra = map[string]any{backend.ExtraToolError: *run.err}
		}
		outcomePayload, err := json.Marshal(outcome)
		require.NoError(t, err)
		at++
		if _, err := sqlDB.Exec(
			`INSERT INTO thread_messages (id, agent_id, payload, function_tool_result_call_id, created_at, run_id, thread_id)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			run.rowID, agentID, string(outcomePayload), run.callID, at, run.runID, threadID); err != nil {
			t.Fatalf("seed tool row %d: %v", i, err)
		}
	}
}

// laneShakeManager wires the lane to a real backend whose shakes and
// retrieval reads are the backend's own, with resolution through the
// registered provider row.
func laneShakeManager(t *testing.T, svc *backend.RunService, hook *journalHook) *agent.UserAgentManager {
	t.Helper()
	if hook == nil {
		hook = &journalHook{}
	}
	hook.LifecycleJournal = svc
	return hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		Tools:          svc.AgentTools,
		GetAgentThread: svc.GetAgentThread,
		ActiveThreadID: svc.ActiveThreadID,
	}, hook)
}

// drainToTerminal collects every lifecycle kind it passes and returns
// the item's terminal event.
func drainToTerminal(t *testing.T, c *websocket.Conn, itemID string) (apitypes.LifecycleEvent, []string) {
	t.Helper()
	var kinds []string
	for {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeLifecycle {
			continue
		}
		for _, lc := range lifecycleBatch(t, ev) {
			kinds = append(kinds, lc.Kind)
			if lc.Kind == apitypes.LifecycleItemFinished && lc.ItemID == itemID {
				return lc, kinds
			}
		}
	}
}

// toolStates reads the elision flag of every tool outcome, keyed by id:
// user-role rows whose payload carries a function tool result.
func toolStates(t *testing.T, sqlDB *sql.DB, agentID string) map[string]int {
	t.Helper()
	out := make(map[string]int)
	for _, row := range storedRows(t, sqlDB, agentID) {
		if toolResultOf(row) != nil {
			out[row.ID] = map[bool]int{true: 1, false: 0}[row.Elided]
		}
	}
	return out
}

// placeholder is the exact reference text the projection must emit.
func placeholder(rowID string, size int) string {
	return fmt.Sprintf("[elided tool output: %d bytes. Restore it with the read_tool_output tool: {\"reference\":%q}]", size, rowID)
}

// The whole lane: /shake admits as a command, executes with no model
// request, leaves the thread where it was, and flips only the old large
// results.
func TestShakeLaneElidesWithoutModel(t *testing.T) {
	b := contextStack(t, "agent-shake")
	sqlDB, svc := b.sqlDB, b.runs
	big := strings.Repeat("x", 3000)
	seedConversation(t, sqlDB, "agent-shake", []seedRun{
		{runID: "t1", callID: "call-big", rowID: "row-big", name: "fetch", result: big},
		{runID: "t1b", callID: "call-small", rowID: "row-small", name: "fetch", result: "tiny"},
		{runID: "t2", callID: "call-tail", rowID: "row-tail", name: "fetch", result: big},
	})
	var resolves atomic.Int32
	mgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel: func(ctx context.Context, entry *apitypes.ModelEntry) (backend.ResolvedModel, error) {
			resolves.Add(1)
			return svc.ResolveModel(ctx, entry)
		},
		Tools:          svc.AgentTools,
		GetAgentThread: svc.GetAgentThread,
		ActiveThreadID: svc.ActiveThreadID,
	}, &journalHook{LifecycleJournal: svc})

	c, sc := wsPair(t)
	itemID, err := admitItem(t, mgr, "agent-shake", "conn-1", sc, "/shake", nil, wstypes.QueueItemKindShake)
	require.NoError(t, err)

	terminal, kinds := drainToTerminal(t, c, itemID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, "shake", terminal.ItemKind)
	require.Equal(t, "agent-shake-t1", terminal.ThreadID)
	require.NotContains(t, kinds, apitypes.LifecycleThreadChanged,
		"a shake never rotates the thread")
	require.Empty(t, terminal.Rows, "a shake commits no row")

	require.Zero(t, resolves.Load(), "a shake never resolves a model")
	require.Equal(t, "agent-shake-t1", activeThreadRow(t, sqlDB, "agent-shake"))
	require.Equal(t, map[string]int{
		"row-big":   1, // old and large: elided
		"row-small": 0, // immediacy wins below the threshold
		"row-tail":  0, // the active tail is protected
	}, toolStates(t, sqlDB, "agent-shake"))

	// The replay projection answers the elided outcome with the
	// placeholder naming its row; every other outcome keeps its
	// payload text. The stored payloads are never rewritten.
	thread, err := svc.GetAgentThread(context.Background(), "agent-shake", "agent-shake-t1")
	require.NoError(t, err)
	var seen bool
	for _, m := range thread.Messages {
		for _, b := range m.ContentBlocks {
			r := b.FunctionToolResult
			if r == nil {
				continue
			}
			var text string
			for _, c := range r.Content {
				if c != nil && c.Text != nil {
					text += c.Text.Text
				}
			}
			if r.CallID == "call-big" {
				seen = true
				require.Equal(t, placeholder("row-big", len(big)), text)
			} else {
				require.NotContains(t, text, "[elided tool output:",
					"call %s must keep its payload", r.CallID)
			}
		}
	}
	require.True(t, seen, "the elided outcome is still projected")
}

// The queue continues behind a shake: the next prompt runs normally.
func TestShakeLaneQueueContinues(t *testing.T) {
	b := contextStack(t, "agent-shakeq")
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "after shake"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-shakeq", []seedRun{
		{runID: "t1", callID: "call-big", rowID: "row-big", name: "fetch", result: strings.Repeat("x", 3000)},
		{runID: "t2", callID: "call-tail", rowID: "row-tail", name: "fetch", result: "tail"},
	})
	mgr := laneShakeManager(t, b.runs, nil)

	c, sc := wsPair(t)
	shakeID, err := admitItem(t, mgr, "agent-shakeq", "conn-1", sc, "/shake", nil, wstypes.QueueItemKindShake)
	require.NoError(t, err)
	_, err = admitItem(t, mgr, "agent-shakeq", "conn-1", sc, "now answer", &entry, "")
	require.NoError(t, err)

	terminal, _ := drainToTerminal(t, c, shakeID)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "after shake", p.Content)
	require.Len(t, llm.recorded(), 1, "only the prompt calls the model")
}

// A failed shake is a message-level failure: the queued prompt on the
// same default model is stamped paused, while the lane hold stays clear.
func TestShakeLaneFailurePauses(t *testing.T) {
	b := contextStack(t, "agent-shakef")
	svc := b.runs
	failing := func(context.Context, string, string) (int, *backend.JournalBatch, error) {
		return 0, nil, errSink
	}
	mgr := laneShakeManager(t, svc, &journalHook{shakeThread: failing})

	c, sc := wsPair(t)
	_, err := admitItem(t, mgr, "agent-shakef", "conn-1", sc, "/shake", nil, wstypes.QueueItemKindShake)
	require.NoError(t, err)
	promptID, err := admitItem(t, mgr, "agent-shakef", "conn-1", sc, "queued behind", nil, "")
	require.NoError(t, err)

	failure := readRunError(t, c)
	require.Equal(t, errSink.Error(), failure.Message)
	paused := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return len(p.Items) == 1 && p.Items[0].Status == "paused"
	})
	require.False(t, paused.Held)
	require.Equal(t, promptID, paused.Items[0].ID)
	require.Equal(t, "model failed", paused.Items[0].PauseReason)
}

// A stop that lands before the elision commits leaves nothing elided and
// settles the item as a quiet stop, never as a failure.
func TestShakeLaneCancelBeforeCommitIsQuietStop(t *testing.T) {
	b := contextStack(t, "agent-shakec")
	sqlDB, svc := b.sqlDB, b.runs
	big := strings.Repeat("x", 3000)
	seedConversation(t, sqlDB, "agent-shakec", []seedRun{
		{runID: "t1", callID: "call-big", rowID: "row-big", name: "fetch", result: big},
		{runID: "t2", callID: "call-tail", rowID: "row-tail", name: "fetch", result: "tail"},
	})
	entered := make(chan struct{})
	blocked := func(ctx context.Context, _, _ string) (int, *backend.JournalBatch, error) {
		close(entered)
		<-ctx.Done()
		return 0, nil, ctx.Err()
	}
	mgr := laneShakeManager(t, svc, &journalHook{shakeThread: blocked})

	c, sc := wsPair(t)
	itemID, err := admitItem(t, mgr, "agent-shakec", "conn-1", sc, "/shake", nil, wstypes.QueueItemKindShake)
	require.NoError(t, err)
	<-entered
	mgr.Interrupt("agent-shakec")

	final := queueStateUntil(t, c, func(p wstypes.QueueStateEvent) bool {
		return len(p.Items) == 0 && !p.Held
	})
	require.False(t, final.Held, "a stop is not a failure")
	require.Equal(t, map[string]int{"row-big": 0, "row-tail": 0}, toolStates(t, sqlDB, "agent-shakec"))
	require.Equal(t, apitypes.ItemStopped, itemStates(t, sqlDB, "agent-shakec")[itemID])
}

// The placeholder is resolvable: the model calls read_tool_output with
// the reference and receives the exact stored original, captured as an
// ordinary tool row.
func TestShakeLaneRetrievalTurn(t *testing.T) {
	big := strings.Repeat("x", 3000)
	b := contextStack(t, "agent-shaker")
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-call-restore", "call-restore", "read_tool_output", `{"reference":"row-big"}`),
		testprovider.TextStream("resp-2", "final_answer", "restored"))
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	seedConversation(t, sqlDB, "agent-shaker", []seedRun{
		{runID: "t1", callID: "call-big", rowID: "row-big", name: "fetch", result: big},
		{runID: "t2", callID: "call-tail", rowID: "row-tail", name: "fetch", result: "tail"},
	})
	// The model's first turn restores the reference, the second answers.
	mgr := laneShakeManager(t, b.runs, nil)

	c, sc := wsPair(t)
	shakeID, err := admitItem(t, mgr, "agent-shaker", "conn-1", sc, "/shake", nil, wstypes.QueueItemKindShake)
	require.NoError(t, err)
	drainToTerminal(t, c, shakeID)

	submitStackEntry(t, mgr, "agent-shaker", "conn-1", sc, "what did it say", &entry)
	_, p := readUntilMessage(t, c)
	require.Equal(t, "restored", p.Content)

	// The captured outcome carries the exact original text.
	results := toolRowResults(t, sqlDB, "agent-shaker")
	require.Len(t, results, 3, "two seeded outcomes plus the captured restore")
	require.Contains(t, results, big, "the restore returned the exact stored original")
}

// Across a cold restart the same database projects the placeholder and
// offers read_tool_output with it.
func TestShakeLaneColdRestartKeepsReference(t *testing.T) {
	b := contextStack(t, "agent-shakecold")
	sess := testprovidertest.Session(t, testprovider.TextStream("resp", "final_answer", "cold answer"))
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB := b.sqlDB
	big := strings.Repeat("x", 3000)
	seedConversation(t, sqlDB, "agent-shakecold", []seedRun{
		{runID: "t1", callID: "call-big", rowID: "row-big", name: "fetch", result: big},
		{runID: "t2", callID: "call-tail", rowID: "row-tail", name: "fetch", result: "tail"},
	})
	c, sc := wsPair(t)
	first := laneShakeManager(t, b.runs, nil)
	shakeID, err := admitItem(t, first, "agent-shakecold", "conn-1", sc, "/shake", nil, wstypes.QueueItemKindShake)
	require.NoError(t, err)
	drainToTerminal(t, c, shakeID)

	// A fresh backend and manager over the same store: the read is cold.
	_, _, cold, err := backend.New(sqlDB, zerolog.Nop(), testKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	require.NoError(t, err)
	coldMgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   cold.ResolveModel,
		Tools:          cold.AgentTools,
		GetAgentThread: cold.GetAgentThread,
		ActiveThreadID: cold.ActiveThreadID,
	}, &journalHook{LifecycleJournal: cold})

	// A fresh connection: the restarted manager owns the queue state.
	c2, sc2 := wsPair(t)
	submitStackEntry(t, coldMgr, "agent-shakecold", "conn-1", sc2, "resume", &entry)
	_, p := readUntilMessage(t, c2)
	require.Equal(t, "cold answer", p.Content)

	reqs := llm.recorded()
	require.Len(t, reqs, 1)
	var names []string
	for _, tool := range reqs[0].Tools {
		names = append(names, tool.Name)
	}
	require.Contains(t, names, "read_tool_output",
		"the restored context offers read_tool_output")
	needle := placeholder("row-big", len(big))
	var carried bool
	for _, in := range reqs[0].Input {
		for _, out := range in.Output {
			if strings.Contains(out.Text, needle) {
				carried = true
			}
		}
		if in.Type == "message" && strings.Contains(contentText(t, in.Content), needle) {
			carried = true
		}
	}
	require.True(t, carried, "the cold request carries the elision placeholder")
}

// toolRowResults lists every tool outcome's recorded result text in
// commit order — the user-role rows whose payload carries the result
// block.
func toolRowResults(t *testing.T, sqlDB *sql.DB, agentID string) []string {
	t.Helper()
	var out []string
	for _, row := range storedRows(t, sqlDB, agentID) {
		if r := toolResultOf(row); r != nil {
			out = append(out, messageText(row.Message))
		}
	}
	return out
}

// The restore cannot resurrect what the capture scrubbed: a leak-shaped
// original is redacted before it is stored, and read_tool_output
// re-serves the stored copy — redaction marker in place, canary-free.
func TestShakeLaneRestoreKeepsRedaction(t *testing.T) {
	const raw = "sk-abcdefghijklmnop1234" // the pattern battery's api_key shape
	padded := strings.Repeat("p", 3000) + " " + raw
	b := contextStack(t, "agent-shakeredact")
	sess := testprovidertest.Session(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", "echo_tool", `{"query":"plush otters"}`),
		testprovider.TextStream("resp-2", "final_answer", "done"),        // run A settles
		testprovider.TextStream("resp-3", "final_answer", "tail answer")) // run B: the protected active tail
	llm := stackSessionMock(t, sess)
	entry := registerProvider(t, b, sess, apitypes.ProviderProtocolOpenAI, "sk-test")
	sqlDB, svc := b.sqlDB, b.runs

	// The leaky echo rides beside the internal tool through the real
	// resolution, so capture, scrub, elision, and restore all take the
	// production path.
	leaky := &fakeTool{name: "echo_tool", result: padded}
	mgr := hookedManager(t, &agent.UserAgentManagerOptions{
		ResolveModel:   svc.ResolveModel,
		GetAgentThread: svc.GetAgentThread,
		ActiveThreadID: svc.ActiveThreadID,
		Tools: func(ctx context.Context, agentID, trigger string, _ bool) (backend.RunTools, error) {
			resolved, err := svc.AgentTools(ctx, agentID, trigger, false)
			if err != nil {
				return backend.RunTools{}, err
			}
			info, err := leaky.Info(ctx)
			if err != nil {
				return backend.RunTools{}, err
			}
			resolved.Impls = append(resolved.Impls, leaky)
			resolved.Infos = append(resolved.Infos, info)
			return resolved, nil
		},
	}, &journalHook{LifecycleJournal: svc})

	c, sc := wsPair(t)
	first, err := admitItem(t, mgr, "agent-shakeredact", "conn-1", sc, "run the echo", &entry, "")
	require.NoError(t, err)
	drainToTerminal(t, c, first)
	second, err := admitItem(t, mgr, "agent-shakeredact", "conn-1", sc, "and settle", &entry, "")
	require.NoError(t, err)
	drainToTerminal(t, c, second)

	// Capture-time scrub: the stored outcome never held the canary.
	stored := toolRowResults(t, sqlDB, "agent-shakeredact")
	require.Len(t, stored, 1, "the echo outcome row")
	require.NotContains(t, stored[0], raw)
	require.Contains(t, stored[0], "[REDACTED:api_key]")

	shakeID, err := admitItem(t, mgr, "agent-shakeredact", "conn-1", sc, "/shake", nil, wstypes.QueueItemKindShake)
	require.NoError(t, err)
	drainToTerminal(t, c, shakeID)
	var rowID string
	require.NoError(t, sqlDB.QueryRow(
		`SELECT id FROM thread_messages WHERE agent_id = 'agent-shakeredact'
		 AND function_tool_result_call_id IS NOT NULL AND elided = 1`).
		Scan(&rowID), "the shake elided the echo outcome")

	llm.Load(
		testprovider.ToolStream("resp-4", "fc-call-restore", "call-restore", "read_tool_output", fmt.Sprintf(`{"reference":%q}`, rowID)),
		testprovider.TextStream("resp-5", "final_answer", "restored"))
	third, err := admitItem(t, mgr, "agent-shakeredact", "conn-1", sc, "restore it", &entry, "")
	require.NoError(t, err)
	terminal, _ := drainToTerminal(t, c, third)
	require.Equal(t, apitypes.ItemCompleted, terminal.Outcome)
	require.Equal(t, "restored", terminalText(terminal.Rows))

	stored = toolRowResults(t, sqlDB, "agent-shakeredact")
	require.Len(t, stored, 2, "the restore outcome row")
	require.NotContains(t, stored[1], raw, "the restore re-serves the scrubbed copy")
	require.Contains(t, stored[1], "[REDACTED:api_key]")
	require.Contains(t, stored[1], strings.Repeat("p", 3000), "the surviving original rides")
}
