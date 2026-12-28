package livetest

// The suite's plumbing: WebSocket frames, a synchronized gateway
// connection, agent creation, run observation, and the tool fixtures.

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	coderws "github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway"
	"github.com/radch-ai/ava/gateway/internal/agent"
	"github.com/radch-ai/ava/gateway/wstypes"
)

// frameDeadline bounds every frame read: a real model answer is slow,
// and a deadline is a test failure naming the frame it waited for.
const frameDeadline = 60 * time.Second

// liveGateway is one client connection synchronized for one agent.
type liveGateway struct {
	conn    *coderws.Conn
	agentID string
	// backlog holds the frames admission read past — the item_accepted
	// lifecycle event rides ahead of its queue_result — so the run's
	// observation starts at the beginning.
	backlog []wstypes.Event
}

// liveConfig fills the gateway seams cmd/ava binds to the run service
// when cfg leaves them nil — the subagent seams stay the caller's.
func liveConfig(cfg *gateway.Config) *gateway.Config {
	if cfg == nil {
		cfg = &gateway.Config{}
	}
	if cfg.ResolveModel == nil {
		cfg.ResolveModel = live.runs.ResolveModel
	}
	if cfg.Journal == nil {
		cfg.Journal = live.runs
	}
	if cfg.GetAgentConfig == nil {
		cfg.GetAgentConfig = live.runs.GetAgentConfig
	}
	if cfg.ActiveThreadID == nil {
		cfg.ActiveThreadID = live.runs.ActiveThreadID
	}
	if cfg.GetAgentThread == nil {
		cfg.GetAgentThread = live.runs.GetAgentThread
	}
	return cfg
}

// createLiveAgent inserts one agent through the API the UI uses and
// returns its id.
func createLiveAgent(t *testing.T, name string) string {
	t.Helper()
	var created apitypes.CreateAgentResponse
	if err := callAPI(live.api, http.MethodPost, "/agent", apitypes.CreateAgentRequest{Name: name}, &created); err != nil {
		t.Fatalf("creating agent %q failed: %v", name, err)
	}
	return created.ID
}

// openLive serves a gateway over cfg, dials it, reads the connected
// event, and synchronizes the connection for agentID to sync_ready —
// the state a client reaches before its first mutation.
func openLive(t *testing.T, cfg *gateway.Config, agentID string) *liveGateway {
	t.Helper()
	handler, err := gateway.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatalf("gateway.New failed: %v", err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })

	g := &liveGateway{conn: conn, agentID: agentID}
	if ev := g.next(t, "connected"); ev.Type != wstypes.EventTypeConnected {
		t.Fatalf("expected connected, got %v", ev.Type)
	}
	cursor := ""
	for {
		writeFrame(t, conn, map[string]any{
			"type": "sync", "agent_id": agentID, "data": map[string]any{"cursor": cursor},
		})
		switch ev := g.next(t, "sync_ready"); ev.Type {
		case wstypes.EventTypeSyncSnapshot:
			cursor = payload[wstypes.SyncSnapshotEvent](t, ev).Cursor
		case wstypes.EventTypeSyncBatch:
			cursor = payload[wstypes.LifecycleBatchEvent](t, ev).Cursor
		case wstypes.EventTypeSyncReady:
			return g
		}
	}
}

// sendPrompt submits one prompt selecting p's model on g, asserts the
// queue_result accepts it, and returns the item id — the run id its
// rows commit under.
func sendPrompt(t *testing.T, g *liveGateway, p liveProvider, content string) string {
	t.Helper()
	itemID := uuid.NewString()
	writeFrame(t, g.conn, map[string]any{
		"type": "prompt", "agent_id": g.agentID,
		"data": map[string]any{
			"item_id": itemID,
			"content": content,
			"model":   map[string]string{"id": p.Model, "provider_id": p.ID},
		},
	})
	for {
		ev := readFrame(t, g.conn, "queue_result for "+itemID)
		if ev.Type != wstypes.EventTypeQueueResult {
			g.backlog = append(g.backlog, ev)
			continue
		}
		if res := payload[wstypes.QueueResultEvent](t, ev); res.ItemID == itemID {
			if !res.Accepted {
				t.Fatalf("prompt %s was not accepted: %+v", itemID, res)
			}
			return itemID
		}
	}
}

// interrupt stops the agent's active run; the connection stays usable.
func interrupt(t *testing.T, g *liveGateway) {
	t.Helper()
	writeFrame(t, g.conn, map[string]string{"type": "interrupt", "agent_id": g.agentID})
}

// runObserved is what one readRun saw: the lifecycle events in arrival
// order and the streamed text so far.
type runObserved struct {
	Events []apitypes.LifecycleEvent
	Text   strings.Builder
}

// readRun drains message_chunk and lifecycle frames until the item's
// item_finished, or until stop returns true — asked after every frame,
// so a caller can act mid-run.
func readRun(t *testing.T, g *liveGateway, itemID string, stop func(o *runObserved) bool) runObserved {
	t.Helper()
	var o runObserved
	for {
		ev := g.next(t, "item_finished for "+itemID)
		switch ev.Type {
		case wstypes.EventTypeMessageChunk:
			o.Text.WriteString(payload[wstypes.MessageChunkEvent](t, ev).Delta)
		case wstypes.EventTypeLifecycle:
			for _, lc := range lifecycleEvents(t, ev) {
				o.Events = append(o.Events, lc)
				if lc.Kind == apitypes.LifecycleItemFinished && lc.ItemID == itemID {
					return o
				}
			}
		case wstypes.EventTypeError:
			// Nothing durable can follow: the outcome did not commit.
			t.Fatalf("run %s failed without a durable outcome: %s", itemID, payload[wstypes.ErrorEvent](t, ev).Message)
		}
		if stop != nil && stop(&o) {
			return o
		}
	}
}

// terminal returns the item_finished event an uninterrupted readRun
// ended on.
func terminal(t *testing.T, o runObserved) apitypes.LifecycleEvent {
	t.Helper()
	if len(o.Events) == 0 {
		t.Fatal("the run committed no lifecycle event")
	}
	last := o.Events[len(o.Events)-1]
	if last.Kind != apitypes.LifecycleItemFinished {
		t.Fatalf("the run did not end on item_finished: last event %s", last.Kind)
	}
	return last
}

// runRows returns the rows one run committed — run_id is the item id —
// as stored: a message payload, or the journal failure text.
func runRows(t *testing.T, agentID, itemID string) []struct{ Payload, Error sql.NullString } {
	t.Helper()
	rows, err := live.sqlDB.Query(
		`SELECT payload, error FROM thread_messages WHERE agent_id = ? AND run_id = ?`, agentID, itemID)
	if err != nil {
		t.Fatalf("reading the rows of run %s failed: %v", itemID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []struct{ Payload, Error sql.NullString }
	for rows.Next() {
		var row struct{ Payload, Error sql.NullString }
		if err := rows.Scan(&row.Payload, &row.Error); err != nil {
			t.Fatalf("scanning a row of run %s failed: %v", itemID, err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the rows of run %s failed: %v", itemID, err)
	}
	return out
}

// storedMessages decodes a run's message rows in storage order.
func storedMessages(t *testing.T, rows []struct{ Payload, Error sql.NullString }) []*schema.AgenticMessage {
	t.Helper()
	var out []*schema.AgenticMessage
	for _, row := range rows {
		if !row.Payload.Valid {
			continue
		}
		var msg schema.AgenticMessage
		if err := json.Unmarshal([]byte(row.Payload.String), &msg); err != nil {
			t.Fatalf("decoding a committed row failed: %v", err)
		}
		out = append(out, &msg)
	}
	return out
}

// messageText is one stored message's visible text: assistant text
// blocks, user input text, and a tool outcome's model-facing result.
func messageText(msg *schema.AgenticMessage) string {
	var out strings.Builder
	for _, b := range msg.ContentBlocks {
		switch {
		case b.AssistantGenText != nil:
			out.WriteString(b.AssistantGenText.Text)
		case b.UserInputText != nil:
			out.WriteString(b.UserInputText.Text)
		case b.FunctionToolResult != nil:
			for _, c := range b.FunctionToolResult.Content {
				if c != nil && c.Text != nil {
					out.WriteString(c.Text.Text)
				}
			}
		}
	}
	return out.String()
}

// liveTools answers every run with the same tools, their metadata
// resolved beside them the way the backend does.
func liveTools(ts ...tool.InvokableTool) agent.AgentToolsFunc {
	return func(ctx context.Context, _, _ string, _ bool) (backend.RunTools, error) {
		infos := make([]*schema.ToolInfo, 0, len(ts))
		for _, tl := range ts {
			info, err := tl.Info(ctx)
			if err != nil {
				return backend.RunTools{}, err
			}
			infos = append(infos, info)
		}
		return backend.RunTools{Impls: ts, Infos: infos}, nil
	}
}

// next returns g's next frame: one that admission read past first, then
// a fresh read under the frame deadline.
func (g *liveGateway) next(t *testing.T, waitingFor string) wstypes.Event {
	t.Helper()
	if len(g.backlog) > 0 {
		ev := g.backlog[0]
		g.backlog = g.backlog[1:]
		return ev
	}
	return readFrame(t, g.conn, waitingFor)
}

// readFrame reads the next server frame from conn under the frame
// deadline; a deadline fails naming what it waited for.
func readFrame(t *testing.T, conn *coderws.Conn, waitingFor string) wstypes.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), frameDeadline)
	defer cancel()
	var ev wstypes.Event
	if err := wsjson.Read(ctx, conn, &ev); err != nil {
		t.Fatalf("waiting for %s: %v", waitingFor, err)
	}
	return ev
}

// writeFrame writes one client frame.
func writeFrame(t *testing.T, conn *coderws.Conn, frame any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, conn, frame); err != nil {
		t.Fatalf("writing frame failed: %v", err)
	}
}

// payload decodes one event's Data into T.
func payload[T any](t *testing.T, ev wstypes.Event) T {
	t.Helper()
	raw, err := json.Marshal(ev.Data)
	if err != nil {
		t.Fatalf("re-marshaling %s payload failed: %v", ev.Type, err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decoding %s payload failed: %v", ev.Type, err)
	}
	return out
}

// lifecycleEvents decodes one lifecycle frame's committed events.
func lifecycleEvents(t *testing.T, ev wstypes.Event) []apitypes.LifecycleEvent {
	t.Helper()
	batch := payload[wstypes.LifecycleBatchEvent](t, ev)
	out := make([]apitypes.LifecycleEvent, 0, len(batch.Events))
	for _, raw := range batch.Events {
		var lc apitypes.LifecycleEvent
		if err := json.Unmarshal(raw, &lc); err != nil {
			t.Fatalf("decoding lifecycle event failed: %v", err)
		}
		out = append(out, lc)
	}
	return out
}

// zeroWindow resolves like the run service but reports no context
// window, which skips the pre-prompt and mid-loop compaction policy.
func zeroWindow(ctx context.Context, entry *apitypes.ModelEntry) (backend.ResolvedModel, error) {
	resolved, err := live.runs.ResolveModel(ctx, entry)
	resolved.ContextWindowTokens = 0
	return resolved, err
}

// giantThread answers every thread read with one user message of huge
// text under the given protocol — an over-window history.
func giantThread(proto apitypes.ProviderProtocol, huge string) agent.AgentThreadSource {
	return func(context.Context, string, string) (backend.AgentThread, error) {
		return backend.AgentThread{
			ProviderProtocol: &proto,
			Messages:         []*schema.AgenticMessage{schema.UserAgenticMessage(huge)},
		}, nil
	}
}

// lookupCode answers one project's access code: the tool a live tool
// loop calls.
type lookupCode struct{}

func (lookupCode) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: "lookup_code",
		Desc: "Returns the access code for a named project.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"project": {Type: schema.String, Desc: "Project name.", Required: true},
		}),
	}, nil
}

func (lookupCode) InvokableRun(_ context.Context, _ string, _ ...tool.Option) (string, error) {
	return "ZAP-42", nil
}

// lookupCodeOptional is lookup_code with an optional unit parameter — a
// shape schema strict mode cannot express, so the provider must take
// the schema non-strict.
type lookupCodeOptional struct{}

func (lookupCodeOptional) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: "lookup_code",
		Desc: "Returns the access code for a named project.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"project": {Type: schema.String, Desc: "Project name.", Required: true},
			"unit":    {Type: schema.String, Desc: "Unit for the result.", Required: false},
		}),
	}, nil
}

func (lookupCodeOptional) InvokableRun(_ context.Context, _ string, _ ...tool.Option) (string, error) {
	return "ZAP-42", nil
}
