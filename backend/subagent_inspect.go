package backend

// Bounded inspection of a saved subagent task: the read-only half of
// the parent's task surface, behind the `task` tool's read action. The
// task tool's result carries a task's id and status, and the report
// arrives as a host message or a wait result; this read exists for the
// optional extra look — a recent window of the child's own
// conversation, its executed tools, run status, and the saved report.
//
// The read goes straight to the task's stored rows across every thread
// on its chain. It never runs the replay projection, so a tool row
// marked elided is returned as stored rather than replaced by the
// read_tool_output placeholder: that placeholder belongs to the owner's
// own model loop, and this read already reads the child's rows directly.

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/threadpage"
)

const (
	// DefaultInspectEntries is the cursorless window: a small tail, never
	// the whole transcript.
	DefaultInspectEntries = 10
	// MaxInspectEntries is the server's entry ceiling; a larger limit is
	// clamped, not rejected.
	MaxInspectEntries = 50
	// DefaultInspectChars bounds one message, argument, result, or report.
	DefaultInspectChars = 2_000
	// MaxInspectChars is the ceiling for a caller-supplied max_chars.
	MaxInspectChars = 8_000
	// MaxInspectBytes bounds one whole result: entries, statuses, report,
	// and metadata together. A window that does not fit keeps its newest
	// entries and hands back a cursor to the rest, so nothing is lost.
	MaxInspectBytes = 24 << 10
	// InspectTruncationMarker ends every text this read cut. It is this
	// read's own marker: the stored row never carries it.
	InspectTruncationMarker = "…[truncated by inspection limit]"
	// inspectTextFloor is the smallest per-text budget the result-cap loop
	// shrinks to. Six texts at the floor stay far below MaxInspectBytes
	// even under JSON escaping, so the loop always ends bounded.
	inspectTextFloor = 64
	// maxInspectCursorBytes bounds an opaque cursor before base64 decode.
	maxInspectCursorBytes = 512
)

// ErrInvalidCursor names a cursor this task cannot resolve: malformed,
// issued for another task, or naming a row that no longer exists. It is
// never resolved to a neighbouring row.
var ErrInvalidCursor = errors.New("invalid cursor")

// SubagentTaskWindow is one read's bounded request. Zero values select
// the server defaults; oversized values are clamped.
type SubagentTaskWindow struct {
	Cursor   string
	Limit    int
	MaxChars int
}

// SubagentTaskInspection is one window of a task's saved work.
type SubagentTaskInspection struct {
	TaskID  string              `json:"task_id"`
	Entries []SubagentTaskEntry `json:"entries"`
	// Cursor names the oldest returned entry; empty when the window
	// reaches the task's first entry.
	Cursor string `json:"cursor,omitempty"`
	// Latest is the newest run's recorded outcome.
	Latest SubagentTaskLatest `json:"latest"`
	// Running says the task has a live child turn now.
	Running bool `json:"running"`
	// ReportPending says the newest turn ended and its report is on its
	// way to the parent.
	ReportPending bool `json:"report_pending,omitempty"`
	// Truncated marks a result this read reduced: entries dropped to fit
	// the result cap, or any entry text cut to max_chars.
	Truncated bool `json:"truncated,omitempty"`
	// TruncatedReport marks a saved report cut to max_chars.
	TruncatedReport bool `json:"truncated_report,omitempty"`
}

// LiveTask is one child task as the liveness read sees it: a running
// child turn, or a report not yet delivered. The list shape is the task
// id, subagent and running flag; SubagentID is the task's recorded
// subagent, so the list can be scoped to the calling turn's enabled set
// like every by-id read, and is never serialized.
type LiveTask struct {
	TaskID     string `json:"task_id"`
	Subagent   string `json:"subagent"`
	SubagentID string `json:"-"`
	Running    bool   `json:"running"`
}

// TaskLiveness is the in-memory registry half the shared read consults:
// whether a task is live is never read from the database.
type TaskLiveness interface {
	LiveTasks(agentID string) []LiveTask
	TaskState(taskID string) (running, reportPending bool)
}

// SubagentTaskList is the no-id read's answer: the calling agent's live
// tasks and the reports not yet delivered.
type SubagentTaskList struct {
	Tasks []LiveTask `json:"tasks"`
}

// SubagentTaskEntry is one stored row as the parent may see it.
type SubagentTaskEntry struct {
	Kind string `json:"kind"` // user | assistant | summary | tool | error
	// Content is the row's text for conversation kinds.
	Content string `json:"content,omitempty"`
	// ToolName, Args, and Result are set on tool entries: the recorded
	// call and its outcome, as stored.
	ToolName string `json:"name,omitempty"`
	Args     string `json:"args,omitempty"`
	Result   string `json:"result,omitempty"`
	Error    string `json:"error,omitempty"`
	// Unconfirmed marks a dispatched tool call with no recorded outcome —
	// neither success nor proof the tool did not run.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
	// Status is the entry's run state, when one is recorded.
	Status string `json:"status,omitempty"`
	// Truncated marks text this read cut; the stored row is unchanged.
	Truncated bool `json:"truncated,omitempty"`
}

// SubagentTaskLatest is the newest run's recorded outcome.
type SubagentTaskLatest struct {
	Status string `json:"status,omitempty"`
	Report string `json:"report,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// GetSubagentTaskOwner resolves a task's subagent under the calling
// agent's authority alone. The shared read has no subagent from the
// model's call, so it learns the task first and checks the recorded
// subagent against the run's enabled set itself. An unknown id and a
// foreign caller are the same not-found outcome.
func (s *RunService) GetSubagentTaskOwner(ctx context.Context, taskID, callingAgentID string) (string, error) {
	return s.taskOwnerOf(ctx, taskID, callingAgentID)
}

// InspectSubagentTask reads one owner-scoped window of a task's saved
// conversation across its whole thread chain. The ownership guard is
// the same one task runs use: (task id, calling agent, target
// subagent); an unknown task and a mismatch are the same not-found
// outcome. No private row is read before that check. One backward
// keyset scan over the task's stored rows and tool intents builds every
// window — the cursorless read and a cursor's read are the same code
// path — so a long task never loads its whole chain to answer one read.
func (s *RunService) InspectSubagentTask(ctx context.Context, taskID, callingAgentID, subagentID string,
	window SubagentTaskWindow) (*SubagentTaskInspection, error) {
	// The cursor names a row, never a query: validate it before anything is
	// loaded, so a malformed or foreign cursor costs no read at all.
	before := inspectFromNewest
	anchorID := ""
	if window.Cursor != "" {
		var err error
		anchorID, err = decodeInspectCursor(taskID, window.Cursor)
		if err != nil {
			return nil, err
		}
	}
	if _, err := ownedTask(ctx, s.queries, taskID, callingAgentID, subagentID); err != nil {
		return nil, err
	}
	if anchorID != "" {
		// The anchor must name an entry of this task that still exists;
		// resolve its current stamp so a moved row keeps the cursor valid.
		createdAt, err := s.queries.GetTaskInspectAnchor(ctx, db.GetTaskInspectAnchorParams{
			AnchorID: anchorID,
			TaskID:   taskID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInvalidCursor
		} else if err != nil {
			return nil, fmt.Errorf("validate inspection cursor: %w", err)
		}
		before = inspectAnchor{createdAt: createdAt, id: anchorID}
	}
	runs, err := s.queries.ListSubagentTaskRuns(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("load subagent task runs: %w", err)
	}
	statuses := make(map[int64]string, len(runs))
	for _, run := range runs {
		statuses[run.RunID] = run.State
	}
	limit, maxChars := inspectBounds(window)
	page, err := s.scanInspectEntries(ctx, taskID, statuses, before, limit)
	if err != nil {
		return nil, err
	}
	dropped := false
	start := 0
	for {
		out := inspectWindow(page.entries, page.keys, runs, taskID, start, maxChars, page.hasOlder)
		out.Truncated = out.Truncated || dropped
		encoded, _ := json.Marshal(out)
		if len(encoded) <= MaxInspectBytes {
			return out, nil
		}
		// The newest entries are the point of the read: drop the oldest
		// first and leave a cursor to them, then shrink the per-text
		// budget. At the floor the result is bounded by construction.
		if len(out.Entries) > 1 {
			start++
			dropped = true
			continue
		}
		if maxChars <= inspectTextFloor {
			return out, nil
		}
		if maxChars /= 2; maxChars < inspectTextFloor {
			maxChars = inspectTextFloor
		}
	}
}

// inspectWindow shapes one result from the pristine window entries: the
// saved report and reason and every entry text are cut to maxChars, the
// cursor is part of the measured result, and the stored rows are never
// touched.
func inspectWindow(entries []SubagentTaskEntry, keys []inspectAnchor, runs []db.ListSubagentTaskRunsRow,
	taskID string, start, maxChars int, hasOlder bool) *SubagentTaskInspection {
	out := &SubagentTaskInspection{TaskID: taskID, Latest: inspectLatest(runs), Entries: []SubagentTaskEntry{}}
	if out.Latest.Report != "" {
		out.Latest.Report, out.TruncatedReport = truncateInspectText(out.Latest.Report, maxChars)
	}
	// A failure reason is diagnostic text like the report and rides the
	// same per-text budget; its marker is the cut signal.
	out.Latest.Reason, _ = truncateInspectText(out.Latest.Reason, maxChars)
	if len(entries) > start {
		out.Entries = make([]SubagentTaskEntry, len(entries)-start)
		copy(out.Entries, entries[start:])
		for i := range out.Entries {
			if truncateInspectEntry(&out.Entries[i], maxChars) {
				out.Truncated = true
			}
		}
		if start > 0 || hasOlder {
			out.Cursor = encodeInspectCursor(taskID, keys[start].id)
		}
	}
	return out
}

// inspectBounds clamps one request to the server's entry and text caps.
func inspectBounds(window SubagentTaskWindow) (limit, maxChars int) {
	limit = window.Limit
	if limit <= 0 {
		limit = DefaultInspectEntries
	}
	if limit > MaxInspectEntries {
		limit = MaxInspectEntries
	}
	maxChars = window.MaxChars
	if maxChars <= 0 {
		maxChars = DefaultInspectChars
	}
	if maxChars > MaxInspectChars {
		maxChars = MaxInspectChars
	}
	return limit, maxChars
}

// inspectAnchor is one entry's position in the store's monotonic order.
type inspectAnchor struct {
	createdAt int64
	id        string
}

// inspectFromNewest sorts after every recorded stamp and id: the
// cursorless read's starting position, so the latest window and a
// cursor's window are the same backward scan.
var inspectFromNewest = inspectAnchor{createdAt: math.MaxInt64, id: "\xff"}

// inspectAfter reports whether a sorts after b in the store's ascending
// (stamp, id) order — the same position comparison the SQL keyset uses.
func inspectAfter(a, b inspectAnchor) bool {
	if a.createdAt != b.createdAt {
		return a.createdAt > b.createdAt
	}
	return a.id > b.id
}

// inspectScanBatch is the size of the backward scan's keyset pages.
const inspectScanBatch int64 = 64

// inspectPage is what the backward scan collected: the newest entries
// up to the requested limit, in display order (oldest first) with each
// entry's placement key, and whether older entries remain before the
// window.
type inspectPage struct {
	entries  []SubagentTaskEntry
	keys     []inspectAnchor
	hasOlder bool
}

// inspectOutcome is one scanned tool-outcome row whose call name and
// arguments still resolve from the task's recorded declarations: the
// scan reads backward, so the lookup runs once for the whole window.
type inspectOutcome struct {
	index     int
	runID     string
	createdAt int64
	rowID     string
	callID    string
}

// scanInspectEntries walks one task's stored rows and tool intents
// backward from before, merging the two streams by the
// store's stamp order and keeping the newest limit entries the parent
// may see. A dispatched call whose outcome was never recorded keeps its
// intent row and surfaces at its own position, marked unconfirmed —
// never as success, never as proof the tool did not run. Nothing beyond
// the window's neighbourhood is read.
func (s *RunService) scanInspectEntries(ctx context.Context, taskID string,
	statuses map[int64]string, before inspectAnchor, limit int) (*inspectPage, error) {
	rowPos, intentPos := before, before
	var rowBuf []db.ListTaskChainRowsRow
	var intentBuf []db.ListSubagentTaskIntentsRow
	rowDone, intentDone := false, false

	nextRow := func() (db.ListTaskChainRowsRow, bool, error) {
		if len(rowBuf) == 0 {
			if rowDone {
				return db.ListTaskChainRowsRow{}, false, nil
			}
			buf, err := s.queries.ListTaskChainRows(ctx, db.ListTaskChainRowsParams{
				TaskID:          sql.NullString{String: taskID, Valid: true},
				BeforeCreatedAt: rowPos.createdAt,
				BeforeID:        rowPos.id,
				RowLimit:        inspectScanBatch,
			})
			if err != nil {
				return db.ListTaskChainRowsRow{}, false, fmt.Errorf("load subagent task rows: %w", err)
			}
			if len(buf) == 0 {
				rowDone = true
				return db.ListTaskChainRowsRow{}, false, nil
			}
			rowBuf = buf
		}
		row := rowBuf[0]
		rowBuf = rowBuf[1:]
		rowPos = inspectAnchor{createdAt: row.CreatedAt, id: row.ID}
		return row, true, nil
	}
	nextIntent := func() (db.ListSubagentTaskIntentsRow, bool, error) {
		if len(intentBuf) == 0 {
			if intentDone {
				return db.ListSubagentTaskIntentsRow{}, false, nil
			}
			buf, err := s.queries.ListSubagentTaskIntents(ctx, db.ListSubagentTaskIntentsParams{
				TaskID:             taskID,
				BeforeStartedMs:    intentPos.createdAt,
				BeforeInvocationID: intentPos.id,
				RowLimit:           inspectScanBatch,
			})
			if err != nil {
				return db.ListSubagentTaskIntentsRow{}, false, fmt.Errorf("load subagent task intents: %w", err)
			}
			if len(buf) == 0 {
				intentDone = true
				return db.ListSubagentTaskIntentsRow{}, false, nil
			}
			intentBuf = buf
		}
		intent := intentBuf[0]
		intentBuf = intentBuf[1:]
		intentPos = inspectAnchor{createdAt: intent.StartedMs, id: intent.InvocationID}
		return intent, true, nil
	}

	// The two streams merge in descending stamp order, so an outcome row
	// is always seen before the intent that dispatched it. The intent
	// query excludes calls whose outcome row already exists anywhere in
	// the task; the same-page recorded set still covers an outcome that
	// commits between the two reads. Both key the invocation identity,
	// never run plus call id alone: repeated provider call ids are
	// distinct dispatches.
	var (
		entries  []SubagentTaskEntry
		keys     []inspectAnchor
		outcomes []inspectOutcome
		recorded = make(map[string]struct{})
	)
	row, rowOK, err := nextRow()
	if err != nil {
		return nil, err
	}
	intent, intentOK, err := nextIntent()
	if err != nil {
		return nil, err
	}
	for len(entries) <= limit {
		if !rowOK && !intentOK {
			break
		}
		rowKey := inspectAnchor{createdAt: row.CreatedAt, id: row.ID}
		intentKey := inspectAnchor{createdAt: intent.StartedMs, id: intent.InvocationID}
		if rowOK && (!intentOK || !inspectAfter(intentKey, rowKey)) {
			cur := row
			row, rowOK, err = nextRow()
			if err != nil {
				return nil, err
			}
			entry, ok, outcome, err := inspectRowEntry(cur, statuses, recorded)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if outcome != nil {
				outcome.index = len(entries)
				outcomes = append(outcomes, *outcome)
			}
			entries = append(entries, entry)
			keys = append(keys, rowKey)
			continue
		}
		cur := intent
		intent, intentOK, err = nextIntent()
		if err != nil {
			return nil, err
		}
		if _, ok := recorded[cur.InvocationID]; ok {
			continue
		}
		entries = append(entries, SubagentTaskEntry{
			Kind: "tool", ToolName: cur.Name, Args: cur.Args,
			Status: statuses[cur.RunID], Unconfirmed: true,
		})
		keys = append(keys, intentKey)
	}
	hasOlder := len(entries) > limit
	if hasOlder {
		entries = entries[:limit]
		keys = keys[:limit]
		kept := outcomes[:0]
		for _, o := range outcomes {
			if o.index < limit {
				kept = append(kept, o)
			}
		}
		outcomes = kept
	}
	// The scan collected newest first; the window is oldest first.
	slices.Reverse(entries)
	slices.Reverse(keys)
	for i := range outcomes {
		outcomes[i].index = len(entries) - 1 - outcomes[i].index
	}
	if err := s.resolveInspectCalls(ctx, taskID, entries, outcomes); err != nil {
		return nil, err
	}
	return &inspectPage{entries: entries, keys: keys, hasOlder: hasOlder}, nil
}

// inspectRowEntry shapes one stored row for the parent — the same rules
// the display projection applies. An assistant row with no text exists
// only to carry a call group (its tool entries come from the outcome
// rows), so it is skipped; a tool outcome carries no call name or
// arguments of its own and resolves after the scan. recorded names every
// invocation id that has an outcome row, so the intent read can tell an
// unconfirmed call from a settled one even when a provider reuses call ids.
func inspectRowEntry(row db.ListTaskChainRowsRow, statuses map[int64]string,
	recorded map[string]struct{}) (SubagentTaskEntry, bool, *inspectOutcome, error) {
	runID, _ := strconv.ParseInt(row.RunID, 10, 64)
	entry := SubagentTaskEntry{Status: statuses[runID]}
	if row.Error.Valid {
		entry.Kind = "error"
		entry.Content = row.Error.String
		return entry, true, nil, nil
	}
	msg, err := decodeMessage(row.ID, row.Payload.String)
	if err != nil {
		return SubagentTaskEntry{}, false, nil, err
	}
	switch {
	case row.IsSummary != 0:
		entry.Kind = "summary"
		entry.Content = threadpage.UserText(msg)
	case msg.Role == schema.AgenticRoleTypeUser:
		if callID, result, errText, ok := threadpage.OutcomeDisplay(msg); ok {
			entry.Kind = "tool"
			entry.Result = result
			entry.Error = errText
			if invocationID, ok := msg.Extra[ExtraToolInvocation].(string); ok && invocationID != "" {
				recorded[invocationID] = struct{}{}
			}
			return entry, true, &inspectOutcome{runID: row.RunID, createdAt: row.CreatedAt, rowID: row.ID, callID: callID}, nil
		}
		entry.Kind = "user"
		entry.Content = threadpage.UserText(msg)
	case msg.Role == schema.AgenticRoleTypeAssistant:
		text := threadpage.AssistantText(msg)
		if text == "" {
			return SubagentTaskEntry{}, false, nil, nil
		}
		entry.Kind = "assistant"
		entry.Content = text
	default:
		return SubagentTaskEntry{}, false, nil, nil
	}
	return entry, true, nil, nil
}

// resolveInspectCalls fills each scanned tool outcome's call name and
// arguments from the task's recorded declarations, through the same
// run-scoped lookup the display page uses: declarations accrue in row
// order, so an outcome pairs with the latest declaration at or before
// its own position, exactly as replay does.
func (s *RunService) resolveInspectCalls(ctx context.Context, taskID string,
	entries []SubagentTaskEntry, outcomes []inspectOutcome) error {
	if len(outcomes) == 0 {
		return nil
	}
	runSet := make(map[string]struct{}, len(outcomes))
	callSet := make(map[string]struct{}, len(outcomes))
	for _, o := range outcomes {
		runSet[o.runID] = struct{}{}
		callSet[o.callID] = struct{}{}
	}
	runJSON, err := json.Marshal(slices.Sorted(maps.Keys(runSet)))
	if err != nil {
		return fmt.Errorf("marshal tool lookup runs: %w", err)
	}
	callJSON, err := json.Marshal(slices.Sorted(maps.Keys(callSet)))
	if err != nil {
		return fmt.Errorf("marshal tool lookup calls: %w", err)
	}
	rows, err := s.queries.ListToolResultsForCalls(ctx, db.ListToolResultsForCallsParams{
		AgentID: sql.NullString{},
		TaskID:  sql.NullString{String: taskID, Valid: true},
		RunIds:  string(runJSON),
		CallIds: string(callJSON),
	})
	if err != nil {
		return fmt.Errorf("load subagent task tool declarations: %w", err)
	}
	decls := make([]threadpage.CallDecl, 0, len(rows))
	for _, row := range rows {
		if row.FunctionToolResultCallID.Valid {
			continue
		}
		msg, err := decodeMessage(row.ID, row.Payload.String)
		if err != nil {
			return err
		}
		if msg.Role == schema.AgenticRoleTypeAssistant {
			decls = append(decls, threadpage.CallDecl{
				RunID: row.RunID, CreatedAt: row.CreatedAt, ID: row.ID, Msg: msg,
			})
		}
	}
	for _, o := range outcomes {
		_, call, found := threadpage.ResolveCall(decls, o.runID, o.createdAt, o.rowID, o.callID)
		if !found {
			return fmt.Errorf("tool outcome %q pairs with no earlier call (row %s)", o.callID, o.rowID)
		}
		entries[o.index].ToolName = call.Name
		entries[o.index].Args = call.Arguments
	}
	return nil
}

// inspectLatest reports the newest run's recorded outcome.
func inspectLatest(runs []db.ListSubagentTaskRunsRow) SubagentTaskLatest {
	if len(runs) == 0 {
		return SubagentTaskLatest{}
	}
	last := runs[len(runs)-1]
	latest := SubagentTaskLatest{Status: last.State}
	if last.FinalReport.Valid {
		latest.Report = last.FinalReport.String
	}
	if last.Reason.Valid {
		latest.Reason = last.Reason.String
	}
	return latest
}

// truncateInspectEntry cuts one entry's texts to maxChars. The stored
// row is never touched: this is the returned copy only.
func truncateInspectEntry(entry *SubagentTaskEntry, maxChars int) bool {
	var cut bool
	entry.Content, cut = truncateInspectText(entry.Content, maxChars)
	entry.Truncated = entry.Truncated || cut
	entry.ToolName, cut = truncateInspectText(entry.ToolName, maxChars)
	entry.Truncated = entry.Truncated || cut
	entry.Args, cut = truncateInspectText(entry.Args, maxChars)
	entry.Truncated = entry.Truncated || cut
	entry.Result, cut = truncateInspectText(entry.Result, maxChars)
	entry.Truncated = entry.Truncated || cut
	entry.Error, cut = truncateInspectText(entry.Error, maxChars)
	entry.Truncated = entry.Truncated || cut
	return entry.Truncated
}

// truncateInspectText cuts one text to maxChars characters and appends the
// read's marker. It reports whether it cut. max_chars counts runes, not
// bytes: a multi-byte message gets the same number of characters whatever
// its encoding.
func truncateInspectText(s string, maxChars int) (string, bool) {
	if maxChars <= 0 || utf8.RuneCountInString(s) <= maxChars {
		return s, false
	}
	keep := maxChars - utf8.RuneCountInString(InspectTruncationMarker)
	if keep < 0 {
		keep = 0
	}
	end := 0
	for kept := 0; kept < keep && end < len(s); kept++ {
		_, size := utf8.DecodeRuneInString(s[end:])
		end += size
	}
	return s[:end] + InspectTruncationMarker, true
}

// encodeInspectCursor renders one entry's id as an opaque string bound
// to its task. The cursor intentionally omits the row stamp: a saved
// joined row can move while it still exists, and validation resolves
// the id's current placement. The model never computes a cursor; it
// reuses one this read issued.
func encodeInspectCursor(taskID, rowID string) string {
	raw := taskID + "\x00" + rowID
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeInspectCursor reads back one cursor and binds it to its task. A
// malformed cursor and another task's cursor are the same refusal.
func decodeInspectCursor(taskID, cursor string) (string, error) {
	if cursor == "" || len(cursor) > maxInspectCursorBytes {
		return "", ErrInvalidCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", ErrInvalidCursor
	}
	parts := strings.Split(string(raw), "\x00")
	if len(parts) != 2 || parts[0] != taskID || parts[1] == "" {
		return "", ErrInvalidCursor
	}
	return parts[1], nil
}

// InspectSource is the durable half the shared read consults:
// *RunService satisfies it.
type InspectSource interface {
	GetSubagentTaskOwner(ctx context.Context, taskID, callingAgentID string) (string, error)
	InspectSubagentTask(ctx context.Context, taskID, callingAgentID, subagentID string,
		window SubagentTaskWindow) (*SubagentTaskInspection, error)
}

// ReadSubagentTask answers one `task` read action. A call without a
// task id lists the calling agent's live and undelivered-outcome tasks
// scoped to the run's enabled subagents, from the liveness registry
// alone; a call with a task id reads the owner-scoped inspection and
// adds its liveness flags. The task's recorded subagent is checked
// against the same enabled set: a task whose subagent is not enabled in
// this run is refused, never read. Nothing is claimed and no event is
// emitted.
func ReadSubagentTask(ctx context.Context, source InspectSource, liveness TaskLiveness,
	callingAgentID string, enabledSubagentIDs []string, taskID string, window SubagentTaskWindow) (any, error) {
	if taskID == "" {
		visible := make([]LiveTask, 0)
		if liveness != nil {
			for _, task := range liveness.LiveTasks(callingAgentID) {
				if slices.Contains(enabledSubagentIDs, task.SubagentID) {
					visible = append(visible, task)
				}
			}
		}
		return &SubagentTaskList{Tasks: visible}, nil
	}
	if len(window.Cursor) > maxInspectCursorBytes {
		return nil, fmt.Errorf("subagent task %q: cursor exceeds %d bytes", taskID, maxInspectCursorBytes)
	}
	subagentID, err := source.GetSubagentTaskOwner(ctx, taskID, callingAgentID)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(enabledSubagentIDs, subagentID) {
		return nil, fmt.Errorf("subagent task %q: %w", taskID, ErrSubagentUnavailable)
	}
	out, err := source.InspectSubagentTask(ctx, taskID, callingAgentID, subagentID, window)
	if err != nil {
		return nil, err
	}
	if liveness != nil {
		out.Running, out.ReportPending = liveness.TaskState(taskID)
	}
	return out, nil
}
