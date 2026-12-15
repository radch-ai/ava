// Package threadpage builds one display page of one conversation
// thread: the projection both the thread endpoint and the lifecycle
// snapshot serve. A page is thread-scoped — the no-cursor read starts at
// the agent's active thread, and each page names the next one through an
// opaque cursor. Rows come from ListThreadPageRows as raw payloads —
// visibility is a payload fact (an assistant message without visible
// text is call structure only), so the read filters in Go: it walks
// keyset batches, drops hidden rows, and continues while the visible
// page is short. Tool rows derive their display envelope from the
// stored message and the paired assistant call of the same run. The
// gateway's replay projection reads the active thread separately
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
	// failed; its value is the recorded error text. The display
	// envelope carries it as the error field.
	ExtraToolError = "ava_tool_error"
	// ExtraIsSummary rides a compaction successor's seeded summary
	// message; the row's is_summary flag drives the display banding,
	// and the marker is what replay-side consumers see, because they
	// read whole messages only.
	ExtraIsSummary = "ava_is_summary"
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

// toolEnvelope is the display content of one tool-outcome row: one
// completed invocation, call and result in one record. Its shape is the
// UI's parse contract — ThreadContent.svelte JSON.parses it into the
// fields ToolLine wants — and its tags match the envelope the journal
// has always written, byte for byte.
type toolEnvelope struct {
	Name   string          `json:"name"`
	CallID string          `json:"callId,omitempty"`
	Args   json.RawMessage `json:"args"`
	Result string          `json:"result"`
	Error  *string         `json:"error,omitempty"`
}

// rawJSONValue keeps JSON verbatim and quotes anything else — a tool's
// plain-text argument stays a valid envelope member, exactly as the
// journal's own writer has always produced it.
func rawJSONValue(s string) json.RawMessage {
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	encoded, _ := json.Marshal(s)
	return encoded
}

// CallDecl is one stored assistant message and its placement key
// (created_at, id): a tool outcome pairs with the latest declaration of
// its call id at or before the outcome's own position.
type CallDecl struct {
	CreatedAt int64
	ID        string
	Msg       *schema.AgenticMessage
}

// CallArgs maps the call ids declared at or before the outcome at
// (at, atID) to the raw JSON arguments those declarations carried — the
// display envelope's args field, read from the paired call. A call id
// declared again by a later assistant message belongs to that later
// message, so an earlier outcome keeps its own declaration's arguments.
func CallArgs(decls []CallDecl, at int64, atID string) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	for _, d := range decls {
		if d.Msg == nil || afterPosition(d.CreatedAt, d.ID, at, atID) {
			continue
		}
		for _, b := range d.Msg.ContentBlocks {
			if b == nil || b.FunctionToolCall == nil {
				continue
			}
			if out == nil {
				out = make(map[string]json.RawMessage)
			}
			out[b.FunctionToolCall.CallID] = rawJSONValue(b.FunctionToolCall.Arguments)
		}
	}
	return out
}

// afterPosition reports whether (createdAt, id) sorts after (at, atID),
// the placement order a run's rows are written and read in.
func afterPosition(createdAt int64, id string, at int64, atID string) bool {
	if createdAt != at {
		return createdAt > at
	}
	return id > atID
}

// DisplayRow derives one wire display row from a stored message — the
// one projection both the committed journal events and this package's
// pages serve, so a live event's rows and a reloaded page never
// disagree. ok reports whether the row is visible: an assistant message
// without visible text is call structure only and never consumes a page
// slot. A user message carrying a function tool result answers as the
// tool envelope, with args from the run's paired calls; every other
// user message answers as its own text. Error rows carry their text
// verbatim (msg nil).
func DisplayRow(id string, msg *schema.AgenticMessage, errorText string, createdAt int64, isSummary bool, argsByCall map[string]json.RawMessage) (apitypes.ThreadMessage, bool, error) {
	row := apitypes.ThreadMessage{
		ID:        id,
		CreatedAt: ISOTime(createdAt),
		IsSummary: isSummary,
	}
	if msg == nil {
		if errorText == "" {
			return row, false, errors.New("thread row carries neither message nor error text")
		}
		row.Role = apitypes.ThreadRoleError
		row.Content = errorText
		return row, true, nil
	}
	switch msg.Role {
	case schema.AgenticRoleTypeUser:
		for _, b := range msg.ContentBlocks {
			if b == nil {
				continue
			}
			if b.FunctionToolResult == nil {
				continue
			}
			tool, err := toolRow(id, msg, b.FunctionToolResult, createdAt, argsByCall)
			if err != nil {
				return apitypes.ThreadMessage{}, false, err
			}
			return tool, true, nil
		}
		// A compaction summary is stored as a user-role continuation
		// message (a Messages request must start at a user turn), but
		// the display contract has always carried it as the assistant
		// summary it replaces: the web client collapses that role.
		if isSummary {
			row.Role = apitypes.ThreadRoleAssistant
			row.Content = userText(msg)
			return row, row.Content != "", nil
		}
		row.Role = apitypes.ThreadRoleUser
		row.Content = userText(msg)
		return row, true, nil
	case schema.AgenticRoleTypeAssistant:
		row.Role = apitypes.ThreadRoleAssistant
		row.Content = assistantText(msg)
		return row, row.Content != "", nil
	default:
		return apitypes.ThreadMessage{}, false, fmt.Errorf("thread row %s: role %q is not displayable", id, msg.Role)
	}
}

// toolRow builds one tool-outcome display row: the envelope JSON with the
// recorded result, the failure's error text when the invocation failed
// (the Extra marker's value), and the paired call's arguments.
func toolRow(id string, msg *schema.AgenticMessage, r *schema.FunctionToolResult, createdAt int64, argsByCall map[string]json.RawMessage) (apitypes.ThreadMessage, error) {
	var result strings.Builder
	for _, c := range r.Content {
		if c != nil && c.Text != nil {
			result.WriteString(c.Text.Text)
		}
	}
	var errRef *string
	if errText, ok := msg.Extra[ExtraToolError].(string); ok && errText != "" {
		errRef = &errText
	}
	args, ok := argsByCall[r.CallID]
	if !ok {
		args = nil // an unpaired outcome has no arguments to show
	}
	envelope, err := json.Marshal(toolEnvelope{
		Name:   r.Name,
		CallID: r.CallID,
		Args:   args,
		Result: result.String(),
		Error:  errRef,
	})
	if err != nil {
		return apitypes.ThreadMessage{}, fmt.Errorf("render tool row %s: %w", id, err)
	}
	return apitypes.ThreadMessage{
		ID:        id,
		Role:      apitypes.ThreadRoleTool,
		Content:   string(envelope),
		CreatedAt: ISOTime(createdAt),
	}, nil
}

// userText is the visible text of a user message's input blocks.
func userText(msg *schema.AgenticMessage) string {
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
func assistantText(msg *schema.AgenticMessage) string {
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
			AgentID: agentID, ID: anchor.threadID,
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
				ID: agentID, AgentID: agentID, ThreadID: threadID, AnchorID: anchor.messageID,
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
	// in a single read. Visibility is decided here — a hidden assistant
	// row never consumes a slot — so the walk continues while the
	// visible page is short, strictly older each batch. The anchors
	// name raw rows: a hidden row places like any other.
	type shownRow struct {
		row apitypes.ThreadMessage
		id  string // the stored row id — the next cursor's anchor
	}
	var shown []shownRow // newest-first
	anchored := beforeMessageID.Valid
	anchorCreatedAt, anchorBand, anchorSeq := beforeCreatedAt, beforeBand, beforeMessageID.String
	for {
		var batch []db.ListThreadPageRowsRow
		var err error
		if anchored {
			var rows []db.ListThreadPageRowsBeforeRow
			rows, err = queries.ListThreadPageRowsBefore(ctx, db.ListThreadPageRowsBeforeParams{
				ID:              agentID,
				AgentID:         agentID,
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
				AgentID:  agentID,
				ThreadID: threadID,
				RowLimit: limit + 1,
			})
		}
		if err != nil {
			return nil, fmt.Errorf("load thread for %q: %w", agentID, err)
		}
		exhausted := int64(len(batch)) <= limit
		if derr := decodeBatch(ctx, queries, agentID, batch, func(row apitypes.ThreadMessage, id string) {
			shown = append(shown, shownRow{row: row, id: id})
		}); derr != nil {
			return nil, derr
		}
		if n := len(batch); n > 0 {
			last := batch[n-1]
			anchored = true
			anchorCreatedAt, anchorBand, anchorSeq = last.PlacementMs, last.PlacementBand, last.PlacementSeq
		}
		if exhausted || int64(len(shown)) > limit {
			break
		}
	}
	hasOlder := int64(len(shown)) > limit
	if hasOlder {
		shown = shown[:limit]
	}

	// The read is newest-first; the page answers oldest-first. The
	// boundary sits above the thread's oldest rows.
	items := make([]apitypes.ThreadMessage, 0, len(shown)+1)
	if !hasOlder && previous != "" {
		items = append(items, Divider(threadID, threadCreatedAt, dividerLabel(threadKind)))
	}
	oldestShownID := ""
	if n := len(shown); n > 0 {
		// The cursor continues strictly older than the oldest row
		// answered — never the newest, or the walk would repeat.
		oldestShownID = shown[n-1].id
	}
	for i := len(shown) - 1; i >= 0; i-- {
		items = append(items, shown[i].row)
	}

	var next *string
	switch {
	case hasOlder:
		// Continue inside this thread, strictly older than the oldest
		// row answered.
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

// decodeBatch turns one raw batch into visible display rows, handing
// each to emit. Tool rows need their paired call's arguments, so the
// run's assistant payloads are fetched once per distinct run that
// carries an outcome.
func decodeBatch(ctx context.Context, queries *db.Queries, agentID string, batch []db.ListThreadPageRowsRow, emit func(apitypes.ThreadMessage, string)) error {
	decoded := make([]*schema.AgenticMessage, len(batch))
	needsArgs := make(map[string]struct{})
	for i, r := range batch {
		if r.Role == string(apitypes.ThreadRoleError) {
			decoded[i] = nil
			continue
		}
		msg, err := decodePayload(r.ID, r.Payload)
		if err != nil {
			return err
		}
		decoded[i] = msg
		for _, b := range msg.ContentBlocks {
			if b == nil {
				continue
			}
			if b.FunctionToolResult != nil {
				needsArgs[r.RunID] = struct{}{}
				break
			}
		}
	}
	argsByRun := make(map[string][]CallDecl, len(needsArgs))
	for runID := range needsArgs {
		payloads, err := queries.ListRunAssistantPayloads(ctx, db.ListRunAssistantPayloadsParams{
			AgentID: agentID,
			RunID:   runID,
		})
		if err != nil {
			return fmt.Errorf("load run calls for %q: %w", runID, err)
		}
		decls := make([]CallDecl, len(payloads))
		for i, row := range payloads {
			msg, err := decodePayload(row.ID, row.Payload)
			if err != nil {
				return err
			}
			decls[i] = CallDecl{CreatedAt: row.CreatedAt, ID: row.ID, Msg: msg}
		}
		argsByRun[runID] = decls
	}
	for i, r := range batch {
		errorText := ""
		if decoded[i] == nil {
			errorText = r.Payload // the journal's plain failure text
		}
		var argsByCall map[string]json.RawMessage
		if decls, ok := argsByRun[r.RunID]; ok {
			argsByCall = CallArgs(decls, r.CreatedAt, r.ID)
		}
		row, ok, err := DisplayRow(r.ID, decoded[i], errorText, r.CreatedAt, r.IsSummary != 0, argsByCall)
		if err != nil {
			return err
		}
		if ok {
			emit(row, r.ID)
		}
	}
	return nil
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
