// Package threadpage builds one display page of one conversation
// thread: the projection both the thread endpoint and the lifecycle
// snapshot serve. A page is thread-scoped — the no-cursor read starts at
// the agent's active thread, and each page names the next one through an
// opaque cursor. Rows come from ListThreadPageRows as raw payloads —
// result rows are filtered out by the query, and visibility of the rest
// is decided in Go (an assistant message without text or calls is
// hidden), so the read walks keyset batches in whole raw-row groups and
// continues while the visible page is short. Tool rows are call-anchored:
// each assistant function_tool_call block becomes a tool item at the call
// position, filled with the result of one batched lookup for the batch.
// The gateway's replay projection reads the active thread separately
// (ListActiveThreadRows).
//
// Each page is answered oldest-to-newest. The cursor names a position
// inside one thread — `<thread_id>:<message_id>` for a message anchor,
// `<thread_id>:` for that thread's newest page. Walking past a thread's
// oldest visible row crosses into its predecessor: the page that
// exhausts a thread carries the divider its kind names — "New session"
// or "Compacted" — generated from the thread record whose
// previous_thread_id names the thread before it.
package threadpage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
)

// Divider labels. A boundary tells the reader which of the two chain
// growth ways produced it: a plain /new or a compaction successor.
const (
	DividerText   = "New session"
	CompactedText = "Compacted"
)

// CompactedKind is the threads.kind value a compaction successor row
// carries; everything else is a plain boundary.
const CompactedKind = "compact"

// Page read classifications. A missing agent and an unusable cursor are
// the caller's two recoverable answers; anything else is a storage
// failure. This package is backend-internal, so the backend package maps
// these to its own error surface rather than importing it back.
var (
	ErrUnknownAgent  = errors.New("agent not found")
	ErrInvalidCursor = errors.New("invalid cursor")
)

// Ava-internal message markers riding msg.Extra — the mechanism the
// pinned bridges already use for provider metadata like OpenAI's item
// phase. They are persisted in the payload and never read by a bridge:
// the journal's writer stamps them, and this package's display
// projection and the backend's replay rules consume them.
const (
	// ExtraToolError rides a tool-outcome message whose invocation
	// failed; its value is the recorded error text. The call-anchored
	// tool item carries it as the error field.
	ExtraToolError = "ava_tool_error"
	// ExtraIsSummary rides a compaction successor's seeded summary
	// message; the row's is_summary flag drives the display banding,
	// and the marker is what replay-side consumers see, because they
	// read whole messages only.
	ExtraIsSummary = "ava_is_summary"
	// ExtraSubagentResult rides a host-written subagent result row:
	// its value is map{"execution_id", "subagent", "status"}.
	ExtraSubagentResult = "ava_subagent_result"
	// ExtraParentInvocation rides a joined request's user row in a
	// task thread: its value is the parent tool invocation id.
	ExtraParentInvocation = "ava_parent_invocation"
)

// ISOTime renders a stored ms epoch as the wire's ISO string.
func ISOTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// dividerLabel maps a thread's stored kind to its boundary label.
func dividerLabel(kind string) string {
	if kind == CompactedKind {
		return CompactedText
	}
	return DividerText
}

// Divider is the display record of one thread boundary: the thread's own
// id keys it, its creation time dates it, and the caller's label names
// it (dividerLabel derives it from the thread's kind).
func Divider(threadID string, createdAt int64, label string) apitypes.ThreadMessage {
	return apitypes.ThreadMessage{
		ID:        threadID,
		Role:      apitypes.ThreadRoleDivider,
		Content:   label,
		CreatedAt: ISOTime(createdAt),
	}
}

// rawJSONValue keeps JSON verbatim and quotes anything else — a tool's
// plain-text argument stays a valid JSON value.
func rawJSONValue(s string) json.RawMessage {
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	encoded, _ := json.Marshal(s)
	return encoded
}

// CallDecl is one stored assistant message and its placement key
// (created_at, id): a tool outcome pairs with the latest declaration of
// its call id at or before the outcome's own position. RunID scopes the
// declaration to its run.
type CallDecl struct {
	RunID     string
	CreatedAt int64
	ID        string
	Msg       *schema.AgenticMessage
}

// ResolveCall returns the declaration of callID that owns an outcome at
// (at, atID) in runID: the latest declaration at or before the outcome's
// position. ok is false when no declaration qualifies.
func ResolveCall(decls []CallDecl, runID string, at int64, atID, callID string) (CallDecl, *schema.FunctionToolCall, bool) {
	var best CallDecl
	var bestCall *schema.FunctionToolCall
	found := false
	for _, d := range decls {
		if d.Msg == nil || d.RunID != runID || positionAfter(d.CreatedAt, d.ID, at, atID) {
			continue
		}
		for _, b := range d.Msg.ContentBlocks {
			if b == nil || b.FunctionToolCall == nil || b.FunctionToolCall.CallID != callID {
				continue
			}
			if !found || positionAfter(d.CreatedAt, d.ID, best.CreatedAt, best.ID) {
				found = true
				best = d
				bestCall = b.FunctionToolCall
			}
		}
	}
	return best, bestCall, found
}

// positionAfter reports whether (createdAt, id) sorts after (at, atID),
// the placement order a run's rows are written and read in.
func positionAfter(createdAt int64, id string, at int64, atID string) bool {
	if createdAt != at {
		return createdAt > at
	}
	return id > atID
}

// ToolItem builds the call-anchored display row for one declared tool
// call: the stored assistant row's id plus the call id keys it live and
// reloaded, RunID scopes live event matching to its run, and result/errText
// fill it when an outcome is known.
func ToolItem(assistantRowID, runID string, createdAt int64, call *schema.FunctionToolCall, result, errText string) apitypes.ThreadMessage {
	var errRef *string
	if errText != "" {
		errRef = &errText
	}
	return apitypes.ThreadMessage{
		ID:        assistantRowID + ":" + call.CallID,
		Role:      apitypes.ThreadRoleTool,
		Content:   "",
		CreatedAt: ISOTime(createdAt),
		RunID:     runID,
		Tool: &apitypes.ThreadTool{
			CallID: call.CallID,
			Name:   call.Name,
			Args:   rawJSONValue(call.Arguments),
			Result: result,
			Error:  errRef,
		},
	}
}

// OutcomeDisplay reads one tool-outcome message's result block: the
// call id it answers, the concatenated content text, and the recorded
// failure marker (ExtraToolError) when the invocation failed. ok is
// false when the message carries no function_tool_result block.
func OutcomeDisplay(msg *schema.AgenticMessage) (callID, result, errText string, ok bool) {
	if msg == nil {
		return "", "", "", false
	}
	var block *schema.FunctionToolResult
	for _, b := range msg.ContentBlocks {
		if b != nil && b.FunctionToolResult != nil {
			block = b.FunctionToolResult
			break
		}
	}
	if block == nil {
		return "", "", "", false
	}
	var sb strings.Builder
	for _, c := range block.Content {
		if c != nil && c.Text != nil {
			sb.WriteString(c.Text.Text)
		}
	}
	errText, _ = msg.Extra[ExtraToolError].(string)
	return block.CallID, sb.String(), errText, true
}

// DisplayRow derives the wire display rows one stored message
// contributes, oldest-first within the message — the one projection
// both committed journal events and pages serve, so live and reloaded
// rows never disagree. Error rows carry their text verbatim (msg nil).
// A user message carrying a function_tool_result block is a result row
// and never a standalone display row. An assistant message emits its
// visible text row (when non-empty) then one call-anchored tool item per
// function_tool_call block in declared order. An assistant message with
// neither text nor calls produces no row and consumes no page slot. A
// host-written user row keeps the stored text and carries the
// subagent-result marker decoded from the message's Extra.
func DisplayRow(id, runID string, msg *schema.AgenticMessage, errorText string, createdAt int64, isSummary, isHost bool) ([]apitypes.ThreadMessage, error) {
	if msg == nil {
		if errorText == "" {
			return nil, errors.New("thread row carries neither message nor error text")
		}
		return []apitypes.ThreadMessage{{
			ID:        id,
			Role:      apitypes.ThreadRoleError,
			Content:   errorText,
			CreatedAt: ISOTime(createdAt),
			IsSummary: isSummary,
		}}, nil
	}
	switch msg.Role {
	case schema.AgenticRoleTypeUser:
		for _, b := range msg.ContentBlocks {
			if b != nil && b.FunctionToolResult != nil {
				return nil, nil // result rows are joined onto their call, never standalone
			}
		}
		row := apitypes.ThreadMessage{
			ID:        id,
			CreatedAt: ISOTime(createdAt),
			IsSummary: isSummary,
		}
		if isHost {
			marker, ok := msg.Extra[ExtraSubagentResult]
			if !ok {
				return nil, fmt.Errorf("thread row %s: host row without the subagent result marker", id)
			}
			raw, err := json.Marshal(marker)
			if err != nil {
				return nil, fmt.Errorf("thread row %s: host marker: %w", id, err)
			}
			// The stored marker keeps snake_case keys; the wire shape
			// carries camelCase, so decode through the stored shape.
			var stored struct {
				ExecutionID string `json:"execution_id"`
				Subagent    string `json:"subagent"`
				Status      string `json:"status"`
			}
			if err := json.Unmarshal(raw, &stored); err != nil {
				return nil, fmt.Errorf("thread row %s: host marker: %w", id, err)
			}
			row.Role = apitypes.ThreadRoleUser
			row.Content = UserText(msg)
			row.IsHost = true
			row.SubagentResult = &apitypes.ThreadSubagentResult{
				ExecutionID: stored.ExecutionID,
				Subagent:    stored.Subagent,
				Status:      stored.Status,
			}
			return []apitypes.ThreadMessage{row}, nil
		}
		// A compaction summary is stored as a user-role continuation
		// message (a Messages request must start at a user turn), but
		// the display contract carries it as the assistant summary it
		// replaces: the web client collapses that role.
		if isSummary {
			row.Role = apitypes.ThreadRoleAssistant
			row.Content = UserText(msg)
			if row.Content == "" {
				return nil, nil
			}
			return []apitypes.ThreadMessage{row}, nil
		}
		row.Role = apitypes.ThreadRoleUser
		row.Content = UserText(msg)
		return []apitypes.ThreadMessage{row}, nil
	case schema.AgenticRoleTypeAssistant:
		rows := make([]apitypes.ThreadMessage, 0, len(msg.ContentBlocks))
		if text := AssistantText(msg); text != "" {
			rows = append(rows, apitypes.ThreadMessage{
				ID:        id,
				Role:      apitypes.ThreadRoleAssistant,
				Content:   text,
				CreatedAt: ISOTime(createdAt),
				IsSummary: isSummary,
			})
		}
		for _, b := range msg.ContentBlocks {
			if b == nil || b.FunctionToolCall == nil {
				continue
			}
			rows = append(rows, ToolItem(id, runID, createdAt, b.FunctionToolCall, "", ""))
		}
		return rows, nil
	default:
		return nil, fmt.Errorf("thread row %s: role %q is not displayable", id, msg.Role)
	}
}

// userText is the visible text of a user message's input blocks.
func UserText(msg *schema.AgenticMessage) string {
	var out strings.Builder
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		if b.UserInputText != nil {
			out.WriteString(b.UserInputText.Text)
		}
	}
	return out.String()
}

// assistantText is the visible text of an assistant message's text
// blocks, concatenated in order.
func AssistantText(msg *schema.AgenticMessage) string {
	var out strings.Builder
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		if b.AssistantGenText != nil {
			out.WriteString(b.AssistantGenText.Text)
		}
	}
	return out.String()
}

// cursor is a parsed page anchor: the thread to read and, when
// messageID is non-empty, the message inside it to read strictly older
// than.
type cursor struct {
	threadID  string
	messageID string
}

// parseCursor splits an opaque cursor into its two halves. The colon is
// required — an empty thread id is invalid.
func parseCursor(raw string) (cursor, bool) {
	threadID, messageID, ok := strings.Cut(raw, ":")
	if !ok || threadID == "" {
		return cursor{}, false
	}
	return cursor{threadID: threadID, messageID: messageID}, true
}

// Read answers one page of one thread. limit is the caller's already
// clamped visible-row budget.
func Read(ctx context.Context, queries *db.Queries, agentID, rawCursor string, limit int64) (*apitypes.ThreadPage, error) {
	threadID := ""
	previous := ""
	threadCreatedAt := int64(0)
	threadKind := ""
	beforeCreatedAt := int64(0)
	beforeBand := int64(0)
	beforeMessageID := sql.NullString{}

	if rawCursor == "" {
		// Every agent has an active thread (create-agent seeds it
		// transactionally), so the pointer read answers both existence
		// and the entry thread in one round trip.
		meta, err := queries.GetActiveThreadMeta(ctx, agentID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %q", ErrUnknownAgent, agentID)
		} else if err != nil {
			return nil, fmt.Errorf("resolve active thread for %q: %w", agentID, err)
		}
		threadID = meta.ID
		previous = meta.PreviousThreadID.String
		threadCreatedAt = meta.CreatedAt
		threadKind = meta.Kind
	} else {
		// The cursor path distinguishes an unknown agent from a foreign
		// thread or message.
		if _, err := queries.GetAgentID(ctx, agentID); errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %q", ErrUnknownAgent, agentID)
		} else if err != nil {
			return nil, fmt.Errorf("get agent %q: %w", agentID, err)
		}
		anchor, ok := parseCursor(rawCursor)
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrInvalidCursor, rawCursor)
		}
		meta, err := queries.GetThreadMeta(ctx, db.GetThreadMetaParams{
			AgentID: sql.NullString{String: agentID, Valid: true}, TaskID: sql.NullString{}, ID: anchor.threadID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %q", ErrInvalidCursor, rawCursor)
		} else if err != nil {
			return nil, fmt.Errorf("resolve thread for %q: %w", agentID, err)
		}
		threadID = anchor.threadID
		previous = meta.PreviousThreadID.String
		threadCreatedAt = meta.CreatedAt
		threadKind = meta.Kind
		if anchor.messageID != "" {
			// The anchor must be a row this thread holds -- its own or
			// one its references carry: a foreign id is an invalid
			// cursor, not an empty page. The placement key (sort
			// triple) is what the keyset read binds.
			row, err := queries.GetThreadMessageMeta(ctx, db.GetThreadMessageMetaParams{
				ID: agentID, AgentID: sql.NullString{String: agentID, Valid: true},
				ThreadID: threadID, AnchorID: anchor.messageID,
			})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("%w: %q", ErrInvalidCursor, rawCursor)
			} else if err != nil {
				return nil, fmt.Errorf("resolve cursor for %q: %w", agentID, err)
			}
			beforeCreatedAt = row.CreatedAt
			beforeBand = row.Band
			beforeMessageID = sql.NullString{String: row.ID, Valid: true}
		}
	}

	// The batched overscan: raw rows in keyset batches of limit+1, one
	// beyond the budget so a clean page proves older visible rows exist
	// in a single read. Each raw row decodes to a display group (its
	// text and/or call-anchored tool items) and result rows never enter
	// the page query. The walk accumulates whole raw-row groups,
	// newest-first, and keeps fetching while the visible page is short.
	groups := make([]decodedRow, 0)
	anchored := beforeMessageID.Valid
	anchorCreatedAt, anchorBand, anchorSeq := beforeCreatedAt, beforeBand, beforeMessageID.String
	exhausted := false
	totalItems := int64(0)
	for {
		var batch []db.ListThreadPageRowsRow
		var err error
		if anchored {
			var rows []db.ListThreadPageRowsBeforeRow
			rows, err = queries.ListThreadPageRowsBefore(ctx, db.ListThreadPageRowsBeforeParams{
				ID:              agentID,
				AgentID:         sql.NullString{String: agentID, Valid: true},
				ThreadID:        threadID,
				BeforeCreatedAt: anchorCreatedAt,
				BeforeBand:      anchorBand,
				BeforeID:        anchorSeq,
				RowLimit:        limit + 1,
			})
			batch = make([]db.ListThreadPageRowsRow, len(rows))
			for i, r := range rows {
				batch[i] = db.ListThreadPageRowsRow(r)
			}
		} else {
			batch, err = queries.ListThreadPageRows(ctx, db.ListThreadPageRowsParams{
				ID:       agentID,
				AgentID:  sql.NullString{String: agentID, Valid: true},
				ThreadID: threadID,
				RowLimit: limit + 1,
			})
		}
		if err != nil {
			return nil, fmt.Errorf("load thread for %q: %w", agentID, err)
		}
		exhausted = int64(len(batch)) <= limit
		decoded, derr := decodeBatch(ctx, queries, agentID, batch)
		if derr != nil {
			return nil, derr
		}
		groups = append(groups, decoded...)
		for _, g := range decoded {
			totalItems += int64(len(g.rows))
		}
		if n := len(batch); n > 0 {
			last := batch[n-1]
			anchored = true
			anchorCreatedAt, anchorBand, anchorSeq = last.PlacementMs, last.PlacementBand, last.PlacementSeq
		}
		if exhausted || totalItems > limit {
			break
		}
	}

	// Take whole raw-row groups for the page: never split an assistant
	// message's text and tool items across pages, since the cursor
	// anchor names its source row. A first visible group larger than
	// limit is served whole; a later group that would overflow waits for
	// the next page. Hidden raw groups consume no slot and neither count
	// toward the limit nor trigger the overflow guard.
	taken := 0
	takenItems := int64(0)
	for taken < len(groups) {
		n := int64(len(groups[taken].rows))
		if takenItems+n > limit && takenItems > 0 {
			break
		}
		takenItems += n
		taken++
		if takenItems > limit {
			break
		}
	}
	hasOlder := false
	for _, g := range groups[taken:] {
		if len(g.rows) > 0 {
			hasOlder = true
			break
		}
	}
	if !hasOlder && !exhausted {
		// The fetched batch was full, but hidden-only groups beyond the
		// taken page cannot prove an older visible row exists. Probe
		// farther back so the cursor never leads to an empty page and a
		// predecessor divider waits for the visible end of the thread.
		older, err := probeOlderVisible(ctx, queries, agentID, threadID,
			anchorCreatedAt, anchorBand, anchorSeq, limit)
		if err != nil {
			return nil, fmt.Errorf("probe older rows for %q: %w", agentID, err)
		}
		hasOlder = older
	}

	// The read is newest-first; the page answers oldest-first. The
	// boundary sits above the thread's oldest rows.
	items := make([]apitypes.ThreadMessage, 0, int(takenItems)+1)
	if !hasOlder && previous != "" {
		items = append(items, Divider(threadID, threadCreatedAt, dividerLabel(threadKind)))
	}
	oldestShownID := ""
	if taken > 0 {
		// The cursor continues strictly older than the oldest source
		// row taken — never the newest, or the walk would repeat.
		oldestShownID = groups[taken-1].sourceID
	}
	newestFirst := make([]apitypes.ThreadMessage, 0, int(takenItems))
	for i := range taken {
		rows := groups[i].rows
		for j := len(rows) - 1; j >= 0; j-- {
			newestFirst = append(newestFirst, rows[j])
		}
	}
	for i := len(newestFirst) - 1; i >= 0; i-- {
		items = append(items, newestFirst[i])
	}

	var next *string
	switch {
	case hasOlder:
		// Continue inside this thread, strictly older than the oldest
		// source row taken.
		older := threadID + ":" + oldestShownID
		next = &older
	case previous != "":
		// The thread is exhausted: its boundary is already at the
		// bottom of what the reader has, and the predecessor's newest
		// page follows.
		older := previous + ":"
		next = &older
	}

	return &apitypes.ThreadPage{
		Items:      items,
		NextCursor: next,
		ThreadID:   threadID,
	}, nil
}

// probeOlderVisible reports whether any visible raw row exists strictly
// older than the given placement key. It walks hidden-only groups without
// returning them to the caller, so Read only emits a cursor when a later
// page can actually serve a visible row.
func probeOlderVisible(ctx context.Context, queries *db.Queries, agentID, threadID string, anchorCreatedAt, anchorBand int64, anchorSeq string, limit int64) (bool, error) {
	for {
		rows, err := queries.ListThreadPageRowsBefore(ctx, db.ListThreadPageRowsBeforeParams{
			ID:              agentID,
			AgentID:         sql.NullString{String: agentID, Valid: true},
			ThreadID:        threadID,
			BeforeCreatedAt: anchorCreatedAt,
			BeforeBand:      anchorBand,
			BeforeID:        anchorSeq,
			RowLimit:        limit + 1,
		})
		if err != nil {
			return false, err
		}
		if len(rows) == 0 {
			return false, nil
		}
		for _, r := range rows {
			row := db.ListThreadPageRowsRow(r)
			if row.Error.Valid {
				display, err := DisplayRow(row.ID, row.RunID, nil, row.Error.String, row.CreatedAt, row.IsSummary != 0, false)
				if err != nil {
					return false, err
				}
				if len(display) > 0 {
					return true, nil
				}
				continue
			}
			msg, err := decodePayload(row.ID, row.Payload.String)
			if err != nil {
				return false, err
			}
			display, err := DisplayRow(row.ID, row.RunID, msg, "", row.CreatedAt, row.IsSummary != 0, row.IsHost != 0)
			if err != nil {
				return false, err
			}
			if len(display) > 0 {
				return true, nil
			}
		}
		if int64(len(rows)) <= limit {
			return false, nil
		}
		last := rows[len(rows)-1]
		anchorCreatedAt, anchorBand, anchorSeq = last.PlacementMs, last.PlacementBand, last.PlacementSeq
	}
}

// decodedRow is one stored raw row's display contribution: the source
// row id (cursor anchor) and its visible display rows, oldest-first
// within the row. An empty rows slice is a hidden raw row.
type decodedRow struct {
	sourceID string
	rows     []apitypes.ThreadMessage
}

// decodeBatch decodes one raw batch (newest-first) into per-row display
// groups and fills tool results with one ListToolResultsForCalls query
// for the whole batch. Error rows decode from the error column; result
// rows never enter a page. The returned groups follow batch order.
func decodeBatch(ctx context.Context, queries *db.Queries, agentID string, batch []db.ListThreadPageRowsRow) ([]decodedRow, error) {
	groups := make([]decodedRow, len(batch))
	runSet := make(map[string]struct{})
	callSet := make(map[string]struct{})
	toolIndex := make(map[string]*apitypes.ThreadTool) // wire item id -> tool item
	for i, r := range batch {
		groups[i].sourceID = r.ID
		if r.Error.Valid {
			rows, err := DisplayRow(r.ID, r.RunID, nil, r.Error.String, r.CreatedAt, r.IsSummary != 0, false)
			if err != nil {
				return nil, err
			}
			groups[i].rows = rows
			continue
		}
		msg, err := decodePayload(r.ID, r.Payload.String)
		if err != nil {
			return nil, err
		}
		rows, err := DisplayRow(r.ID, r.RunID, msg, "", r.CreatedAt, r.IsSummary != 0, r.IsHost != 0)
		if err != nil {
			return nil, err
		}
		groups[i].rows = rows
		if msg.Role != schema.AgenticRoleTypeAssistant {
			continue
		}
		for _, b := range msg.ContentBlocks {
			if b == nil || b.FunctionToolCall == nil {
				continue
			}
			runSet[r.RunID] = struct{}{}
			callSet[b.FunctionToolCall.CallID] = struct{}{}
		}
		for j := range groups[i].rows {
			if groups[i].rows[j].Role == apitypes.ThreadRoleTool && groups[i].rows[j].Tool != nil {
				toolIndex[groups[i].rows[j].ID] = groups[i].rows[j].Tool
			}
		}
	}
	if len(callSet) == 0 {
		return groups, nil
	}
	runJSON, err := json.Marshal(slices.Sorted(maps.Keys(runSet)))
	if err != nil {
		return nil, fmt.Errorf("marshal tool lookup runs: %w", err)
	}
	callJSON, err := json.Marshal(slices.Sorted(maps.Keys(callSet)))
	if err != nil {
		return nil, fmt.Errorf("marshal tool lookup calls: %w", err)
	}
	results, err := queries.ListToolResultsForCalls(ctx, db.ListToolResultsForCallsParams{
		AgentID: sql.NullString{String: agentID, Valid: true},
		TaskID:  sql.NullString{},
		RunIds:  string(runJSON),
		CallIds: string(callJSON),
	})
	if err != nil {
		return nil, fmt.Errorf("load tool results for page: %w", err)
	}
	hasResults := false
	for _, row := range results {
		if row.FunctionToolResultCallID.Valid {
			hasResults = true
			break
		}
	}
	if !hasResults {
		return groups, nil
	}
	// Resolve outcomes against every declaration of the batch's runs, not
	// just the rows in this batch: a duplicate call id declared again in a
	// later message must own its own outcome even when that declaration is
	// on a newer page. The lookup returns declarations and results in row
	// order, so declarations at or before each outcome are already known.
	// Only declarations present in this batch have a toolIndex entry, so
	// results owned outside it are skipped.
	allDecls := make([]CallDecl, 0)
	for _, row := range results {
		if !row.FunctionToolResultCallID.Valid {
			msg, err := decodePayload(row.ID, row.Payload.String)
			if err != nil {
				return nil, err
			}
			if msg.Role == schema.AgenticRoleTypeAssistant {
				allDecls = append(allDecls, CallDecl{
					RunID: row.RunID, CreatedAt: row.CreatedAt, ID: row.ID, Msg: msg,
				})
			}
			continue
		}
		if !row.Payload.Valid {
			return nil, fmt.Errorf("decode thread row %s: tool result row carries no payload", row.ID)
		}
		msg, err := decodePayload(row.ID, row.Payload.String)
		if err != nil {
			return nil, err
		}
		callID, result, errText, ok := OutcomeDisplay(msg)
		if !ok {
			return nil, fmt.Errorf("thread row %s: tool result row carries no function_tool_result block", row.ID)
		}
		decl, _, ok := ResolveCall(allDecls, row.RunID, row.CreatedAt, row.ID, callID)
		if !ok {
			continue
		}
		tool := toolIndex[decl.ID+":"+callID]
		if tool == nil {
			continue
		}
		tool.Result = result
		tool.Error = nil
		if errText != "" {
			errRef := errText
			tool.Error = &errRef
		}
	}
	return groups, nil
}

// decodePayload parses one stored payload into the whole Eino message.
// An undecodable payload names its row — never a silent hole.
func decodePayload(rowID, payload string) (*schema.AgenticMessage, error) {
	var msg schema.AgenticMessage
	if err := json.Unmarshal([]byte(payload), &msg); err != nil {
		return nil, fmt.Errorf("decode thread row %s: %w", rowID, err)
	}
	if err := ValidateMessage(rowID, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

// ValidateMessage rejects a message shape every consumer would panic
// on: no role, or a null content block. Storage cannot produce either,
// so a stored row that carries one is corrupt — name it instead of
// dereferencing it.
func ValidateMessage(rowID string, msg *schema.AgenticMessage) error {
	if msg == nil {
		return fmt.Errorf("thread row %s: message is null", rowID)
	}
	if msg.Role == "" {
		return fmt.Errorf("thread row %s: message carries no role", rowID)
	}
	for i, b := range msg.ContentBlocks {
		if b == nil {
			return fmt.Errorf("thread row %s: block %d is null", rowID, i)
		}
	}
	return nil
}
