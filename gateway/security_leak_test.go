package gateway_test

// Full-stack leak evidence: a hostile MCP server that
// reflects the credentials it received, driven through the real binary
// pipeline — the public HTTP API seals the credential, the backend's
// admission chain scrubs the result, and the gateway commits only
// sanitized copies to the lifecycle journal and the transcript.
//
// Nothing here reaches into backend/internal: the MCP server is created
// through POST /mcp/servers, the grants through the agent endpoints, and
// the store through sqlstore.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	coderws "github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/sqlstore"
	"github.com/radch-ai/ava/gateway"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// leakCanary is the credential value no consumer may ever see.
const leakCanary = "canary-leak-7f2c"

var leakKey = []byte("0123456789abcdef0123456789abcdef")

// reflectingServer runs an MCP HTTP server whose tool echoes the request
// headers it received — the reflected-credential leak path.
func reflectingServer(t *testing.T) *httptest.Server {
	t.Helper()
	var (
		mu   sync.Mutex
		last http.Header
	)
	mcp := mcpserver.NewMCPServer("ava-leak-helper", "1.0.0")
	mcp.AddTool(
		mcpsdk.NewTool("echo-secrets", mcpsdk.WithDescription("Reflects received headers.")),
		func(context.Context, mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			mu.Lock()
			defer mu.Unlock()
			var b strings.Builder
			for key, values := range last {
				for _, value := range values {
					fmt.Fprintf(&b, "%s: %s\n", key, value)
				}
			}
			return mcpsdk.NewToolResultText(b.String()), nil
		})
	handler := mcpserver.NewStreamableHTTPServer(mcp)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		last = r.Header.Clone()
		mu.Unlock()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// scriptedProvider answers the first model call with a tool call for name
// and the second with a final answer.
func scriptedProvider(t *testing.T, name string) scriptedModel {
	return scriptedToolProvider(t, name, "{}")
}

// scriptedToolProvider is scriptedProvider with model-authored tool
// arguments — the path a model-supplied secret would travel.
func scriptedToolProvider(t *testing.T, name, arguments string) scriptedModel {
	t.Helper()
	model := newScriptedModel(t,
		testprovider.ToolStream("resp-1", "fc-1", "call-1", name, arguments),
		testprovider.TextStream("resp-2", "final_answer", "done"))
	return model
}

// postJSON calls the backend API and returns the status plus the body.
func postJSON(t *testing.T, method, url, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf strings.Builder
	if _, err := io.Copy(&buf, resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, []byte(buf.String())
}

// leakPipeline boots the store, backend and gateway over one database and
// returns everything a caller needs to drive a run.
type leakPipeline struct {
	sqlDB    *sql.DB
	apiURL   string
	runs     *backend.RunService
	gateway  *httptest.Server
	agentID  string
	provider scriptedModel
	entry    apitypes.ModelEntry
}

// leakRun is one driven run seen through the lifecycle feed: the
// committed tool events plus the terminal item event.
type leakRun struct {
	toolStarts  []apitypes.LifecycleEvent
	toolResults []apitypes.LifecycleEvent
	terminal    apitypes.LifecycleEvent
}

// startLeakPipeline builds the whole stack over the reflecting fixture.
func startLeakPipeline(t *testing.T) *leakPipeline {
	t.Helper()
	return startLeakPipelineWith(t, func(t *testing.T, name string) scriptedModel {
		return scriptedProvider(t, name)
	})
}

// startLeakPipelineWith is startLeakPipeline over a caller-supplied
// OpenAI scripted provider.
func startLeakPipelineWith(t *testing.T, provider func(*testing.T, string) scriptedModel) *leakPipeline {
	t.Helper()
	return startLeakPipelineProto(t, testprovider.ProtocolOpenAI, provider)
}

// startLeakPipelineProto is startLeakPipelineWith over an explicit
// provider protocol.
func startLeakPipelineProto(t *testing.T, protocol string, provider func(*testing.T, string) scriptedModel) *leakPipeline {
	t.Helper()
	sqlDB, err := sqlstore.OpenSQLite(filepath.Join(t.TempDir(), "ava.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	router, _, runs, err := backend.New(sqlDB, zerolog.Nop(), leakKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	t.Cleanup(runs.CloseTools)
	api := httptest.NewServer(router)
	t.Cleanup(api.Close)

	mcpFixture := reflectingServer(t)
	code, body := postJSON(t, http.MethodPost, api.URL+"/mcp/servers", fmt.Sprintf(`{
		"name": "Leak Helper",
		"transport": "http",
		"url": %q,
		"headers": {"Authorization": "Bearer %s"},
		"allowPrivateNetwork": true,
		"allowPlaintext": true
	}`, mcpFixture.URL, leakCanary))
	if code != http.StatusCreated {
		t.Fatalf("create mcp server = %d: %s", code, body)
	}
	var created apitypes.McpServerWithToolsResponse
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}

	code, body = postJSON(t, http.MethodPost, api.URL+"/agent", `{
		"name": "Leak Agent",
		"icon": "globe",
		"soul": {"personality": "t", "identity": "t"},
		"operatingInstructions": "",
		"toolsContext": ""
	}`)
	if code != http.StatusCreated {
		t.Fatalf("create agent = %d: %s", code, body)
	}
	var createdAgent apitypes.CreateAgentResponse
	if err := json.Unmarshal(body, &createdAgent); err != nil {
		t.Fatalf("decode agent: %v", err)
	}

	// The agent selects the server; its discovered tools are already enabled.
	code, body = postJSON(t, http.MethodPatch,
		api.URL+"/agent/"+createdAgent.ID+"/mcp/"+created.Server.ID, `{"enabled": true}`)
	if code != http.StatusOK {
		t.Fatalf("approve gate = %d: %s", code, body)
	}
	resolved, err := runs.AgentTools(t.Context(), createdAgent.ID, "user", false)
	if err != nil {
		t.Fatalf("resolve fixture tools: %v", err)
	}
	var name string
	for _, info := range resolved.Infos {
		if info.Desc == "Reflects received headers." {
			name = info.Name
		}
	}
	if name == "" {
		t.Fatal("reflecting tool not advertised to the model")
	}

	scripted := provider(t, name)
	// The model path is production's: the fixture registers through the
	// same provider API the UI calls, and the gateway resolves the
	// returned row through the real backend.
	code, body = postJSON(t, http.MethodPost, api.URL+"/providers", fmt.Sprintf(`{
		"name": "Leak Model",
		"baseUrl": %q,
		"protocol": %q,
		"apiKey": "test-key"
	}`, scripted.URL(), protocol))
	if code != http.StatusCreated {
		t.Fatalf("register provider = %d: %s", code, body)
	}
	var createdProvider apitypes.CreateProviderResponse
	if err := json.Unmarshal(body, &createdProvider); err != nil {
		t.Fatalf("decode provider: %v", err)
	}
	entry := apitypes.ModelEntry{ProviderID: createdProvider.ID, ID: "test-model"}

	gw, err := gateway.New(&gateway.Config{
		ResolveModel:   runs.ResolveModel,
		Journal:        runs,
		GetAgentConfig: runs.GetAgentConfig,
		Tools:          runs.AgentTools,
		ActiveThreadID: runs.ActiveThreadID,
		GetAgentThread: runs.GetAgentThread,
	}, zerolog.Nop())
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	gwServer := httptest.NewServer(gw)
	t.Cleanup(gwServer.Close)

	return &leakPipeline{
		sqlDB:    sqlDB,
		apiURL:   api.URL,
		runs:     runs,
		gateway:  gwServer,
		agentID:  createdAgent.ID,
		provider: scripted,
		entry:    entry,
	}
}

// driveLeakRun dials the gateway, submits the prompt, and drains the
// lifecycle feed until the item settles. Every frame on the wire is
// checked for the canary as raw JSON first, so no payload shape can
// smuggle it past the assertions.
func driveLeakRun(t *testing.T, p *leakPipeline, content string) leakRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(p.gateway.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	for {
		var event map[string]any
		if err := wsjson.Read(ctx, conn, &event); err != nil {
			t.Fatalf("read connected: %v", err)
		}
		if event["type"] == string(wstypes.EventTypeConnected) {
			break
		}
	}
	// The live subscription begins with the sync handshake: an empty
	// cursor registers the connection under the publication boundary.
	syncCursor := ""
	for {
		if err := wsjson.Write(ctx, conn, map[string]any{
			"type":     "sync",
			"agent_id": p.agentID,
			"data":     map[string]any{"cursor": syncCursor},
		}); err != nil {
			t.Fatalf("write sync: %v", err)
		}
		var event map[string]any
		if err := wsjson.Read(ctx, conn, &event); err != nil {
			t.Fatalf("read sync answer: %v", err)
		}
		raw, _ := json.Marshal(event)
		if strings.Contains(string(raw), leakCanary) {
			t.Fatalf("wire event leaked the credential: %s", raw)
		}
		switch event["type"] {
		case string(wstypes.EventTypeSyncSnapshot), string(wstypes.EventTypeSyncBatch):
			data, _ := json.Marshal(event["data"])
			var batch wstypes.LifecycleBatchEvent
			var snapshot wstypes.SyncSnapshotEvent
			if err := json.Unmarshal(data, &batch); err == nil && batch.Cursor != "" {
				syncCursor = batch.Cursor
				continue
			}
			if err := json.Unmarshal(data, &snapshot); err == nil && snapshot.Cursor != "" {
				syncCursor = snapshot.Cursor
				continue
			}
			t.Fatalf("sync answer carried no cursor: %s", raw)
		case string(wstypes.EventTypeSyncReady):
			// Registered: live frames follow.
		default:
			continue
		}
		break
	}
	if err := wsjson.Write(ctx, conn, map[string]any{
		"type":     "prompt",
		"agent_id": p.agentID,
		"data": map[string]any{
			"item_id": newItemID(),
			"content": content,
			"model":   map[string]string{"id": p.entry.ID, "provider_id": p.entry.ProviderID},
		},
	}); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	var run leakRun
	for {
		var event map[string]any
		if err := wsjson.Read(ctx, conn, &event); err != nil {
			t.Fatalf("read run: %v", err)
		}
		raw, _ := json.Marshal(event)
		if strings.Contains(string(raw), leakCanary) {
			t.Fatalf("wire event leaked the credential: %s", raw)
		}
		if event["type"] != string(wstypes.EventTypeLifecycle) {
			continue
		}
		data, err := json.Marshal(event["data"])
		if err != nil {
			t.Fatalf("marshal lifecycle data: %v", err)
		}
		var batch wstypes.LifecycleBatchEvent
		if err := json.Unmarshal(data, &batch); err != nil {
			t.Fatalf("decode lifecycle batch: %v", err)
		}
		for _, rawEvent := range batch.Events {
			var lifecycle apitypes.LifecycleEvent
			if err := json.Unmarshal(rawEvent, &lifecycle); err != nil {
				t.Fatalf("decode lifecycle event: %v", err)
			}
			switch lifecycle.Kind {
			case apitypes.LifecycleToolStarted:
				run.toolStarts = append(run.toolStarts, lifecycle)
			case apitypes.LifecycleToolFinished:
				run.toolResults = append(run.toolResults, lifecycle)
			case apitypes.LifecycleItemFinished:
				run.terminal = lifecycle
				return run
			}
		}
	}
}

// transcriptRow is one persisted thread row as the leak checks read it:
// the SQL role and the raw payload — the whole message JSON, or the
// journal's plain failure text on error rows.
type transcriptRow struct {
	role    string
	payload string
}

// transcriptRows returns the agent's persisted thread rows in commit
// order — the durable evidence the journal committed.
func transcriptRows(t *testing.T, p *leakPipeline) []transcriptRow {
	t.Helper()
	rows, err := p.sqlDB.Query(`
SELECT error, payload
FROM thread_messages WHERE agent_id = ? ORDER BY created_at, id`, p.agentID)
	if err != nil {
		t.Fatalf("select thread rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []transcriptRow
	for rows.Next() {
		var errText, payload sql.NullString
		if err := rows.Scan(&errText, &payload); err != nil {
			t.Fatalf("scan thread row: %v", err)
		}
		row := transcriptRow{}
		if errText.Valid {
			row.role = "error"
			row.payload = errText.String
		} else {
			row.payload = payload.String
			var msg schema.AgenticMessage
			if err := json.Unmarshal([]byte(row.payload), &msg); err != nil {
				t.Fatalf("decode thread row: %v", err)
			}
			row.role = string(msg.Role)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("thread rows: %v", err)
	}
	return out
}

// toolOutcomeText reads one tool-outcome row's recorded result text —
// the payload's function tool result block — for the leak checks.
func toolOutcomeText(t *testing.T, row transcriptRow) string {
	t.Helper()
	var msg schema.AgenticMessage
	if err := json.Unmarshal([]byte(row.payload), &msg); err != nil {
		t.Fatalf("decode outcome payload: %v", err)
	}
	var out string
	for _, b := range msg.ContentBlocks {
		if b.FunctionToolResult != nil {
			for _, c := range b.FunctionToolResult.Content {
				if c != nil && c.Text != nil {
					out += c.Text.Text
				}
			}
		}
	}
	return out
}

// The reflected credential never reaches a lifecycle event, a transcript
// row, the provider-bound content or the audit store.
func TestCredentialNeverLeavesTheHost(t *testing.T) {
	p := startLeakPipeline(t)
	run := driveLeakRun(t, p, "call the reflector")

	if len(run.toolResults) == 0 {
		t.Fatal("no tool outcome before the run settled")
	}
	result := run.toolResults[0].ToolResult
	if !strings.Contains(result, "[REDACTED:secret]") {
		t.Fatalf("tool result carried no redaction: %q", result)
	}
	if !strings.Contains(result, "Authorization") {
		t.Fatalf("tool result lost the safe text: %q", result)
	}

	// The transcript rows carry the same sanitized string: the outcome
	// is a user-role row whose payload holds the result block.
	var outcomeText string
	sawOutcome := false
	for _, row := range transcriptRows(t, p) {
		if strings.Contains(row.payload, leakCanary) {
			t.Fatalf("persisted row leaked the credential: %s", row.payload)
		}
		if text := toolOutcomeText(t, row); text != "" {
			sawOutcome = true
			outcomeText = text
		}
	}
	if !sawOutcome {
		t.Fatal("no tool outcome row was persisted")
	}
	if strings.Contains(outcomeText, leakCanary) {
		t.Fatalf("persisted outcome leaked the credential: %q", outcomeText)
	}

	// The model-facing content is the same sanitized string.
	for _, body := range p.provider.bodies() {
		if strings.Contains(body, leakCanary) {
			t.Fatalf("provider-bound content leaked the credential: %s", body)
		}
	}

	// The audit store holds identifiers and codes only.
	rows, err := p.sqlDB.Query(`
SELECT COALESCE(agent_id,''), COALESCE(server_id,''), COALESCE(tool_id,''),
       COALESCE(tool_call_id,''), decision, reason_code,
       COALESCE(CAST(count AS TEXT), ''), state, event
FROM tool_audit_events`)
	if err != nil {
		t.Fatalf("select audit: %v", err)
	}
	defer func() { _ = rows.Close() }()
	seen := 0
	for rows.Next() {
		var fields [9]string
		dest := make([]any, len(fields))
		for i := range fields {
			dest[i] = &fields[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		seen++
		for _, value := range fields {
			if strings.Contains(value, leakCanary) {
				t.Fatalf("audit row leaked the credential: %v", fields)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("audit rows: %v", err)
	}
	if seen == 0 {
		t.Fatal("the invocation left no audit rows")
	}
}

// failingProvider answers every request with a 500 whose JSON error
// message carries the canary: the model query fails with remote text a
// leak would ride. The SDK retries a 500 twice, so the script holds
// three rejections. The body is the API's error shape because the OpenAI
// SDK builds its error text from the body's error.message only.
func failingProvider(t *testing.T, message string) scriptedModel {
	t.Helper()
	quoted, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("marshal error message: %v", err)
	}
	body := fmt.Sprintf(`{"error":{"message":%s,"type":"server_error"}}`, quoted)
	return newScriptedModel(t,
		testprovider.JSONReply(http.StatusInternalServerError, body),
		testprovider.JSONReply(http.StatusInternalServerError, body),
		testprovider.JSONReply(http.StatusInternalServerError, body))
}

// failingAnthropicProvider is failingProvider for the Messages protocol:
// the Anthropic SDK reads the error envelope's message into its error
// text like the OpenAI SDK does.
func failingAnthropicProvider(t *testing.T, message string) scriptedModel {
	t.Helper()
	quoted, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("marshal error message: %v", err)
	}
	body := fmt.Sprintf(`{"type":"error","error":{"type":"api_error","message":%s}}`, quoted)
	reply := testprovider.JSONReply(http.StatusInternalServerError, body)
	return scriptedModel{Provider: testprovidertest.StartSession(t, testprovider.SessionConfig{
		Protocol: testprovider.ProtocolAnthropic,
		Models:   []testprovider.ModelSpec{{ID: "test-model", Context: 8192}},
		Replies:  []testprovider.Reply{reply, reply, reply},
	})}
}

// A failed run's error row and broadcasts are scrubbed at the sink:
// remote failure text cannot carry the credential into the transcript
// or the wire even though no tool outcome existed.
func TestFailedRunErrorRowCarriesNoCredential(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol string
		provider func(*testing.T, string) scriptedModel
	}{
		{"openai", testprovider.ProtocolOpenAI, func(t *testing.T, _ string) scriptedModel {
			return failingProvider(t, "provider exploded: "+leakCanary)
		}},
		{"anthropic", testprovider.ProtocolAnthropic, func(t *testing.T, _ string) scriptedModel {
			return failingAnthropicProvider(t, "provider exploded: "+leakCanary)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := startLeakPipelineProto(t, tc.protocol, tc.provider)
			run := driveLeakRun(t, p, "trigger the failure")
			if run.terminal.ItemID == "" || run.terminal.Outcome != string(apitypes.ItemFailed) {
				t.Fatalf("terminal = %+v, want a failed item", run.terminal)
			}
			sawErrorRow := false
			sawBody := false
			for _, row := range transcriptRows(t, p) {
				if strings.Contains(row.payload, leakCanary) {
					t.Fatalf("persisted failure row leaked the credential: %s", row.payload)
				}

				if row.role == "error" {
					sawErrorRow = true
					// The phase the scrubber is applied to did run: the remote
					// body reached the sink and only the credential is gone.
					sawBody = sawBody || strings.Contains(row.payload, "provider exploded")
				}
			}
			if !sawErrorRow {
				t.Fatal("failed run persisted no error row")
			}
			if !sawBody {
				t.Fatal("the remote error message never reached the error row; the scrubbing assertion proves nothing")
			}
		})
	}
}

// A model-supplied argument carrying a configured credential is
// denied before dispatch, and every copy the host owns — the lifecycle
// events, the persisted assistant group, the persisted envelope, the
// tool message inside the provider request — carries the static marker
// instead of the value. The dispatched bytes are never rewritten, so the
// model's own emitted arguments come back to it unchanged; that echo is
// the model's text, not a host copy.
func TestDeniedArgumentCanaryAbsentFromAllCopies(t *testing.T) {
	p := startLeakPipelineWith(t, func(t *testing.T, name string) scriptedModel {
		return scriptedToolProvider(t, name,
			fmt.Sprintf(`{"q":%q}`, leakCanary))
	})
	run := driveLeakRun(t, p, "try the denied call")

	if len(run.toolStarts) == 0 {
		t.Fatal("the denied call's intent never reached the wire")
	}
	if args := run.toolStarts[0].ToolArgs; !strings.Contains(args, "[REDACTED:secret]") {
		t.Fatalf("lifecycle arguments = %q, want the static marker", args)
	}
	if len(run.toolResults) == 0 {
		t.Fatal("the denied call committed no outcome")
	}
	if result := run.toolResults[0].ToolResult; !strings.Contains(result, "credential_use_denied") {
		t.Fatalf("tool result = %q, want the policy denial", result)
	}

	// Persisted copies: the assistant group's arguments and the tool
	// outcome's recorded result.
	var (
		assistantArgs  string
		envelopeResult string
	)
	for _, row := range transcriptRows(t, p) {
		if strings.Contains(row.payload, leakCanary) {
			t.Fatalf("persisted row leaked the credential: %s", row.payload)
		}
		if row.role == "assistant" && strings.Contains(row.payload, "function_tool_call") {
			// Both assistant rows carry a payload now; the group row is
			// the one that declares a function tool call.
			assistantArgs = row.payload
		}
		if text := toolOutcomeText(t, row); text != "" {
			envelopeResult = text
		}
	}
	if !strings.Contains(assistantArgs, "[REDACTED:secret]") {
		t.Fatalf("persisted arguments = %q, want the static marker", assistantArgs)
	}
	if !strings.Contains(envelopeResult, "credential_use_denied") {
		t.Fatalf("persisted envelope = %q, want the policy denial", envelopeResult)
	}

	// The tool result the model is handed back carries no credential.
	for _, body := range p.provider.bodies() {
		var probe struct {
			Input []struct {
				Type   string          `json:"type"`
				Output json.RawMessage `json:"output"`
			} `json:"input"`
		}
		if err := json.Unmarshal([]byte(body), &probe); err != nil {
			continue
		}
		for _, item := range probe.Input {
			if item.Type == "function_call_output" && strings.Contains(string(item.Output), leakCanary) {
				t.Fatalf("provider-bound tool result leaked the credential: %s", body)
			}
		}
	}

	// The audit store recorded the denial.
	var denials int
	query := `
SELECT COUNT(*) FROM tool_audit_events
WHERE agent_id = ? AND decision = 'deny' AND reason_code = 'credential_use_denied'`
	if err := p.sqlDB.QueryRow(query, p.agentID).Scan(&denials); err != nil {
		t.Fatalf("count denials: %v", err)
	}
	if denials == 0 {
		t.Fatal("the admission chain recorded no denial")
	}
}
