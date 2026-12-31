package agent_test

// The task entry end to end: the parent's model calls the task tool,
// which starts or continues a subagent as a background task and
// returns at once; the child runs its own ReAct loop over its own
// instruction, model, and tools in a private task, and its report
// reaches the parent later as a host message (or a wait result). The
// parent never sees the child's transcript.
//
// Two doubles answer what a test scripted, in call order: the parent's
// model is the registered provider the lane resolves, the child's is
// the endpoint its runtime names. Both are served by the lane's
// ModelFactory, routed by the resolved endpoint's provider id.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/coder/websocket"
	"github.com/eino-contrib/jsonschema"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
	"github.com/radch-ai/ava/gateway/wstypes"
)

// modelCall is one tool call a scripted reply declares.
type modelCall struct{ ID, Name, Args string }

// openaiToolCalls scripts one reply declaring the given calls, in order.
func openaiToolCalls(calls ...modelCall) modeldouble.Reply {
	steps := make([]modeldouble.Step, 0, len(calls)+1)
	for _, call := range calls {
		steps = append(steps, modeldouble.Tool(call.ID, call.Name, call.Args))
	}
	return modeldouble.Turn(append(steps, modeldouble.Done())...)
}

// openaiTool is openaiToolCalls for one call.
func openaiTool(callID, name, args string) modeldouble.Reply {
	return modeldouble.ToolCall(callID, name, args)
}

// openaiAnswer scripts one final answer.
func openaiAnswer(text string) modeldouble.Reply {
	return modeldouble.Say(text)
}

// parked is a model call that never answers: it waits on a gate no test
// opens, so it ends only when its client goes away.
func parked() modeldouble.Reply {
	return modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Done())
}

// refusal scripts a provider that fails the call with the message.
func refusal(msg string) []modeldouble.Reply {
	return []modeldouble.Reply{modeldouble.Fail(errors.New(msg))}
}

// conversation is a recorded call's input after its instruction
// message.
func conversation(c modeldouble.Call) []*schema.AgenticMessage {
	if len(c.Input) > 0 && c.Input[0].Role == schema.AgenticRoleTypeSystem {
		return c.Input[1:]
	}
	return c.Input
}

// turns renders a call's conversation as "role:text" per message, the
// text the model sees: assistant text, user input, and tool outcomes.
func turns(c modeldouble.Call) []string {
	msgs := conversation(c)
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, string(m.Role)+":"+messageText(m))
	}
	return out
}

// conversationText joins a call's conversation text, tool outcomes
// included, the way the model saw it.
func conversationText(c modeldouble.Call) string {
	var out strings.Builder
	for _, m := range conversation(c) {
		out.WriteString(messageText(m))
	}
	return out.String()
}

// lastMessage is a call's final conversation message.
func lastMessage(c modeldouble.Call) *schema.AgenticMessage {
	msgs := conversation(c)
	if len(msgs) == 0 {
		return nil
	}
	return msgs[len(msgs)-1]
}

// outcomeHold parks a lane after a tool outcome commits and before its
// next model call, so a test can read what the call committed (a
// started task's id, a finished child's report) and script the reply
// that names it.
type outcomeHold struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newOutcomeHold() *outcomeHold {
	return &outcomeHold{entered: make(chan struct{}), release: make(chan struct{})}
}

// await waits for the held outcome commit.
func (h *outcomeHold) await(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the lane never committed the held tool outcome")
	}
}

// open releases the lane to make its next model call.
func (h *outcomeHold) open() { close(h.release) }

// park blocks the first held outcome commit until release or ctx ends.
func (h *outcomeHold) park(ctx context.Context) {
	h.once.Do(func() {
		close(h.entered)
		select {
		case <-h.release:
		case <-ctx.Done():
		}
	})
}

// holdJournal is the lane's journal with one outcome-hold seam: an
// armed hold parks the lane after the next tool outcome commits.
type holdJournal struct {
	agent.LifecycleJournal
	mu   sync.Mutex
	hold *outcomeHold
}

func (j *holdJournal) armOutcomeHold() *outcomeHold {
	h := newOutcomeHold()
	j.mu.Lock()
	j.hold = h
	j.mu.Unlock()
	return h
}

func (j *holdJournal) RecordToolFinishedWithHandOver(ctx context.Context, agentID, itemID, invocationID, result string,
	errText *string, tasks []backend.SubagentTask) (*backend.JournalBatch, error) {
	batch, err := j.LifecycleJournal.RecordToolFinishedWithHandOver(ctx, agentID, itemID, invocationID, result, errText, tasks)
	if err == nil {
		j.mu.Lock()
		h := j.hold
		j.hold = nil
		j.mu.Unlock()
		if h != nil {
			h.park(ctx)
		}
	}
	return batch, err
}

// childFixture is the subagent runtime source: the child's identity,
// instruction fields, model endpoint, tools, and scrubber, counting
// how often a run resolved it.
type childFixture struct {
	resolved atomic.Int32
	lookup   *fakeTool
	scrubber *backend.Scrubber
	// window is the child model's declared context window; zero leaves
	// the child's mid-loop protection dormant.
	window int
	// instructions is the Operating Instructions text the runtime
	// returns; a test that changes configuration between runs rewrites
	// it between calls.
	instructions string
	// dbName overrides the runtime config's display name, modeling a
	// rename persisted after the parent turn's advertisement snapshot.
	dbName string
	// failRuntime models an unavailable subagent setup after the initial
	// turn already started.
	failRuntime atomic.Bool
}

var researcherConfig = &apitypes.SubagentConfigWithIdentity{
	SubagentIdentity: apitypes.SubagentIdentity{ID: "researcher", Name: "Researcher", Icon: "globe"},
	SubagentConfig: apitypes.SubagentConfig{
		SubagentEditableFields: apitypes.SubagentEditableFields{
			CallingAgentDescription: textPtr("Compares providers"),
			Soul:                    &apitypes.SoulConfig{Personality: "patient", Identity: "shelves"},
			OperatingInstructions:   textPtr("cite everything"),
			ToolsContext:            textPtr("use lookup"),
		},
	},
}

func newChildFixture() *childFixture {
	return &childFixture{lookup: &fakeTool{name: "lookup", result: "found: A"}, instructions: "cite everything"}
}

// runtime is the runtime source for the child whose model is the
// provider row childEntry names.
func (f *childFixture) runtime(providerID, url string, protocol apitypes.ProviderProtocol) agent.SubagentRuntimeSource {
	return func(ctx context.Context, subagentID string, _ *apitypes.ModelEntry) (backend.SubagentRuntime, error) {
		f.resolved.Add(1)
		if f.failRuntime.Load() {
			return backend.SubagentRuntime{}, fmt.Errorf("subagent runtime unavailable")
		}
		tools, err := fixedTools(f.lookup)(ctx, subagentID, "", false)
		if err != nil {
			return backend.SubagentRuntime{}, err
		}
		tools.Scrubber = f.scrubber
		cfg := *researcherConfig
		cfg.OperatingInstructions = textPtr(f.instructions)
		if f.dbName != "" {
			cfg.Name = f.dbName
		}
		return backend.SubagentRuntime{
			Config: &cfg,
			Model: backend.ResolvedModel{
				ProviderID: providerID, ProviderProtocol: protocol, BaseURL: url, APIKey: "sk-test",
				Model: "child-model", ContextWindowTokens: f.window,
			},
			Tools: tools,
		}, nil
	}
}

func (f *childFixture) runtimeSourceCalls() int32 { return f.resolved.Load() }

// subagentStack is one wired parent lane over the real backend with the
// researcher team entry: parent is the registered provider the lane
// resolves, child the endpoint the child's model talks to, and entry
// the selection a prompt submits.
type subagentStack struct {
	mgr        *agent.UserAgentManager
	sqlDB      *sql.DB
	runs       *backend.RunService
	journal    *holdJournal
	parent     *double
	child      *double
	entry      apitypes.ModelEntry
	childEntry apitypes.ModelEntry
}

// newSubagentStack wires a lane for every agent, with the real backend
// as the task store.
func newSubagentStack(t *testing.T, child *childFixture,
	parentReplies, childReplies []modeldouble.Reply) *subagentStack {
	t.Helper()
	return newSubagentStackWithSubagents(t, child, everyAgent, parentReplies, childReplies)
}

// everyAgent advertises the researcher to every agent.
func everyAgent(context.Context, string) ([]backend.SubagentRef, error) {
	return []backend.SubagentRef{{ID: "researcher", Name: "Researcher", Description: "Compares providers"}}, nil
}

// newSubagentStackWithSubagents is newSubagentStack with a
// caller-supplied membership seam, so a test can change availability
// between runs.
func newSubagentStackWithSubagents(t *testing.T, child *childFixture,
	subagents agent.AgentSubagentsSource,
	parentReplies, childReplies []modeldouble.Reply) *subagentStack {
	t.Helper()
	return wireSubagentStack(t, child, subagents,
		stackLLM(t, parentReplies...), stackLLM(t, childReplies...))
}

// wireSubagentStack is the construction over two doubles a test created
// itself.
func wireSubagentStack(t *testing.T, child *childFixture,
	subagents agent.AgentSubagentsSource,
	parent, childModel *double, base ...tool.InvokableTool) *subagentStack {
	t.Helper()
	return wireSubagentStackConfigured(t, child, subagents, parent, childModel, nil, base...)
}

// wireSubagentStackConfigured is wireSubagentStack with a hook to
// adjust the manager options and extra base tools. The lane's model
// factory routes the child's provider id to the child's double and
// every other endpoint to the parent's.
func wireSubagentStackConfigured(t *testing.T, child *childFixture,
	subagents agent.AgentSubagentsSource,
	parent, childModel *double,
	configure func(*agent.UserAgentManagerOptions), base ...tool.InvokableTool) *subagentStack {
	t.Helper()
	b := newStackBackend(t)
	if _, err := b.sqlDB.Exec(
		`INSERT INTO subagents (id, name, icon, calling_agent_description, soul_personality,
			soul_identity, operating_instructions, tools_context)
		 VALUES ('researcher', 'Researcher', 'globe', 'Compares providers', 'patient', 'shelves', 'cite everything', 'use lookup')`,
	); err != nil {
		t.Fatalf("seed subagent: %v", err)
	}
	entry := registerLLM(t, b, parent, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	childEntry := registerLLM(t, b, childModel, apitypes.ProviderProtocolOpenAIResponses, "sk-test")
	// A host-started run resolves the default model, as the composer's
	// saved selection does in production; these tests submit prompts with
	// an explicit selection.
	if _, err := b.sqlDB.Exec(`INSERT INTO default_model (id, model, provider_id) VALUES (1, ?, ?)`,
		entry.ID, entry.ProviderID); err != nil {
		t.Fatalf("set default model: %v", err)
	}
	journal := &holdJournal{LifecycleJournal: &lazyJournal{RunService: b.runs, sqlDB: b.sqlDB, seen: make(map[string]struct{})}}
	st := &subagentStack{
		sqlDB: b.sqlDB, runs: b.runs, journal: journal,
		parent: parent, child: childModel, entry: entry, childEntry: childEntry,
	}
	opts := &agent.UserAgentManagerOptions{
		Tools:           fixedTools(base...),
		Subagents:       subagents,
		SubagentRuntime: child.runtime(childEntry.ProviderID, childModel.url, apitypes.ProviderProtocolOpenAIResponses),
		Tasks:           b.runs,
		SubagentWake:    20 * time.Millisecond,
		ResolveModel:    b.runs.ResolveModel,
		ActiveThreadID:  b.runs.ActiveThreadID,
		GetAgentThread:  b.runs.GetAgentThread,
		ModelFactory: modeldouble.Route(func(cfg backend.ResolvedModel) *modeldouble.Model {
			if cfg.ProviderID == st.childEntry.ProviderID {
				return st.child.Model
			}
			return st.parent.Model
		}),
	}
	if configure != nil {
		configure(opts)
	}
	st.mgr = hookedManager(t, opts, &journalHook{LifecycleJournal: journal})
	return st
}

// holdNextOutcome parks the lane after its next tool outcome commits and
// before its next model call.
func (st *subagentStack) holdNextOutcome() *outcomeHold {
	return st.journal.armOutcomeHold()
}

// load scripts what the parent's and the child's models answer next.
func (st *subagentStack) load(parent []modeldouble.Reply, child ...modeldouble.Reply) {
	st.parent.Load(parent...)
	st.child.Load(child...)
}

// run submits one prompt on a fresh connection and drains it to the
// parent run's terminal answer, failing the test on an errored or
// non-completed run. It returns the run's item id and final text.
func (st *subagentStack) run(t *testing.T, agentID, connID, prompt string) (string, string) {
	t.Helper()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, agentID, connID, sc, prompt, &st.entry)
	return itemID, parentAnswer(t, c)
}

// taskRows reads one task's stored rows in display order — the child's
// private conversation — decoded the way storedRows decodes an agent's.
// A child run never writes a journal error row; one here is a failure.
func taskRows(t *testing.T, sqlDB *sql.DB, executionID string) []threadRow {
	t.Helper()
	rows, err := sqlDB.Query(
		`SELECT id, payload, created_at, run_id, thread_id, elided, is_summary
		 FROM thread_messages WHERE task_id = ? ORDER BY created_at ASC, id ASC`, executionID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []threadRow
	for rows.Next() {
		var row threadRow
		var payload sql.NullString
		var elided, summary int
		require.NoError(t, rows.Scan(&row.ID, &payload, &row.CreatedAt,
			&row.RunID, &row.ThreadID, &elided, &summary))
		require.True(t, payload.Valid, "task row %s carries no message", row.ID)
		row.Payload = payload.String
		row.Elided, row.IsSummary = elided == 1, summary == 1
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

func scalar(t *testing.T, sqlDB *sql.DB, query string, args ...any) string {
	t.Helper()
	var out string
	require.NoError(t, sqlDB.QueryRow(query, args...).Scan(&out))
	return out
}

func rowCount(t *testing.T, sqlDB *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, sqlDB.QueryRow(query, args...).Scan(&n))
	return n
}

// eventuallyCount waits until the query's integer result equals want.
func eventuallyCount(t *testing.T, sqlDB *sql.DB, want int, query string, args ...any) {
	t.Helper()
	require.Eventually(t, func() bool {
		var n int
		if err := sqlDB.QueryRow(query, args...).Scan(&n); err != nil {
			return false
		}
		return n == want
	}, 10*time.Second, 10*time.Millisecond, "waiting for count %d of %q", want, query)
}

// roles lists the stored rows' roles in order. A tool outcome is a
// user-role row: the thread stores it as the model received it.
func roles(rows []threadRow) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, string(row.Role))
	}
	return out
}

// prompts lists the user input rows' text: the user-role rows that
// carry no tool outcome.
func prompts(rows []threadRow) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Role == apitypes.ThreadRoleUser && toolResultOf(row) == nil {
			out = append(out, row.Content)
		}
	}
	return out
}

// resultText is a tool outcome's model-facing text.
func resultText(result *schema.FunctionToolResult) string {
	var out strings.Builder
	for _, part := range result.Content {
		if part != nil && part.Text != nil {
			out.WriteString(part.Text.Text)
		}
	}
	return out.String()
}

// taskArgs renders one task tool call: the action, the subagent kind,
// and the action's extra fields.
func taskArgs(t *testing.T, action string, extra map[string]any) string {
	t.Helper()
	args := map[string]any{"action": action, "kind": backend.TaskKindSubagent}
	for k, v := range extra {
		args[k] = v
	}
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	return string(raw)
}

// runTaskArgs renders a run action call.
func runTaskArgs(t *testing.T, subagentName, prompt string) string {
	t.Helper()
	return taskArgs(t, "run", map[string]any{
		"payload": map[string]any{"subagentname": subagentName, "prompt": prompt},
	})
}

// continueTaskArgs renders a continue action call.
func continueTaskArgs(t *testing.T, taskID, prompt string) string {
	t.Helper()
	return taskArgs(t, "continue", map[string]any{
		"task_id": taskID,
		"payload": map[string]any{"prompt": prompt},
	})
}

// waitTaskArgs renders a wait action call over the given ids (none
// omits task_ids).
func waitTaskArgs(t *testing.T, ids ...string) string {
	t.Helper()
	extra := map[string]any{}
	if ids != nil {
		extra["task_ids"] = ids
	}
	return taskArgs(t, "wait", extra)
}

// stopTaskArgs renders a stop action call over the given ids.
func stopTaskArgs(t *testing.T, ids ...string) string {
	t.Helper()
	return taskArgs(t, "stop", map[string]any{"task_ids": ids})
}

// decodeUpdate decodes one lifecycle update from a tool result or a
// stored host row.
func decodeUpdate(t *testing.T, s string) backend.TaskUpdate {
	t.Helper()
	var out backend.TaskUpdate
	require.NoError(t, json.Unmarshal([]byte(s), &out), "result %q is not a task_update", s)
	return out
}

// decodeStatus decodes one status-only answer.
func decodeStatus(t *testing.T, s string) backend.TaskStatus {
	t.Helper()
	var out backend.TaskStatus
	require.NoError(t, json.Unmarshal([]byte(s), &out), "result %q is not a status entry", s)
	return out
}

// decodeEntries decodes a wait/stop array result into one raw JSON
// entry per element, so callers can distinguish updates from statuses.
func decodeEntries(t *testing.T, s string) []json.RawMessage {
	t.Helper()
	var out []json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(s), &out), "result %q is not an array", s)
	return out
}

// hostUpdateText renders one update's exact wire text.
func hostUpdateText(t *testing.T, u backend.TaskUpdate) string {
	t.Helper()
	return inputText(u.Message())
}

// outcomeText returns the result text of the outcome row a named tool
// produced.
func outcomeText(t *testing.T, rows []threadRow, name string) string {
	t.Helper()
	for _, row := range rows {
		if result := toolResultOf(row); result != nil && result.Name == name {
			return resultText(result)
		}
	}
	t.Fatalf("no %s outcome row among %d rows", name, len(rows))
	return ""
}

// toolFailure returns the recorded failure of the first failed tool row.
// The outcome row keeps a failed invocation's cause in its Extra marker.
func toolFailure(t *testing.T, rows []threadRow) string {
	t.Helper()
	for _, row := range rows {
		if toolResultOf(row) == nil {
			continue
		}
		if text, ok := row.Message.Extra[backend.ExtraToolError].(string); ok && text != "" {
			return text
		}
	}
	t.Fatalf("no failed tool row among %d rows", len(rows))
	return ""
}

// taskID reads the first task a run's calls started: the task id the
// task row links to the parent item.
func taskID(t *testing.T, st *subagentStack, itemID string) string {
	t.Helper()
	var id string
	require.NoError(t, st.sqlDB.QueryRow(
		`SELECT task_id FROM subagent_tasks WHERE parent_item_id = ? ORDER BY created_ms, task_id LIMIT 1`,
		itemID).Scan(&id))
	return id
}

// hostRow is one host-written task row as stored.
type hostRow struct {
	Text   string
	RunID  string
	Update *backend.TaskUpdate // nil for a plain notice row
}

// hostRows reads one agent's host-written rows in order.
func hostRows(t *testing.T, sqlDB *sql.DB, agentID string) []hostRow {
	t.Helper()
	rows, err := sqlDB.Query(`SELECT run_id, payload FROM thread_messages
		WHERE agent_id = ? AND is_host = 1 ORDER BY created_at, id`, agentID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []hostRow
	for rows.Next() {
		var runID, payload string
		require.NoError(t, rows.Scan(&runID, &payload))
		var msg schema.AgenticMessage
		require.NoError(t, json.Unmarshal([]byte(payload), &msg))
		row := hostRow{Text: inputText(&msg), RunID: runID}
		var update backend.TaskUpdate
		if err := json.Unmarshal([]byte(row.Text), &update); err == nil && update.Type == backend.TaskUpdateType {
			row.Update = &update
		}
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

// hostItemID reads the accepted host item's id for an agent.
func hostItemID(t *testing.T, sqlDB *sql.DB, agentID string) string {
	t.Helper()
	var id string
	require.NoError(t, sqlDB.QueryRow(
		`SELECT id FROM queue_items WHERE agent_id = ? AND kind = 'host' ORDER BY accepted_ms, id LIMIT 1`,
		agentID).Scan(&id))
	return id
}

// lifecycleEvents reads every journal event an agent committed.
func lifecycleEvents(t *testing.T, sqlDB *sql.DB, agentID string) []apitypes.LifecycleEvent {
	t.Helper()
	rows, err := sqlDB.Query(`SELECT payload FROM lifecycle_journal WHERE agent_id = ? ORDER BY pos`, agentID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []apitypes.LifecycleEvent
	for rows.Next() {
		var payload string
		require.NoError(t, rows.Scan(&payload))
		var ev apitypes.LifecycleEvent
		require.NoError(t, json.Unmarshal([]byte(payload), &ev))
		out = append(out, ev)
	}
	require.NoError(t, rows.Err())
	return out
}

// parentAnswer drains frames until the parent run settles and returns
// its final text; an errored run fails the test with its message.
func parentAnswer(t *testing.T, c *websocket.Conn) string {
	t.Helper()
	for {
		ev := readEvent(t, c)
		switch ev.Type {
		case wstypes.EventTypeError:
			t.Fatalf("the parent run errored: %s", eventPayload[wstypes.ErrorEvent](t, ev).Message)
		case wstypes.EventTypeLifecycle:
			for _, lifecycle := range lifecycleBatch(t, ev) {
				if lifecycle.Kind != apitypes.LifecycleItemFinished {
					continue
				}
				if lifecycle.Outcome != apitypes.ItemCompleted {
					t.Fatalf("the parent run settled as %s: %+v", lifecycle.Outcome, lifecycle.Rows)
				}
				return terminalText(lifecycle.Rows)
			}
		}
	}
}

// inputText is a message's user-role input text.
func inputText(msg *schema.AgenticMessage) string {
	var out strings.Builder
	for _, block := range msg.ContentBlocks {
		if block != nil && block.UserInputText != nil {
			out.WriteString(block.UserInputText.Text)
		}
	}
	return out.String()
}

// toolQueries lists the query arguments the lookup tool ran with.
func toolQueries(child *childFixture) []string {
	out := make([]string, 0, len(child.lookup.ranWith()))
	for _, args := range child.lookup.ranWith() {
		var call struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal([]byte(args), &call)
		out = append(out, call.Query)
	}
	return out
}

// taskRefs lists the source rows a task thread carries as references.
func taskRefs(t *testing.T, sqlDB *sql.DB, executionID, threadID string) []string {
	t.Helper()
	rows, err := sqlDB.Query(
		`SELECT message_id FROM thread_context_refs WHERE task_id = ? AND thread_id = ? ORDER BY position`,
		executionID, threadID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		out = append(out, id)
	}
	require.NoError(t, rows.Err())
	return out
}

// runStates reads a task's runs in order.
func runStates(t *testing.T, sqlDB *sql.DB, executionID string) []string {
	t.Helper()
	rows, err := sqlDB.Query(
		`SELECT run_id || '|' || state FROM subagent_task_runs WHERE task_id = ? ORDER BY run_id`, executionID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	require.NoError(t, rows.Err())
	return out
}

// gatedTool blocks one invocation until released, recording that it
// entered — the model turn's window during which a report lands.
type gatedTool struct {
	name    string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (t *gatedTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: t.name, Desc: "gated test tool"}, nil
}

func (t *gatedTool) InvokableRun(ctx context.Context, _ string, _ ...tool.Option) (string, error) {
	t.once.Do(func() { close(t.entered) })
	select {
	case <-t.release:
		return "stalled result", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// TestTaskCallReturnsBeforeTheChildAnswers: the call returns the
// running envelope at once, the child runs its own loop in a private
// task, and its report arrives later as a host-started run's host
// message before the parent's next model call.
func TestTaskCallReturnsBeforeTheChildAnswers(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-sub", "conn-1", sc, "which provider?", &st.entry)
	require.Equal(t, "started it", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-sub")
	require.Equal(t, []string{"user", "assistant", "user", "assistant"}, roles(rows))
	upd := decodeUpdate(t, outcomeText(t, rows, "task"))
	require.Equal(t, backend.TaskUpdateType, upd.Type)
	require.Equal(t, backend.TaskKindSubagent, upd.Kind)
	require.Equal(t, backend.TaskEventStarted, upd.Event)
	require.NotEmpty(t, upd.TaskID)
	require.Equal(t, backend.TaskStatusRunning, upd.Payload.(map[string]any)["status"])
	require.Equal(t, upd.TaskID, taskID(t, st, itemID))
	require.Equal(t, "running", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE task_id = ?`, upd.TaskID))

	// The child's first request: its own instruction and tools, the
	// assigned request alone — no caller state, no recursive subagents.
	waitCalls(t, st.child, 1)
	first := st.child.Calls()[0]
	require.Contains(t, callSystemText(first), "cite everything")
	require.Contains(t, callSystemText(first), "patient")
	require.NotContains(t, callSystemText(first), "Compares providers")
	require.Contains(t, callToolNames(first), "lookup")
	require.NotContains(t, callToolNames(first), "task")
	require.Equal(t, []string{"user:compare providers"}, turns(first))

	// Release the child once the parent is idle: its report wakes one
	// host-started run, whose model call sees the host message last.
	st.parent.Load(openaiAnswer("thanks"))
	st.child.OpenGate("never")

	hostText := hostUpdateText(t, backend.FinishedUpdate(backend.SubagentTaskResult{
		TaskID: upd.TaskID, Status: backend.TaskStatusCompleted, Body: "Provider A wins",
	}))
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-sub' AND kind = 'host'`)
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-sub' AND is_host = 1`)
	require.Eventually(t, func() bool { return st.parent.CallCount() >= 3 }, 5*time.Second, 10*time.Millisecond)

	hosts := hostRows(t, st.sqlDB, "agent-sub")
	require.Len(t, hosts, 1)
	require.Equal(t, hostText, hosts[0].Text)
	require.Equal(t, upd.TaskID, hosts[0].Update.TaskID)
	require.Equal(t, backend.TaskEventFinished, hosts[0].Update.Event)
	require.Equal(t, backend.TaskStatusCompleted, hosts[0].Update.Payload.(map[string]any)["status"])
	require.Equal(t, "Provider A wins", hosts[0].Update.Payload.(map[string]any)["report"])
	require.Equal(t, "completed", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE task_id = ?`, upd.TaskID))

	parentCalls := st.parent.Calls()
	require.Len(t, parentCalls, 3)
	last := lastMessage(parentCalls[2])
	require.NotNil(t, last)
	require.Equal(t, schema.AgenticRoleTypeUser, last.Role)
	require.Equal(t, hostText, messageText(last))
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM lifecycle_journal WHERE payload LIKE '%found: A%'`),
		"the child's tool output must not enter the parent's journal")
}

// TestTaskCallJoinsLiveTurn: a call on a task whose child is still
// running joins that turn — the request is saved, read before the
// child's next model call, and answered by that turn's one report.
func TestTaskCallJoinsLiveTurn(t *testing.T) {
	child := newChildFixture()
	// The child's first call parks until released; its next model call
	// runs the lookup before the one report.
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
		},
		[]modeldouble.Reply{
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Tool("call-c", "lookup", `{"query":"providers"}`), modeldouble.Done()),
			openaiAnswer("Provider A wins"),
		})
	hold := st.holdNextOutcome()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-join", "conn-1", sc, "which provider?", &st.entry)
	// The parent is parked after the task outcome commits: the execution
	// id is read before its next model call is scripted. The child's
	// first call is in flight before the join lands.
	hold.await(t)
	waitCalls(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also pricing")),
		openaiAnswer("joined it"),
	)
	hold.open()
	require.Equal(t, "joined it", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-join")
	require.Equal(t, []string{"user", "assistant", "user", "assistant", "user", "assistant"}, roles(rows))
	first := decodeUpdate(t, outcomeText(t, rows, "task"))
	require.Equal(t, executionID, first.TaskID)
	require.Equal(t, backend.TaskEventStarted, first.Event)
	var taskOutcomes []backend.TaskStatus
	for _, row := range rows {
		if result := toolResultOf(row); result != nil && result.Name == "task" && result.CallID == "call-2" {
			taskOutcomes = append(taskOutcomes, decodeStatus(t, resultText(result)))
		}
	}
	require.Len(t, taskOutcomes, 1)
	require.Equal(t, backend.TaskStatus{TaskID: executionID, Status: backend.TaskStatusAccepted}, taskOutcomes[0])

	// Joining a live run saves the request in the durable inbox; the
	// child's next model request appends it to the task thread.
	require.Equal(t, "1", scalar(t, st.sqlDB,
		`SELECT COUNT(*) FROM subagent_task_inbox WHERE task_id = ? AND request = 'also pricing'`, executionID))
	joinedInvocation := scalar(t, st.sqlDB,
		`SELECT id FROM tool_invocations WHERE agent_id = 'agent-join' AND item_id = ? AND call_id = 'call-2'`, itemID)
	require.NotEmpty(t, joinedInvocation)

	// Release the child: the joined request is read before its next
	// model call, which ends with it, and the one report follows.
	st.parent.Load(openaiAnswer("thanks"))
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-join' AND is_host = 1`)
	require.Eventually(t, func() bool { return st.child.CallCount() >= 2 }, 5*time.Second, 10*time.Millisecond)

	childCalls := st.child.Calls()
	require.Len(t, childCalls, 2)
	second := lastMessage(childCalls[1])
	require.NotNil(t, second)
	require.Equal(t, schema.AgenticRoleTypeUser, second.Role)
	require.Equal(t, "also pricing", messageText(second))
	require.Equal(t, []string{"1|completed"}, runStates(t, st.sqlDB, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-join")
	require.Len(t, hosts, 1)
	require.Equal(t, hostUpdateText(t, backend.FinishedUpdate(backend.SubagentTaskResult{
		TaskID: executionID, Status: backend.TaskStatusCompleted, Body: "Provider A wins",
	})), hosts[0].Text)
	require.Equal(t, []string{"compare providers", "also pricing"}, prompts(taskRows(t, st.sqlDB, executionID)))
}

// TestTaskCallJoinsLiveTurnWithoutSetupResolution: a call joining a live
// child only saves the request and enters the inbox; it must not resolve
// a fresh subagent runtime, so a setup error cannot refuse the join.
func TestTaskCallJoinsLiveTurnWithoutSetupResolution(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{parked()})
	itemID, answer := st.run(t, "agent-livejoin-setup", "conn-1", "go")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)
	require.Equal(t, int32(1), child.runtimeSourceCalls(), "the initial task resolved its setup once")

	child.failRuntime.Store(true)
	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also pricing")),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-livejoin-setup", "conn-2", "also")
	require.Equal(t, "joined it", answer)
	require.Equal(t, int32(1), child.runtimeSourceCalls(), "the live join resolved no setup")
	require.Equal(t, "also pricing", scalar(t, st.sqlDB,
		`SELECT request FROM subagent_task_inbox WHERE task_id = ?`, executionID))
	require.True(t, st.mgr.StopSubagentTask("agent-livejoin-setup", executionID))
}

// TestTaskCallArgumentErrors: every malformed call is an ordinary failed
// tool outcome whose text names the tool; the parent run continues and
// no task is created.
func TestTaskCallArgumentErrors(t *testing.T) {
	cases := []struct {
		name       string
		args       string
		want       string
		wantPrefix bool
	}{
		{"not json", `not json`, "task: arguments must be a JSON object:", true},
		{"null", `null`, "task: arguments must be a JSON object", false},
		{"array", `[]`, "task: arguments must be a JSON object", false},
		{"empty", `{}`, `task: unsupported kind ""`, false},
		{"unsupported kind", `{"action":"run","kind":"shell","payload":{"prompt":"x"}}`, `task: unsupported kind "shell"`, false},
		{"unsupported action", `{"action":"pause","kind":"subagent","task_id":"t-1"}`, `task: unsupported action "pause"`, false},
		{"run without payload", `{"action":"run","kind":"subagent"}`, `task: payload is required`, false},
		{"run missing subagent", `{"action":"run","kind":"subagent","payload":{"prompt":"x"}}`, `task: payload.subagentname is required`, false},
		{"run missing prompt", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher"}}`, `task: payload.prompt is required`, false},
		{"unknown top-level field", `{"action":"run","kind":"subagent","extra":1,"payload":{"subagentname":"Researcher","prompt":"x"}}`, `task: json: unknown field "extra"`, false},
		{"run with task_id", `{"action":"run","kind":"subagent","task_id":"t-1","payload":{"subagentname":"Researcher","prompt":"x"}}`, `task: json: unknown field "task_id"`, false},
		{"continue with task_ids", `{"action":"continue","kind":"subagent","task_id":"t-1","task_ids":["t-1"],"payload":{"prompt":"x"}}`, `task: json: unknown field "task_ids"`, false},
		{"read with task_ids", `{"action":"read","kind":"subagent","task_id":"t-1","task_ids":["t-1"]}`, `task: json: unknown field "task_ids"`, false},
		{"wait with task_id", `{"action":"wait","kind":"subagent","task_id":"t-1"}`, `task: json: unknown field "task_id"`, false},
		{"stop with task_id", `{"action":"stop","kind":"subagent","task_id":"t-1","task_ids":["t-1"]}`, `task: json: unknown field "task_id"`, false},
		{"read with null payload", `{"action":"read","kind":"subagent","payload":null}`, `task: payload must be a JSON object`, false},
		{"wait with null payload", `{"action":"wait","kind":"subagent","payload":null}`, `task: payload must be a JSON object`, false},
		{"stop with null payload", `{"action":"stop","kind":"subagent","task_ids":["t-1"],"payload":null}`, `task: payload must be a JSON object`, false},
		{"unknown payload field", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"x","model":"m"}}`, "task: payload: json: unknown field", true},
		{"continue without task_id", `{"action":"continue","kind":"subagent","payload":{"prompt":"x"}}`, `task: task_id is required`, false},
		{"continue without payload", `{"action":"continue","kind":"subagent","task_id":"t-1"}`, `task: payload is required`, false},
		{"continue missing prompt", `{"action":"continue","kind":"subagent","task_id":"t-1","payload":{}}`, `task: payload.prompt is required`, false},
		{"stop without ids", `{"action":"stop","kind":"subagent"}`, `task: task_ids is required`, false},
		{"stop empty ids", `{"action":"stop","kind":"subagent","task_ids":[]}`, `task: task_ids is required`, false},
		{"stop payload field", `{"action":"stop","kind":"subagent","task_ids":["t-1"],"payload":{"x":1}}`, "task: payload: json: unknown field", true},
		{"wait payload field", `{"action":"wait","kind":"subagent","payload":{"x":1}}`, "task: payload: json: unknown field", true},
		{"read payload field", `{"action":"read","kind":"subagent","payload":{"x":1}}`, "task: payload: json: unknown field", true},
		{"unknown subagent", `{"action":"run","kind":"subagent","payload":{"subagentname":"Reserch Bot","prompt":"x"}}`, `task: unknown subagent "Reserch Bot"`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			child := newChildFixture()
			st := newSubagentStack(t, child,
				[]modeldouble.Reply{
					openaiTool("call-1", "task", tc.args),
					openaiAnswer("continued"),
				}, nil)
			_, answer := st.run(t, "agent-args", "conn-1", "go")
			require.Equal(t, "continued", answer)

			rows := storedRows(t, st.sqlDB, "agent-args")
			require.Equal(t, []string{"user", "assistant", "user", "assistant"}, roles(rows))
			got := toolFailure(t, rows)
			if tc.wantPrefix {
				require.True(t, strings.HasPrefix(got, tc.want), "error = %q, want prefix %q", got, tc.want)
			} else {
				require.Equal(t, tc.want, got)
			}
			require.Zero(t, child.runtimeSourceCalls())
			require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_tasks`))
		})
	}

	t.Run("omitted payload equals empty object", func(t *testing.T) {
		child := newChildFixture()
		st := newSubagentStack(t, child,
			[]modeldouble.Reply{
				openaiToolCalls(
					modelCall{"call-1", "task", `{"action":"read","kind":"subagent"}`},
					modelCall{"call-2", "task", `{"action":"read","kind":"subagent","payload":{}}`},
					modelCall{"call-3", "task", `{"action":"wait","kind":"subagent"}`},
					modelCall{"call-4", "task", `{"action":"wait","kind":"subagent","payload":{}}`},
				),
				openaiAnswer("succeeded"),
			}, nil)
		_, answer := st.run(t, "agent-emptypayload", "conn-1", "go")
		require.Equal(t, "succeeded", answer)
		rows := storedRows(t, st.sqlDB, "agent-emptypayload")
		require.Equal(t, `{"tasks":[]}`, resultText(toolResultForCall(t, rows, "task", "call-1")))
		require.Equal(t, `{"tasks":[]}`, resultText(toolResultForCall(t, rows, "task", "call-2")))
		require.Equal(t, `[]`, resultText(toolResultForCall(t, rows, "task", "call-3")))
		require.Equal(t, `[]`, resultText(toolResultForCall(t, rows, "task", "call-4")))
	})
}

// toolResultForCall returns one named tool call's result, matched by
// call id.
func toolResultForCall(t *testing.T, rows []threadRow, name, callID string) *schema.FunctionToolResult {
	t.Helper()
	for _, row := range rows {
		if result := toolResultOf(row); result != nil && result.Name == name && result.CallID == callID {
			return result
		}
	}
	var seen []string
	for _, row := range rows {
		if result := toolResultOf(row); result != nil {
			seen = append(seen, fmt.Sprintf("%s/%s=%q", result.Name, result.CallID, resultText(result)))
		}
	}
	t.Fatalf("no %s outcome row for call %q among %d rows: %v", name, callID, len(rows), seen)
	return nil
}

// A non-live task whose subagent membership was disabled after the
// parent turn snapshotted its team is not-found before setup resolves
// or any prompt is persisted.
func TestContinueAfterDisableIsNotFoundBeforeSetup(t *testing.T) {
	child := newChildFixture()
	gate := &gatedTool{name: "stall", entered: make(chan struct{}), release: make(chan struct{})}
	st := wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "stall", `{}`),
			openaiTool("call-2", "task", continueTaskArgs(t, "exec-nonlive", "retry")),
			openaiAnswer("done"),
		),
		stackLLM(t, parked()),
		nil, gate,
	)
	const agentID = "agent-midturn-disabled"
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, agentID, "conn-1", sc, "go", &st.entry)
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("parent never reached the gated tool")
	}
	task, err := st.runs.StartSubagentTask(context.Background(), "exec-nonlive",
		backend.SubagentTaskParent{AgentID: agentID, ItemID: itemID, InvocationID: "old-inv"},
		"researcher", "old")
	require.NoError(t, err)
	require.NoError(t, st.runs.StopSubagentTaskRun(context.Background(), *task, backend.ReasonStoppedByUser))
	_, err = st.sqlDB.Exec(`UPDATE agent_subagent_memberships SET enabled = 0
		WHERE agent_id = ? AND subagent_id = 'researcher'`, agentID)
	require.NoError(t, err)
	close(gate.release)
	require.Equal(t, "done", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, agentID)
	require.Equal(t, `task: task_id "exec-nonlive" not found for this agent`, toolFailure(t, rows))
	require.Zero(t, child.runtimeSourceCalls(), "disabled membership is checked before setup resolution")
	require.Zero(t, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM subagent_task_inbox WHERE task_id = 'exec-nonlive'`))
	require.Equal(t, 1, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE task_id = 'exec-nonlive'`),
		"a refused continuation starts no follow-up run")
}

// TestTaskCallNotFoundBeforeSetup: another agent's task and a disabled
// subagent's task are the same not-found, answered before any setup is
// resolved; the parent run continues.
func TestTaskCallNotFoundBeforeSetup(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", continueTaskArgs(t, "exec-foreign", "steal")),
			openaiAnswer("continued"),
			openaiTool("call-2", "task", continueTaskArgs(t, "exec-disabled", "steal")),
			openaiAnswer("still continued"),
		}, nil)
	// A foreign agent with its own task, and a task of a subagent the
	// caller's team does not include.
	tx, err := st.sqlDB.Begin()
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO agents (id, name, icon, soul_personality, soul_identity,
		operating_instructions, tools_context, active_thread_id)
		VALUES ('agent-foreign', 'Foreign', 'globe', '', '', '', '', 'agent-foreign-t1')`)
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO threads (id, agent_id) VALUES ('agent-foreign-t1', 'agent-foreign')`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	_, err = st.sqlDB.Exec(`INSERT INTO subagents (id, name, icon, calling_agent_description,
		soul_personality, soul_identity, operating_instructions, tools_context)
		VALUES ('librarian', 'Librarian', 'globe', 'Finds sources', 'patient', 'shelves', 'cite', 'card')`)
	require.NoError(t, err)
	tx, err = st.sqlDB.Begin()
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO agents (id, name, icon, soul_personality, soul_identity,
		operating_instructions, tools_context, active_thread_id)
		VALUES ('agent-nf', 'NF', 'globe', '', '', '', '', 'agent-nf-t1')`)
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO threads (id, agent_id) VALUES ('agent-nf-t1', 'agent-nf')`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	// The first start reads membership too: enable it only to commit these
	// rows, while the caller's advertised team below still excludes the
	// librarian.
	_, err = st.sqlDB.Exec(`INSERT OR IGNORE INTO agent_subagent_memberships (agent_id, subagent_id, enabled)
		VALUES ('agent-foreign', 'researcher', 1), ('agent-nf', 'librarian', 1)`)
	require.NoError(t, err)

	_, err = st.runs.StartSubagentTask(context.Background(), "exec-foreign",
		backend.SubagentTaskParent{AgentID: "agent-foreign", ItemID: "old", InvocationID: "old-inv"},
		"researcher", "steal")
	require.NoError(t, err)
	_, err = st.runs.StartSubagentTask(context.Background(), "exec-disabled",
		backend.SubagentTaskParent{AgentID: "agent-nf", ItemID: "old", InvocationID: "old-inv"},
		"librarian", "steal")
	require.NoError(t, err)

	_, answer := st.run(t, "agent-nf", "conn-1", "go")
	require.Equal(t, "continued", answer)
	rows := storedRows(t, st.sqlDB, "agent-nf")
	require.Equal(t, `task: task_id "exec-foreign" not found for this agent`, toolFailure(t, rows))
	require.Equal(t, int32(0), child.runtimeSourceCalls(), "nothing may resolve before the not-found answer")

	// The second run names the disabled subagent's task.
	c, sc := wsPair(t)
	submitStackEntry(t, st.mgr, "agent-nf", "conn-2", sc, "go again", &st.entry)
	require.Equal(t, "still continued", parentAnswer(t, c))
	var failures []string
	for _, row := range storedRows(t, st.sqlDB, "agent-nf") {
		if result := toolResultOf(row); result != nil && result.Name == "task" {
			if text, ok := row.Message.Extra[backend.ExtraToolError].(string); ok {
				failures = append(failures, text)
			}
		}
	}
	require.Equal(t, []string{
		`task: task_id "exec-foreign" not found for this agent`,
		`task: task_id "exec-disabled" not found for this agent`,
	}, failures)
	require.Equal(t, int32(0), child.runtimeSourceCalls(), "a disabled subagent's task resolves nothing")
	require.Equal(t, 2, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_tasks`))
}

// TestTaskCallAboveCapIsRefused: the per-agent cap refuses a call with
// the count and the two ways out; the first task stays running.
func TestTaskCallAboveCapIsRefused(t *testing.T) {
	child := newChildFixture()
	st := wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiToolCalls(
				modelCall{"call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"look up a"}}`},
				modelCall{"call-2", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"look up b"}}`},
			),
			openaiAnswer("one only"),
		),
		stackLLM(t, parked()),
		func(opts *agent.UserAgentManagerOptions) { opts.SubagentConcurrency = 1 },
	)
	_, answer := st.run(t, "agent-cap", "conn-1", "two tasks")
	require.Equal(t, "one only", answer)

	rows := storedRows(t, st.sqlDB, "agent-cap")
	require.Equal(t, []string{"user", "assistant", "user", "user", "assistant"}, roles(rows))
	var running, refused int
	for _, row := range []threadRow{rows[2], rows[3]} {
		if text, ok := row.Message.Extra[backend.ExtraToolError].(string); ok {
			require.Equal(t, "task: 1 subagent tasks are already running for this agent; wait for one to end or stop one", text)
			refused++
			continue
		}
		upd := decodeUpdate(t, resultText(toolResultOf(row)))
		require.Equal(t, backend.TaskEventStarted, upd.Event)
		require.Equal(t, backend.TaskStatusRunning, upd.Payload.(map[string]any)["status"])
		running++
	}
	require.Equal(t, 1, running)
	require.Equal(t, 1, refused)
	require.Equal(t, 1, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_tasks`))
}

// TestParentStopKeepsChildrenRunning: Stop ends only the parent's run;
// the child keeps running and still reports.
func TestParentStopKeepsChildrenRunning(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			parked(),
		},
		[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-stop", "conn-1", sc, "which provider?", &st.entry)
	waitCalls(t, st.parent, 2)
	executionID := taskID(t, st, itemID)

	st.mgr.Interrupt("agent-stop")
	settled := readTerminal(t, c, itemID)
	require.Equal(t, apitypes.ItemStopped, settled.Outcome)
	require.Equal(t, "running|0", scalar(t, st.sqlDB,
		`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE task_id = ?`, executionID),
		"Stop must not cancel the child")

	// The child finishes later and its report wakes a run of its own.
	st.parent.Load(openaiAnswer("thanks"))
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-stop' AND is_host = 1`)
	require.Eventually(t, func() bool {
		return scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE task_id = ?`, executionID) == "completed"
	}, 5*time.Second, 10*time.Millisecond)
	hosts := hostRows(t, st.sqlDB, "agent-stop")
	require.Len(t, hosts, 1)
	require.Equal(t, hostUpdateText(t, backend.FinishedUpdate(backend.SubagentTaskResult{
		TaskID: executionID, Status: backend.TaskStatusCompleted, Body: "Provider A wins",
	})), hosts[0].Text)
}

// TestChildFailureIsAFailedReport: a child that fails ends its run as
// failed with the reason and reports it as a failed host message; the
// parent run goes on.
func TestChildFailureIsAFailedReport(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
			openaiAnswer("noted"),
		},
		refusal("the child provider exploded"))
	itemID, answer := st.run(t, "agent-subfail", "conn-1", "which provider?")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)

	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-subfail' AND is_host = 1`)
	hosts := hostRows(t, st.sqlDB, "agent-subfail")
	require.Len(t, hosts, 1)
	require.Equal(t, backend.TaskEventFinished, hosts[0].Update.Event)
	require.Equal(t, executionID, hosts[0].Update.TaskID)
	require.Equal(t, backend.TaskStatusFailed, hosts[0].Update.Payload.(map[string]any)["status"])
	require.Contains(t, hosts[0].Update.Payload.(map[string]any)["reason"], "the child provider exploded")

	require.Equal(t, "failed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE task_id = ?`, executionID))
	require.Contains(t, scalar(t, st.sqlDB, `SELECT COALESCE(reason, '') FROM subagent_task_runs WHERE task_id = ?`, executionID),
		"the child provider exploded")
}

// TestJoinedRequestUnreadStartsTheNextTurn: a request that joined a
// turn the child ended before reading it starts the next turn by
// itself — the saved row is replayed, no duplicate row commits — and
// each turn produces its own report.
func TestJoinedRequestUnreadStartsTheNextTurn(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("first report"), modeldouble.Done()),
			openaiAnswer("second report"),
		})
	itemID, answer := st.run(t, "agent-unread", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)

	// The join lands while the child is parked at its answer: its first
	// model call has already passed the inbox hook, so the request stays
	// unread until the turn ends. The joining parent run resolves a fresh
	// setup (new instructions) in its own turn toolset.
	child.instructions = "cite run two"
	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also pricing")),
		openaiAnswer("joined it"),
	)
	secondItem, answer := st.run(t, "agent-unread", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	// Release the child: its held answer ends turn 1 with the join
	// unread, and the joined request starts turn 2. Setup resolves when
	// that next turn actually starts, so later configuration is observed.
	child.instructions = "cite after join"
	st.parent.Load(openaiAnswer("first noted"), openaiAnswer("second noted"))
	st.child.OpenGate("never")

	require.Eventually(t, func() bool { return len(runStates(t, st.sqlDB, executionID)) == 2 }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		states := runStates(t, st.sqlDB, executionID)
		return len(states) == 2 && states[0] == "1|completed" && states[1] == "2|completed"
	}, 5*time.Second, 10*time.Millisecond)
	eventuallyCount(t, st.sqlDB, 3, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread' AND is_host = 1`)

	// Run 2 records the joined request as its own, with no new user row:
	// the saved thread is replayed including the joined row. Its
	// parent invocation is the join call's, not empty.
	require.Equal(t, "also pricing", scalar(t, st.sqlDB,
		`SELECT request FROM subagent_task_runs WHERE task_id = ? AND run_id = 2`, executionID))
	joinInvocation := scalar(t, st.sqlDB,
		`SELECT id FROM tool_invocations WHERE agent_id = 'agent-unread' AND call_id = 'call-2'`)
	require.NotEmpty(t, joinInvocation)
	require.Equal(t, joinInvocation, scalar(t, st.sqlDB,
		`SELECT parent_invocation_id FROM subagent_task_runs WHERE task_id = ? AND run_id = 2`, executionID))
	require.Equal(t, secondItem, scalar(t, st.sqlDB,
		`SELECT parent_item_id FROM subagent_task_runs WHERE task_id = ? AND run_id = 2`, executionID),
		"the next turn links to the item of the call that submitted the joined request")
	task := taskRows(t, st.sqlDB, executionID)
	require.Equal(t, []string{"compare providers", "also pricing"}, prompts(task))
	childCalls := st.child.Calls()
	require.Len(t, childCalls, 2)
	require.Contains(t, callSystemText(childCalls[1]), "cite after join", "the joined turn resolves current configuration when it starts")
	require.NotContains(t, callSystemText(childCalls[1]), "cite everything", "the first turn's setup is not restored")
	require.Equal(t, []string{
		"user:compare providers",
		"assistant:first report",
		"user:also pricing",
	}, turns(childCalls[1]), "turn 2 replays the saved thread with the unread request after the previous answer")

	hosts := hostRows(t, st.sqlDB, "agent-unread")
	require.Len(t, hosts, 3)
	require.Equal(t, backend.TaskEventFinished, hosts[0].Update.Event)
	require.Contains(t, hosts[0].Text, "first report")
	require.Equal(t, backend.TaskEventStarted, hosts[1].Update.Event)
	require.Equal(t, backend.TaskEventFinished, hosts[2].Update.Event)
	require.Contains(t, hosts[2].Text, "second report")
}

// busyStartError is the transient SQLite-busy class a start retry sees.
type busyStartError struct{}

func (busyStartError) Error() string { return "database is locked" }
func (busyStartError) Code() int     { return 5 }

// failNextTurnTasks injects one configured next-turn start failure
// before delegating to the real task store.
type failNextTurnTasks struct {
	agent.TaskStore
	mu           sync.Mutex
	busyFailures int
	definiteErr  error
	calls        int
}

func (s *failNextTurnTasks) StartNextSubagentTaskTurn(ctx context.Context, taskID string,
	parent backend.SubagentTaskParent, subagentID, request string) (*backend.SubagentTask, error) {
	s.mu.Lock()
	s.calls++
	busy := s.busyFailures > 0
	if busy {
		s.busyFailures--
	}
	definite := s.definiteErr
	s.mu.Unlock()
	if busy {
		return nil, fmt.Errorf("start next subagent task turn: %w", busyStartError{})
	}
	if definite != nil {
		return nil, fmt.Errorf("start next subagent task turn: %w", definite)
	}
	return s.TaskStore.StartNextSubagentTaskTurn(ctx, taskID, parent, subagentID, request)
}

func (s *failNextTurnTasks) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// ambiguousDisableTasks commits a next run, disables its membership,
// then reports a transient commit error so the caller must recover the
// committed run without launching it.
type ambiguousDisableTasks struct {
	agent.TaskStore
	sqlDB *sql.DB
	mu    sync.Mutex
	fired bool
	calls int
}

func (s *ambiguousDisableTasks) StartNextSubagentTaskTurn(ctx context.Context, taskID string,
	parent backend.SubagentTaskParent, subagentID, request string) (*backend.SubagentTask, error) {
	s.mu.Lock()
	if s.fired {
		s.mu.Unlock()
		return s.TaskStore.StartNextSubagentTaskTurn(ctx, taskID, parent, subagentID, request)
	}
	s.fired = true
	s.mu.Unlock()
	if _, err := s.TaskStore.StartNextSubagentTaskTurn(ctx, taskID, parent, subagentID, request); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	if _, err := s.sqlDB.ExecContext(ctx,
		`UPDATE agent_subagent_memberships SET enabled = 0 WHERE agent_id = ? AND subagent_id = ?`,
		parent.AgentID, subagentID); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("start next subagent task turn: %w", busyStartError{})
}

func (s *ambiguousDisableTasks) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// TestUnreadJoinedFollowUpRetriesTransientStartFailure: a transient
// startup failure for an unread joined request is retried in process,
// the saved rows are reused once, and no notice is queued.
func TestUnreadJoinedFollowUpRetriesTransientStartFailure(t *testing.T) {
	child := newChildFixture()
	var tasks *failNextTurnTasks
	st := wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		),
		stackLLM(t,
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("first report"), modeldouble.Done()),
			openaiAnswer("second report"),
		),
		func(opts *agent.UserAgentManagerOptions) {
			tasks = &failNextTurnTasks{TaskStore: opts.Tasks, busyFailures: 1}
			opts.Tasks = tasks
		},
	)
	itemID, answer := st.run(t, "agent-unread-retry", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also pricing")),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-unread-retry", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("first noted"), openaiAnswer("second noted"))
	st.child.OpenGate("never")

	require.Eventually(t, func() bool {
		states := runStatesQuiet(st.sqlDB, executionID)
		return len(states) == 2 && states[0] == "1|completed" && states[1] == "2|completed"
	}, 5*time.Second, 10*time.Millisecond)
	eventuallyCount(t, st.sqlDB, 3, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-retry' AND is_host = 1`)
	require.Equal(t, 2, tasks.callCount())
	require.Zero(t, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-retry' AND is_host = 0 AND payload LIKE '%subagent task notice%'`))
	hosts := hostRows(t, st.sqlDB, "agent-unread-retry")
	require.Len(t, hosts, 3)
	require.Equal(t, backend.TaskEventFinished, hosts[0].Update.Event)
	require.Equal(t, backend.TaskEventStarted, hosts[1].Update.Event)
	require.Equal(t, backend.TaskEventFinished, hosts[2].Update.Event)
}

// TestUnreadJoinedFollowUpFailureNotifiesParent: a definitive startup
// failure tells the parent once, in a plain user row, how to continue
// the saved task by id.
func TestUnreadJoinedFollowUpFailureNotifiesParent(t *testing.T) {
	child := newChildFixture()
	var tasks *failNextTurnTasks
	st := wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		),
		stackLLM(t, modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("first report"), modeldouble.Done())),
		func(opts *agent.UserAgentManagerOptions) {
			tasks = &failNextTurnTasks{TaskStore: opts.Tasks, definiteErr: backend.ErrSubagentUnavailable}
			opts.Tasks = tasks
		},
	)
	itemID, answer := st.run(t, "agent-unread-notice", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also pricing")),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-unread-notice", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("noted"), openaiAnswer("noted2"))
	st.child.OpenGate("never")

	require.Eventually(t, func() bool {
		return slices.Equal(runStatesQuiet(st.sqlDB, executionID), []string{"1|completed"})
	}, 5*time.Second, 10*time.Millisecond)
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-notice' AND is_host = 0 AND payload LIKE '%subagent task notice%'`)
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-notice' AND is_host = 1`)
	require.Eventually(t, func() bool {
		calls := st.parent.Calls()
		if len(calls) == 0 {
			return false
		}
		text := conversationText(calls[len(calls)-1])
		return strings.Contains(text, "subagent task notice") && strings.Contains(text, executionID)
	}, 5*time.Second, 10*time.Millisecond)

	require.Equal(t, 1, tasks.callCount())
	require.Equal(t, []string{"1|completed"}, runStates(t, st.sqlDB, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-unread-notice")
	require.Len(t, hosts, 1)
	parentCalls := st.parent.Calls()
	last := conversationText(parentCalls[len(parentCalls)-1])
	require.Contains(t, last, "subagent task notice")
	require.Contains(t, last, executionID)
	require.Contains(t, last, "Follow-up saved but could not start")
	require.Contains(t, last, "Continue task "+executionID)
}

// TestUnreadJoinedFollowUpDisablesAfterCommitAndRetiresRun: disabling
// the subagent after a run commits but before launch stops that
// committed run without spending a child model call, and notifies the
// parent once.
func TestUnreadJoinedFollowUpDisablesAfterCommitAndRetiresRun(t *testing.T) {
	child := newChildFixture()
	var st *subagentStack
	var tasks *ambiguousDisableTasks
	st = wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		),
		stackLLM(t, modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("first report"), modeldouble.Done())),
		func(opts *agent.UserAgentManagerOptions) {
			tasks = &ambiguousDisableTasks{TaskStore: opts.Tasks}
			opts.Tasks = tasks
		},
	)
	tasks.sqlDB = st.sqlDB
	itemID, answer := st.run(t, "agent-unread-retire", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also pricing")),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-unread-retire", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("noted"), openaiAnswer("noted2"))
	st.child.OpenGate("never")

	require.Eventually(t, func() bool {
		return slices.Equal(runStatesQuiet(st.sqlDB, executionID), []string{"1|completed", "2|stopped"})
	}, 15*time.Second, 10*time.Millisecond)
	require.Contains(t, scalarQuiet(st.sqlDB,
		`SELECT COALESCE(reason, '') FROM subagent_task_runs WHERE task_id = ? AND run_id = 2`, executionID), "launch failed:")
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-retire' AND is_host = 0 AND payload LIKE '%subagent task notice%'`)
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-retire' AND is_host = 1`)
	require.Equal(t, 1, tasks.callCount())
	require.Equal(t, 1, st.child.CallCount(), "the disabled committed run spends no child model call")
}

// TestContinueAfterRetiredFollowUpStartsFreshRun: a stopped run with
// the same parent invocation is never relaunched; a later continue
// commits a fresh run that drains the prompts left pending beside the
// retired run.
func TestContinueAfterRetiredFollowUpStartsFreshRun(t *testing.T) {
	child := newChildFixture()
	const agentID = "agent-retired-fresh"
	var st *subagentStack
	var tasks *ambiguousDisableTasks
	st = wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		),
		stackLLM(t,
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("first report"), modeldouble.Done()),
			openaiAnswer("third report"),
		),
		func(opts *agent.UserAgentManagerOptions) {
			tasks = &ambiguousDisableTasks{TaskStore: opts.Tasks}
			opts.Tasks = tasks
		},
	)
	tasks.sqlDB = st.sqlDB
	itemID, answer := st.run(t, agentID, "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also pricing")),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, agentID, "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("noted"), openaiAnswer("noted2"))
	st.child.OpenGate("never")

	require.Eventually(t, func() bool {
		return slices.Equal(runStatesQuiet(st.sqlDB, executionID), []string{"1|completed", "2|stopped"})
	}, 15*time.Second, 10*time.Millisecond)
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = ? AND is_host = 0 AND payload LIKE '%subagent task notice%'`, agentID)
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = ? AND is_host = 1`, agentID)
	require.Eventually(t, func() bool {
		var n int
		err := st.sqlDB.QueryRow(`SELECT COUNT(*) FROM queue_items
			WHERE agent_id = ? AND state IN ('accepted', 'started')`, agentID).Scan(&n)
		return err == nil && n == 0
	}, 5*time.Second, 10*time.Millisecond)

	_, err := st.sqlDB.Exec(`UPDATE agent_subagent_memberships SET enabled = 1
		WHERE agent_id = ? AND subagent_id = 'researcher'`, agentID)
	require.NoError(t, err)

	st.parent.Load(
		openaiTool("call-3", "task", continueTaskArgs(t, executionID, "retry after retire")),
		openaiAnswer("retried"),
		openaiAnswer("noted3"),
	)
	_, answer = st.run(t, agentID, "conn-3", "continue after retire")
	require.Equal(t, "retried", answer)

	require.Eventually(t, func() bool {
		return slices.Equal(runStatesQuiet(st.sqlDB, executionID), []string{"1|completed", "2|stopped", "3|completed"})
	}, 15*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, tasks.callCount(), "only the first ambiguous start hit the wrapper")
	require.Equal(t, 2, st.child.CallCount(), "run 2 never launched; run 3 ran once")
	require.Equal(t, []string{"compare providers", "also pricing", "retry after retire"},
		prompts(taskRows(t, st.sqlDB, executionID)))
	require.Zero(t, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM subagent_task_inbox WHERE task_id = ?`, executionID), "run 3 drained the pending prompts")
}

// TestTaskContinuationUsesSavedThreadAndCurrentConfig: a later parent
// turn continuing a task resolves the subagent's current configuration
// and runs the child over its own saved thread plus the new request.
func TestTaskContinuationUsesSavedThreadAndCurrentConfig(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("research done"),
		},
		[]modeldouble.Reply{
			modeldouble.Turn(modeldouble.Hold("report"), modeldouble.Text("first report"), modeldouble.Done()),
			openaiAnswer("second report"),
		})
	itemID, answer := st.run(t, "agent-cont", "conn-1", "which provider?")
	require.Equal(t, "research done", answer)
	st.child.OpenGate("report")
	executionID := taskID(t, st, itemID)
	// The first turn's report is delivered while the parent is idle; the
	// next prompt waits until the host run settled, so the continuation
	// starts a fresh turn.
	st.parent.Load(openaiAnswer("ack"))
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-cont' AND kind = 'host' AND state = 'completed'`)
	require.Equal(t, 1, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-cont' AND is_host = 1`))

	child.instructions = "cite the pricing policy"
	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "now pricing")),
		openaiAnswer("research done"),
		openaiAnswer("ack2"),
	)
	secondItem, answer := st.run(t, "agent-cont", "conn-2", "and pricing?")
	require.Equal(t, "research done", answer)

	childCalls := st.child.Calls()
	require.Len(t, childCalls, 2)
	require.Contains(t, callSystemText(childCalls[0]), "cite everything")
	require.Contains(t, callSystemText(childCalls[1]), "cite the pricing policy")
	require.NotContains(t, callSystemText(childCalls[1]), "cite everything", "the first run's instruction must not be restored")
	require.Equal(t, []string{
		"user:compare providers",
		"assistant:first report",
		"user:now pricing",
	}, turns(childCalls[1]), "the saved child context plus the new request exactly once")
	require.Equal(t, int32(2), child.runtimeSourceCalls(), "one setup per parent run")

	// The second turn's report is delivered by its own host-started run.
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-cont' AND is_host = 1`)
	require.Eventually(t, func() bool {
		states := runStatesQuiet(st.sqlDB, executionID)
		return len(states) == 2 && states[1] == "2|completed"
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"1|completed", "2|completed"}, runStates(t, st.sqlDB, executionID))
	require.Equal(t, secondItem, scalar(t, st.sqlDB,
		`SELECT parent_item_id FROM subagent_task_runs WHERE task_id = ? AND run_id = 2`, executionID))
	require.Equal(t, []string{"compare providers", "now pricing"}, prompts(taskRows(t, st.sqlDB, executionID)))
}

// TestDisabledSubagentRegistersNoEntries: a team with no enabled
// subagent registers no task entry and none of the shared task tools;
// membership removed between turns takes the entries with it.
func TestDisabledSubagentRegistersNoEntries(t *testing.T) {
	child := newChildFixture()
	var advertise atomic.Bool
	advertise.Store(true)
	st := newSubagentStackWithSubagents(t, child,
		func(context.Context, string) ([]backend.SubagentRef, error) {
			if !advertise.Load() {
				return nil, nil
			}
			return []backend.SubagentRef{{ID: "researcher", Name: "Researcher", Description: "Compares providers"}}, nil
		},
		[]modeldouble.Reply{openaiAnswer("plain answer")},
		nil)
	_, answer := st.run(t, "agent-disabled", "conn-1", "start")
	require.Equal(t, "plain answer", answer)

	advertise.Store(false)
	st.load([]modeldouble.Reply{openaiAnswer("plain answer again")})
	_, answer = st.run(t, "agent-disabled", "conn-2", "follow up")
	require.Equal(t, "plain answer again", answer)

	parentCalls := st.parent.Calls()
	require.Len(t, parentCalls, 2)
	require.Contains(t, callToolNames(parentCalls[0]), "task", "the enabled team advertises the task entry")
	require.NotContains(t, callToolNames(parentCalls[1]), "task", "a disabled team must not advertise the task entry")
	require.NotContains(t, callToolNames(parentCalls[1]), "read_subagent_execution")
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_tasks`))
}

// A secret only the child's tools know is scrubbed from everything the
// child stores and from what the parent receives — the tool row and the
// host message included.
func TestChildSecretsAreScrubbedFromTaskAndReport(t *testing.T) {
	const secret = "child-secret-1234"
	child := newChildFixture()
	child.lookup.result = "token=" + secret
	child.scrubber = backend.NewScrubber([]string{secret})
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("Research says use the token"),
			openaiAnswer("noted"),
		},
		[]modeldouble.Reply{
			openaiTool("call-c", "lookup", `{"query":"providers"}`),
			openaiAnswer("use token=" + secret),
		})

	itemID, answer := st.run(t, "agent-subscrub", "conn-1", "which provider?")
	require.Equal(t, "Research says use the token", answer)
	executionID := taskID(t, st, itemID)

	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-subscrub' AND is_host = 1`)
	hosts := hostRows(t, st.sqlDB, "agent-subscrub")
	require.Len(t, hosts, 1)
	require.Contains(t, hosts[0].Text, "use token=")
	require.NotContains(t, hosts[0].Text, secret, "the host message leaked the child's secret")
	for _, row := range taskRows(t, st.sqlDB, executionID) {
		require.NotContains(t, row.Payload, secret, "task row %s leaked the child's secret", row.ID)
	}
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM lifecycle_journal WHERE payload LIKE ?`, "%"+secret+"%"))
}

// A child runtime failure can carry the child's own secrets: the cause
// the parent stores, displays and reports is scrubbed with the child's
// scrubber, not only the parent's pattern battery.
func TestChildFailureSecretsAreScrubbedFromError(t *testing.T) {
	const secret = "child-error-secret-1234"
	child := newChildFixture()
	child.scrubber = backend.NewScrubber([]string{secret})
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("the researcher failed"),
			openaiAnswer("noted"),
		},
		refusal("upstream rejected key "+secret))
	itemID, answer := st.run(t, "agent-suberrscrub", "conn-1", "which provider?")
	require.Equal(t, "the researcher failed", answer)
	executionID := taskID(t, st, itemID)

	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-suberrscrub' AND is_host = 1`)
	hosts := hostRows(t, st.sqlDB, "agent-suberrscrub")
	require.Len(t, hosts, 1)
	require.NotContains(t, hosts[0].Text, secret, "the host message leaked the child's secret")
	require.Contains(t, hosts[0].Text, `"task_id":"`+executionID+`"`)
	require.NotContains(t, scalar(t, st.sqlDB, `SELECT COALESCE(reason, '') FROM subagent_task_runs`), secret)
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM lifecycle_journal WHERE payload LIKE ?`, "%"+secret+"%"))
}

// A request joining a live child during a tool call must reach the model
// after that tool's outcome and stay there durably across a mid-loop
// rotation: the saved row is bound to the turn tail when the child reads
// it, not left at its acceptance stamp before the outcome.
func TestLiveJoinedRequestPersistsAtModelTailAcrossRotation(t *testing.T) {
	const agentID = "agent-livejoinorder"
	child := newChildFixture()
	child.window = 2000
	child.lookup.started = make(chan struct{}, 1)
	child.lookup.hold = make(chan struct{})
	released := false
	release := func() {
		if !released {
			released = true
			close(child.lookup.hold)
		}
	}
	t.Cleanup(release)
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"first request"}}`),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{
			mlToolTurnArgs("lookup", "call-c", `{"query":"providers"}`, 1700),
			mlSummary("rolling summary"),
			mlFinal("Provider A wins", 0),
		})
	itemID, answer := st.run(t, agentID, "conn-1", "go")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	select {
	case <-child.lookup.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the child never entered its lookup tool")
	}

	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "joined during tool")),
		openaiAnswer("joined it"),
	)
	joinedItemID, joinedAnswer := st.run(t, agentID, "conn-2", "join")
	require.Equal(t, "joined it", joinedAnswer)
	joinedInvocation := scalar(t, st.sqlDB,
		`SELECT id FROM tool_invocations WHERE agent_id = ? AND item_id = ? AND call_id = 'call-2'`,
		agentID, joinedItemID)
	require.NotEmpty(t, joinedInvocation)
	// The joined prompt waits in the durable inbox until the child's
	// next model request drains it into the task thread.
	require.Equal(t, "joined during tool", scalar(t, st.sqlDB,
		`SELECT request FROM subagent_task_inbox WHERE task_id = ?`, executionID))
	require.Equal(t, "0", scalar(t, st.sqlDB,
		`SELECT COUNT(*) FROM thread_messages WHERE task_id = ?
		 AND json_extract(payload, '$.content_blocks[0].user_input_text.text') = 'joined during tool'`,
		executionID), "the unread follow-up is not a thread message yet")
	var joinedRowID string

	st.parent.Load(openaiAnswer("noted"))
	release()
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE task_id = ? AND state = 'completed'`,
		executionID)
	require.Equal(t, 1, mlSummarizerCalls(st.child), "the child checkpoint rotates after the tool outcome")

	joinedRowID = scalar(t, st.sqlDB,
		`SELECT id FROM thread_messages WHERE task_id = ?
		 AND json_extract(payload, '$.content_blocks[0].user_input_text.text') = 'joined during tool'`,
		executionID)
	require.NotEmpty(t, joinedRowID)
	childCalls := st.child.Calls()
	require.NotEmpty(t, childCalls)
	lastChild := conversationText(childCalls[len(childCalls)-1])
	require.Contains(t, lastChild, "joined during tool", "the child's next request carries the drained prompt")
	var outcomeIdx, joinedIdx int
	for i, msg := range conversation(childCalls[len(childCalls)-1]) {
		text := messageText(msg)
		if strings.Contains(text, "found:") {
			outcomeIdx = i
		}
		if text == "joined during tool" {
			joinedIdx = i
		}
	}
	require.NotZero(t, joinedIdx)
	require.Greater(t, joinedIdx, outcomeIdx, "the drained prompt follows the tool outcome in the model input")

	successor := scalar(t, st.sqlDB,
		`SELECT thread_id FROM subagent_tasks WHERE task_id = ?`, executionID)
	refs := taskRefs(t, st.sqlDB, executionID, successor)
	require.NotEmpty(t, refs)
	require.Equal(t, joinedRowID, refs[len(refs)-1],
		"the rotation retains the live join after its tool batch")
}

// A long child run gets the same mid-loop context protection the user
// lane has: past the threshold the task's thread rotates — summary
// seeded, latest batch retained, later rows in the successor — inside
// the same execution, and the parent notices nothing but the report.
func TestChildContextProtectionRotatesTaskThread(t *testing.T) {
	child := newChildFixture()
	child.window = 2000
	big := strings.Repeat("measurement observation record ", 40)
	child.lookup.result = big
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			mlToolTurnArgs("task", "call-1", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`, 0),
			modeldouble.Turn(modeldouble.Hold("child-done"), modeldouble.Text("Research says Provider A"), modeldouble.Done()),
			openaiAnswer("ack"),
		},
		[]modeldouble.Reply{
			mlToolTurnArgs("lookup", "call-c", `{"query":"providers"}`, 1000), // 50%: no trigger
			mlToolTurnArgs("lookup", "call-d", `{"query":"more"}`, 1700),      // 85%: trigger
			mlSummary("rolling summary"),
			mlFinal("Provider A wins", 0),
		})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-subrotate", "conn-1", sc, "which provider?", &st.entry)
	// The child's whole turn finishes while the parent's answer is held:
	// its report is not delivered into the running parent.
	require.Eventually(t, func() bool {
		return rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_task_runs WHERE finished_ms IS NOT NULL`) == 1
	}, 5*time.Second, 10*time.Millisecond, "the child turn finishes while the parent is held")
	st.parent.OpenGate("child-done")
	require.Equal(t, "Research says Provider A", parentAnswer(t, c))
	executionID := taskID(t, st, itemID)
	// The child runs detached: its report is delivered by a host-started
	// run, whose completion means the child's turns all settled.
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-subrotate' AND is_host = 1`)
	require.Equal(t, 1, mlSummarizerCalls(st.child), "exactly one rotation")
	requireInstructionOnRequests(t, st.child, "lookup", "cite everything")
	require.Equal(t, 3, mlStreamCalls(st.child), "the child's rounds and answer")
	require.Equal(t, []string{"providers", "more"}, toolQueries(child))
	require.Equal(t, "completed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE task_id = ?`, executionID))

	task := taskRows(t, st.sqlDB, executionID)
	source := rowThreadOf(t, st.sqlDB, task[0].ID)
	successor := scalar(t, st.sqlDB, `SELECT thread_id FROM subagent_tasks WHERE task_id = ?`, executionID)
	require.NotEqual(t, source, successor, "the task's thread pointer must move to the successor")
	require.Equal(t, source+"|compact", scalar(t, st.sqlDB,
		`SELECT COALESCE(previous_thread_id, '') || '|' || kind FROM threads WHERE id = ?`, successor))
	// The retained tail is the latest batch: its call group and outcome.
	refs := taskRefs(t, st.sqlDB, executionID, successor)
	require.Len(t, refs, 2)
	var answerRow threadRow
	for _, row := range task {
		if row.Role == apitypes.ThreadRoleAssistant && row.Content == "Provider A wins" {
			answerRow = row
		}
	}
	require.Equal(t, successor, answerRow.ThreadID, "the report must land in the successor")

	// The task's replay projection reads the whole chain: the seeded
	// summary, the retained batch, the answer.
	records, err := st.runs.GetSubagentTaskThread(context.Background(), executionID, "agent-subrotate", "researcher")
	require.NoError(t, err)
	projected := make([]string, 0, len(records.Messages))
	for _, msg := range records.Messages {
		projected = append(projected, string(msg.Role))
	}
	require.Equal(t, []string{"user", "assistant", "user", "assistant"}, projected)
	require.Equal(t, true, records.Messages[0].Extra[backend.ExtraIsSummary], "the chain replays from the seeded summary")
	require.Equal(t, "rolling summary", inputText(records.Messages[0]))

	// The parent saw one ordinary tool call and its answer, then its
	// host-started run; its own thread and feed never grew a child row.
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-subrotate' AND kind = 'host' AND state = 'completed'`)
	rows := storedRows(t, st.sqlDB, "agent-subrotate")
	require.Equal(t, []string{"user", "assistant", "user", "assistant", "user", "assistant"}, roles(rows))
	require.Equal(t, itemID, scalar(t, st.sqlDB, `SELECT parent_item_id FROM subagent_tasks WHERE task_id = ?`, executionID))
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM lifecycle_journal WHERE payload LIKE ?`, "%"+big[:30]+"%"))
}

// TestChildFirstCallCompactsReplayedThread: a child turn has no
// pre-prompt compaction step, so a continuation whose replayed task
// thread is over the window compacts before its first model request
// instead of sending the old thread whole.
func TestChildFirstCallCompactsReplayedThread(t *testing.T) {
	child := newChildFixture()
	child.window = 2000
	st := wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it")),
		stackLLM(t, modeldouble.Turn(modeldouble.Hold("child-done"),
			modeldouble.Text("run one answer body"),
			modeldouble.Done(schema.TokenUsage{PromptTokens: 1695, CompletionTokens: 5, TotalTokens: 1700}))),
		func(opts *agent.UserAgentManagerOptions) { opts.SubagentWake = time.Hour })
	itemID, answer := st.run(t, "agent-firstcompact", "conn-1", "go")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	// The child's first answer is held until the parent run has settled,
	// so its finished report stays pending instead of landing in the
	// running parent.
	st.child.OpenGate("child-done")
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE task_id = ? AND run_id = 1`, executionID) == "running|1"
	}, 5*time.Second, 10*time.Millisecond, "the first child turn finishes its work")

	// Continue the task: the replayed thread reports 1700 of the 2000
	// window, so the child's first checkpoint must compact before its
	// first model request.
	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "second request")),
		openaiAnswer("done"),
	)
	st.child.Load(mlSummary("first call summary"),
		modeldouble.Turn(modeldouble.Hold("answer"), modeldouble.Text("second report"), modeldouble.Done()))
	_, second := st.run(t, "agent-firstcompact", "conn-2", "continue")
	require.Equal(t, "done", second)
	// The parent run has settled before the child answers, so the
	// continued turn's report stays pending.
	st.child.OpenGate("answer")
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE task_id = ? AND run_id = 2`, executionID) == "running|1"
	}, 5*time.Second, 10*time.Millisecond, "the continued child turn finishes its work")

	require.Equal(t, 1, mlSummarizerCalls(st.child), "the replayed thread's first child model call must compact before it")
	require.Equal(t, 2, mlStreamCalls(st.child), "one streaming call per child turn")
	childCalls := st.child.Calls()
	require.GreaterOrEqual(t, len(childCalls), 3, "summary call plus one request per child turn")
	last := conversationText(childCalls[len(childCalls)-1])
	require.Contains(t, last, "first call summary", "the first request of the continued turn carries the summary")
	require.Contains(t, last, "second request")
	require.NotContains(t, last, "run one answer body", "the replayed answer was summarized away before the request")
	require.Equal(t, "completed", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE task_id = ? AND run_id = 1`, executionID),
		"the continuation drained the first turn's pending report")
	require.Equal(t, "second report", scalar(t, st.sqlDB,
		`SELECT COALESCE(final_report, '') FROM subagent_task_runs WHERE task_id = ? AND run_id = 2`, executionID))
	require.Equal(t, "compact", scalar(t, st.sqlDB,
		`SELECT th.kind FROM subagent_tasks t JOIN threads th ON th.id = t.thread_id WHERE t.task_id = ?`, executionID))
}

// An advertised subagent that the model never calls resolves nothing.
func TestUnusedSubagentIsNeverResolved(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{openaiAnswer("direct answer")}, nil)

	_, answer := st.run(t, "agent-unused", "conn-1", "just answer")
	require.Equal(t, "direct answer", answer)

	parentCalls := st.parent.Calls()
	require.Len(t, parentCalls, 1)
	require.Contains(t, callToolNames(parentCalls[0]), "task", "the entry is advertised all the same")
	require.Zero(t, child.runtimeSourceCalls(), "an unused entry must not resolve its runtime")
	require.Zero(t, st.child.CallCount(), "an unused entry must never call the child's model")
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_tasks`))
}

// Two task calls to one subagent in one parent run share the resolved
// setup and nothing else: each gets its own task and conversation.
func TestParallelCallsShareSetupButNotTasks(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiToolCalls(
				modelCall{"call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"look up a"}}`},
				modelCall{"call-2", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"look up b"}}`},
			),
			openaiAnswer("both done"),
			openaiAnswer("ack"),
			openaiAnswer("ack"),
		},
		[]modeldouble.Reply{
			modeldouble.Turn(modeldouble.Hold("report"), modeldouble.Text("done"), modeldouble.Done()),
			modeldouble.Turn(modeldouble.Hold("report"), modeldouble.Text("done"), modeldouble.Done()),
		})

	_, answer := st.run(t, "agent-twice", "conn-1", "two lookups")
	require.Equal(t, "both done", answer)
	st.child.OpenGate("report")

	require.Equal(t, int32(1), child.runtimeSourceCalls(), "both calls share one setup")
	rows := storedRows(t, st.sqlDB, "agent-twice")
	require.Equal(t, []string{"user", "assistant", "user", "user", "assistant"}, roles(rows))
	first := decodeUpdate(t, resultText(toolResultOf(rows[2])))
	second := decodeUpdate(t, resultText(toolResultOf(rows[3])))
	require.Equal(t, backend.TaskEventStarted, first.Event)
	require.Equal(t, backend.TaskEventStarted, second.Event)
	require.NotEqual(t, first.TaskID, second.TaskID)
	require.NotEqual(t, first.TaskID, "")
	require.Equal(t, []string{"completed"}, runStatesAfter(t, st, first.TaskID))
	require.Equal(t, []string{"completed"}, runStatesAfter(t, st, second.TaskID))

	// Each child's request is its own alone, each task keeps its own
	// conversation: its request and its answer.
	var assigned []string
	for _, call := range st.child.Calls() {
		items := conversation(call)
		require.Len(t, items, 1, "a child's conversation holds its own request alone")
		assigned = append(assigned, messageText(items[0]))
	}
	slices.Sort(assigned)
	require.Equal(t, []string{"look up a", "look up b"}, assigned)
	var kept []string
	for _, id := range []string{first.TaskID, second.TaskID} {
		task := taskRows(t, st.sqlDB, id)
		require.Equal(t, []string{"user", "assistant"}, roles(task), "task %s keeps its own conversation", id)
		require.Equal(t, "done", task[1].Content)
		kept = append(kept, prompts(task)...)
	}
	slices.Sort(kept)
	require.Equal(t, []string{"look up a", "look up b"}, kept, "each task holds one call's request")
}

// runStatesAfter reports a task's runs, waiting for the first report's
// hand-over when the child has just settled.
func runStatesAfter(t *testing.T, st *subagentStack, executionID string) []string {
	t.Helper()
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state FROM subagent_task_runs WHERE task_id = ?`, executionID) == "completed"
	}, 5*time.Second, 10*time.Millisecond)
	states := runStates(t, st.sqlDB, executionID)
	for i := range states {
		_, state, _ := strings.Cut(states[i], "|")
		states[i] = state
	}
	return states
}

// scalarQuiet is scalar without failing the test inside an Eventually.
func scalarQuiet(sqlDB *sql.DB, query string, args ...any) string {
	var out string
	if err := sqlDB.QueryRow(query, args...).Scan(&out); err != nil {
		return ""
	}
	return out
}

// TestTaskDefinitionFollowsRenameNextTurn: a rename between parent
// turns changes the team list line and the enum, and nothing else of
// the pinned definition.
func TestTaskDefinitionFollowsRenameNextTurn(t *testing.T) {
	child := newChildFixture()
	var renamed atomic.Bool
	refs := func(context.Context, string) ([]backend.SubagentRef, error) {
		name := "Researcher"
		if renamed.Load() {
			name = "Research Bot"
		}
		return []backend.SubagentRef{{ID: "researcher", Name: name, Description: "Compares providers"}}, nil
	}
	st := newSubagentStackWithSubagents(t, child, refs,
		[]modeldouble.Reply{openaiAnswer("first")}, nil)
	_, answer := st.run(t, "agent-rename", "conn-1", "first")
	require.Equal(t, "first", answer)

	renamed.Store(true)
	st.load([]modeldouble.Reply{openaiAnswer("second")})
	_, answer = st.run(t, "agent-rename", "conn-2", "second")
	require.Equal(t, "second", answer)

	calls := st.parent.Calls()
	require.Len(t, calls, 2)
	descFirst, enumFirst := taskToolSchema(t, calls[0])
	descSecond, enumSecond := taskToolSchema(t, calls[1])
	require.Equal(t, []string{"Researcher"}, enumFirst)
	require.Equal(t, []string{"Research Bot"}, enumSecond)
	require.Contains(t, descFirst, "- Researcher: Compares providers\n")
	require.NotContains(t, descFirst, "Research Bot")
	require.Contains(t, descSecond, "- Research Bot: Compares providers\n")
	require.NotContains(t, descSecond, "- Researcher:")
	// Only the list line and the enum differ: the prose around the list
	// is the same definition.
	head, tail, ok := strings.Cut(descFirst, "- Researcher: Compares providers\n")
	require.True(t, ok)
	head2, tail2, ok := strings.Cut(descSecond, "- Research Bot: Compares providers\n")
	require.True(t, ok)
	require.Equal(t, head, head2)
	require.Equal(t, tail, tail2)
}

// taskToolSchema reads the task tool's description and subagent enum
// from one recorded call's advertised tools.
func taskToolSchema(t *testing.T, call modeldouble.Call) (string, []string) {
	t.Helper()
	for _, tool := range call.Tools {
		if tool.Name != "task" {
			continue
		}
		sc, err := tool.ToJSONSchema()
		require.NoError(t, err)
		require.Len(t, sc.OneOf, 5, "one exact branch per (kind, action)")
		var runBranch *jsonschema.Schema
		for _, branch := range sc.OneOf {
			action, ok := branch.Properties.Get("action")
			require.True(t, ok, "every branch names its action")
			require.Len(t, action.Enum, 1)
			if action.Enum[0] == "run" {
				runBranch = branch
			}
		}
		require.NotNil(t, runBranch, "the run branch exists")
		payload, ok := runBranch.Properties.Get("payload")
		require.True(t, ok, "the run branch requires payload")
		subagent, ok := payload.Properties.Get("subagentname")
		require.True(t, ok, "the run payload declares subagentname")
		enum := make([]string, 0, len(subagent.Enum))
		for _, v := range subagent.Enum {
			name, ok := v.(string)
			require.True(t, ok, "subagentname enum entry %v is not a string", v)
			enum = append(enum, name)
		}
		return tool.Desc, enum
	}
	t.Fatalf("no task tool advertised in %v", callToolNames(call))
	return "", nil
}

// runStatesQuiet is runStates without failing inside an Eventually.
func runStatesQuiet(sqlDB *sql.DB, executionID string) []string {
	rows, err := sqlDB.Query(
		`SELECT run_id || '|' || state FROM subagent_task_runs WHERE task_id = ? ORDER BY run_id`, executionID)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil
		}
		out = append(out, s)
	}
	return out
}

// TestDeletedSubagentStopsChildWithoutReport: deleting the subagent
// while its child runs cascades the task rows away; the child's next
// save meets no row, so the turn settles without a report — nothing is
// queued for delivery, no host item is admitted, no error reaches the
// agent, and later prompts run normally.
func TestDeletedSubagentStopsChildWithoutReport(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
			openaiAnswer("after"),
		},
		[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())})
	c, sc := wsPair(t)
	submitStackEntry(t, st.mgr, "agent-deleted", "conn-1", sc, "go", &st.entry)
	require.Equal(t, "started it", parentAnswer(t, c))
	waitCalls(t, st.child, 1)

	_, err := st.sqlDB.Exec(`DELETE FROM subagents WHERE id = 'researcher'`)
	require.NoError(t, err)
	// A fresh subscriber observes the child's end and no delivery error.
	c2, sc2 := wsPair(t)
	subscribe(st.mgr, "agent-deleted", "conn-2", sc2)
	st.child.OpenGate("never")
	for {
		ev := readEvent(t, c2)
		require.NotEqual(t, wstypes.EventTypeError, ev.Type, "a deleted subagent's child settles without a delivery error")
		if ev.Type == wstypes.EventTypeSubagentTaskEnded {
			break
		}
	}
	time.Sleep(120 * time.Millisecond)
	require.Empty(t, hostRows(t, st.sqlDB, "agent-deleted"))
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-deleted' AND kind = 'host'`))
	_, answer := st.run(t, "agent-deleted", "conn-3", "again?")
	require.Equal(t, "after", answer)
}

// TestDisabledSubagentStopsChildAtNextSave: disabling the membership
// while the child runs stops its turn at the next save — recorded as
// stopped with the reason, no report, no host item — and the parent's
// next prompt runs normally.
func TestDisabledSubagentStopsChildAtNextSave(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
			openaiAnswer("after"),
		},
		[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-disabled", "conn-1", sc, "go", &st.entry)
	require.Equal(t, "started it", parentAnswer(t, c))
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)

	_, err := st.sqlDB.Exec(`UPDATE agent_subagent_memberships SET enabled = 0 WHERE agent_id = 'agent-disabled' AND subagent_id = 'researcher'`)
	require.NoError(t, err)
	st.child.OpenGate("never")
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state || '|' || COALESCE(reason, '') FROM subagent_task_runs WHERE task_id = ?`, executionID) == "stopped|subagent disabled"
	}, 5*time.Second, 10*time.Millisecond)
	time.Sleep(120 * time.Millisecond)
	require.Empty(t, hostRows(t, st.sqlDB, "agent-disabled"))
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-disabled' AND kind = 'host'`))
	require.Equal(t, 1, st.child.CallCount(), "the child stopped at its next save")
	_, answer := st.run(t, "agent-disabled", "conn-2", "again?")
	require.Equal(t, "after", answer)
}

// TestLiveJoinAfterDisableIsNotFound: a live child's subagent can be
// disabled after the parent turn snapshotted its team; a task call
// joining that live turn returns the same owner-safe not-found refusal
// as every other disabled task access.
func TestLiveJoinAfterDisableIsNotFound(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
		},
		[]modeldouble.Reply{parked()})
	hold := st.holdNextOutcome()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-livejoin-disabled", "conn-1", sc, "go", &st.entry)
	hold.await(t)
	waitCalls(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	_, err := st.sqlDB.Exec(
		`UPDATE agent_subagent_memberships SET enabled = 0
		 WHERE agent_id = 'agent-livejoin-disabled' AND subagent_id = 'researcher'`)
	require.NoError(t, err)
	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also pricing")),
		openaiAnswer("done"),
	)
	hold.open()
	require.Equal(t, "done", parentAnswer(t, c))

	require.Equal(t, `task: task_id "`+executionID+`" not found for this agent`,
		toolFailure(t, storedRows(t, st.sqlDB, "agent-livejoin-disabled")))
	require.Equal(t, int32(1), child.runtimeSourceCalls(), "the refused live join resolved no setup")
	require.Equal(t, 1, st.child.CallCount(), "the child stays parked and reads no new request")
}

// TestJoinedRequestUnreadStartsTheNextTurnAtCapOne: the cap counts the
// agent's live entries minus a task's own undelivered report, so with
// AVA_SUBAGENT_CONCURRENCY=1 the next turn for an unread joined request
// still starts and answers it.
func TestJoinedRequestUnreadStartsTheNextTurnAtCapOne(t *testing.T) {
	child := newChildFixture()
	st := wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		),
		stackLLM(t,
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("first report"), modeldouble.Done()),
			openaiAnswer("second report"),
		),
		func(opts *agent.UserAgentManagerOptions) { opts.SubagentConcurrency = 1 },
	)
	itemID, answer := st.run(t, "agent-unread1", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also pricing")),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-unread1", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("first noted"), openaiAnswer("second noted"))
	st.child.OpenGate("never")
	require.Eventually(t, func() bool {
		states := runStates(t, st.sqlDB, executionID)
		return len(states) == 2 && states[0] == "1|completed" && states[1] == "2|completed"
	}, 5*time.Second, 10*time.Millisecond, "the joined request's next turn must start at the cap")
	eventuallyCount(t, st.sqlDB, 3, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread1' AND is_host = 1`)
	require.Equal(t, 2, st.child.CallCount())
}

// TestJoinedRequestUnreadScrubsNextRunRequest: the next turn started
// for an unread joined request records the child scrubber's copy of the
// request in its run row, never the raw secret-bearing text.
func TestJoinedRequestUnreadScrubsNextRunRequest(t *testing.T) {
	const secret = "secret"
	child := newChildFixture()
	child.scrubber = backend.NewScrubber([]string{secret})
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("first report"), modeldouble.Done()),
			openaiAnswer("second report"),
		})
	itemID, answer := st.run(t, "agent-join-scrub", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also use "+secret)),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-join-scrub", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("first noted"), openaiAnswer("second noted"))
	st.child.OpenGate("never")
	require.Eventually(t, func() bool {
		states := runStates(t, st.sqlDB, executionID)
		return len(states) == 2 && states[0] == "1|completed" && states[1] == "2|completed"
	}, 5*time.Second, 10*time.Millisecond)
	runRequest := scalar(t, st.sqlDB,
		`SELECT request FROM subagent_task_runs WHERE task_id = ? AND run_id = 2`, executionID)
	require.NotContains(t, runRequest, "also use "+secret, "the next run stored the raw joined request")
	require.Equal(t, "also use [REDACTED:secret]", runRequest)
}

// TestChildLiveModelInputUsesScrubbedRequests: the child's first request
// and a joined request read before its next model call reach the model
// as the same scrubbed copies stored in its task thread.
func TestChildLiveModelInputUsesScrubbedRequests(t *testing.T) {
	const secret = "live-secret-4321"
	child := newChildFixture()
	child.scrubber = backend.NewScrubber([]string{secret})
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", runTaskArgs(t, "Researcher", "handle "+secret)),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Tool("call-c", "lookup", `{"query":"providers"}`), modeldouble.Done()),
			openaiAnswer("done"),
		})
	itemID, answer := st.run(t, "agent-live-scrub", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitCalls(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "also "+secret)),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-live-scrub", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("thanks"))
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-live-scrub' AND is_host = 1`)

	childCalls := st.child.Calls()
	require.Len(t, childCalls, 2)
	firstRequest := lastMessage(childCalls[0])
	require.NotNil(t, firstRequest)
	require.Equal(t, "handle [REDACTED:secret]", messageText(firstRequest),
		"the new task request reaches the model scrubbed")
	require.NotContains(t, conversationText(childCalls[1]), secret)
	lastJoined := lastMessage(childCalls[1])
	require.NotNil(t, lastJoined)
	require.Equal(t, schema.AgenticRoleTypeUser, lastJoined.Role)
	require.Equal(t, "also [REDACTED:secret]", messageText(lastJoined),
		"the live joined request reaches the model scrubbed")
}

// TestJoinOnStoppingChildStartsTheNextTurn: a task call naming an
// execution id whose live turn is stopping is not answered as joined —
// that turn settles without reading its inbox — and instead starts the
// next turn from the saved request once the stopping turn settles.
func TestJoinOnStoppingChildStartsTheNextTurn(t *testing.T) {
	child := newChildFixture()
	release := make(chan struct{})
	child.lookup.hold = release
	child.lookup.started = make(chan struct{}, 1)
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{
			openaiTool("lookup-1", "lookup", `{"query":"providers"}`),
			openaiAnswer("joined report"),
		})
	itemID, answer := st.run(t, "agent-join-stop", "conn-1", "go")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	select {
	case <-child.lookup.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the child's lookup never started")
	}

	// Stop lands while the child's tool call is in flight: the turn is
	// stopping but has not settled yet.
	require.True(t, st.mgr.StopSubagentTask("agent-join-stop", executionID))

	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "after the stop")),
		openaiAnswer("continued"),
		openaiAnswer("noted"),
	)
	// Release the child once the continue call accepted the request into
	// the durable inbox: the stopping turn never reads it, so the next
	// turn starts from it after the stop settles.
	released := make(chan struct{})
	go func() {
		defer close(released)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var n int
			err := st.sqlDB.QueryRow(
				`SELECT COUNT(*) FROM subagent_task_inbox WHERE task_id = ? AND request = 'after the stop'`, executionID).Scan(&n)
			if err == nil && n > 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		close(release)
	}()
	_, second := st.run(t, "agent-join-stop", "conn-2", "also")
	<-released
	require.Equal(t, "continued", second)

	// The stopping turn ended stopped; the request it would never read
	// started the next turn, whose report reaches the parent.
	eventuallyCount(t, st.sqlDB, 3,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-join-stop' AND is_host = 1`)
	require.Equal(t, []string{"1|stopped", "2|completed"}, runStates(t, st.sqlDB, executionID))
	require.Equal(t, "after the stop", scalar(t, st.sqlDB,
		`SELECT request FROM subagent_task_runs WHERE task_id = ? AND run_id = 2`, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-join-stop")
	require.Equal(t, backend.TaskEventStopped, hosts[0].Update.Event)
	require.Equal(t, backend.TaskEventStarted, hosts[1].Update.Event)
	require.Equal(t, backend.TaskEventFinished, hosts[2].Update.Event)
	require.Contains(t, hosts[2].Text, "joined report")
	require.Equal(t, "0", scalar(t, st.sqlDB,
		`SELECT COUNT(*) FROM subagent_task_inbox WHERE task_id = ?`, executionID))
	require.Equal(t, 1, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM thread_messages WHERE task_id = ? AND payload LIKE '%after the stop%'`, executionID))
}

// TestParentStopCancelsTaskWaitingOnStoppingChild: a task call that
// must wait for a stopping child (its held tool ignores cancellation)
// selects on the parent run's own context; Stop ends the parent run at
// once, without releasing the child or starting a second child turn.
func TestParentStopCancelsTaskWaitingOnStoppingChild(t *testing.T) {
	child := newChildFixture()
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseChild := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseChild)
	child.lookup.hold = release
	child.lookup.started = make(chan struct{}, 1)
	const agentID = "agent-join-cancel"
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{
			openaiTool("lookup-1", "lookup", `{"query":"providers"}`),
			openaiAnswer("child report"),
		})
	itemID, answer := st.run(t, agentID, "conn-1", "go")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	select {
	case <-child.lookup.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the child's lookup never started")
	}

	// Stop lands while the child's tool call is in flight: the turn is
	// stopping but cannot settle until the held tool returns.
	require.True(t, st.mgr.StopSubagentTask(agentID, executionID))

	st.parent.Load(
		openaiTool("call-2", "task", continueTaskArgs(t, executionID, "after the stop")),
		openaiAnswer("never reached"),
	)
	c, sc := wsPair(t)
	second := submitStackEntry(t, st.mgr, agentID, "conn-2", sc, "also", &st.entry)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT COUNT(*) FROM subagent_task_inbox WHERE task_id = ? AND request = 'after the stop'`,
			executionID) == "1"
	}, 5*time.Second, 5*time.Millisecond, "the task call saved its prompt before waiting on the stopping child")

	st.mgr.Interrupt(agentID)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB, `SELECT state FROM queue_items WHERE id = ?`, second) == "stopped"
	}, 2*time.Second, 10*time.Millisecond, "parent Stop must cancel the task call waiting on a stopping child")
	settled := readTerminal(t, c, second)
	require.Equal(t, apitypes.ItemStopped, settled.Outcome)

	// The held child is untouched and no second child turn started.
	require.Equal(t, "running|0", scalar(t, st.sqlDB,
		`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE task_id = ? AND run_id = 1`,
		executionID), "Stop of the parent run must not cancel the child")
	require.Zero(t, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE task_id = ? AND run_id = 2`, executionID),
		"a cancelled join wait must not start the next child turn")

	releaseChild()
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state FROM subagent_task_runs WHERE task_id = ? AND run_id = 1`, executionID) == "stopped"
	}, 5*time.Second, 10*time.Millisecond, "the held child turn settles stopped after release")
	time.Sleep(50 * time.Millisecond)
	require.Zero(t, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE task_id = ? AND run_id = 2`, executionID),
		"the stopped child's saved join row starts no turn on its own")
	require.Zero(t, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM queue_items WHERE agent_id = ? AND kind = 'host'`, agentID))
	require.Equal(t, "1", scalar(t, st.sqlDB,
		`SELECT COUNT(*) FROM subagent_task_inbox WHERE task_id = ?`, executionID),
		"the accepted prompt stays in the durable inbox for a later continue")
}

// TestHostItemWithoutResultsSettlesQuietly: a host item that carries no
// reports (a wait took them after admission) is retired quietly — no
// model call, no error frame, no transcript row — and the lane keeps
// serving later work.
func TestHostItemWithoutResultsSettlesQuietly(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{parked()}, nil)
	c, sc := wsPair(t)
	subscribe(st.mgr, "agent-emptyhost", "conn-1", sc)
	hostID := newItemID()
	require.NoError(t, st.mgr.Submit("agent-emptyhost", hostID, "subagent results: Researcher", nil, wstypes.QueueItemKindHost))

	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state FROM queue_items WHERE agent_id = 'agent-emptyhost' AND id = ?`, hostID) == "cancelled"
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 0, st.parent.CallCount(), "an empty host item never reaches the model")
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-emptyhost'`))
	for {
		ev, ok := readEventMaybe(t, c, 150*time.Millisecond)
		if !ok {
			break
		}
		require.NotEqual(t, wstypes.EventTypeError, ev.Type, "an empty host item settles without an error")
	}
	st.parent.Load(openaiAnswer("ok"))
	_, answer := st.run(t, "agent-emptyhost", "conn-2", "go")
	require.Equal(t, "ok", answer)
}

// TestPillEventCarriesScrubbedInitialPrompt: the pill's initial prompt is
// an observable copy like the stored request and the tool row, so the
// child's own scrubber redacts it before the started event leaves.
func TestPillEventCarriesScrubbedInitialPrompt(t *testing.T) {
	const secret = "pill-secret-1234"
	child := newChildFixture()
	child.scrubber = backend.NewScrubber([]string{secret})
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", runTaskArgs(t, "Researcher", "compare key="+secret)),
			openaiAnswer("started it"),
		},
		[]modeldouble.Reply{parked()})
	c, sc := wsPair(t)
	submitStackEntry(t, st.mgr, "agent-pillscrub", "conn-1", sc, "go", &st.entry)
	var started *wstypes.SubagentTaskStartedEvent
	for started == nil {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeSubagentTaskStarted {
			continue
		}
		payload := eventPayload[wstypes.SubagentTaskStartedEvent](t, ev)
		started = &payload
	}
	require.NotContains(t, started.InitialPrompt, secret, "the pill event leaked the child's secret")
	require.Contains(t, started.InitialPrompt, "compare key=")
	require.Equal(t, "started it", parentAnswer(t, c))
}

// stateOf is one queue item's stored state.
func stateOf(t *testing.T, sqlDB *sql.DB, itemID string) string {
	t.Helper()
	return scalar(t, sqlDB, `SELECT state FROM queue_items WHERE id = ?`, itemID)
}

// TestHostItemRunFailureStopsRetrying: a host item that was accepted
// and then failed downstream (here the parent prompt's provider no longer
// resolves) restores its reports and retries — but only up to the wake
// bound; after that the reports wait in the inbox for the next run's
// hook instead of looping forever.
func TestHostItemRunFailureStopsRetrying(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("started it"), modeldouble.Done()),
		},
		[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-hostfail", "conn-1", sc, "which provider?", &st.entry)
	waitCalls(t, st.parent, 2)
	waitCalls(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	// The host run resolves the parent prompt's provider; remove that
	// provider, so every host run fails after its item was accepted.
	_, err := st.sqlDB.Exec(`DELETE FROM providers WHERE id = ?`, st.entry.ProviderID)
	require.NoError(t, err)
	st.parent.OpenGate("never")
	require.Equal(t, apitypes.ItemCompleted, readTerminal(t, c, itemID).Outcome)
	st.child.OpenGate("never")

	const hosts = `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-hostfail' AND kind = 'host'`
	require.Eventually(t, func() bool { return rowCount(t, st.sqlDB, hosts) == 5 }, 5*time.Second, 10*time.Millisecond,
		"the wake retries the failed host run up to its bound")
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, 5, rowCount(t, st.sqlDB, hosts), "no retry past the wake bound")
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-hostfail' AND is_host = 1`))
	require.Equal(t, "running|1", scalar(t, st.sqlDB,
		`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE task_id = ?`, executionID),
		"the saved outcome waits for the next run's hook or the boot check")
}

// TestHostItemRunUsesParentPromptModel: host delivery must follow the
// parent prompt's stored selection instead of falling back to the global
// default; otherwise an agent with no default row, or whose default uses
// another protocol than its bound thread, can never receive reports.
func TestHostItemRunUsesParentPromptModel(t *testing.T) {
	cases := []struct {
		name         string
		breakDefault func(t *testing.T, st *subagentStack)
	}{
		{
			name: "no default model",
			breakDefault: func(t *testing.T, st *subagentStack) {
				_, err := st.sqlDB.Exec(`DELETE FROM default_model`)
				require.NoError(t, err)
			},
		},
		{
			name: "default model incompatible with bound thread",
			breakDefault: func(t *testing.T, st *subagentStack) {
				_, err := st.sqlDB.Exec(`INSERT INTO providers (id, name, base_url, protocol, models)
					VALUES ('anthropic-default', 'Anthropic', 'http://127.0.0.1:1', 'anthropic', '[]')`)
				require.NoError(t, err)
				_, err = st.sqlDB.Exec(`UPDATE default_model
					SET model = 'claude-default', provider_id = 'anthropic-default' WHERE id = 1`)
				require.NoError(t, err)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			child := newChildFixture()
			st := newSubagentStack(t, child,
				[]modeldouble.Reply{
					openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
					openaiAnswer("started it"),
				},
				[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())})
			itemID, answer := st.run(t, "agent-hostmodel", "conn-1", "go")
			require.Equal(t, "started it", answer)

			tc.breakDefault(t, st)
			st.parent.Load(openaiAnswer("report received"))
			st.child.OpenGate("never")
			require.Eventually(t, func() bool {
				return scalarQuiet(st.sqlDB,
					`SELECT state FROM queue_items WHERE agent_id = 'agent-hostmodel' AND kind = 'host'`) == "completed"
			}, 5*time.Second, 10*time.Millisecond)

			hosts := hostRows(t, st.sqlDB, "agent-hostmodel")
			require.Len(t, hosts, 1)
			require.Contains(t, hosts[0].Text, "Provider A wins")
			require.NotEqual(t, itemID, hosts[0].RunID)
		})
	}
}

// TestWaitResultOverflowDeliversReportsAsHostMessages: a wait result too
// large for the delivered-output ceiling puts its taken reports back;
// the model gets the overflow notice for the wait call, and the report
// arrives whole as a host message before its next model call. No
// websocket connection is subscribed: the host row is bounded at the
// 64 KiB ceiling, above the test feed's read limit.
func TestWaitResultOverflowDeliversReportsAsHostMessages(t *testing.T) {
	child := newChildFixture()
	report := strings.Repeat("REPORTLINE-\"0123456789\\\n", 3500)
	st := wireSubagentStackConfigured(t, child, everyAgent,
		windowedLLM(t, 200000,
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`)),
		stackLLM(t, modeldouble.Turn(modeldouble.Hold("report"), modeldouble.Text(report), modeldouble.Done())),
		func(opts *agent.UserAgentManagerOptions) { opts.SubagentWaitCap = 1500 * time.Millisecond })
	hold := st.holdNextOutcome()
	itemID := newItemID()
	require.NoError(t, st.mgr.Submit("agent-waitcap", itemID, "go", &st.entry, ""))
	hold.await(t)
	waitCalls(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	st.parent.Load(
		openaiTool("call-2", "task", waitTaskArgs(t, executionID)),
		openaiAnswer("done"))
	hold.open()
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM tool_invocations WHERE agent_id = 'agent-waitcap' AND call_id = 'call-2'`)

	// The report lands while the wait is watching: the wait takes it, its
	// oversized result becomes the overflow notice, and the report is
	// delivered as a host message before the parent's next call.
	st.child.OpenGate("report")
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB, `SELECT state FROM queue_items WHERE id = ?`, itemID) == "completed"
	}, 5*time.Second, 10*time.Millisecond, "the parent run settled")

	outcome := resultText(toolResultForCall(t, storedRows(t, st.sqlDB, "agent-waitcap"), "task", "call-2"))
	require.Contains(t, outcome, "result unavailable", "the oversized wait result became the overflow notice")
	require.Equal(t, "completed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE task_id = ?`, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-waitcap")
	require.Len(t, hosts, 1, "the report arrives as a host message instead of being dropped")
	require.LessOrEqual(t, len(hosts[0].Text), backend.MaxDeliveredBytes,
		"the escaped host update stays within the delivered-output ceiling")
	require.Contains(t, hosts[0].Text, "REPORTLINE-")
	parentCalls := st.parent.Calls()
	require.GreaterOrEqual(t, len(parentCalls), 3)
	require.Contains(t, conversationText(parentCalls[len(parentCalls)-1]), "REPORTLINE-",
		"the report reached the parent model before its next call")
}

// TestWaitInvalidIdKeepsTakenReport: a wait naming a ready report and an
// unknown id fails on the unknown id and puts the taken report back, so
// the report still reaches the parent as a host message.
func TestWaitInvalidIdKeepsTakenReport(t *testing.T) {
	child := newChildFixture()
	st := wireSubagentStackConfigured(t, child, everyAgent,
		stackLLM(t,
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`)),
		stackLLM(t, modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())),
		func(opts *agent.UserAgentManagerOptions) { opts.SubagentWaitCap = 1500 * time.Millisecond })
	hold := st.holdNextOutcome()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-waitbad", "conn-1", sc, "go", &st.entry)
	hold.await(t)
	waitCalls(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	// The child ends while the parent is parked before its second model
	// call.
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE task_id = ? AND finished_ms IS NOT NULL`, executionID)

	st.parent.Load(
		openaiTool("call-2", "task", waitTaskArgs(t, executionID, "no-such-task")),
		openaiAnswer("done"))
	hold.open()
	require.Equal(t, "done", parentAnswer(t, c))

	require.Equal(t, "completed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE task_id = ?`, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-waitbad")
	require.Len(t, hosts, 1, "the taken report arrives as a host message after the failed wait")
	require.Contains(t, hosts[0].Text, "Provider A wins")
	parentCalls := st.parent.Calls()
	require.Contains(t, conversationText(parentCalls[len(parentCalls)-1]), "Provider A wins")
}

// TestStopAnswersReportPendingTaskWithItsStatus: a task whose turn ended
// and whose report is waiting for delivery cannot be stopped; stop
// answers the ready report's status, not the still-running row's.
func TestStopAnswersReportPendingTaskWithItsStatus(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
		},
		[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())})
	hold := st.holdNextOutcome()
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-stoppending", "conn-1", sc, "go", &st.entry)
	hold.await(t)
	waitCalls(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	// The child ends while the parent is parked before its second model
	// call: its report waits in the inbox, not yet hand-over-able.
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE task_id = ? AND finished_ms IS NOT NULL`, executionID)
	require.Equal(t, "running", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE task_id = ?`, executionID))

	st.parent.Load(
		openaiTool("call-2", "task", stopTaskArgs(t, executionID)),
		openaiAnswer("done"))
	hold.open()
	require.Equal(t, "done", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-stoppending")
	entries := decodeEntries(t, resultText(toolResultForCall(t, rows, "task", "call-2")))
	require.Len(t, entries, 1)
	require.Equal(t, backend.TaskStatus{TaskID: executionID, Status: backend.TaskStatusCompleted},
		decodeStatus(t, string(entries[0])))
	// The report itself still arrives, as a host message.
	require.Equal(t, "completed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE task_id = ?`, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-stoppending")
	require.Len(t, hosts, 1)
	require.Contains(t, hosts[0].Text, "Provider A wins")
}

// TestStopHoldSurvivesSubagentReport: Stop with a queued prompt holds
// it; a subagent report arriving while held runs its own host item but
// leaves the hold set, so the queued prompt waits for the user's next
// action.
func TestStopHoldSurvivesSubagentReport(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			parked(),
			openaiAnswer("host noted"),
			openaiAnswer("B ran"),
			openaiAnswer("C ran"),
		},
		[]modeldouble.Reply{modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Text("Provider A wins"), modeldouble.Done())})
	c, sc := wsPair(t)
	first := submitStackEntry(t, st.mgr, "agent-hold", "conn-1", sc, "go", &st.entry)
	waitCalls(t, st.parent, 2)
	waitCalls(t, st.child, 1)
	executionID := taskID(t, st, first)

	// A second prompt queues behind the active run; Stop holds it.
	second := newItemID()
	require.NoError(t, st.mgr.Submit("agent-hold", second, "B waits", &st.entry, ""))
	st.mgr.Interrupt("agent-hold")
	require.Equal(t, apitypes.ItemStopped, readTerminal(t, c, first).Outcome)
	require.Equal(t, "accepted", stateOf(t, st.sqlDB, second))

	// The child finishes while the lane is held: its report still runs a
	// host item of its own, and the held prompt does not start.
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-hold' AND is_host = 1`)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB, `SELECT state FROM queue_items WHERE agent_id = 'agent-hold' AND kind = 'host'`) == "completed"
	}, 5*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, "accepted", stateOf(t, st.sqlDB, second), "the host item left the stop hold set")
	require.Equal(t, "completed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE task_id = ?`, executionID))

	// The user's next prompt clears the hold; the held prompt runs.
	third := newItemID()
	require.NoError(t, st.mgr.Submit("agent-hold", third, "C now", &st.entry, ""))
	eventuallyCount(t, st.sqlDB, 2,
		`SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-hold' AND kind = 'prompt' AND state = 'completed'`)
}

// TestRenamedSubagentKeepsTheTurnsAdvertisedName: the parent turn's
// advertisement snapshot names the subagent for that whole turn — the
// started task's running-pill event keeps the turn-start name even when
// the stored configuration was renamed before the first task call.
func TestRenamedSubagentKeepsTheTurnsAdvertisedName(t *testing.T) {
	child := newChildFixture()
	child.dbName = "Renamed Researcher"
	st := newSubagentStack(t, child,
		[]modeldouble.Reply{
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("started it"),
			openaiAnswer("noted"),
		},
		[]modeldouble.Reply{openaiAnswer("child report")})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-rename", "conn-1", sc, "go", &st.entry)
	var started *wstypes.SubagentTaskStartedEvent
	for started == nil {
		ev := readEvent(t, c)
		if ev.Type != wstypes.EventTypeSubagentTaskStarted {
			continue
		}
		payload := eventPayload[wstypes.SubagentTaskStartedEvent](t, ev)
		started = &payload
	}
	require.Equal(t, "started it", parentAnswer(t, c))
	require.NotEmpty(t, taskID(t, st, itemID))
	require.Equal(t, "Researcher", started.SubagentName, "the running task keeps the turn-start name")
	require.NotContains(t, started.SubagentName, "Renamed Researcher")
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-rename' AND is_host = 1`)

	rows := storedRows(t, st.sqlDB, "agent-rename")
	upd := decodeUpdate(t, outcomeText(t, rows, "task"))
	require.Equal(t, started.TaskID, upd.TaskID)
	require.NotContains(t, outcomeText(t, rows, "task"), "Renamed Researcher")
	hosts := hostRows(t, st.sqlDB, "agent-rename")
	require.Len(t, hosts, 1)
	require.Equal(t, backend.TaskEventFinished, hosts[0].Update.Event)
	require.NotContains(t, hosts[0].Text, "Renamed Researcher")
	require.Equal(t, int32(1), child.runtimeSourceCalls(), "one setup per parent run")
}

// TestNewTaskRefusedAfterMembershipDisabled: membership is read when a
// new task commits, not only on saves; a subagent disabled after the
// parent turn's advertisement snapshot starts no task row, commits no
// run and spends no child model call.
func TestNewTaskRefusedAfterMembershipDisabled(t *testing.T) {
	child := newChildFixture()
	var st *subagentStack
	refs := func(ctx context.Context, agentID string) ([]backend.SubagentRef, error) {
		// The turn's snapshot is taken here; disabling the membership
		// right after models a disable while the run is preparing.
		if _, err := st.sqlDB.Exec(
			`UPDATE agent_subagent_memberships SET enabled = 0 WHERE agent_id = ? AND subagent_id = 'researcher'`,
			agentID); err != nil {
			return nil, err
		}
		return []backend.SubagentRef{{ID: "researcher", Name: "Researcher", Description: "Compares providers"}}, nil
	}
	st = wireSubagentStackConfigured(t, child, refs,
		stackLLM(t,
			openaiTool("call-1", "task", `{"action":"run","kind":"subagent","payload":{"subagentname":"Researcher","prompt":"compare providers"}}`),
			openaiAnswer("continued")),
		stackLLM(t, parked()), nil)
	_, answer := st.run(t, "agent-disabled-new", "conn-1", "go")
	require.Equal(t, "continued", answer)
	require.Contains(t, toolFailure(t, storedRows(t, st.sqlDB, "agent-disabled-new")),
		"not enabled for this agent")
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_tasks`), "no task row is committed")
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_task_runs`), "no run is committed")
	require.Zero(t, st.child.CallCount(), "no child model call is spent")
}
