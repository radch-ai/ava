package agent_test

// The task entry end to end: the parent's model calls the task tool,
// which starts or continues a subagent as a background task and
// returns at once; the child runs its own ReAct loop over its own
// instruction, model, and tools in a private task, and its report
// reaches the parent later as a host message (or a wait result). The
// parent never sees the child's transcript.
//
// Two provider sessions answer what a test scripted, in request order:
// the parent's model is the registered provider the lane resolves, the
// child's is the endpoint its runtime names. Both speak OpenAI
// Responses; the request reader below decodes that shape.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// modelRequest is one provider request as the subagent tests read it,
// whichever protocol carried it: the instruction, the conversation after
// it in order, and the advertised tool names.
type modelRequest struct {
	System string
	Items  []modelItem
	Tools  []string
}

// modelItem is one conversation message: a user's input, an assistant's
// answer with the tool calls it declared, or the tool outcomes that
// answered those calls.
type modelItem struct {
	Role    string
	Text    string
	Calls   []modelCall
	Results []modelResult
}

// modelCall is one tool call the model declared.
type modelCall struct{ ID, Name, Args string }

// modelResult is one tool outcome the model received.
type modelResult struct{ CallID, Text string }

func (r modelRequest) hasTool(name string) bool {
	return slices.Contains(r.Tools, name)
}

// assistantItem returns the trailing assistant item, appending one when
// the conversation does not end on an assistant message: the calls one
// response declares ride a single item.
func (r *modelRequest) assistantItem() *modelItem {
	if n := len(r.Items); n > 0 && r.Items[n-1].Role == "assistant" {
		return &r.Items[n-1]
	}
	r.Items = append(r.Items, modelItem{Role: "assistant"})
	return &r.Items[len(r.Items)-1]
}

// modelRequests parses every model call a session served.
func modelRequests(t *testing.T, llm *mockLLM) []modelRequest {
	t.Helper()
	calls := llm.ModelCalls()
	out := make([]modelRequest, 0, len(calls))
	for _, call := range calls {
		out = append(out, parseResponsesRequest(t, call.Body))
	}
	return out
}

// parseResponsesRequest reads an OpenAI Responses request: the
// instruction is a system item, a call a function_call item, and an
// outcome a function_call_output item.
func parseResponsesRequest(t *testing.T, body string) modelRequest {
	t.Helper()
	var req struct {
		Input []struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			CallID    string          `json:"call_id"`
			Name      string          `json:"name"`
			Arguments string          `json:"arguments"`
			Output    []struct {
				Text string `json:"text"`
			} `json:"output"`
		} `json:"input"`
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	var out modelRequest
	for _, in := range req.Input {
		switch {
		case in.Role == "system":
			out.System += contentText(t, in.Content)
		case in.Type == "function_call":
			item := out.assistantItem()
			item.Calls = append(item.Calls, modelCall{ID: in.CallID, Name: in.Name, Args: in.Arguments})
		case in.Type == "function_call_output":
			texts := make([]string, 0, len(in.Output))
			for _, part := range in.Output {
				texts = append(texts, part.Text)
			}
			out.Items = append(out.Items, modelItem{Role: "user",
				Results: []modelResult{{CallID: in.CallID, Text: strings.Join(texts, "")}}})
		case in.Role == "assistant":
			out.assistantItem().Text += contentText(t, in.Content)
		default:
			out.Items = append(out.Items, modelItem{Role: in.Role, Text: contentText(t, in.Content)})
		}
	}
	for _, tool := range req.Tools {
		out.Tools = append(out.Tools, tool.Name)
	}
	return out
}

// openaiSession opens one scripted OpenAI-protocol provider session.
func openaiSession(t *testing.T, replies ...testprovider.Reply) *testprovidertest.Provider {
	return testprovidertest.Session(t, replies...)
}

// openaiToolCalls scripts one streamed reply declaring the given calls,
// in order.
func openaiToolCalls(calls ...modelCall) testprovider.Reply {
	events := []testprovider.Event{testprovider.CreatedEvent("resp-1")}
	for i, call := range calls {
		events = append(events, testprovider.CallItemEvents(i, "fc-"+call.ID, call.ID, call.Name, call.Args)...)
	}
	return testprovider.Stream(append(events,
		testprovider.CompletedEvent("resp-1", testprovider.Usage{Input: 12, Output: 3}))...)
}

// openaiTool is openaiToolCalls for one call.
func openaiTool(callID, name, args string) testprovider.Reply {
	return openaiToolCalls(modelCall{ID: callID, Name: name, Args: args})
}

// openaiAnswer scripts one streamed final answer.
func openaiAnswer(text string) testprovider.Reply {
	return testprovider.TextStream("resp-1", "final_answer", text)
}

// parked is a model call that never answers: it waits on a gate no test
// opens, so it ends only when its client goes away.
func parked() testprovider.Reply { return testprovider.Gate("never") }

// refusal scripts a provider that refuses every attempt with the body:
// the provider SDKs retry a 5xx, and one scripted reply would hand the
// retry the fixture's own 404 instead of the cause.
func refusal(body string) []testprovider.Reply {
	replies := make([]testprovider.Reply, 4)
	for i := range replies {
		replies[i] = testprovider.JSONReply(http.StatusInternalServerError, body)
	}
	return replies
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

// runtime is the runtime source for a child whose model answers at url
// on the protocol.
func (f *childFixture) runtime(url string, protocol apitypes.ProviderProtocol) agent.SubagentRuntimeSource {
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
				ProviderProtocol: protocol, BaseURL: url, APIKey: "sk-test",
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
	mgr    *agent.UserAgentManager
	sqlDB  *sql.DB
	runs   *backend.RunService
	parent *mockLLM
	child  *mockLLM
	entry  apitypes.ModelEntry
}

// newSubagentStack wires a lane for every agent, with the real backend
// as the task store.
func newSubagentStack(t *testing.T, child *childFixture,
	parentReplies, childReplies []testprovider.Reply) *subagentStack {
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
	subagents func(context.Context, string) ([]backend.SubagentRef, error),
	parentReplies, childReplies []testprovider.Reply) *subagentStack {
	t.Helper()
	return wireSubagentStack(t, child, subagents,
		openaiSession(t, parentReplies...), openaiSession(t, childReplies...))
}

// wireSubagentStack is the construction over two provider sessions a
// test created itself.
func wireSubagentStack(t *testing.T, child *childFixture,
	subagents func(context.Context, string) ([]backend.SubagentRef, error),
	parent, childSession *testprovidertest.Provider, base ...tool.InvokableTool) *subagentStack {
	t.Helper()
	return wireSubagentStackConfigured(t, child, subagents, parent, childSession, nil, base...)
}

// wireSubagentStackConfigured is wireSubagentStack with a hook to
// adjust the manager options and extra base tools.
func wireSubagentStackConfigured(t *testing.T, child *childFixture,
	subagents func(context.Context, string) ([]backend.SubagentRef, error),
	parent, childSession *testprovidertest.Provider,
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
	entry := registerProvider(t, b, parent, apitypes.ProviderProtocolOpenAI, "sk-test")
	// A host-started run resolves the default model, as the composer's
	// saved selection does in production; these tests submit prompts with
	// an explicit selection.
	if _, err := b.sqlDB.Exec(`INSERT INTO default_model (id, model, provider_id) VALUES (1, ?, ?)`,
		entry.ID, entry.ProviderID); err != nil {
		t.Fatalf("set default model: %v", err)
	}
	opts := &agent.UserAgentManagerOptions{
		Tools:           fixedTools(base...),
		Subagents:       subagents,
		SubagentRuntime: child.runtime(childSession.URL(), apitypes.ProviderProtocolOpenAI),
		Tasks:           b.runs,
		SubagentWake:    20 * time.Millisecond,
	}
	if configure != nil {
		configure(opts)
	}
	mgr := stackManager(t, b, opts)
	return &subagentStack{
		mgr: mgr, sqlDB: b.sqlDB, runs: b.runs, entry: entry,
		parent: stackSessionMock(t, parent), child: stackSessionMock(t, childSession),
	}
}

// load scripts what the parent's and the child's models answer next.
func (st *subagentStack) load(parent []testprovider.Reply, child ...testprovider.Reply) {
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

// envelopeResult is the decoded task/wait envelope JSON a parent tool
// row carries.
type envelopeResult struct {
	Subagent    string `json:"subagent"`
	ExecutionID string `json:"execution_id"`
	Status      string `json:"status"`
	Turn        string `json:"turn"`
	Response    string `json:"response"`
	Reason      string `json:"reason"`
}

// decodeEnvelope decodes one task call's running envelope from its
// outcome row.
func decodeEnvelope(t *testing.T, row threadRow) envelopeResult {
	t.Helper()
	result := toolResultOf(row)
	require.NotNil(t, result, "the parent's row must carry the task call's outcome")
	require.Nil(t, row.Message.Extra[backend.ExtraToolError], "a running envelope carries no error")
	var out envelopeResult
	require.NoError(t, json.Unmarshal([]byte(resultText(result)), &out))
	return out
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

// taskID reads the first task a run's calls started: the execution id
// the task row links to the parent item.
func taskID(t *testing.T, st *subagentStack, itemID string) string {
	t.Helper()
	var id string
	require.NoError(t, st.sqlDB.QueryRow(
		`SELECT execution_id FROM subagent_tasks WHERE parent_item_id = ? ORDER BY created_ms, execution_id LIMIT 1`,
		itemID).Scan(&id))
	return id
}

// hostRow is one host-written subagent result row as stored.
type hostRow struct {
	Text        string
	RunID       string
	ExecutionID string
	Subagent    string
	Status      string
}

// hostRows reads one agent's host-written result rows in order.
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
		if marker, ok := msg.Extra[backend.ExtraSubagentResult].(map[string]any); ok {
			row.ExecutionID, _ = marker["execution_id"].(string)
			row.Subagent, _ = marker["subagent"].(string)
			row.Status, _ = marker["status"].(string)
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

// callArgs renders tool arguments as JSON.
func callArgs(fields map[string]string) string {
	raw, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// runStates reads a task's runs in order.
func runStates(t *testing.T, sqlDB *sql.DB, executionID string) []string {
	t.Helper()
	rows, err := sqlDB.Query(
		`SELECT run_no || '|' || state FROM subagent_task_runs WHERE execution_id = ? ORDER BY run_no`, executionID)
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		},
		[]testprovider.Reply{parked()})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-sub", "conn-1", sc, "which provider?", &st.entry)
	require.Equal(t, "started it", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-sub")
	require.Equal(t, []string{"user", "assistant", "user", "assistant"}, roles(rows))
	env := decodeEnvelope(t, rows[2])
	require.Equal(t, "Researcher", env.Subagent)
	require.Equal(t, "running", env.Status)
	require.Equal(t, "new", env.Turn)
	require.NotEmpty(t, env.ExecutionID)
	require.Equal(t, env.ExecutionID, taskID(t, st, itemID))
	require.Equal(t, "running", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE execution_id = ?`, env.ExecutionID))

	// The child's first request: its own instruction and tools, the
	// assigned request alone — no caller state, no recursive subagents.
	waitForRequests(t, st.child, 1)
	childReqs := modelRequests(t, st.child)
	require.Len(t, childReqs, 1)
	first := childReqs[0]
	require.Contains(t, first.System, "cite everything")
	require.Contains(t, first.System, "patient")
	require.NotContains(t, first.System, "Compares providers")
	require.True(t, first.hasTool("lookup"))
	require.False(t, first.hasTool("task"))
	require.Equal(t, []modelItem{{Role: "user", Text: "compare providers"}}, first.Items)

	// Release the child once the parent is idle: its report wakes one
	// host-started run, whose model call sees the host message last.
	st.child.Load(openaiAnswer("Provider A wins"))
	st.parent.Load(openaiAnswer("thanks"))
	st.child.OpenGate("never")

	hostText := "[subagent result · Researcher · completed · execution " + env.ExecutionID + "]\nProvider A wins"
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-sub' AND kind = 'host' AND content = 'subagent results: Researcher'`)
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-sub' AND is_host = 1`)
	require.Eventually(t, func() bool { return st.parent.ModelCallCount() >= 3 }, 5*time.Second, 10*time.Millisecond)

	hosts := hostRows(t, st.sqlDB, "agent-sub")
	require.Len(t, hosts, 1)
	require.Equal(t, hostText, hosts[0].Text)
	require.Equal(t, env.ExecutionID, hosts[0].ExecutionID)
	require.Equal(t, "Researcher", hosts[0].Subagent)
	require.Equal(t, "completed", hosts[0].Status)
	require.Equal(t, "completed", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE execution_id = ?`, env.ExecutionID))

	parentReqs := modelRequests(t, st.parent)
	require.Len(t, parentReqs, 3)
	last := parentReqs[2].Items[len(parentReqs[2].Items)-1]
	require.Equal(t, modelItem{Role: "user", Text: hostText}, last)
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM lifecycle_journal WHERE payload LIKE '%found: A%'`),
		"the child's tool output must not enter the parent's journal")
}

// TestTaskCallJoinsLiveTurn: a call on a task whose child is still
// running joins that turn — the request is saved, read before the
// child's next model call, and answered by that turn's one report.
func TestTaskCallJoinsLiveTurn(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			testprovider.Gate("join"),
		},
		[]testprovider.Reply{
			parked(),
			openaiTool("call-c", "lookup", `{"query":"providers"}`),
			openaiAnswer("Provider A wins"),
		})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-join", "conn-1", sc, "which provider?", &st.entry)
	// The parent's second request (the one after the task outcome) is
	// gated: the execution id is read while it waits.
	waitForRequests(t, st.parent, 2)
	executionID := taskID(t, st, itemID)

	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "also pricing"})),
		openaiAnswer("joined it"),
	)
	st.parent.OpenGate("join")
	require.Equal(t, "joined it", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-join")
	require.Equal(t, []string{"user", "assistant", "user", "assistant", "user", "assistant"}, roles(rows))
	first, joined := decodeEnvelope(t, rows[2]), decodeEnvelope(t, rows[4])
	require.Equal(t, executionID, first.ExecutionID)
	require.Equal(t, "Researcher", joined.Subagent)
	require.Equal(t, executionID, joined.ExecutionID)
	require.Equal(t, "running", joined.Status)
	require.Equal(t, "joined", joined.Turn)

	// The joined request was saved in the task's thread with the parent
	// invocation that submitted it.
	joinedInvocation := scalar(t, st.sqlDB,
		`SELECT id FROM tool_invocations WHERE agent_id = 'agent-join' AND item_id = ? AND call_id = 'call-2'`, itemID)
	require.NotEmpty(t, joinedInvocation)
	require.Equal(t, joinedInvocation, scalar(t, st.sqlDB,
		`SELECT json_extract(payload, '$.extra.ava_parent_invocation')
		 FROM thread_messages WHERE task_id = ?
		   AND json_extract(payload, '$.content_blocks[0].user_input_text.text') = 'also pricing'`, executionID))

	// Release the child: the joined request is read before its next
	// model call, which ends with it, and the one report follows.
	st.parent.Load(openaiAnswer("thanks"))
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-join' AND is_host = 1`)
	require.Eventually(t, func() bool { return len(modelRequests(t, st.child)) >= 2 }, 5*time.Second, 10*time.Millisecond)

	childReqs := modelRequests(t, st.child)
	require.Len(t, childReqs, 2)
	second := childReqs[1].Items
	require.NotEmpty(t, second)
	require.Equal(t, modelItem{Role: "user", Text: "also pricing"}, second[len(second)-1])
	require.Equal(t, []string{"1|completed"}, runStates(t, st.sqlDB, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-join")
	require.Len(t, hosts, 1)
	require.Equal(t, "[subagent result · Researcher · completed · execution "+executionID+"]\nProvider A wins", hosts[0].Text)
}

// TestTaskCallJoinsLiveTurnWithoutSetupResolution: a call joining a live
// child only saves the request and enters the inbox; it must not resolve
// a fresh subagent runtime, so a setup error cannot refuse the join.
func TestTaskCallJoinsLiveTurnWithoutSetupResolution(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		},
		[]testprovider.Reply{parked()})
	itemID, answer := st.run(t, "agent-livejoin-setup", "conn-1", "go")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitForRequests(t, st.child, 1)
	require.Equal(t, int32(1), child.runtimeSourceCalls(), "the initial task resolved its setup once")

	child.failRuntime.Store(true)
	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "also pricing"})),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-livejoin-setup", "conn-2", "also")
	require.Equal(t, "joined it", answer)
	require.Equal(t, int32(1), child.runtimeSourceCalls(), "the live join resolved no setup")
	require.Equal(t, "also pricing", scalar(t, st.sqlDB,
		`SELECT json_extract(payload, '$.content_blocks[0].user_input_text.text')
		 FROM thread_messages WHERE task_id = ?
		   AND json_extract(payload, '$.extra.ava_parent_invocation') IS NOT NULL`, executionID))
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
		{"null", `null`, "task: arguments must be a JSON object:", true},
		{"array", `[]`, "task: arguments must be a JSON object:", true},
		{"neither", `{}`, `task: "subagent" or "execution_id" is required`, false},
		{"missing request", `{"subagent":"Researcher"}`, "task: request is required", false},
		{"unknown subagent", `{"subagent":"Reserch Bot","request":"x"}`, `task: unknown subagent "Reserch Bot"`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			child := newChildFixture()
			st := newSubagentStack(t, child,
				[]testprovider.Reply{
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

	t.Run("mismatched pair", func(t *testing.T) {
		refs := func(context.Context, string) ([]backend.SubagentRef, error) {
			return []backend.SubagentRef{
				{ID: "researcher", Name: "Researcher", Description: "Compares providers"},
				{ID: "librarian", Name: "Librarian", Description: "Finds sources"},
			}, nil
		}
		child := newChildFixture()
		st := newSubagentStackWithSubagents(t, child, refs,
			[]testprovider.Reply{
				openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
				openaiAnswer("ok"),
			},
			[]testprovider.Reply{parked()})
		itemID, answer := st.run(t, "agent-mismatch", "conn-1", "start")
		require.Equal(t, "ok", answer)
		executionID := taskID(t, st, itemID)

		want := `task: execution "` + executionID + `" belongs to "Researcher", not "Librarian"`
		st.load([]testprovider.Reply{
			openaiTool("call-2", "task", callArgs(map[string]string{
				"subagent": "Librarian", "execution_id": executionID, "request": "x",
			})),
			openaiAnswer("continued"),
		})
		_, answer = st.run(t, "agent-mismatch", "conn-2", "again")
		require.Equal(t, "continued", answer)
		require.Equal(t, want, toolFailure(t, storedRows(t, st.sqlDB, "agent-mismatch")))
		require.Equal(t, 1, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_tasks`))
	})
}

// TestTaskCallNotFoundBeforeSetup: another agent's task and a disabled
// subagent's task are the same not-found, answered before any setup is
// resolved; the parent run continues.
func TestTaskCallNotFoundBeforeSetup(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]testprovider.Reply{
			openaiTool("call-1", "task", callArgs(map[string]string{"execution_id": "exec-foreign", "request": "steal"})),
			openaiAnswer("continued"),
			openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": "exec-disabled", "request": "steal"})),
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
	require.Equal(t, `task: execution "exec-foreign" not found for this agent`, toolFailure(t, rows))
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
		`task: execution "exec-foreign" not found for this agent`,
		`task: execution "exec-disabled" not found for this agent`,
	}, failures)
	require.Equal(t, int32(0), child.runtimeSourceCalls(), "a disabled subagent's task resolves nothing")
	require.Equal(t, 2, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_tasks`))
}

// TestTaskCallAboveCapIsRefused: the per-agent cap refuses a call with
// the count and the two ways out; the first task stays running.
func TestTaskCallAboveCapIsRefused(t *testing.T) {
	child := newChildFixture()
	st := wireSubagentStackConfigured(t, child, everyAgent,
		openaiSession(t,
			openaiToolCalls(
				modelCall{"call-1", "task", `{"subagent":"Researcher","request":"look up a"}`},
				modelCall{"call-2", "task", `{"subagent":"Researcher","request":"look up b"}`},
			),
			openaiAnswer("one only"),
		),
		openaiSession(t, parked()),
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
		env := decodeEnvelope(t, row)
		require.Equal(t, "running", env.Status)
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			parked(),
		},
		[]testprovider.Reply{parked()})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-stop", "conn-1", sc, "which provider?", &st.entry)
	waitForRequests(t, st.parent, 2)
	executionID := taskID(t, st, itemID)

	st.mgr.Interrupt("agent-stop")
	settled := readTerminal(t, c, itemID)
	require.Equal(t, apitypes.ItemStopped, settled.Outcome)
	require.Equal(t, "running|0", scalar(t, st.sqlDB,
		`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE execution_id = ?`, executionID),
		"Stop must not cancel the child")

	// The child finishes later and its report wakes a run of its own.
	st.parent.Load(openaiAnswer("thanks"))
	st.child.Load(openaiAnswer("Provider A wins"))
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-stop' AND is_host = 1`)
	require.Eventually(t, func() bool {
		return scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID) == "completed"
	}, 5*time.Second, 10*time.Millisecond)
	hosts := hostRows(t, st.sqlDB, "agent-stop")
	require.Len(t, hosts, 1)
	require.Equal(t, "[subagent result · Researcher · completed · execution "+executionID+"]\nProvider A wins", hosts[0].Text)
}

// TestChildFailureIsAFailedReport: a child that fails ends its run as
// failed with the reason and reports it as a failed host message; the
// parent run goes on.
func TestChildFailureIsAFailedReport(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
			openaiAnswer("noted"),
		},
		refusal(`{"error":{"message":"the child provider exploded"}}`))
	itemID, answer := st.run(t, "agent-subfail", "conn-1", "which provider?")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)

	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-subfail' AND is_host = 1`)
	hosts := hostRows(t, st.sqlDB, "agent-subfail")
	require.Len(t, hosts, 1)
	require.Equal(t, "[subagent result · Researcher · failed · execution "+executionID+"]\n", hosts[0].Text[:len("[subagent result · Researcher · failed · execution "+executionID+"]\n")])
	require.Contains(t, hosts[0].Text, "the child provider exploded")
	require.Equal(t, "failed", hosts[0].Status)

	require.Equal(t, "failed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID))
	require.Contains(t, scalar(t, st.sqlDB, `SELECT COALESCE(reason, '') FROM subagent_task_runs WHERE execution_id = ?`, executionID),
		"the child provider exploded")
}

// TestJoinedRequestUnreadStartsTheNextTurn: a request that joined a
// turn the child ended before reading it starts the next turn by
// itself — the saved row is replayed, no duplicate row commits — and
// each turn produces its own report.
func TestJoinedRequestUnreadStartsTheNextTurn(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		},
		[]testprovider.Reply{parked()})
	itemID, answer := st.run(t, "agent-unread", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitForRequests(t, st.child, 1)

	// The join lands while the child is parked at its answer: its first
	// model call has already passed the inbox hook, so the request stays
	// unread until the turn ends. The joining parent run resolves a fresh
	// setup (new instructions) in its own turn toolset.
	child.instructions = "cite run two"
	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "also pricing"})),
		openaiAnswer("joined it"),
	)
	secondItem, answer := st.run(t, "agent-unread", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	// Release the child: its held answer ends turn 1 with the join
	// unread, and the joined request starts turn 2. Setup resolves when
	// that next turn actually starts, so later configuration is observed.
	child.instructions = "cite after join"
	st.parent.Load(openaiAnswer("first noted"), openaiAnswer("second noted"))
	st.child.Load(openaiAnswer("first report"), openaiAnswer("second report"))
	st.child.OpenGate("never")

	require.Eventually(t, func() bool { return len(runStates(t, st.sqlDB, executionID)) == 2 }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		states := runStates(t, st.sqlDB, executionID)
		return len(states) == 2 && states[0] == "1|completed" && states[1] == "2|completed"
	}, 5*time.Second, 10*time.Millisecond)
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread' AND is_host = 1`)

	// Run 2 records the joined request as its own, with no new user row:
	// the saved thread is replayed including the joined row. Its
	// parent invocation is the join call's, not empty.
	require.Equal(t, "also pricing", scalar(t, st.sqlDB,
		`SELECT request FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, executionID))
	joinInvocation := scalar(t, st.sqlDB,
		`SELECT id FROM tool_invocations WHERE agent_id = 'agent-unread' AND call_id = 'call-2'`)
	require.NotEmpty(t, joinInvocation)
	require.Equal(t, joinInvocation, scalar(t, st.sqlDB,
		`SELECT parent_invocation_id FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, executionID))
	require.Equal(t, secondItem, scalar(t, st.sqlDB,
		`SELECT parent_item_id FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, executionID),
		"the next turn links to the item of the call that submitted the joined request")
	task := taskRows(t, st.sqlDB, executionID)
	require.Equal(t, []string{"compare providers", "also pricing"}, prompts(task))
	childReqs := modelRequests(t, st.child)
	require.Len(t, childReqs, 2)
	require.Contains(t, childReqs[1].System, "cite after join", "the joined turn resolves current configuration when it starts")
	require.NotContains(t, childReqs[1].System, "cite everything", "the first turn's setup is not restored")
	require.Equal(t, []modelItem{
		{Role: "user", Text: "compare providers"},
		{Role: "assistant", Text: "first report"},
		{Role: "user", Text: "also pricing"},
	}, childReqs[1].Items, "turn 2 replays the saved thread with the unread request after the previous answer")

	hosts := hostRows(t, st.sqlDB, "agent-unread")
	require.Len(t, hosts, 2)
	require.Contains(t, hosts[0].Text, "first report")
	require.Contains(t, hosts[1].Text, "second report")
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

func (s *failNextTurnTasks) StartNextSubagentTaskTurn(ctx context.Context, executionID string,
	parent backend.SubagentTaskParent, subagentID, request string, savedInvocations []string) (*backend.SubagentTask, error) {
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
	return s.TaskStore.StartNextSubagentTaskTurn(ctx, executionID, parent, subagentID, request, savedInvocations)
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
	calls int
}

func (s *ambiguousDisableTasks) StartNextSubagentTaskTurn(ctx context.Context, executionID string,
	parent backend.SubagentTaskParent, subagentID, request string, savedInvocations []string) (*backend.SubagentTask, error) {
	if _, err := s.TaskStore.StartNextSubagentTaskTurn(ctx, executionID, parent, subagentID, request, savedInvocations); err != nil {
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
		openaiSession(t,
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		),
		openaiSession(t, parked()),
		func(opts *agent.UserAgentManagerOptions) {
			tasks = &failNextTurnTasks{TaskStore: opts.Tasks, busyFailures: 1}
			opts.Tasks = tasks
		},
	)
	itemID, answer := st.run(t, "agent-unread-retry", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitForRequests(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "also pricing"})),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-unread-retry", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("first noted"), openaiAnswer("second noted"))
	st.child.Load(openaiAnswer("first report"), openaiAnswer("second report"))
	st.child.OpenGate("never")

	require.Eventually(t, func() bool {
		states := runStatesQuiet(st.sqlDB, executionID)
		return len(states) == 2 && states[0] == "1|completed" && states[1] == "2|completed"
	}, 5*time.Second, 10*time.Millisecond)
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-retry' AND is_host = 1`)
	require.Equal(t, 2, tasks.callCount())
	require.Zero(t, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-retry' AND is_host = 0 AND payload LIKE '%subagent task notice%'`))
}

// TestUnreadJoinedFollowUpFailureNotifiesParent: a definitive startup
// failure tells the parent once, in a plain user row, how to continue
// the saved task by id.
func TestUnreadJoinedFollowUpFailureNotifiesParent(t *testing.T) {
	child := newChildFixture()
	var tasks *failNextTurnTasks
	st := wireSubagentStackConfigured(t, child, everyAgent,
		openaiSession(t,
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		),
		openaiSession(t, parked()),
		func(opts *agent.UserAgentManagerOptions) {
			tasks = &failNextTurnTasks{TaskStore: opts.Tasks, definiteErr: backend.ErrSubagentUnavailable}
			opts.Tasks = tasks
		},
	)
	itemID, answer := st.run(t, "agent-unread-notice", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitForRequests(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "also pricing"})),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-unread-notice", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("noted"), openaiAnswer("noted2"))
	st.child.Load(openaiAnswer("first report"))
	st.child.OpenGate("never")

	require.Eventually(t, func() bool {
		return slices.Equal(runStatesQuiet(st.sqlDB, executionID), []string{"1|completed"})
	}, 5*time.Second, 10*time.Millisecond)
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-notice' AND is_host = 0 AND payload LIKE '%subagent task notice%'`)
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-notice' AND is_host = 1`)
	require.Eventually(t, func() bool {
		reqs := modelRequests(t, st.parent)
		if len(reqs) == 0 {
			return false
		}
		text := modelText(reqs[len(reqs)-1])
		return strings.Contains(text, "subagent task notice") && strings.Contains(text, executionID)
	}, 5*time.Second, 10*time.Millisecond)

	require.Equal(t, 1, tasks.callCount())
	require.Equal(t, []string{"1|completed"}, runStates(t, st.sqlDB, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-unread-notice")
	require.Len(t, hosts, 1)
	reqs := modelRequests(t, st.parent)
	last := modelText(reqs[len(reqs)-1])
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
		openaiSession(t,
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		),
		openaiSession(t, parked()),
		func(opts *agent.UserAgentManagerOptions) {
			tasks = &ambiguousDisableTasks{TaskStore: opts.Tasks}
			opts.Tasks = tasks
		},
	)
	tasks.sqlDB = st.sqlDB
	itemID, answer := st.run(t, "agent-unread-retire", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitForRequests(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "also pricing"})),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-unread-retire", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("noted"), openaiAnswer("noted2"))
	st.child.Load(openaiAnswer("first report"))
	st.child.OpenGate("never")

	require.Eventually(t, func() bool {
		return slices.Equal(runStatesQuiet(st.sqlDB, executionID), []string{"1|completed", "2|stopped"})
	}, 15*time.Second, 10*time.Millisecond)
	require.Contains(t, scalarQuiet(st.sqlDB,
		`SELECT COALESCE(reason, '') FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, executionID), "launch failed:")
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-retire' AND is_host = 0 AND payload LIKE '%subagent task notice%'`)
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread-retire' AND is_host = 1`)
	require.Equal(t, 1, tasks.callCount())
	require.Equal(t, 1, len(modelRequests(t, st.child)), "the disabled committed run spends no child model call")
}

// TestTaskContinuationUsesSavedThreadAndCurrentConfig: a later parent
// turn continuing a task resolves the subagent's current configuration
// and runs the child over its own saved thread plus the new request.
func TestTaskContinuationUsesSavedThreadAndCurrentConfig(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("research done"),
		},
		[]testprovider.Reply{openaiAnswer("first report")})
	itemID, answer := st.run(t, "agent-cont", "conn-1", "which provider?")
	require.Equal(t, "research done", answer)
	executionID := taskID(t, st, itemID)
	// The first turn's report is delivered while the parent is idle; the
	// next prompt waits until the host run settled, so the continuation
	// starts a fresh turn.
	st.parent.Load(openaiAnswer("ack"))
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-cont' AND kind = 'host' AND state = 'completed'`)
	require.Equal(t, 1, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-cont' AND is_host = 1`))

	child.instructions = "cite the pricing policy"
	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "now pricing"})),
		openaiAnswer("research done"),
		openaiAnswer("ack2"),
	)
	st.child.Load(openaiAnswer("second report"))
	secondItem, answer := st.run(t, "agent-cont", "conn-2", "and pricing?")
	require.Equal(t, "research done", answer)

	childReqs := modelRequests(t, st.child)
	require.Len(t, childReqs, 2)
	require.Contains(t, childReqs[0].System, "cite everything")
	require.Contains(t, childReqs[1].System, "cite the pricing policy")
	require.NotContains(t, childReqs[1].System, "cite everything", "the first run's instruction must not be restored")
	require.Equal(t, []modelItem{
		{Role: "user", Text: "compare providers"},
		{Role: "assistant", Text: "first report"},
		{Role: "user", Text: "now pricing"},
	}, childReqs[1].Items, "the saved child context plus the new request exactly once")
	require.Equal(t, int32(2), child.runtimeSourceCalls(), "one setup per parent run")

	// The second turn's report is delivered by its own host-started run.
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-cont' AND is_host = 1`)
	require.Eventually(t, func() bool {
		states := runStatesQuiet(st.sqlDB, executionID)
		return len(states) == 2 && states[1] == "2|completed"
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"1|completed", "2|completed"}, runStates(t, st.sqlDB, executionID))
	require.Equal(t, secondItem, scalar(t, st.sqlDB,
		`SELECT parent_item_id FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, executionID))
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
		[]testprovider.Reply{openaiAnswer("plain answer")},
		nil)
	_, answer := st.run(t, "agent-disabled", "conn-1", "start")
	require.Equal(t, "plain answer", answer)

	advertise.Store(false)
	st.load([]testprovider.Reply{openaiAnswer("plain answer again")})
	_, answer = st.run(t, "agent-disabled", "conn-2", "follow up")
	require.Equal(t, "plain answer again", answer)

	parentReqs := modelRequests(t, st.parent)
	require.True(t, parentReqs[0].hasTool("task"), "the enabled team advertises the task entry")
	require.False(t, parentReqs[1].hasTool("task"), "a disabled team must not advertise the task entry")
	require.False(t, parentReqs[1].hasTool("read_subagent_execution"))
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("Research says use the token"),
			openaiAnswer("noted"),
		},
		[]testprovider.Reply{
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("the researcher failed"),
			openaiAnswer("noted"),
		},
		refusal(`{"error":{"message":"upstream rejected key `+secret+`"}}`))
	itemID, answer := st.run(t, "agent-suberrscrub", "conn-1", "which provider?")
	require.Equal(t, "the researcher failed", answer)
	executionID := taskID(t, st, itemID)

	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-suberrscrub' AND is_host = 1`)
	hosts := hostRows(t, st.sqlDB, "agent-suberrscrub")
	require.Len(t, hosts, 1)
	require.NotContains(t, hosts[0].Text, secret, "the host message leaked the child's secret")
	require.Contains(t, hosts[0].Text, "execution "+executionID)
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"first request"}`),
			openaiAnswer("started it"),
		},
		[]testprovider.Reply{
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
		openaiTool("call-2", "task", callArgs(map[string]string{
			"execution_id": executionID, "request": "joined during tool",
		})),
		openaiAnswer("joined it"),
	)
	joinedItemID, joinedAnswer := st.run(t, agentID, "conn-2", "join")
	require.Equal(t, "joined it", joinedAnswer)
	joinedInvocation := scalar(t, st.sqlDB,
		`SELECT id FROM tool_invocations WHERE agent_id = ? AND item_id = ? AND call_id = 'call-2'`,
		agentID, joinedItemID)
	require.NotEmpty(t, joinedInvocation)
	joinedRowID := scalar(t, st.sqlDB,
		`SELECT id FROM thread_messages WHERE task_id = ?
		 AND json_extract(payload, '$.extra.ava_parent_invocation') = ?`,
		executionID, joinedInvocation)
	require.NotEmpty(t, joinedRowID)

	st.parent.Load(openaiAnswer("noted"))
	release()
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE execution_id = ? AND state = 'completed'`,
		executionID)
	require.Equal(t, 1, mlSummarizerCalls(st.child), "the child checkpoint rotates after the tool outcome")

	var joinedCreated, toolCreated int64
	require.NoError(t, st.sqlDB.QueryRow(
		`SELECT created_at FROM thread_messages WHERE id = ?`, joinedRowID).Scan(&joinedCreated))
	require.NoError(t, st.sqlDB.QueryRow(
		`SELECT created_at FROM thread_messages WHERE task_id = ? AND function_tool_result_call_id = 'call-c'`,
		executionID).Scan(&toolCreated))
	require.Greater(t, joinedCreated, toolCreated,
		"the live join must move to its model-visible tail after the tool outcome")

	successor := scalar(t, st.sqlDB,
		`SELECT thread_id FROM subagent_tasks WHERE execution_id = ?`, executionID)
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
		[]testprovider.Reply{
			mlToolTurnArgs("task", "call-1", `{"subagent":"Researcher","request":"compare providers"}`, 0),
			mlFinal("Research says Provider A", 0),
			openaiAnswer("ack"),
		},
		[]testprovider.Reply{
			mlToolTurnArgs("lookup", "call-c", `{"query":"providers"}`, 1000), // 50%: no trigger
			mlToolTurnArgs("lookup", "call-d", `{"query":"more"}`, 1700),      // 85%: trigger
			mlSummary("rolling summary"),
			mlFinal("Provider A wins", 0),
		})
	itemID, answer := st.run(t, "agent-subrotate", "conn-1", "which provider?")

	require.Equal(t, "Research says Provider A", answer)
	executionID := taskID(t, st, itemID)
	// The child runs detached: its report is delivered by a host-started
	// run, whose completion means the child's turns all settled.
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-subrotate' AND is_host = 1`)
	require.Equal(t, 1, mlSummarizerCalls(st.child), "exactly one rotation")
	requireInstructionOnRequests(t, st.child, "lookup", "cite everything")
	require.Equal(t, 3, mlStreamCalls(st.child), "the child's rounds and answer")
	require.Equal(t, []string{"providers", "more"}, toolQueries(child))
	require.Equal(t, "completed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID))

	task := taskRows(t, st.sqlDB, executionID)
	source := rowThreadOf(t, st.sqlDB, task[0].ID)
	successor := scalar(t, st.sqlDB, `SELECT thread_id FROM subagent_tasks WHERE execution_id = ?`, executionID)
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
	require.Equal(t, itemID, scalar(t, st.sqlDB, `SELECT parent_item_id FROM subagent_tasks WHERE execution_id = ?`, executionID))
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
		openaiSession(t,
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it")),
		openaiSession(t, mlFinal("run one answer body", 1700)),
		func(opts *agent.UserAgentManagerOptions) { opts.SubagentWake = time.Hour })
	itemID, answer := st.run(t, "agent-firstcompact", "conn-1", "go")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE execution_id = ? AND run_no = 1`, executionID) == "running|1"
	}, 5*time.Second, 10*time.Millisecond, "the first child turn finishes its work")

	// Continue the task: the replayed thread reports 1700 of the 2000
	// window, so the child's first checkpoint must compact before its
	// first model request.
	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "second request"})),
		openaiAnswer("done"),
	)
	st.child.Load(mlSummary("first call summary"), openaiAnswer("second report"))
	_, second := st.run(t, "agent-firstcompact", "conn-2", "continue")
	require.Equal(t, "done", second)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, executionID) == "running|1"
	}, 5*time.Second, 10*time.Millisecond, "the continued child turn finishes its work")

	require.Equal(t, 1, mlSummarizerCalls(st.child), "the replayed thread's first child model call must compact before it")
	require.Equal(t, 2, mlStreamCalls(st.child), "one streaming call per child turn")
	reqs := modelRequests(t, st.child)
	require.GreaterOrEqual(t, len(reqs), 3, "summary call plus one request per child turn")
	last := modelText(reqs[len(reqs)-1])
	require.Contains(t, last, "first call summary", "the first request of the continued turn carries the summary")
	require.Contains(t, last, "second request")
	require.NotContains(t, last, "run one answer body", "the replayed answer was summarized away before the request")
	require.Equal(t, "completed", scalar(t, st.sqlDB,
		`SELECT state FROM subagent_task_runs WHERE execution_id = ? AND run_no = 1`, executionID),
		"the continuation drained the first turn's pending report")
	require.Equal(t, "second report", scalar(t, st.sqlDB,
		`SELECT COALESCE(final_report, '') FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, executionID))
	require.Equal(t, "compact", scalar(t, st.sqlDB,
		`SELECT th.kind FROM subagent_tasks t JOIN threads th ON th.id = t.thread_id WHERE t.execution_id = ?`, executionID))
}

// An advertised subagent that the model never calls resolves nothing.
func TestUnusedSubagentIsNeverResolved(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]testprovider.Reply{openaiAnswer("direct answer")}, nil)

	_, answer := st.run(t, "agent-unused", "conn-1", "just answer")
	require.Equal(t, "direct answer", answer)

	parentReqs := modelRequests(t, st.parent)
	require.Len(t, parentReqs, 1)
	require.True(t, parentReqs[0].hasTool("task"), "the entry is advertised all the same")
	require.Zero(t, child.runtimeSourceCalls(), "an unused entry must not resolve its runtime")
	require.Empty(t, modelRequests(t, st.child), "an unused entry must never call the child's model")
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_tasks`))
}

// Two task calls to one subagent in one parent run share the resolved
// setup and nothing else: each gets its own task and conversation.
func TestParallelCallsShareSetupButNotTasks(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]testprovider.Reply{
			openaiToolCalls(
				modelCall{"call-1", "task", `{"subagent":"Researcher","request":"look up a"}`},
				modelCall{"call-2", "task", `{"subagent":"Researcher","request":"look up b"}`},
			),
			openaiAnswer("both done"),
			openaiAnswer("ack"),
			openaiAnswer("ack"),
		},
		[]testprovider.Reply{
			openaiAnswer("done"),
			openaiAnswer("done"),
		})

	_, answer := st.run(t, "agent-twice", "conn-1", "two lookups")
	require.Equal(t, "both done", answer)

	require.Equal(t, int32(1), child.runtimeSourceCalls(), "both calls share one setup")
	rows := storedRows(t, st.sqlDB, "agent-twice")
	require.Equal(t, []string{"user", "assistant", "user", "user", "assistant"}, roles(rows))
	first, second := decodeEnvelope(t, rows[2]), decodeEnvelope(t, rows[3])
	require.NotEqual(t, first.ExecutionID, second.ExecutionID)
	require.NotEqual(t, first.ExecutionID, "")
	require.Equal(t, []string{"1|completed"}, runStatesAfter(t, st, first.ExecutionID))
	require.Equal(t, []string{"1|completed"}, runStatesAfter(t, st, second.ExecutionID))

	// Each child's request is its own alone, each task keeps its own
	// conversation: its request and its answer.
	var assigned []string
	for _, req := range modelRequests(t, st.child) {
		require.Len(t, req.Items, 1, "a child's conversation holds its own request alone")
		assigned = append(assigned, req.Items[0].Text)
	}
	slices.Sort(assigned)
	require.Equal(t, []string{"look up a", "look up b"}, assigned)
	var kept []string
	for _, id := range []string{first.ExecutionID, second.ExecutionID} {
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
			`SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID) == "completed"
	}, 5*time.Second, 10*time.Millisecond)
	return runStates(t, st.sqlDB, executionID)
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
		[]testprovider.Reply{openaiAnswer("first")}, nil)
	_, answer := st.run(t, "agent-rename", "conn-1", "first")
	require.Equal(t, "first", answer)

	renamed.Store(true)
	st.load([]testprovider.Reply{openaiAnswer("second")})
	_, answer = st.run(t, "agent-rename", "conn-2", "second")
	require.Equal(t, "second", answer)

	calls := st.parent.ModelCalls()
	require.Len(t, calls, 2)
	descFirst, enumFirst := taskToolSchema(t, calls[0].Body)
	descSecond, enumSecond := taskToolSchema(t, calls[1].Body)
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
// from one OpenAI Responses request body.
func taskToolSchema(t *testing.T, body string) (string, []string) {
	t.Helper()
	var req struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Parameters  struct {
				Properties struct {
					Subagent struct {
						Enum []string `json:"enum"`
					} `json:"subagent"`
				} `json:"properties"`
			} `json:"parameters"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	for _, tool := range req.Tools {
		if tool.Name == "task" {
			return tool.Description, tool.Parameters.Properties.Subagent.Enum
		}
	}
	t.Fatalf("no task tool advertised in %s", body)
	return "", nil
}

// runStatesQuiet is runStates without failing inside an Eventually.
func runStatesQuiet(sqlDB *sql.DB, executionID string) []string {
	rows, err := sqlDB.Query(
		`SELECT run_no || '|' || state FROM subagent_task_runs WHERE execution_id = ? ORDER BY run_no`, executionID)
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
			openaiAnswer("after"),
		},
		[]testprovider.Reply{parked()})
	c, sc := wsPair(t)
	submitStackEntry(t, st.mgr, "agent-deleted", "conn-1", sc, "go", &st.entry)
	require.Equal(t, "started it", parentAnswer(t, c))
	waitForRequests(t, st.child, 1)

	_, err := st.sqlDB.Exec(`DELETE FROM subagents WHERE id = 'researcher'`)
	require.NoError(t, err)
	// A fresh subscriber observes the child's end and no delivery error.
	c2, sc2 := wsPair(t)
	subscribe(st.mgr, "agent-deleted", "conn-2", sc2)
	st.child.Load(openaiAnswer("Provider A wins"))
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
			openaiAnswer("after"),
		},
		[]testprovider.Reply{parked()})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-disabled", "conn-1", sc, "go", &st.entry)
	require.Equal(t, "started it", parentAnswer(t, c))
	executionID := taskID(t, st, itemID)
	waitForRequests(t, st.child, 1)

	_, err := st.sqlDB.Exec(`UPDATE agent_subagent_memberships SET enabled = 0 WHERE agent_id = 'agent-disabled' AND subagent_id = 'researcher'`)
	require.NoError(t, err)
	st.child.Load(openaiAnswer("Provider A wins"))
	st.child.OpenGate("never")
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state || '|' || COALESCE(reason, '') FROM subagent_task_runs WHERE execution_id = ?`, executionID) == "stopped|subagent disabled"
	}, 5*time.Second, 10*time.Millisecond)
	time.Sleep(120 * time.Millisecond)
	require.Empty(t, hostRows(t, st.sqlDB, "agent-disabled"))
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-disabled' AND kind = 'host'`))
	require.Equal(t, 1, len(modelRequests(t, st.child)), "the child stopped at its next save")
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			testprovider.Gate("pause"),
		},
		[]testprovider.Reply{parked()})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-livejoin-disabled", "conn-1", sc, "go", &st.entry)
	waitForRequests(t, st.parent, 2)
	waitForRequests(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	_, err := st.sqlDB.Exec(
		`UPDATE agent_subagent_memberships SET enabled = 0
		 WHERE agent_id = 'agent-livejoin-disabled' AND subagent_id = 'researcher'`)
	require.NoError(t, err)
	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "also pricing"})),
		openaiAnswer("done"),
	)
	st.parent.OpenGate("pause")
	require.Equal(t, "done", parentAnswer(t, c))

	require.Equal(t, `task: execution "`+executionID+`" not found for this agent`,
		toolFailure(t, storedRows(t, st.sqlDB, "agent-livejoin-disabled")))
	require.Equal(t, int32(1), child.runtimeSourceCalls(), "the refused live join resolved no setup")
	require.Len(t, modelRequests(t, st.child), 1, "the child stays parked and reads no new request")
}

// TestJoinedRequestUnreadStartsTheNextTurnAtCapOne: the cap counts the
// agent's live entries minus a task's own undelivered report, so with
// AVA_SUBAGENT_CONCURRENCY=1 the next turn for an unread joined request
// still starts and answers it.
func TestJoinedRequestUnreadStartsTheNextTurnAtCapOne(t *testing.T) {
	child := newChildFixture()
	st := wireSubagentStackConfigured(t, child, everyAgent,
		openaiSession(t,
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		),
		openaiSession(t, parked()),
		func(opts *agent.UserAgentManagerOptions) { opts.SubagentConcurrency = 1 },
	)
	itemID, answer := st.run(t, "agent-unread1", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitForRequests(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "also pricing"})),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-unread1", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("first noted"), openaiAnswer("second noted"))
	st.child.Load(openaiAnswer("first report"), openaiAnswer("second report"))
	st.child.OpenGate("never")
	require.Eventually(t, func() bool {
		states := runStates(t, st.sqlDB, executionID)
		return len(states) == 2 && states[0] == "1|completed" && states[1] == "2|completed"
	}, 5*time.Second, 10*time.Millisecond, "the joined request's next turn must start at the cap")
	eventuallyCount(t, st.sqlDB, 2, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-unread1' AND is_host = 1`)
	require.Equal(t, 2, len(modelRequests(t, st.child)))
}

// TestJoinedRequestUnreadScrubsNextRunRequest: the next turn started
// for an unread joined request records the child scrubber's copy of the
// request in its run row, never the raw secret-bearing text.
func TestJoinedRequestUnreadScrubsNextRunRequest(t *testing.T) {
	const secret = "secret"
	child := newChildFixture()
	child.scrubber = backend.NewScrubber([]string{secret})
	st := newSubagentStack(t, child,
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		},
		[]testprovider.Reply{parked()})
	itemID, answer := st.run(t, "agent-join-scrub", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitForRequests(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "also use " + secret})),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-join-scrub", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("first noted"), openaiAnswer("second noted"))
	st.child.Load(openaiAnswer("first report"), openaiAnswer("second report"))
	st.child.OpenGate("never")
	require.Eventually(t, func() bool {
		states := runStates(t, st.sqlDB, executionID)
		return len(states) == 2 && states[0] == "1|completed" && states[1] == "2|completed"
	}, 5*time.Second, 10*time.Millisecond)
	runRequest := scalar(t, st.sqlDB,
		`SELECT request FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, executionID)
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", callArgs(map[string]string{"subagent": "Researcher", "request": "handle " + secret})),
			openaiAnswer("started it"),
		},
		[]testprovider.Reply{
			parked(),
			openaiTool("call-c", "lookup", `{"query":"providers"}`),
			openaiAnswer("done"),
		})
	itemID, answer := st.run(t, "agent-live-scrub", "conn-1", "start")
	require.Equal(t, "started it", answer)
	executionID := taskID(t, st, itemID)
	waitForRequests(t, st.child, 1)

	st.parent.Load(
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "also " + secret})),
		openaiAnswer("joined it"),
	)
	_, answer = st.run(t, "agent-live-scrub", "conn-2", "also")
	require.Equal(t, "joined it", answer)

	st.parent.Load(openaiAnswer("thanks"))
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-live-scrub' AND is_host = 1`)

	reqs := modelRequests(t, st.child)
	require.Len(t, reqs, 2)
	require.Equal(t, "handle [REDACTED:secret]", reqs[0].Items[len(reqs[0].Items)-1].Text,
		"the new task request reaches the model scrubbed")
	lastJoined := ""
	for _, item := range reqs[1].Items {
		require.NotContains(t, item.Text, secret)
		if item.Role == "user" {
			lastJoined = item.Text
		}
	}
	require.Equal(t, "also [REDACTED:secret]", lastJoined,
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		},
		[]testprovider.Reply{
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
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "after the stop"})),
		openaiAnswer("continued"),
		openaiAnswer("noted"),
	)
	// Release the child once its stopping turn's saved request row
	// exists, so the next turn starts from the replayed thread.
	released := make(chan struct{})
	go func() {
		defer close(released)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var n int
			err := st.sqlDB.QueryRow(
				`SELECT COUNT(*) FROM thread_messages WHERE task_id = ? AND payload LIKE '%after the stop%'`, executionID).Scan(&n)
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
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-join-stop' AND is_host = 1`)
	require.Equal(t, []string{"1|stopped", "2|completed"}, runStates(t, st.sqlDB, executionID))
	require.Equal(t, "after the stop", scalar(t, st.sqlDB,
		`SELECT request FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-join-stop")
	require.Contains(t, hosts[0].Text, "joined report")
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
		},
		[]testprovider.Reply{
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
		openaiTool("call-2", "task", callArgs(map[string]string{"execution_id": executionID, "request": "after the stop"})),
		openaiAnswer("never reached"),
	)
	c, sc := wsPair(t)
	second := submitStackEntry(t, st.mgr, agentID, "conn-2", sc, "also", &st.entry)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT COUNT(*) FROM thread_messages WHERE task_id = ? AND payload LIKE '%after the stop%'`,
			executionID) == "1"
	}, 5*time.Second, 5*time.Millisecond, "the task call saved its join row before waiting on the stopping child")

	st.mgr.Interrupt(agentID)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB, `SELECT state FROM queue_items WHERE id = ?`, second) == "stopped"
	}, 2*time.Second, 10*time.Millisecond, "parent Stop must cancel the task call waiting on a stopping child")
	settled := readTerminal(t, c, second)
	require.Equal(t, apitypes.ItemStopped, settled.Outcome)

	// The held child is untouched and no second child turn started.
	require.Equal(t, "running|0", scalar(t, st.sqlDB,
		`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE execution_id = ? AND run_no = 1`,
		executionID), "Stop of the parent run must not cancel the child")
	require.Zero(t, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, executionID),
		"a cancelled join wait must not start the next child turn")

	releaseChild()
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state FROM subagent_task_runs WHERE execution_id = ? AND run_no = 1`, executionID) == "stopped"
	}, 5*time.Second, 10*time.Millisecond, "the held child turn settles stopped after release")
	time.Sleep(50 * time.Millisecond)
	require.Zero(t, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE execution_id = ? AND run_no = 2`, executionID),
		"the stopped child's saved join row starts no turn on its own")
	require.Zero(t, rowCount(t, st.sqlDB,
		`SELECT COUNT(*) FROM queue_items WHERE agent_id = ? AND kind = 'host'`, agentID))
}

// TestHostItemWithoutResultsSettlesQuietly: a host item that carries no
// reports (a wait took them after admission) is retired quietly — no
// model call, no error frame, no transcript row — and the lane keeps
// serving later work.
func TestHostItemWithoutResultsSettlesQuietly(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]testprovider.Reply{parked()}, nil)
	c, sc := wsPair(t)
	subscribe(st.mgr, "agent-emptyhost", "conn-1", sc)
	hostID := newItemID()
	require.NoError(t, st.mgr.Submit("agent-emptyhost", hostID, "subagent results: Researcher", nil, wstypes.QueueItemKindHost))

	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB,
			`SELECT state FROM queue_items WHERE agent_id = 'agent-emptyhost' AND id = ?`, hostID) == "cancelled"
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 0, st.parent.ModelCallCount(), "an empty host item never reaches the model")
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare key=`+secret+`"}`),
			openaiAnswer("started it"),
		},
		[]testprovider.Reply{parked()})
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

// modelText joins one model request's input texts, tool outcomes
// included.
func modelText(req modelRequest) string {
	var out strings.Builder
	for _, item := range req.Items {
		out.WriteString(item.Text)
		for _, result := range item.Results {
			out.WriteString(result.Text)
		}
	}
	return out.String()
}

// waitOutcomeText is the stored wait call's outcome text for the agent.
func waitOutcomeText(t *testing.T, sqlDB *sql.DB, agentID string) string {
	t.Helper()
	for _, row := range storedRows(t, sqlDB, agentID) {
		if result := toolResultOf(row); result != nil && result.Name == "wait" {
			return resultText(result)
		}
	}
	return ""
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			parked(),
		},
		[]testprovider.Reply{parked()})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-hostfail", "conn-1", sc, "which provider?", &st.entry)
	waitForRequests(t, st.parent, 2)
	waitForRequests(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	// The host run resolves the parent prompt's provider; remove that
	// provider, so every host run fails after its item was accepted.
	_, err := st.sqlDB.Exec(`DELETE FROM providers WHERE id = ?`, st.entry.ProviderID)
	require.NoError(t, err)
	st.parent.Load(openaiAnswer("started it"))
	st.parent.OpenGate("never")
	require.Equal(t, apitypes.ItemCompleted, readTerminal(t, c, itemID).Outcome)
	st.child.Load(openaiAnswer("Provider A wins"))
	st.child.OpenGate("never")

	const hosts = `SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-hostfail' AND kind = 'host'`
	require.Eventually(t, func() bool { return rowCount(t, st.sqlDB, hosts) == 5 }, 5*time.Second, 10*time.Millisecond,
		"the wake retries the failed host run up to its bound")
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, 5, rowCount(t, st.sqlDB, hosts), "no retry past the wake bound")
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-hostfail' AND is_host = 1`))
	require.Equal(t, "running|1", scalar(t, st.sqlDB,
		`SELECT state || '|' || (finished_ms IS NOT NULL) FROM subagent_task_runs WHERE execution_id = ?`, executionID),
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
				[]testprovider.Reply{
					openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
					openaiAnswer("started it"),
				},
				[]testprovider.Reply{parked()})
			itemID, answer := st.run(t, "agent-hostmodel", "conn-1", "go")
			require.Equal(t, "started it", answer)

			tc.breakDefault(t, st)
			st.parent.Load(openaiAnswer("report received"))
			st.child.Load(openaiAnswer("Provider A wins"))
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
	report := strings.Repeat("REPORTLINE-0123456789\n", 3500)
	st := wireSubagentStackConfigured(t, child, everyAgent,
		openaiSession(t,
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			testprovider.Gate("batch"),
			openaiAnswer("done")),
		openaiSession(t, openaiAnswer(report)),
		func(opts *agent.UserAgentManagerOptions) { opts.SubagentWaitCap = 1500 * time.Millisecond })
	itemID := newItemID()
	require.NoError(t, st.mgr.Submit("agent-waitcap", itemID, "go", &st.entry, ""))
	waitForRequests(t, st.parent, 2)
	waitForRequests(t, st.child, 1)
	executionID := taskID(t, st, itemID)
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE execution_id = ? AND finished_ms IS NOT NULL`, executionID)

	// The pending report is large enough to cross a small window's
	// compaction threshold: when the model's context window is small the
	// checkpoint spends a call on the summarizer (which the stripped
	// scripted answer cannot serve, so compaction degrades and the run
	// continues), and when the window is large no compaction runs. Both
	// paths end on the scripted answer, two replies covering either.
	st.parent.Load(
		openaiTool("call-2", "wait", waitArgs(executionID)),
		openaiAnswer("done"),
		openaiAnswer("done"))
	st.parent.OpenGate("batch")
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB, `SELECT state FROM queue_items WHERE id = ?`, itemID) == "completed"
	}, 5*time.Second, 10*time.Millisecond, "the parent run settled")

	outcome := waitOutcomeText(t, st.sqlDB, "agent-waitcap")
	require.Contains(t, outcome, "result unavailable", "the oversized wait result became the overflow notice")
	require.Equal(t, "completed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-waitcap")
	require.Len(t, hosts, 1, "the report arrives as a host message instead of being dropped")
	require.Contains(t, hosts[0].Text, "REPORTLINE-0123456789")
	reqs := modelRequests(t, st.parent)
	require.GreaterOrEqual(t, len(reqs), 3)
	require.Contains(t, modelText(reqs[len(reqs)-1]), "REPORTLINE-0123456789",
		"the report reached the parent model before its next call")
}

// TestWaitInvalidIdKeepsTakenReport: a wait naming a ready report and an
// unknown id fails on the unknown id and puts the taken report back, so
// the report still reaches the parent as a host message.
func TestWaitInvalidIdKeepsTakenReport(t *testing.T) {
	child := newChildFixture()
	st := wireSubagentStackConfigured(t, child, everyAgent,
		openaiSession(t,
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			testprovider.Gate("batch"),
			openaiAnswer("done")),
		openaiSession(t, parked()),
		func(opts *agent.UserAgentManagerOptions) { opts.SubagentWaitCap = 1500 * time.Millisecond })
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-waitbad", "conn-1", sc, "go", &st.entry)
	waitForRequests(t, st.parent, 2)
	waitForRequests(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	// The child ends while the parent is inside its second model call.
	st.child.Load(openaiAnswer("Provider A wins"))
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE execution_id = ? AND finished_ms IS NOT NULL`, executionID)

	st.parent.Load(
		openaiTool("call-2", "wait", `{"execution_ids":["`+executionID+`","no-such-task"]}`),
		openaiAnswer("done"))
	st.parent.OpenGate("batch")
	require.Equal(t, "done", parentAnswer(t, c))

	require.Equal(t, "completed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID))
	hosts := hostRows(t, st.sqlDB, "agent-waitbad")
	require.Len(t, hosts, 1, "the taken report arrives as a host message after the failed wait")
	require.Contains(t, hosts[0].Text, "Provider A wins")
	reqs := modelRequests(t, st.parent)
	require.Contains(t, modelText(reqs[len(reqs)-1]), "Provider A wins")
}

// TestStopAnswersReportPendingTaskWithItsStatus: a task whose turn ended
// and whose report is waiting for delivery cannot be stopped; stop
// answers the ready report's status, not the still-running row's.
func TestStopAnswersReportPendingTaskWithItsStatus(t *testing.T) {
	child := newChildFixture()
	st := newSubagentStack(t, child,
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			testprovider.Gate("stopcall"),
			openaiAnswer("done"),
		},
		[]testprovider.Reply{parked()})
	c, sc := wsPair(t)
	itemID := submitStackEntry(t, st.mgr, "agent-stoppending", "conn-1", sc, "go", &st.entry)
	waitForRequests(t, st.parent, 2)
	waitForRequests(t, st.child, 1)
	executionID := taskID(t, st, itemID)

	// The child ends while the parent's model call is parked: its report
	// waits in the inbox, not yet hand-over-able.
	st.child.Load(openaiAnswer("Provider A wins"))
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM subagent_task_runs WHERE execution_id = ? AND finished_ms IS NOT NULL`, executionID)
	require.Equal(t, "running", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID))

	st.parent.Load(
		openaiTool("call-2", "stop", stopArgs(executionID)),
		openaiAnswer("done"))
	st.parent.OpenGate("stopcall")
	require.Equal(t, "done", parentAnswer(t, c))

	rows := storedRows(t, st.sqlDB, "agent-stoppending")
	require.Equal(t, `[{"subagent":"Researcher","execution_id":"`+executionID+`","status":"completed"}]`,
		outcomeText(t, rows, "stop"))
	// The report itself still arrives, as a host message.
	require.Equal(t, "completed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID))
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
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			parked(),
			openaiAnswer("host noted"),
			openaiAnswer("B ran"),
			openaiAnswer("C ran"),
		},
		[]testprovider.Reply{parked()})
	c, sc := wsPair(t)
	first := submitStackEntry(t, st.mgr, "agent-hold", "conn-1", sc, "go", &st.entry)
	waitForRequests(t, st.parent, 2)
	waitForRequests(t, st.child, 1)
	executionID := taskID(t, st, first)

	// A second prompt queues behind the active run; Stop holds it.
	second := newItemID()
	require.NoError(t, st.mgr.Submit("agent-hold", second, "B waits", &st.entry, ""))
	st.mgr.Interrupt("agent-hold")
	require.Equal(t, apitypes.ItemStopped, readTerminal(t, c, first).Outcome)
	require.Equal(t, "accepted", stateOf(t, st.sqlDB, second))

	// The child finishes while the lane is held: its report still runs a
	// host item of its own, and the held prompt does not start.
	st.child.Load(openaiAnswer("Provider A wins"))
	st.child.OpenGate("never")
	eventuallyCount(t, st.sqlDB, 1, `SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-hold' AND is_host = 1`)
	require.Eventually(t, func() bool {
		return scalarQuiet(st.sqlDB, `SELECT state FROM queue_items WHERE agent_id = 'agent-hold' AND kind = 'host'`) == "completed"
	}, 5*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, "accepted", stateOf(t, st.sqlDB, second), "the host item left the stop hold set")
	require.Equal(t, "completed", scalar(t, st.sqlDB, `SELECT state FROM subagent_task_runs WHERE execution_id = ?`, executionID))

	// The user's next prompt clears the hold; the held prompt runs.
	third := newItemID()
	require.NoError(t, st.mgr.Submit("agent-hold", third, "C now", &st.entry, ""))
	eventuallyCount(t, st.sqlDB, 2,
		`SELECT COUNT(*) FROM queue_items WHERE agent_id = 'agent-hold' AND kind = 'prompt' AND state = 'completed'`)
}

// TestRenamedSubagentKeepsTheTurnsAdvertisedName: the parent turn's
// advertisement snapshot names the subagent for that whole turn — its
// running envelope and host report keep the turn-start name even when
// the stored configuration was renamed before the first task call.
func TestRenamedSubagentKeepsTheTurnsAdvertisedName(t *testing.T) {
	child := newChildFixture()
	child.dbName = "Renamed Researcher"
	st := newSubagentStack(t, child,
		[]testprovider.Reply{
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("started it"),
			openaiAnswer("noted"),
		},
		[]testprovider.Reply{openaiAnswer("child report")})
	itemID, answer := st.run(t, "agent-rename", "conn-1", "go")
	require.Equal(t, "started it", answer)
	require.NotEmpty(t, taskID(t, st, itemID))
	eventuallyCount(t, st.sqlDB, 1,
		`SELECT COUNT(*) FROM thread_messages WHERE agent_id = 'agent-rename' AND is_host = 1`)

	rows := storedRows(t, st.sqlDB, "agent-rename")
	envelope := outcomeText(t, rows, "task")
	require.Contains(t, envelope, `"subagent":"Researcher"`, "the running envelope keeps the turn-start name")
	require.NotContains(t, envelope, "Renamed Researcher")
	hosts := hostRows(t, st.sqlDB, "agent-rename")
	require.Len(t, hosts, 1)
	require.Equal(t, "Researcher", hosts[0].Subagent, "the host report keeps the turn-start name")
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
		openaiSession(t,
			openaiTool("call-1", "task", `{"subagent":"Researcher","request":"compare providers"}`),
			openaiAnswer("continued")),
		openaiSession(t, parked()), nil)
	_, answer := st.run(t, "agent-disabled-new", "conn-1", "go")
	require.Equal(t, "continued", answer)
	require.Contains(t, toolFailure(t, storedRows(t, st.sqlDB, "agent-disabled-new")),
		"not enabled for this agent")
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_tasks`), "no task row is committed")
	require.Zero(t, rowCount(t, st.sqlDB, `SELECT COUNT(*) FROM subagent_task_runs`), "no run is committed")
	require.Empty(t, modelRequests(t, st.child), "no child model call is spent")
}
