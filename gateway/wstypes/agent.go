package wstypes

import "encoding/json"

// Queue item kinds. QueueItemKindPrompt is an ordinary Eino run;
// QueueItemKindNewThread is a /new or /reset command; QueueItemKindShake
// is a /shake command — both commands execute without a model call and
// store no user row. QueueItemKindCompact is a /compact command: it
// makes one summarization model call, but is still a command, not a
// synthetic prompt. Every item carries one of these — there is no
// zero-value spelling.
const (
	QueueItemKindPrompt    = "prompt"
	QueueItemKindNewThread = "new_thread"
	QueueItemKindShake     = "shake"
	QueueItemKindCompact   = "compact"
	QueueItemKindHost      = "host"
)

// ModelRef is a prompt's model selection: the model id plus the
// provider row that owns it.
type ModelRef struct {
	ID         string `json:"id"`
	ProviderID string `json:"provider_id"`
}

// PromptMessage is the payload of a prompt frame; the client mints the
// item UUID and queue_result echoes it. Model nil = default routing.
type PromptMessage struct {
	ItemID  string    `json:"item_id"`
	Content string    `json:"content"`
	Model   *ModelRef `json:"model" tstype:"ModelRef | null"`
}

// SendNowMessage is the payload of a send_now frame: move one queued
// entry to the front, interrupt the active run, and clear the hold. The
// item is addressed by its queue ID alone; no model rides the frame.
type SendNowMessage struct {
	ItemID string `json:"item_id"`
}

// EditBeginMessage is the payload of an edit_begin frame: pause one
// queued or paused entry for editing.
type EditBeginMessage struct {
	ItemID string `json:"item_id"`
}

// EditUpdateMessage is the payload of an edit_update frame: replace one
// paused entry's content, kind, and model in place and mark it queued.
// Model nil = default routing.
type EditUpdateMessage struct {
	ItemID  string    `json:"item_id"`
	Content string    `json:"content"`
	Model   *ModelRef `json:"model" tstype:"ModelRef | null"`
}

// LaneStatus is the payload of a lane_status event. Model is the
// active lane's model id — display only. Working reports a run in
// flight from claim through the run's end; the composer's stop control
// tracks it. Reasoning reports the model streaming reasoning tokens
// right now.
// Compacting reports auto-compaction's summarization in flight — the
// claim's prep or a mid-loop rotation; the stream's pulse marker
// tracks it.
type LaneStatus struct {
	Active     bool   `json:"active"`
	Working    bool   `json:"working"`
	Reasoning  bool   `json:"reasoning"`
	Compacting bool   `json:"compacting"`
	Model      string `json:"model"`
}

// QueueItem is one waiting entry: queued or paused. Kind is always set
// — a command or an ordinary prompt. Status is queued or paused;
// PauseReason is display text present only while paused. Model is the
// entry's selection (null = default routing).
type QueueItem struct {
	ID          string    `json:"id"`
	Content     string    `json:"content"`
	Kind        string    `json:"kind"`
	Status      string    `json:"status"`
	PauseReason string    `json:"pause_reason,omitempty"`
	Model       *ModelRef `json:"model" tstype:"ModelRef | null"`
}

// QueueResultEvent is the per-frame ack on the requesting connection,
// correlated by item_id. A rejection carries a user-facing reason and
// changes no queue state.
type QueueResultEvent struct {
	ItemID   string `json:"item_id"`
	Accepted bool   `json:"accepted"`
	Error    string `json:"error,omitempty"`
}

// QueueStateEvent is the payload of a queue_state event: the
// authoritative queue snapshot, always a full replacement. Items are
// every entry still in the list — queued and paused, oldest first;
// preparing entries are omitted. Held is the lane-level stop hold.
type QueueStateEvent struct {
	Items []QueueItem `json:"items"`
	Held  bool        `json:"held"`
}

// MessageChunkEvent is the payload of a message_chunk event: one
// streamed piece of the answer in flight. Seq is the stream's own
// increasing sequence — a client ignores a duplicate and reconnects on a
// gap rather than display incomplete text. Streaming is transient: the
// authoritative record is the committed row in the lifecycle feed.
type MessageChunkEvent struct {
	ID    string `json:"id"`
	Delta string `json:"delta"`
	Seq   int64  `json:"seq"`
}

// ErrorEvent is the payload of a transient error event: why a run
// failed when nothing durable could carry the failure. Durable failures
// arrive as lifecycle events carrying their stored rows; this frame
// never does.
type ErrorEvent struct {
	RunID   string `json:"run_id,omitempty"`
	Message string `json:"message"`
}

// SyncMessage is the payload of a sync frame: continue from the cursor the
// client last applied, or omit it for a fresh baseline. A client that
// reconnects keeps its cursor and replays what it missed.
type SyncMessage struct {
	Cursor string `json:"cursor,omitempty"`
}

// SyncSnapshotEvent answers a sync request with the authoritative
// baseline — the active thread's newest display page — and the cursor a
// client checkpoints after applying it. Page is an apitypes.ThreadPage.
type SyncSnapshotEvent struct {
	Cursor string          `json:"cursor"`
	Page   json.RawMessage `json:"page"`
}

// SyncReadyEvent ends synchronization: the committed head and the runtime
// state a live client needs. Queue and Lane replace stale runtime state;
// Prefix is the in-flight run's answer so far while its worker lives.
type SyncReadyEvent struct {
	Cursor string          `json:"cursor"`
	Queue  QueueStateEvent `json:"queue"`
	Lane   LaneStatus      `json:"lane"`
	Prefix *RunPrefix      `json:"prefix,omitempty"`
}

// RunPrefix is one in-flight run's replayable state: the answer text
// streamed so far, the last chunk sequence it includes, and every
// invocation of the run — pending ones included. UserMessageID and
// Content describe the in-flight prompt's user row; both are omitted for
// commands, before the run's start commits, and after a mid-loop
// rotation clears the user row identity.
type RunPrefix struct {
	ItemID        string                `json:"item_id"`
	UserMessageID string                `json:"user_message_id,omitempty"`
	Content       string                `json:"content,omitempty"`
	Text          string                `json:"text"`
	LastSeq       int64                 `json:"last_seq"`
	Invocations   []ToolInvocationState `json:"invocations,omitempty"`
}

// ToolInvocationState is one tool invocation of the in-flight run, keyed
// by the server-assigned invocation id. CallID is the provider call id
// the call-anchored stored tool item keys on.
type ToolInvocationState struct {
	InvocationID string `json:"invocation_id"`
	CallID       string `json:"call_id,omitempty"`
	Name         string `json:"name"`
	Args         string `json:"args"`
	Result       string `json:"result,omitempty"`
	Error        string `json:"error,omitempty"`
	Pending      bool   `json:"pending"`
}

// LifecycleBatchEvent is one committed transaction's lifecycle events
// (backend/apitypes.LifecycleEvent) plus the cursor a client checkpoints
// after applying them — the payload of both the sync_batch replay answer
// and the live lifecycle feed.
type LifecycleBatchEvent struct {
	Cursor string            `json:"cursor"`
	Events []json.RawMessage `json:"events"`
}

// SubagentTaskStartedEvent is the running pill's data for one live child
// turn: its execution id, subagent identity and name, the turn's
// initial prompt, and the resolved model.
type SubagentTaskStartedEvent struct {
	ExecutionID   string `json:"execution_id"`
	SubagentID    string `json:"subagent_id"`
	SubagentName  string `json:"subagent_name"`
	InitialPrompt string `json:"initial_prompt"`
	Model         string `json:"model"`
}

// SubagentTaskEndedEvent retires one pill entry: the turn settled (a
// report, a failure, or a stop).
type SubagentTaskEndedEvent struct {
	ExecutionID string `json:"execution_id"`
}

// StopSubagentTaskMessage is the payload of a stop_subagent_task frame:
// stop one running child turn of the bound agent.
type StopSubagentTaskMessage struct {
	ExecutionID string `json:"execution_id"`
}
