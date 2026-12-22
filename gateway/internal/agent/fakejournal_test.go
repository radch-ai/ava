package agent

// An in-memory lifecycle journal for unit tests that exercise queue and
// recorder mechanics without storage: item transitions, journal positions,
// and the drafts each commit carried are recorded so a test can assert
// what a transition actually wrote.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

// fakeWrite is one committed row batch, as a test observes it.
type fakeWrite struct {
	AgentID string
	ItemID  string
	Kind    string
	Drafts  []backend.ThreadMessageDraft
	Rows    []apitypes.ThreadMessage
}

type fakeItem struct {
	agentID       string
	id            string
	kind          string
	content       string
	model         *apitypes.ModelEntry
	state         string
	threadID      string
	userMessageID string
	seq           int64
}

type fakeInvocation struct {
	callID string
	name   string
	args   string
}

type fakeJournal struct {
	mu        sync.Mutex
	history   string
	heads     map[string]int64
	events    map[string][]apitypes.LifecycleEvent
	items     map[string]*fakeItem
	starts    map[string]fakeInvocation
	writes    []fakeWrite
	handOvers [][]backend.SubagentTask
	nextSeq   int64

	// Failure injection, per operation.
	failAccept   error
	failStart    error
	failAppend   error
	failTool     error
	failFinish   error
	failSwitch   error
	failShake    error
	failSnapshot error
}

func newFakeJournal() *fakeJournal {
	return &fakeJournal{
		history: "hist",
		heads:   make(map[string]int64),
		events:  make(map[string][]apitypes.LifecycleEvent),
		items:   make(map[string]*fakeItem),
		starts:  make(map[string]fakeInvocation),
	}
}

func fakeKey(agentID, itemID string) string { return agentID + "/" + itemID }

// appendLocked records one event and advances the agent's head.
func (f *fakeJournal) appendLocked(agentID, itemID string, ev apitypes.LifecycleEvent) *backend.JournalBatch {
	f.heads[agentID]++
	ev.Pos = f.heads[agentID]
	ev.BatchEnd = true
	f.events[agentID] = append(f.events[agentID], ev)
	return &backend.JournalBatch{
		Cursor: backend.FormatCursor(f.history, ev.Pos),
		Events: []apitypes.LifecycleEvent{ev},
	}
}

func (f *fakeJournal) AcceptItem(_ context.Context, agentID, itemID, content, kind string, model *apitypes.ModelEntry) (*backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failAccept != nil {
		return nil, f.failAccept
	}
	f.items[fakeKey(agentID, itemID)] = &fakeItem{
		agentID: agentID, id: itemID, kind: kind, content: content, model: model, state: "accepted",
		seq: f.nextSeq,
	}
	f.nextSeq++
	return f.appendLocked(agentID, itemID, apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleItemAccepted, ItemID: itemID, ItemKind: kind, Content: content,
	}), nil
}

func (f *fakeJournal) UpdateAcceptedItem(_ context.Context, agentID, itemID, content, kind string, model *apitypes.ModelEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	item := f.items[fakeKey(agentID, itemID)]
	if item == nil || item.state != "accepted" {
		return errors.New("item is not accepted")
	}
	item.content = content
	item.kind = kind
	item.model = model
	return nil
}

func (f *fakeJournal) LatestPromptModel(_ context.Context, agentID string) (*apitypes.ModelEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var latest *fakeItem
	for _, item := range f.items {
		if item.agentID != agentID || item.kind != "prompt" || item.threadID == "" {
			continue
		}
		if latest == nil || item.seq > latest.seq {
			latest = item
		}
	}
	if latest == nil {
		return nil, nil
	}
	return latest.model, nil
}

func (f *fakeJournal) StartItem(_ context.Context, agentID, itemID string, _ *apitypes.ProviderProtocol,
	resolvedModel *apitypes.ModelEntry) (*backend.ItemStart, *backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStart != nil {
		return nil, nil, f.failStart
	}
	item := f.items[fakeKey(agentID, itemID)]
	if item == nil || item.state != "accepted" {
		return nil, nil, errors.New("item is not accepted")
	}
	item.state = "started"
	item.threadID = "thread-" + agentID
	if item.kind == "prompt" && resolvedModel != nil {
		item.model = resolvedModel
	}
	ev := apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleItemStarted, ItemID: itemID, ItemKind: item.kind, ThreadID: item.threadID,
	}
	start := &backend.ItemStart{}
	if item.kind == "prompt" {
		item.userMessageID = "user-" + itemID
		start.UserMessageID = item.userMessageID
		row := apitypes.ThreadMessage{ID: item.userMessageID, Role: apitypes.ThreadRoleUser, Content: item.content}
		ev.UserMessageID = item.userMessageID
		ev.Rows = []apitypes.ThreadMessage{row}
	}
	return start, f.appendLocked(agentID, itemID, ev), nil
}

func (f *fakeJournal) RecordToolStarted(_ context.Context, agentID, itemID, invocationID, callID, name, args string) (*backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failTool != nil {
		return nil, f.failTool
	}
	f.starts[fakeKey(agentID, itemID)+"/"+invocationID] = fakeInvocation{
		callID: callID, name: name, args: args,
	}
	return f.appendLocked(agentID, itemID, apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleToolStarted, ItemID: itemID,
		InvocationID: invocationID, CallID: callID, ToolName: name, ToolArgs: args,
	}), nil
}

func (f *fakeJournal) RecordToolFinishedWithHandOver(ctx context.Context, agentID, itemID, invocationID, result string, errText *string, tasks []backend.SubagentTask) (*backend.JournalBatch, error) {
	f.mu.Lock()
	f.handOvers = append(f.handOvers, append([]backend.SubagentTask(nil), tasks...))
	f.mu.Unlock()
	return f.RecordToolFinished(ctx, agentID, itemID, invocationID, result, errText)
}

func (f *fakeJournal) handOverFinishes() [][]backend.SubagentTask {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]backend.SubagentTask(nil), f.handOvers...)
}

func (f *fakeJournal) RecordToolFinished(_ context.Context, agentID, itemID, invocationID, result string, errText *string) (*backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failTool != nil {
		return nil, f.failTool
	}
	item := f.items[fakeKey(agentID, itemID)]
	threadID := "thread-" + agentID
	if item != nil {
		threadID = item.threadID
	}
	startKey := fakeKey(agentID, itemID) + "/" + invocationID
	start, ok := f.starts[startKey]
	if !ok {
		start = fakeInvocation{callID: invocationID, name: invocationID}
	}
	delete(f.starts, startKey)
	args := json.RawMessage(start.args)
	if !json.Valid(args) {
		encoded, _ := json.Marshal(start.args)
		args = encoded
	}
	row := apitypes.ThreadMessage{
		ID:        "assistant-" + itemID + ":" + start.callID,
		RunID:     itemID,
		Role:      apitypes.ThreadRoleTool,
		Content:   "",
		CreatedAt: "2026-11-21T00:00:00.000Z",
		Tool: &apitypes.ThreadTool{
			CallID: start.callID,
			Name:   start.name,
			Args:   args,
			Result: result,
			Error:  errText,
		},
	}
	f.writes = append(f.writes, fakeWrite{AgentID: agentID, ItemID: itemID, Kind: apitypes.LifecycleToolFinished,
		Rows: []apitypes.ThreadMessage{row}})
	return f.appendLocked(agentID, itemID, apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleToolFinished, ItemID: itemID, ThreadID: threadID,
		InvocationID: invocationID, CallID: start.callID, ToolName: start.name,
		ToolResult: result, ToolError: errText,
		Rows: []apitypes.ThreadMessage{row},
	}), nil
}

func (f *fakeJournal) StartHostItem(_ context.Context, agentID, itemID string, _ *apitypes.ProviderProtocol,
	msgs []backend.ThreadMessageDraft, _ []backend.SubagentTask) (*backend.ItemStart, *backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStart != nil {
		return nil, nil, f.failStart
	}
	item := f.items[fakeKey(agentID, itemID)]
	if item == nil || item.state != "accepted" {
		return nil, nil, errors.New("item is not accepted")
	}
	item.state = "started"
	item.threadID = "thread-" + agentID
	rows := fakeDraftRows(msgs)
	return &backend.ItemStart{}, f.appendLocked(agentID, itemID, apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleItemStarted, ItemID: itemID, ItemKind: item.kind, ThreadID: item.threadID, Rows: rows,
	}), nil
}

func (f *fakeJournal) AppendHostMessages(ctx context.Context, agentID, itemID string,
	msgs []backend.ThreadMessageDraft, _ []backend.SubagentTask) (*backend.JournalBatch, error) {
	return f.AppendItemMessages(ctx, agentID, itemID, msgs)
}

func (f *fakeJournal) CancelAcceptedHostItem(_ context.Context, agentID, itemID string) (*backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	item := f.items[fakeKey(agentID, itemID)]
	if item == nil || item.state != "accepted" {
		return nil, errors.New("item is not accepted")
	}
	if item.kind != "host" {
		return nil, errors.New("item is not a host item")
	}
	item.state = "cancelled"
	return f.appendLocked(agentID, itemID, apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleItemFinished, ItemID: itemID, ItemKind: item.kind,
		Outcome: apitypes.ItemCancelled, Reason: "no subagent results to deliver",
	}), nil
}

func (f *fakeJournal) AppendItemMessages(_ context.Context, agentID, itemID string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failAppend != nil {
		return nil, f.failAppend
	}
	rows := fakeDraftRows(msgs)
	f.writes = append(f.writes, fakeWrite{AgentID: agentID, ItemID: itemID,
		Kind: apitypes.LifecycleMessageCommitted, Drafts: msgs, Rows: rows})
	return f.appendLocked(agentID, itemID, apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleMessageCommitted, ItemID: itemID, Rows: rows,
	}), nil
}

func (f *fakeJournal) FinishItem(_ context.Context, agentID, itemID, outcome, reason string, msgs []backend.ThreadMessageDraft) (*backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failFinish != nil {
		return nil, f.failFinish
	}
	item := f.items[fakeKey(agentID, itemID)]
	if item == nil || item.state != "started" {
		return nil, errors.New("item is not started")
	}
	item.state = outcome
	rows := fakeDraftRows(msgs)
	f.writes = append(f.writes, fakeWrite{AgentID: agentID, ItemID: itemID,
		Kind: apitypes.LifecycleItemFinished, Drafts: msgs, Rows: rows})
	return f.appendLocked(agentID, itemID, apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleItemFinished, ItemID: itemID, ItemKind: item.kind,
		ThreadID: item.threadID, Rows: rows, Outcome: outcome, Reason: reason,
	}), nil
}

func (f *fakeJournal) ExecuteThreadSwitch(_ context.Context, agentID, itemID string) (*backend.ActivatedThread, *backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSwitch != nil {
		return nil, nil, f.failSwitch
	}
	item := f.items[fakeKey(agentID, itemID)]
	if item == nil || item.state != "started" {
		return nil, nil, errors.New("item is not started")
	}
	item.state = apitypes.ItemCompleted
	previous := "thread-" + agentID
	f.heads[agentID]++
	changed := apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleThreadChanged, ItemID: itemID, ItemKind: item.kind,
		ThreadID: "thread-new-" + itemID, PreviousThreadID: previous,
		Divider: &apitypes.ThreadMessage{ID: "thread-new-" + itemID, Role: apitypes.ThreadRoleDivider, Content: "New session"},
		Pos:     f.heads[agentID],
	}
	f.heads[agentID]++
	done := apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleItemFinished, ItemID: itemID, ItemKind: item.kind,
		ThreadID: changed.ThreadID, Outcome: apitypes.ItemCompleted,
		Pos: f.heads[agentID], BatchEnd: true,
	}
	f.events[agentID] = append(f.events[agentID], changed, done)
	return &backend.ActivatedThread{ID: changed.ThreadID, PreviousID: previous},
		&backend.JournalBatch{Cursor: backend.FormatCursor(f.history, done.Pos),
			Events: []apitypes.LifecycleEvent{changed, done}}, nil
}

func (f *fakeJournal) ShakeThreadContext(_ context.Context, agentID, itemID string) (int, *backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failShake != nil {
		return 0, nil, f.failShake
	}
	item := f.items[fakeKey(agentID, itemID)]
	if item == nil || item.state != "started" {
		return 0, nil, errors.New("item is not started")
	}
	item.state = apitypes.ItemCompleted
	f.writes = append(f.writes, fakeWrite{AgentID: agentID, ItemID: itemID, Kind: apitypes.LifecycleItemFinished})
	return 0, f.appendLocked(agentID, itemID, apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleItemFinished, ItemID: itemID, ItemKind: item.kind,
		ThreadID: item.threadID, Outcome: apitypes.ItemCompleted,
	}), nil
}

func (f *fakeJournal) ShakeAgentContext(_ context.Context, _ string) (int, error) {
	return 0, nil
}

func (f *fakeJournal) RotateThreadCompacted(_ context.Context, agentID, tagItemID, summary string) (*backend.ActivatedThread, *backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	item := f.items[fakeKey(agentID, tagItemID)]
	if item == nil || item.state != "accepted" {
		return nil, nil, errors.New("item is not accepted")
	}
	if summary == "" {
		return nil, nil, errors.New("empty summary")
	}
	return &backend.ActivatedThread{ID: tagItemID + "-successor", PreviousID: "thread-" + agentID},
		f.appendLocked(agentID, tagItemID, apitypes.LifecycleEvent{
			Kind: apitypes.LifecycleThreadChanged, ItemID: tagItemID, ItemKind: item.kind,
			ThreadID: tagItemID + "-successor", PreviousThreadID: "thread-" + agentID,
		}), nil
}

// RotateThreadMidRun mirrors the real rotation's contract on the
// in-memory store: only a running prompt rotates, the successor
// inherits the retained tail as references derived from the item's own
// recorded writes, and one refresh event carries a minimal page.
func (f *fakeJournal) RotateThreadMidRun(_ context.Context, agentID, itemID, summary string,
	retain backend.MidRunRetainMode) (*backend.ActivatedThread, *backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	item := f.items[fakeKey(agentID, itemID)]
	if item == nil || item.state != "started" || item.kind != "prompt" {
		return nil, nil, errors.New("item is not a running prompt")
	}
	if summary == "" {
		return nil, nil, errors.New("empty summary")
	}
	type row struct {
		role          schema.AgenticRoleType
		content       string
		declaresCalls bool
	}
	var rows []row
	for _, w := range f.writesFor(itemID) {
		for _, d := range w.Drafts {
			// The real rotation retains from the last assistant row whose
			// payload declares calls. Every model-written row has a
			// payload now, the terminal answer included.
			if d.Message == nil {
				continue // an error row never carries calls
			}
			rows = append(rows, row{role: d.Message.Role, content: fakeText(d.Message),
				declaresCalls: len(functionToolCalls(d.Message)) > 0})
		}
	}
	if retain == backend.RetainLatestBatch {
		from := -1
		for i := len(rows) - 1; i >= 0; i-- {
			if rows[i].role == schema.AgenticRoleTypeAssistant && rows[i].declaresCalls {
				from = i
				break
			}
		}
		if from < 0 {
			return nil, nil, errors.New("no complete assistant/tool batch to retain")
		}
		rows = rows[from:]
	}
	if len(rows) == 0 {
		return nil, nil, errors.New("retained no rows")
	}
	successor := itemID + "-midsuccessor"
	previous := item.threadID
	item.threadID = successor
	page := []apitypes.ThreadMessage{{
		ID: successor, Role: apitypes.ThreadRoleDivider, Content: "Compacted",
	}}
	page = append(page, apitypes.ThreadMessage{
		ID: successor + "-summary", Role: apitypes.ThreadRoleAssistant, Content: summary,
	})
	for i, r := range rows {
		page = append(page, apitypes.ThreadMessage{
			ID: itemID + "-ref-" + strconv.Itoa(i), Role: apitypes.ThreadRole(r.role), Content: r.content,
		})
	}
	return &backend.ActivatedThread{ID: successor, PreviousID: previous}, f.appendLocked(agentID, itemID, apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleConversationRefresh, ItemID: itemID, ItemKind: "prompt",
		ThreadID: successor, PreviousThreadID: previous,
		Page: &apitypes.ThreadPage{Items: page, ThreadID: successor},
	}), nil
}

func (f *fakeJournal) ExecuteCompaction(_ context.Context, agentID, itemID, summary string) (*backend.ActivatedThread, *backend.JournalBatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	item := f.items[fakeKey(agentID, itemID)]
	if item == nil || item.state != "started" {
		return nil, nil, errors.New("item is not started")
	}
	if summary == "" {
		return nil, nil, errors.New("empty summary")
	}
	item.state = apitypes.ItemCompleted
	f.writes = append(f.writes, fakeWrite{AgentID: agentID, ItemID: itemID, Kind: apitypes.LifecycleItemFinished})
	return &backend.ActivatedThread{ID: itemID + "-successor"}, f.appendLocked(agentID, itemID, apitypes.LifecycleEvent{
		Kind: apitypes.LifecycleItemFinished, ItemID: itemID, ItemKind: item.kind,
		ThreadID: item.threadID, Outcome: apitypes.ItemCompleted,
	}), nil
}

func (f *fakeJournal) ReplayAfter(_ context.Context, agentID, historyID string, afterPos int64, limit int) (*backend.JournalPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if historyID != f.history {
		return nil, fmt.Errorf("replay journal: %w", backend.ErrReplayForeign)
	}
	if head := f.heads[agentID]; afterPos > head {
		return nil, fmt.Errorf("replay journal: %w", backend.ErrReplayAhead)
	}
	page := &backend.JournalPage{}
	for _, ev := range f.events[agentID] {
		if ev.Pos > afterPos && len(page.Events) < limit {
			raw, err := json.Marshal(ev)
			if err != nil {
				return nil, err
			}
			page.Events = append(page.Events, raw)
			page.LastPos = ev.Pos
		}
	}
	return page, nil
}

func (f *fakeJournal) JournalStatus(_ context.Context, agentID string) (string, int64, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.history, f.heads[agentID], 0, nil
}

func (f *fakeJournal) SyncSnapshot(_ context.Context, agentID string, _ int64) (*backend.SyncSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSnapshot != nil {
		return nil, f.failSnapshot
	}
	return &backend.SyncSnapshot{
		Cursor: backend.FormatCursor(f.history, f.heads[agentID]),
		Page:   &apitypes.ThreadPage{Items: []apitypes.ThreadMessage{}},
	}, nil
}

// writesFor returns the recorded row batches for one item.
func (f *fakeJournal) writesFor(itemID string) []fakeWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeWrite
	for _, w := range f.writes {
		if w.ItemID == itemID {
			out = append(out, w)
		}
	}
	return out
}

// fakeDraftRows derives one draft batch's wire rows the way the real
// journal's display projection does, reduced to the shapes the lane
// tests read: each draft's message role and its visible text, an error
// draft's failure text. The envelope derivation the real projection
// performs lives in the backend; its consumers are pinned there.
func fakeDraftRows(msgs []backend.ThreadMessageDraft) []apitypes.ThreadMessage {
	rows := make([]apitypes.ThreadMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.Message == nil {
			rows = append(rows, apitypes.ThreadMessage{ID: m.ID, Role: apitypes.ThreadRoleError, Content: m.ErrorText})
			continue
		}
		rows = append(rows, apitypes.ThreadMessage{ID: m.ID, Role: fakeRole(m.Message), Content: fakeText(m.Message)})
	}
	return rows
}

// fakeRole maps one message role onto its wire row role.
func fakeRole(msg *schema.AgenticMessage) apitypes.ThreadRole {
	if msg.Role == schema.AgenticRoleTypeAssistant {
		return apitypes.ThreadRoleAssistant
	}
	return apitypes.ThreadRoleUser
}

// fakeText is one message's visible text: assistant text blocks or user
// input text.
func fakeText(msg *schema.AgenticMessage) string {
	if msg.Role == schema.AgenticRoleTypeAssistant {
		return assistantText(msg)
	}
	return userText(msg)
}
