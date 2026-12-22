package apitypes

import "encoding/json"

// ThreadRole is the kind of row a thread message is.
type ThreadRole string

const (
	ThreadRoleUser      ThreadRole = "user"
	ThreadRoleAssistant ThreadRole = "assistant"
	ThreadRoleTool      ThreadRole = "tool"
	ThreadRoleError     ThreadRole = "error"
	// ThreadRoleDivider is display-only: generated from thread
	// records, never stored.
	ThreadRoleDivider ThreadRole = "divider"
)

// ThreadTool is one tool invocation on the wire: the call declaration's
// identity, name and arguments, filled with the recorded result or
// failure when one exists. Args keeps valid JSON verbatim and quotes
// anything else.
type ThreadTool struct {
	CallID string          `json:"callId"`
	Name   string          `json:"name"`
	Args   json.RawMessage `json:"args,omitempty"`
	Result string          `json:"result"`
	Error  *string         `json:"error,omitempty"`
}

// ThreadSubagentResult is the host-written result marker's wire shape:
// the child task a report row names.
type ThreadSubagentResult struct {
	ExecutionID string `json:"executionId"`
	Subagent    string `json:"subagent"`
	Status      string `json:"status"`
}

// ThreadMessage is one message in the agent's conversation. A
// divider's ID is its thread id — a different namespace from message
// ids, so display keys never collide.
type ThreadMessage struct {
	ID        string     `json:"id"`
	Role      ThreadRole `json:"role"`
	Content   string     `json:"content"`
	CreatedAt string     `json:"createdAt"`
	// IsSummary marks a compaction successor's seeded summary row;
	// clients collapse it behind its boundary instead of rendering
	// the summary as prose.
	IsSummary bool `json:"isSummary,omitempty"`
	// IsHost marks a host-written row (a subagent result); clients
	// render it as a card, never as a user bubble.
	IsHost bool `json:"isHost,omitempty"`
	// SubagentResult is set when IsHost: the task the report row names.
	SubagentResult *ThreadSubagentResult `json:"subagentResult,omitempty"`
	// RunID is the queue item id of the run that wrote a tool row; tool
	// events and stored pages share it so repeated provider call ids
	// resolve to the item's owning run.
	RunID string `json:"runId,omitempty"`
	// Tool is set when Role == ThreadRoleTool: the call's identity,
	// name and arguments plus its recorded result or failure.
	Tool *ThreadTool `json:"tool,omitempty"`
}

// ThreadPage is one page of one thread, its items ordered
// oldest→newest — the display order. NextCursor is opaque to
// clients and is null on the last page: the first thread of the
// chain, whose page it never names. ThreadID names the thread these
// items belong to.
type ThreadPage struct {
	Items      []ThreadMessage `json:"items"`
	NextCursor *string         `json:"nextCursor"`
	ThreadID   string          `json:"threadId"`
}
