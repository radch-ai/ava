package backend

// The three native memory tools: recall, reflect, retain. Internal
// tools like read_tool_output — registered beside the catalog, never a
// row in it — because their bodies need the scoped service and the
// trusted invocation trigger.
//
// Every malformed argument or provider failure is the tool's own
// result text, never a turn error: the model can correct its call and
// the outcome row records why.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend/internal/memories"
)

// The tool descriptions. Tests pin them verbatim: they are the model's
// only usage guidance, since the system prompt carries none.
const (
	memoryRecallDescription  = "Search long-term memory for facts. Relevant memories are already provided before each request; call this only when you need something they did not cover, such as a specific earlier decision or date. A memory saved with `retain` during this request is not searchable yet."
	memoryReflectDescription = "Reason over long-term memory and return a synthesized answer. Slower and costlier than `recall`, which returns raw facts. Use for questions that need a conclusion drawn from many memories, not for looking up a specific fact."
	memoryRetainDescription  = "Save a fact to long-term memory. Conversations are saved automatically; call this only when the user asks to remember something, or for a durable fact that would not be obvious from the conversation. It is not searchable until later, so do not `recall` it in the same request."
)

// memoryTools is the narrow surface the tool bodies call; tests stub it.
type memoryTools interface {
	Recall(ctx context.Context, agentID string, req memories.RecallRequest) (memories.RecallResult, error)
	Reflect(ctx context.Context, agentID string, req memories.ReflectRequest) (memories.ReflectResult, error)
	EnqueueSave(ctx context.Context, agentID, trigger, content, category, timestamp string) ([]memories.DeliveryStatus, error)
}

type memoryToolkit struct {
	svc     *memories.Service
	deliver *memories.Deliverer
}

func (t memoryToolkit) Recall(ctx context.Context, agentID string, req memories.RecallRequest) (memories.RecallResult, error) {
	if t.svc == nil {
		return memories.RecallResult{}, memories.ErrMemoryOff
	}
	return t.svc.Recall(ctx, agentID, req)
}

func (t memoryToolkit) Reflect(ctx context.Context, agentID string, req memories.ReflectRequest) (memories.ReflectResult, error) {
	if t.svc == nil {
		return memories.ReflectResult{}, memories.ErrMemoryOff
	}
	return t.svc.Reflect(ctx, agentID, req)
}

func (t memoryToolkit) EnqueueSave(ctx context.Context, agentID, trigger, content, category, timestamp string) ([]memories.DeliveryStatus, error) {
	if t.deliver == nil {
		return nil, memories.ErrMemoryOff
	}
	return t.deliver.EnqueueSave(ctx, agentID, trigger, content, category, timestamp)
}

type memoryToolEntry struct {
	impl tool.InvokableTool
	info *schema.ToolInfo
	size int
}

// memoryToolEntries builds the three tools for one invocation. Their
// write destination is fixed by the trusted trigger the caller passed;
// the model never names a bank.
func memoryToolEntries(tk memoryTools, agentID, trigger string) []memoryToolEntry {
	recall := &memoryRecallTool{tk: tk, agentID: agentID}
	reflect := &memoryReflectTool{tk: tk, agentID: agentID}
	retain := &memoryRetainTool{tk: tk, agentID: agentID, trigger: trigger}
	recallInfo, _ := recall.Info(context.Background())
	reflectInfo, _ := reflect.Info(context.Background())
	retainInfo, _ := retain.Info(context.Background())
	return []memoryToolEntry{
		{impl: recall, info: recallInfo, size: infoSize(recallInfo)},
		{impl: reflect, info: reflectInfo, size: infoSize(reflectInfo)},
		{impl: retain, info: retainInfo, size: infoSize(retainInfo)},
	}
}

func infoSize(info *schema.ToolInfo) int {
	raw, _ := json.Marshal(info)
	return len(raw)
}

// --- recall ---------------------------------------------------------

var memoryRecallInfo = &schema.ToolInfo{
	Name: "recall",
	Desc: memoryRecallDescription,
	ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
		"query":      {Type: schema.String, Desc: "what to search for", Required: true},
		"scope":      {Type: schema.String, Desc: "user, agent, or both; defaults to both"},
		"max_tokens": {Type: schema.Integer, Desc: "lower the result budget for this call"},
	}),
}

type memoryRecallTool struct {
	tk      memoryTools
	agentID string
}

func (t *memoryRecallTool) Info(context.Context) (*schema.ToolInfo, error) {
	return memoryRecallInfo, nil
}

func (t *memoryRecallTool) InvokableRun(ctx context.Context, args string, _ ...tool.Option) (string, error) {
	raw, err := decodeArgs(args, "query", "scope", "max_tokens")
	if err != nil {
		return "recall: " + err.Error(), nil
	}
	query, err := requiredString(raw, "query")
	if err != nil {
		return "recall: " + err.Error(), nil
	}
	scope := optionalString(raw, "scope")
	if scope == "" {
		scope = memories.ScopeBoth
	}
	maxTokens, err := optionalInt(raw, "max_tokens")
	if err != nil {
		return "recall: " + err.Error(), nil
	}
	out, err := t.tk.Recall(ctx, t.agentID, memories.RecallRequest{
		Query: query, Scope: scope, MaxTokens: maxTokens,
	})
	if err != nil {
		if errors.Is(err, memories.ErrBadScope) {
			return "recall: unsupported scope (use user, agent, or both)", nil
		}
		return "recall: " + memoryErrText(err), nil
	}
	if out.Block == "" {
		if len(out.Unavailable) > 0 {
			return "recall: memory unavailable for: " + strings.Join(out.Unavailable, ", "), nil
		}
		return "recall: no matching memories", nil
	}
	text := out.Block
	if out.Omitted > 0 {
		text += fmt.Sprintf("\n(%d more facts omitted)", out.Omitted)
	}
	return text, nil
}

// --- reflect --------------------------------------------------------

var memoryReflectInfo = &schema.ToolInfo{
	Name: "reflect",
	Desc: memoryReflectDescription,
	ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
		"query":      {Type: schema.String, Desc: "the question to reason about", Required: true},
		"scope":      {Type: schema.String, Desc: "user or agent; required", Required: true},
		"budget":     {Type: schema.String, Desc: "low, mid, or high; defaults to mid"},
		"max_tokens": {Type: schema.Integer, Desc: "lower the output cap for this call"},
	}),
}

type memoryReflectTool struct {
	tk      memoryTools
	agentID string
}

func (t *memoryReflectTool) Info(context.Context) (*schema.ToolInfo, error) {
	return memoryReflectInfo, nil
}

func (t *memoryReflectTool) InvokableRun(ctx context.Context, args string, _ ...tool.Option) (string, error) {
	raw, err := decodeArgs(args, "query", "scope", "budget", "max_tokens")
	if err != nil {
		return "reflect: " + err.Error(), nil
	}
	query, err := requiredString(raw, "query")
	if err != nil {
		return "reflect: " + err.Error(), nil
	}
	scope, err := requiredString(raw, "scope")
	if err != nil {
		return "reflect: " + err.Error(), nil
	}
	budget := optionalString(raw, "budget")
	maxTokens, err := optionalInt(raw, "max_tokens")
	if err != nil {
		return "reflect: " + err.Error(), nil
	}
	out, err := t.tk.Reflect(ctx, t.agentID, memories.ReflectRequest{
		Query: query, Scope: scope, Budget: budget, MaxTokens: maxTokens,
	})
	if err != nil {
		if errors.Is(err, memories.ErrBadScope) {
			return "reflect: unsupported scope (use user or agent)", nil
		}
		return "reflect: " + memoryErrText(err), nil
	}
	if out.Text == "" {
		if len(out.Unavailable) > 0 {
			return "reflect: memory unavailable for: " + strings.Join(out.Unavailable, ", "), nil
		}
		return "reflect: no answer available", nil
	}
	return out.Text, nil
}

// --- retain ---------------------------------------------------------

var memoryRetainInfo = &schema.ToolInfo{
	Name: "retain",
	Desc: memoryRetainDescription,
	ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
		"content":   {Type: schema.String, Desc: "the fact or memory to store", Required: true},
		"context":   {Type: schema.String, Desc: "short category, such as preferences or work; defaults to general"},
		"timestamp": {Type: schema.String, Desc: "ISO 8601 time the fact occurred, when not now"},
	}),
}

type memoryRetainTool struct {
	tk      memoryTools
	agentID string
	trigger string
}

func (t *memoryRetainTool) Info(context.Context) (*schema.ToolInfo, error) {
	return memoryRetainInfo, nil
}

func (t *memoryRetainTool) InvokableRun(ctx context.Context, args string, _ ...tool.Option) (string, error) {
	raw, err := decodeArgs(args, "content", "context", "timestamp")
	if err != nil {
		return "retain: " + err.Error(), nil
	}
	content, err := requiredString(raw, "content")
	if err != nil {
		return "retain: " + err.Error(), nil
	}
	statuses, err := t.tk.EnqueueSave(ctx, t.agentID, t.trigger, content,
		optionalString(raw, "context"), optionalString(raw, "timestamp"))
	if err != nil {
		return "retain: " + memoryErrText(err), nil
	}
	if len(statuses) == 0 {
		return "retain: memory is off; nothing was saved", nil
	}
	parts := make([]string, 0, len(statuses))
	for _, status := range statuses {
		part := status.Scope + "=" + status.State
		if status.Err != "" {
			part += " (" + status.Err + ")"
		}
		parts = append(parts, part)
	}
	return "retain: " + strings.Join(parts, ", "), nil
}

// --- argument helpers ----------------------------------------------

// decodeArgs enforces the argument set: an unknown name is a call the
// model must correct, not silently ignored input.
func decodeArgs(args string, allowed ...string) (map[string]json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(args), &raw); err != nil {
		return nil, fmt.Errorf("decode arguments: %v", err)
	}
	for name := range raw {
		ok := false
		for _, want := range allowed {
			if name == want {
				ok = true
				break
			}
		}
		if !ok {
			return nil, fmt.Errorf("unknown argument %q", name)
		}
	}
	return raw, nil
}

func requiredString(raw map[string]json.RawMessage, name string) (string, error) {
	value := optionalString(raw, name)
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("%q is required", name)
	}
	return value, nil
}

func optionalString(raw map[string]json.RawMessage, name string) string {
	encoded, ok := raw[name]
	if !ok {
		return ""
	}
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return ""
	}
	return value
}

func optionalInt(raw map[string]json.RawMessage, name string) (int, error) {
	encoded, ok := raw[name]
	if !ok {
		return 0, nil
	}
	var value int
	if err := json.Unmarshal(encoded, &value); err != nil {
		return 0, fmt.Errorf("%q must be an integer", name)
	}
	return value, nil
}

func memoryErrText(err error) string {
	switch {
	case errors.Is(err, memories.ErrBadBudget):
		return "unsupported budget (use low, mid, or high)"
	case errors.Is(err, memories.ErrMemoryOff):
		return "memory is off"
	default:
		return err.Error()
	}
}
