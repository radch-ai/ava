package backend

// The lifecycle journal: durable item bookkeeping plus the ordered feed
// every subscribed device replays. The message and thread tables stay
// the conversation's source of truth; this file records which admitted
// item produced which committed rows, in which order, so a device that
// missed frames — or missed a whole process lifetime — is told what
// happened instead of inferring it.
//
// Every mutator here owns one transaction: the conversation rows, the
// item transition, the journal append, and the coordinates update commit
// together or not at all. Item identity is stable from admission
// (`AcceptItem`) through settlement (`FinishItem`), and the transition
// guards live in the SQL predicates, so a second terminal write is a
// no-op by construction and recovery is idempotent.
//
// Publication is the gateway's half: these methods return the events
// they committed, in position order, and the gateway enqueues them after
// the commit.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/threadpage"
)

// Cursor shape: a version tag, the database's lifecycle-history
// identity, and the last applied journal position. Clients treat it as
// opaque; the gateway validates shape, history, and retention bounds.
const cursorVersion = "v1"

// FormatCursor renders the opaque cursor for one history position.
func FormatCursor(historyID string, pos int64) string {
	return fmt.Sprintf("%s:%s:%d", cursorVersion, historyID, pos)
}

// ParseCursor checks a cursor's shape and returns its two coordinates.
// It says nothing about whether this database retains the position —
// ReplayAfter owns that check.
func ParseCursor(raw string) (historyID string, pos int64, ok bool) {
	rest, found := strings.CutPrefix(raw, cursorVersion+":")
	if !found {
		return "", 0, false
	}
	historyID, posText, found := strings.Cut(rest, ":")
	if !found || historyID == "" {
		return "", 0, false
	}
	pos, err := strconv.ParseInt(posText, 10, 64)
	if err != nil || pos < 0 {
		return "", 0, false
	}
	return historyID, pos, true
}

// Replay classifications: a cursor this database can never resume from.
// All three send the client to the snapshot path.
var (
	ErrReplayExpired = errors.New("cursor predates retained history")
	ErrReplayAhead   = errors.New("cursor is ahead of committed history")
	ErrReplayForeign = errors.New("cursor belongs to another journal history")
)

// Item state-machine violations: the caller asked for a transition the
// item's recorded state does not allow.
var (
	errItemNotAccepted   = errors.New("item is not accepted")
	errItemNotStarted    = errors.New("item is not started")
	errItemDuplicate     = errors.New("item id is already in use")
	errInvocationNotOpen = errors.New("tool invocation is not open")
)

// Retention knobs. Package variables so tests can shrink them; the
// production budget is 10,000 recent journal entries per agent, pruned
// after every 100 appended events.
var (
	journalRetainPerAgent int64 = 10_000
	journalPruneEvery           = 100
)

// maxReplayPageRows bounds one replay read. Real batches hold one or two
// events and the replay limit is a hundred, so a page that grows past this
// without meeting a batch boundary means the journal's batch markers are
// corrupt — fail instead of extending forever.
const maxReplayPageRows = 1000

// Admission kinds, as stored in queue_items.kind.
const (
	itemKindPrompt    = "prompt"
	itemKindNewThread = "new_thread"
	itemKindShake     = "shake"
	itemKindCompact   = "compact"
	// ItemKindHost is the queue-item kind of a host-started run: the
	// item carries pending subagent results in place of a prompt.
	ItemKindHost = "host"
)

// threadKindNew is the threads.kind value a plain /new boundary writes;
// a compaction successor writes threadpage.CompactedKind instead.
const threadKindNew = "new"

// restartReason explains every outcome recovery assigns.
const restartReason = "service_restart"

// interruptedNotice is the display row a started item gets when the
// service died mid-run: the outcome is unknown, so nothing is
// fabricated beyond the notice itself.
const interruptedNotice = "interrupted by service restart"

// JournalBatch is one committed transaction's lifecycle events, in
// position order, with the cursor a client checkpoints after applying
// all of them.
type JournalBatch struct {
	Cursor string
	Events []apitypes.LifecycleEvent
}

// ItemStart is what starting an item committed: for a prompt, the user
// row's id ("" for commands).
type ItemStart struct {
	UserMessageID string
}

// JournalPage is one bounded replay answer: complete transaction batches
// after the requested position, payloads verbatim from the journal — the
// same bytes that were committed. A client asks again from LastPos, the
// page's final position; the page itself does not promise what remains.
type JournalPage struct {
	Events  []json.RawMessage
	LastPos int64
}

// SyncSnapshot is the authoritative baseline a fresh or unusable cursor
// recovers from: the cursor at the committed head and the active
// thread's newest display page, read in one transaction.
type SyncSnapshot struct {
	Cursor string
	Page   *apitypes.ThreadPage
}

// nextStamp mints a row timestamp strictly above every row written so
// far. Caller holds persistMu.
func (s *RunService) nextStamp() int64 {
	now := time.Now().UnixMilli()
	if now <= s.lastPersistedMs {
		now = s.lastPersistedMs + 1
	}
	return now
}

// commitTx commits the caller's transaction and, on a failed commit that
// the store nevertheless applied, resyncs the writer's watermark from
// storage so later batches never mint timestamps at or below committed
// rows.
func (s *RunService) commitTx(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		if max, rerr := s.queries.MaxThreadCreatedAt(context.Background()); rerr == nil && max > s.lastPersistedMs {
			s.lastPersistedMs = max
		}
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// persistTx is one transaction on the shared writer lock: beginPersist
// takes the lock and mints the stamp, commit commits, release rolls
// back whatever is left and unlocks. Both writers use it — the agent
// journal below and the subagent task sink (subagent_tasks.go) — so
// every conversation row shares one stamp sequence and one watermark.
type persistTx struct {
	svc   *RunService
	tx    *sql.Tx
	qtx   *db.Queries
	stamp int64
}

// beginPersist takes the writer lock and opens the transaction. The
// caller pairs every begin with release.
func (s *RunService) beginPersist(ctx context.Context, label string) (*persistTx, error) {
	s.persistMu.Lock()
	stamp := s.nextStamp()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		s.persistMu.Unlock()
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	return &persistTx{svc: s, tx: tx, qtx: s.queries.WithTx(tx), stamp: stamp}, nil
}

// release rolls back an uncommitted transaction (a no-op after a
// successful commit) and unlocks the writer.
func (p *persistTx) release() {
	_ = p.tx.Rollback()
	p.svc.persistMu.Unlock()
}

// commit commits the transaction, resyncing the watermark when the
// store applied a commit it nevertheless reported as failed.
func (p *persistTx) commit() error { return p.svc.commitTx(p.tx) }

// taskTx runs one subagent task transaction: the shared shell alone.
// Task rows never append lifecycle events or touch an agent's journal
// coordinates, so there is nothing to read back on an ambiguous
// commit — the invocation fails and settlement is the caller's.
// body performs the writes; an error abandons the transaction.
func (s *RunService) taskTx(ctx context.Context, label string, body func(qtx *db.Queries, stamp int64) error) error {
	p, err := s.beginPersist(ctx, label)
	if err != nil {
		return err
	}
	defer p.release()
	if err := body(p.qtx, p.stamp); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	return p.commit()
}

// journalTx runs one journaling transaction: it owns the writer lock,
// the stamp, the transaction, rollback on error, the ambiguous-commit
// readback, and retention accounting. body performs the domain writes
// and returns the batch appendEvents committed — or nil to abandon the
// transaction as a no-op (an idempotent repeat). It may advance
// s.lastPersistedMs directly: a watermark ahead of a rolled-back commit
// is harmless, because stamps must rise, not stay dense.
func journalTx(ctx context.Context, s *RunService, agentID, label string,
	body func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error)) (*JournalBatch, error) {
	p, err := s.beginPersist(ctx, label)
	if err != nil {
		return nil, err
	}
	defer p.release()
	qtx := p.qtx
	preHead, _, err := s.agentCoords(ctx, qtx, agentID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	batch, err := body(qtx, p.stamp, preHead)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	if batch == nil {
		// Nothing committed: the deferred rollback discards the
		// transaction and the caller sees the no-op it asked for.
		return nil, nil
	}
	if err := p.commit(); err != nil {
		// An ambiguous commit is re-read before classification: events
		// past the pre-call head mean the transaction applied, so the
		// result is rebuilt from the recorded state and reported as the
		// success it became. The read runs under the writer lock this
		// transaction still holds.
		applied := s.readbackBatch(ctx, agentID, preHead)
		if applied == nil {
			return nil, fmt.Errorf("%s: %w", label, err)
		}
		batch = applied
	}

	s.afterJournalCommit(ctx, agentID, len(batch.Events))
	return batch, nil
}

// writeHandOverRows writes the parent delivery rows and hands over the named
// child task runs inside the caller's transaction: a failing hand-over fails
// the whole write, so delivery and end states commit together or not at all.
func (s *RunService) writeHandOverRows(ctx context.Context, qtx *db.Queries, owner threadOwner, threadID string,
	stampMs int64, msgs []ThreadMessageDraft, tasks []SubagentTask) ([]apitypes.ThreadMessage, error) {
	rows, err := s.insertRows(ctx, qtx, owner, threadID, stampMs, msgs)
	if err != nil {
		return nil, err
	}
	if len(tasks) > 0 {
		if err := handOverTaskRuns(ctx, qtx, tasks); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// insertRows writes drafts into one thread inside the caller's
// transaction: either every row becomes visible or none does. The
// owner names the thread's conversation owner (an agent or a subagent
// task). Empty ids are minted here; a supplied id is the caller's
// claim about a stored row and is used verbatim. Each row gets a
// strictly rising millisecond timestamp from the batch's stamp, so a
// run's rows always sort in the order they were written. The
// committed rows are returned in display shape, the identity events
// carry.
//
// Structure is the read path's contract, so validation rejects a draft
// the replay or display projection would treat as corruption before any
// write: a role the sink never stores, an assistant message with
// unnamed or repeated calls, or a tool outcome whose call id no earlier
// assistant row of the same run declared.
func (s *RunService) insertRows(ctx context.Context, qtx *db.Queries, owner threadOwner, threadID string, stampMs int64, drafts []ThreadMessageDraft) ([]apitypes.ThreadMessage, error) {
	agentCol, taskCol := owner.cols()
	// The subagent-result marker and the host flag are two halves of one
	// row identity: a host row is a user message carrying the marker,
	// and no other row carries it.
	for i, m := range drafts {
		marked := false
		if m.Message != nil {
			_, marked = m.Message.Extra[ExtraSubagentResult]
		}
		if m.IsHost {
			if m.Message == nil || m.Message.Role != schema.AgenticRoleTypeUser {
				return nil, fmt.Errorf("draft %d: host rows must be user messages", i)
			}
			if !marked {
				return nil, fmt.Errorf("draft %d: host row without the subagent result marker", i)
			}
		} else if marked {
			return nil, fmt.Errorf("draft %d: subagent result marker on a non-host row", i)
		}
	}
	// The summary marker is the compaction seed's identity: a draft
	// carrying it may land only in a compact-kind thread, so no other
	// writer can forge the row that range detection and display banding
	// key on. Checked once, before any write.
	for _, m := range drafts {
		if !m.IsSummary {
			continue
		}
		meta, err := qtx.GetThreadMeta(ctx, db.GetThreadMetaParams{AgentID: agentCol, TaskID: taskCol, ID: threadID})
		if err != nil {
			return nil, fmt.Errorf("summary draft: resolve thread %s: %w", threadID, err)
		}
		if meta.Kind != threadpage.CompactedKind {
			return nil, fmt.Errorf("summary rows may only seed a compaction successor, not thread %s (kind %s)", threadID, meta.Kind)
		}
		break
	}

	ids := make([]string, len(drafts))
	stamps := make([]int64, len(drafts))
	seen := make(map[string]struct{}, len(drafts))
	for i, m := range drafts {
		id := m.ID
		if id == "" {
			id = uuid.NewString()
		} else if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("draft %d: duplicate row id %q", i, id)
		}
		seen[id] = struct{}{}
		ids[i] = id
		stamps[i] = stampMs + int64(i)
	}

	// One ordered walk validates the batch and accumulates each run's
	// declared calls: a tool outcome checks its id against exactly the
	// rows earlier than it — the run's committed assistant rows plus
	// this batch's own earlier drafts. Only runs a tool outcome names
	// are loaded.
	runs := make(map[string]*draftRun)
	for i, m := range drafts {
		if m.Message == nil {
			continue
		}
		// The shape check precedes every block walk: a null block
		// would panic the pairing scan below.
		if err := threadpage.ValidateMessage(fmt.Sprintf("draft %d", i), m.Message); err != nil {
			return nil, err
		}
		resultBlocks := 0
		for _, b := range m.Message.ContentBlocks {
			if b == nil || b.FunctionToolResult == nil {
				continue
			}
			resultBlocks++
			if b.FunctionToolResult.CallID == "" {
				return nil, fmt.Errorf("draft %d: tool outcome without call id", i)
			}
		}
		if resultBlocks > 1 {
			return nil, fmt.Errorf("draft %d: multiple function_tool_result blocks", i)
		}
		if resultBlocks > 0 && m.Message.Role != schema.AgenticRoleTypeUser {
			return nil, fmt.Errorf("draft %d: role %q cannot carry a function_tool_result block", i, m.Message.Role)
		}
		if resultBlocks == 1 {
			if _, ok := runs[m.RunID]; !ok {
				run, err := loadDraftRun(ctx, qtx, owner, m.RunID)
				if err != nil {
					return nil, err
				}
				runs[m.RunID] = run
			}
		}
	}
	for i, m := range drafts {
		if m.Message == nil {
			if m.ErrorText == "" {
				return nil, fmt.Errorf("draft %d: error row without text", i)
			}
			continue
		}
		if m.ErrorText != "" {
			return nil, fmt.Errorf("draft %d: error text on a message row", i)
		}
		// Call blocks carry their shape contract on every role; only an
		// earlier assistant row's declaration satisfies an outcome.
		calls, err := declaredCallIDs(m.Message)
		if err != nil {
			return nil, fmt.Errorf("draft %d: %w", i, err)
		}
		switch m.Message.Role {
		case schema.AgenticRoleTypeAssistant:
			if run := runs[m.RunID]; run != nil {
				for _, id := range calls {
					run.declared[id] = struct{}{}
				}
				run.calls.inBatch = append(run.calls.inBatch, threadpage.CallDecl{
					RunID: m.RunID, CreatedAt: stamps[i], ID: ids[i], Msg: m.Message,
				})
			}
		case schema.AgenticRoleTypeUser:
			for _, b := range m.Message.ContentBlocks {
				if b.FunctionToolResult == nil {
					continue
				}
				if b.FunctionToolResult.CallID == "" {
					return nil, fmt.Errorf("draft %d: tool outcome without call id", i)
				}
				if _, ok := runs[m.RunID].declared[b.FunctionToolResult.CallID]; !ok {
					return nil, fmt.Errorf("draft %d: tool outcome %q pairs with no earlier call of run %s",
						i, b.FunctionToolResult.CallID, m.RunID)
				}
			}
		default:
			return nil, fmt.Errorf("draft %d: role %q is not a storable message", i, m.Message.Role)
		}
	}

	for i, m := range drafts {
		params := db.InsertThreadMessageParams{
			ID:        ids[i],
			AgentID:   agentCol,
			TaskID:    taskCol,
			ThreadID:  threadID,
			RunID:     m.RunID,
			CreatedAt: stamps[i],
			IsSummary: boolInt(m.IsSummary),
			IsHost:    boolInt(m.IsHost),
		}
		if m.Message != nil {
			raw, err := json.Marshal(m.Message)
			if err != nil {
				return nil, fmt.Errorf("marshal draft %d: %w", i, err)
			}
			params.Payload = sql.NullString{String: string(raw), Valid: true}
			for _, b := range m.Message.ContentBlocks {
				if b == nil || b.FunctionToolResult == nil {
					continue
				}
				params.FunctionToolResultCallID = sql.NullString{
					String: b.FunctionToolResult.CallID, Valid: true,
				}
				break
			}
		} else {
			params.Error = sql.NullString{String: m.ErrorText, Valid: true}
		}
		if err := qtx.InsertThreadMessage(ctx, params); err != nil {
			return nil, fmt.Errorf("insert row %d: %w", i, err)
		}
	}
	sources := make(map[string]*callSources, len(runs))
	for runID, run := range runs {
		sources[runID] = run.calls
	}
	return displayRows(drafts, ids, stamps, sources)
}

// draftRun is one run's declared-call state as a batch's validation
// walk sees it: the run's committed assistant messages plus the batch's
// own earlier assistant drafts, and the call ids they declare.
type draftRun struct {
	calls    *callSources
	declared map[string]struct{}
}

// loadDraftRun loads one run's committed assistant messages and the
// call ids they declare — the pairing a tool outcome validates against
// and the call declarations its live display row resolves from.
func loadDraftRun(ctx context.Context, qtx *db.Queries, owner threadOwner, runID string) (*draftRun, error) {
	calls, err := loadRunCalls(ctx, qtx, owner, runID)
	if err != nil {
		return nil, err
	}
	declared := make(map[string]struct{})
	for _, decl := range calls.committed {
		ids, err := declaredCallIDs(decl.Msg)
		if err != nil {
			return nil, fmt.Errorf("run %s: %w", runID, err)
		}
		for _, id := range ids {
			declared[id] = struct{}{}
		}
	}
	return &draftRun{calls: calls, declared: declared}, nil
}

// appendEvents writes one transaction's lifecycle events: positions are
// allocated from the agent's committed head, the payload is the fully
// hydrated wire event, and the last event carries the batch boundary.
// Caller holds persistMu and runs the same transaction.
func (s *RunService) appendEvents(ctx context.Context, qtx *db.Queries, agentID, itemID string, head, createdMs int64, events []apitypes.LifecycleEvent) (*JournalBatch, error) {
	pos := head
	for i := range events {
		pos++
		events[i].Pos = pos
		events[i].BatchEnd = i == len(events)-1
		payload, err := json.Marshal(events[i])
		if err != nil {
			return nil, fmt.Errorf("marshal event %d: %w", i, err)
		}
		var outcome sql.NullString
		if events[i].Outcome != "" {
			outcome = sql.NullString{String: events[i].Outcome, Valid: true}
		}
		if err := qtx.InsertLifecycleEvent(ctx, db.InsertLifecycleEventParams{
			AgentID:   agentID,
			Pos:       pos,
			ItemID:    itemID,
			Kind:      events[i].Kind,
			BatchEnd:  boolInt(events[i].BatchEnd),
			Payload:   string(payload),
			CreatedMs: createdMs,
			Outcome:   outcome,
		}); err != nil {
			return nil, fmt.Errorf("insert event %d: %w", i, err)
		}
	}
	if err := qtx.ReplaceAgentSyncHead(ctx, db.ReplaceAgentSyncHeadParams{
		HeadPos: pos,
		AgentID: agentID,
	}); err != nil {
		return nil, fmt.Errorf("advance head: %w", err)
	}
	return &JournalBatch{Cursor: FormatCursor(s.historyID, pos), Events: events}, nil
}

// boolInt renders a boolean for the journal's 0/1 column.
func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// afterJournalCommit counts appended events toward retention and, at the
// threshold, prunes this agent's journal. Caller holds persistMu; a
// pruning failure is maintenance noise, never the caller's failure.
func (s *RunService) afterJournalCommit(ctx context.Context, agentID string, events int) {
	if s.appendCounts == nil {
		s.appendCounts = make(map[string]int)
	}
	s.appendCounts[agentID] += events
	if s.appendCounts[agentID] < journalPruneEvery {
		return
	}
	s.appendCounts[agentID] = 0
	if err := s.pruneJournalLocked(ctx, agentID); err != nil {
		s.logger.Warn().Err(err).Str("agent_id", agentID).
			Msg("prune lifecycle journal")
	}
}

// AcceptItem records one admitted submission under its stable item id and
// journals the acceptance. Admission is durable before the gateway
// exposes the item, so a crash here leaves a known item recovery cancels.
func (s *RunService) AcceptItem(ctx context.Context, agentID, itemID, content, kind string, model *apitypes.ModelEntry) (*JournalBatch, error) {
	switch kind {
	case itemKindPrompt, itemKindNewThread, itemKindShake, itemKindCompact, ItemKindHost:
	default:
		return nil, fmt.Errorf("accept item: unknown kind %q", kind)
	}
	var modelJSON sql.NullString
	if model != nil {
		encoded, err := json.Marshal(model)
		if err != nil {
			return nil, fmt.Errorf("accept item: marshal model: %w", err)
		}
		modelJSON = sql.NullString{String: string(encoded), Valid: true}
	}

	batch, err := journalTx(ctx, s, agentID, "accept item",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			inUse, err := qtx.ItemIDInThreadUse(ctx, db.ItemIDInThreadUseParams{
				AgentID: agentOwner(agentID).agentCol(),
				RunID:   itemID,
				ID:      itemID,
			})
			if err != nil {
				return nil, fmt.Errorf("check item id in thread: %w", err)
			}
			if inUse {
				return nil, errItemDuplicate
			}
			if err := qtx.InsertQueueItem(ctx, db.InsertQueueItemParams{
				ID:         itemID,
				AgentID:    agentID,
				Kind:       kind,
				Content:    content,
				Model:      modelJSON,
				AcceptedMs: stamp,
			}); err != nil {
				return nil, err
			}
			return s.appendEvents(ctx, qtx, agentID, itemID, head, stamp, []apitypes.LifecycleEvent{{
				Kind:      apitypes.LifecycleItemAccepted,
				ItemID:    itemID,
				ItemKind:  kind,
				Content:   content,
				Model:     model,
				CreatedAt: threadpage.ISOTime(stamp),
			}})
		})
	if errors.Is(err, errItemDuplicate) || (err != nil && api.IsUniqueConstraint(err)) {
		return nil, errItemDuplicate
	}
	return batch, err
}

// LatestPromptModel returns the concrete model selection recorded
// when the newest prompt started for one agent (including a resolved
// default), or nil when no prompt started with a recorded model.
func (s *RunService) LatestPromptModel(ctx context.Context, agentID string) (*apitypes.ModelEntry, error) {
	raw, err := s.queries.LatestStartedPromptModel(ctx, agentID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read latest prompt model: %w", err)
	}
	if !raw.Valid || raw.String == "" {
		return nil, nil
	}
	var entry apitypes.ModelEntry
	if err := json.Unmarshal([]byte(raw.String), &entry); err != nil {
		return nil, fmt.Errorf("decode latest prompt model: %w", err)
	}
	if entry.ID == "" || entry.ProviderID == "" {
		return nil, nil
	}
	return &entry, nil
}

// UpdateAcceptedItem replaces an accepted item's content, kind, and model
// before its start. It emits no lifecycle event: the edited prompt is
// observed by StartItem and its committed user row.
func (s *RunService) UpdateAcceptedItem(ctx context.Context, agentID, itemID, content, kind string, model *apitypes.ModelEntry) error {
	switch kind {
	case itemKindPrompt, itemKindNewThread, itemKindShake, itemKindCompact:
	default:
		return fmt.Errorf("update accepted item: unknown kind %q", kind)
	}
	var modelJSON sql.NullString
	if model != nil {
		encoded, err := json.Marshal(model)
		if err != nil {
			return fmt.Errorf("update accepted item: marshal model: %w", err)
		}
		modelJSON = sql.NullString{String: string(encoded), Valid: true}
	}

	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("update accepted item: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	n, err := s.queries.WithTx(tx).UpdateAcceptedQueueItem(ctx, db.UpdateAcceptedQueueItemParams{
		Content: content,
		Kind:    kind,
		Model:   modelJSON,
		AgentID: agentID,
		ID:      itemID,
	})
	if err != nil {
		return fmt.Errorf("update accepted item: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("update accepted item: %s: %w", itemID, errItemNotAccepted)
	}
	if err := s.commitTx(tx); err != nil {
		return s.reconcileAcceptedUpdate(ctx, agentID, itemID, content, kind, modelJSON, err)
	}
	return nil
}

// reconcileAcceptedUpdate resolves an ambiguous commit for the edit
// path: an applied update is recorded as success when the stored row
// already carries the requested accepted content, kind, and model;
// otherwise the original commit error stands. The readback uses the
// caller's context so a draining shutdown is not held past its timeout.
func (s *RunService) reconcileAcceptedUpdate(ctx context.Context, agentID, itemID, content, kind string, modelJSON sql.NullString, commitErr error) error {
	item, err := s.queries.GetQueueItem(ctx, db.GetQueueItemParams{
		AgentID: agentID,
		ID:      itemID,
	})
	if err == nil && item.State == "accepted" && item.Content == content && item.Kind == kind && item.Model == modelJSON {
		return nil
	}
	return fmt.Errorf("update accepted item: %w", commitErr)
}

// hostStart is what a host-started item commits instead of a prompt row:
// the subagent result messages and the task runs they hand over.
type hostStart struct {
	msgs  []ThreadMessageDraft
	tasks []SubagentTask
}

// StartItem moves an accepted item to execution: the execution thread is
// resolved, a prompt's user row commits with the transition, and
// item_started is journaled. A command records the pre-switch thread and
// no row. A non-nil bind stores the resolved model's provider protocol
// on the thread in the same transaction: the SQL guard binds only an
// unbound thread with no real history, so a raced or stale attempt
// silently matches nothing. The caller publishes the batch before doing
// model or tool work. A host item is refused here: it starts through
// StartHostItem.
func (s *RunService) StartItem(ctx context.Context, agentID, itemID string, bind *apitypes.ProviderProtocol,
	resolvedModel *apitypes.ModelEntry) (*ItemStart, *JournalBatch, error) {
	return s.startItem(ctx, agentID, itemID, bind, nil, resolvedModel)
}

// StartHostItem moves an accepted host item to execution: its result
// rows or plain user notices commit with the transition and the named
// task runs are handed over in the same transaction. Only a host item
// starts here.
func (s *RunService) StartHostItem(ctx context.Context, agentID, itemID string, bind *apitypes.ProviderProtocol,
	msgs []ThreadMessageDraft, tasks []SubagentTask) (*ItemStart, *JournalBatch, error) {
	if len(msgs) == 0 {
		return nil, nil, errors.New("start host item: no host messages")
	}
	if err := validateHostDeliveryDrafts(msgs); err != nil {
		return nil, nil, fmt.Errorf("start host item: %w", err)
	}
	return s.startItem(ctx, agentID, itemID, bind, &hostStart{msgs: msgs, tasks: tasks}, nil)
}

// validateHostDeliveryDrafts admits the two host-delivery row shapes:
// host rows (whose user-role and marker identity insertRows checks) and
// plain role-user notices.
func validateHostDeliveryDrafts(msgs []ThreadMessageDraft) error {
	for i, m := range msgs {
		if m.IsHost {
			continue
		}
		if m.Message == nil || m.Message.Role != schema.AgenticRoleTypeUser {
			return fmt.Errorf("draft %d: host delivery rows must be user messages", i)
		}
	}
	return nil
}

// CancelAcceptedHostItem settles an accepted host item that carries no
// results — a wait took them after the item was admitted — so the item
// is retired without ever running: cancelled, no rows, no transcript
// notice (a host item has no user-visible row), and one
// item_finished(cancelled) event. Another kind is refused.
func (s *RunService) CancelAcceptedHostItem(ctx context.Context, agentID, itemID string) (*JournalBatch, error) {
	const reason = "no subagent results to deliver"
	batch, err := journalTx(ctx, s, agentID, "cancel accepted host item",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			item, err := qtx.GetQueueItem(ctx, db.GetQueueItemParams{AgentID: agentID, ID: itemID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errItemNotAccepted
			} else if err != nil {
				return nil, err
			}
			if item.Kind != ItemKindHost {
				return nil, fmt.Errorf("cancel accepted host item: kind %q is not a host item", item.Kind)
			}
			n, err := qtx.CancelAcceptedQueueItem(ctx, db.CancelAcceptedQueueItemParams{
				FinishedMs: sql.NullInt64{Int64: stamp, Valid: true},
				Reason:     sql.NullString{String: reason, Valid: true},
				AgentID:    agentID,
				ID:         itemID,
			})
			if err != nil {
				return nil, err
			}
			if n == 0 {
				return nil, fmt.Errorf("%s: %w", itemID, errItemNotAccepted)
			}
			return s.appendEvents(ctx, qtx, agentID, itemID, head, stamp, []apitypes.LifecycleEvent{{
				Kind:      apitypes.LifecycleItemFinished,
				ItemID:    itemID,
				ItemKind:  item.Kind,
				Outcome:   apitypes.ItemCancelled,
				Reason:    reason,
				CreatedAt: threadpage.ISOTime(stamp),
			}})
		})
	return batch, err
}

// startItem is the one start transaction behind both entries: the
// caller's host non-nil selects the host-item path.
func (s *RunService) startItem(ctx context.Context, agentID, itemID string, bind *apitypes.ProviderProtocol,
	host *hostStart, resolvedModel *apitypes.ModelEntry) (*ItemStart, *JournalBatch, error) {
	var start *ItemStart
	batch, err := journalTx(ctx, s, agentID, "start item",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			item, err := qtx.GetQueueItem(ctx, db.GetQueueItemParams{AgentID: agentID, ID: itemID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errItemNotAccepted
			} else if err != nil {
				return nil, err
			}
			if item.Kind == ItemKindHost && host == nil {
				return nil, fmt.Errorf("start item: kind %q starts through StartHostItem", item.Kind)
			}
			if host != nil && item.Kind != ItemKindHost {
				return nil, fmt.Errorf("start host item: kind %q is not a host item", item.Kind)
			}
			threadID, err := qtx.GetActiveThreadID(ctx, agentID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrUnknownAgent
			} else if err != nil {
				return nil, fmt.Errorf("resolve active thread: %w", err)
			}

			start = &ItemStart{}
			event := apitypes.LifecycleEvent{
				Kind:      apitypes.LifecycleItemStarted,
				ItemID:    itemID,
				ItemKind:  item.Kind,
				ThreadID:  threadID,
				CreatedAt: threadpage.ISOTime(stamp),
			}
			// A prompt's start records the concrete model selection
			// that ran, including a resolved default, so a later host
			// run follows the same model even if the default changes.
			startModel := item.Model
			if item.Kind == itemKindPrompt {
				if resolvedModel != nil && resolvedModel.ID != "" && resolvedModel.ProviderID != "" {
					encoded, err := json.Marshal(resolvedModel)
					if err != nil {
						return nil, fmt.Errorf("marshal resolved prompt model: %w", err)
					}
					startModel = sql.NullString{String: string(encoded), Valid: true}
				} else if !startModel.Valid {
					def, err := qtx.GetDefaultModel(ctx)
					if err == nil && def.Model != "" && def.ProviderID != "" {
						encoded, merr := json.Marshal(&apitypes.ModelEntry{ID: def.Model, ProviderID: def.ProviderID})
						if merr != nil {
							return nil, fmt.Errorf("marshal default prompt model: %w", merr)
						}
						startModel = sql.NullString{String: string(encoded), Valid: true}
					} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return nil, fmt.Errorf("read default model for prompt start: %w", err)
					}
				}
			}
			// The bind precedes the row it shares the transaction with: the
			// guard reads the thread's pre-prompt history, so binding after
			// the prompt row lands would always match nothing.
			if bind != nil {
				if _, err := qtx.BindThreadProtocol(ctx, db.BindThreadProtocolParams{
					ProviderProtocol: sql.NullString{String: string(*bind), Valid: true},
					AgentID:          agentOwner(agentID).agentCol(),
					ID:               threadID,
				}); err != nil {
					return nil, fmt.Errorf("bind thread protocol: %w", err)
				}
			}
			switch {
			case item.Kind == itemKindPrompt:
				userMsgID := uuid.NewString()
				rows, err := s.insertRows(ctx, qtx, agentOwner(agentID), threadID, stamp, []ThreadMessageDraft{{
					ID:    userMsgID,
					RunID: itemID,
					// The user's own words, verbatim and never scrubbed:
					// the prompt row is exactly what the user typed.
					Message: schema.UserAgenticMessage(item.Content),
				}})
				if err != nil {
					return nil, fmt.Errorf("user row: %w", err)
				}
				start.UserMessageID = userMsgID
				event.UserMessageID = userMsgID
				event.Rows = rows
			case host != nil:
				rows, err := s.writeHandOverRows(ctx, qtx, agentOwner(agentID), threadID, stamp, host.msgs, host.tasks)
				if err != nil {
					return nil, err
				}
				event.Rows = rows
			}
			if n, err := qtx.SetQueueItemStarted(ctx, db.SetQueueItemStartedParams{
				ThreadID:      sql.NullString{String: threadID, Valid: true},
				UserMessageID: sql.NullString{String: start.UserMessageID, Valid: start.UserMessageID != ""},
				StartedMs:     sql.NullInt64{Int64: stamp, Valid: true},
				Model:         startModel,
				AgentID:       agentID,
				ID:            itemID,
			}); err != nil {
				return nil, err
			} else if n != 1 {
				return nil, fmt.Errorf("%s: %w", itemID, errItemNotAccepted)
			}
			batch, err := s.appendEvents(ctx, qtx, agentID, itemID, head, stamp, []apitypes.LifecycleEvent{event})
			if err != nil {
				return nil, err
			}
			if start.UserMessageID != "" {
				s.lastPersistedMs = stamp
			}
			if host != nil && len(host.msgs) > 0 {
				s.lastPersistedMs = stamp + int64(len(host.msgs)) - 1
			}
			return batch, nil
		})
	return start, batch, err
}

// RecordToolStarted records one invocation's intent, keyed by the
// server-minted invocation id: what was authorized and where. It is
// intent, not proof an external effect happened.
func (s *RunService) RecordToolStarted(ctx context.Context, agentID, itemID, invocationID, callID, name, args string) (*JournalBatch, error) {
	batch, err := journalTx(ctx, s, agentID, "record tool start",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			item, err := qtx.GetQueueItem(ctx, db.GetQueueItemParams{AgentID: agentID, ID: itemID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errItemNotStarted
			} else if err != nil {
				return nil, err
			}
			if item.State != "started" || !item.ThreadID.Valid {
				return nil, fmt.Errorf("%s: %w", itemID, errItemNotStarted)
			}
			if err := qtx.InsertToolInvocation(ctx, db.InsertToolInvocationParams{
				ID:        invocationID,
				AgentID:   agentID,
				ItemID:    itemID,
				CallID:    callID,
				Name:      name,
				Args:      args,
				StartedMs: stamp,
			}); err != nil {
				return nil, err
			}
			return s.appendEvents(ctx, qtx, agentID, itemID, head, stamp, []apitypes.LifecycleEvent{{
				Kind:         apitypes.LifecycleToolStarted,
				ItemID:       itemID,
				ItemKind:     item.Kind,
				ThreadID:     item.ThreadID.String,
				InvocationID: invocationID,
				CallID:       callID,
				ToolName:     name,
				ToolArgs:     args,
				CreatedAt:    threadpage.ISOTime(stamp),
			}})
		})
	return batch, err
}

// RecordToolFinished commits one invocation's actual outcome as a tool
// row in the item's execution thread and journals the result — the
// gateway hands over the raw strings; the call-anchored tool item is
// derived from the stored message by threadpage.
func (s *RunService) RecordToolFinished(ctx context.Context, agentID, itemID, invocationID, result string, errText *string) (*JournalBatch, error) {
	return s.recordToolFinished(ctx, agentID, itemID, invocationID, result, errText, nil)
}

// RecordToolFinishedWithHandOver commits a wait outcome and the named
// child runs' end states in one transaction: the result row and every
// hand-over state commit together or not at all.
func (s *RunService) RecordToolFinishedWithHandOver(ctx context.Context, agentID, itemID, invocationID, result string,
	errText *string, tasks []SubagentTask) (*JournalBatch, error) {
	return s.recordToolFinished(ctx, agentID, itemID, invocationID, result, errText, tasks)
}

func (s *RunService) recordToolFinished(ctx context.Context, agentID, itemID, invocationID, result string,
	errText *string, tasks []SubagentTask) (*JournalBatch, error) {
	batch, err := journalTx(ctx, s, agentID, "record tool finish",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			invocation, err := qtx.GetToolInvocation(ctx, db.GetToolInvocationParams{
				AgentID: agentID, ItemID: itemID, ID: invocationID,
			})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errInvocationNotOpen
			} else if err != nil {
				return nil, err
			}
			item, err := qtx.GetQueueItem(ctx, db.GetQueueItemParams{AgentID: agentID, ID: itemID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errItemNotStarted
			} else if err != nil {
				return nil, err
			}
			if item.State != "started" || !item.ThreadID.Valid {
				return nil, fmt.Errorf("%s: %w", itemID, errItemNotStarted)
			}
			// The outcome is one whole user message: the function tool
			// result block carries the exact result the tool returned,
			// and a failed invocation stamps its rendered cause as the
			// Extra marker — replay answers with it, and the call-anchored
			// tool item carries it as the error field. Both strings
			// arrive already scrubbed, from the recorder.
			outcome := &schema.AgenticMessage{
				Role: schema.AgenticRoleTypeUser,
				ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolResult{
					CallID: invocation.CallID,
					Name:   invocation.Name,
					Content: []*schema.FunctionToolResultContentBlock{{
						Type: schema.FunctionToolResultContentBlockTypeText,
						Text: &schema.UserInputText{Text: result},
					}},
				})},
			}
			if errText != nil && *errText != "" {
				outcome.Extra = map[string]any{ExtraToolError: *errText}
			}
			rows, err := s.writeHandOverRows(ctx, qtx, agentOwner(agentID), item.ThreadID.String, stamp, []ThreadMessageDraft{{
				RunID:   itemID,
				Message: outcome,
			}}, tasks)
			if err != nil {
				return nil, err
			}
			if n, err := qtx.FinishToolInvocation(ctx, db.FinishToolInvocationParams{
				AgentID: agentID, ItemID: itemID, ID: invocationID,
			}); err != nil {
				return nil, err
			} else if n != 1 {
				return nil, fmt.Errorf("%s: %w", invocationID, errInvocationNotOpen)
			}
			batch, err := s.appendEvents(ctx, qtx, agentID, itemID, head, stamp, []apitypes.LifecycleEvent{{
				Kind:         apitypes.LifecycleToolFinished,
				ItemID:       itemID,
				ItemKind:     item.Kind,
				ThreadID:     item.ThreadID.String,
				InvocationID: invocationID,
				CallID:       invocation.CallID,
				ToolName:     invocation.Name,
				ToolResult:   result,
				ToolError:    errText,
				Rows:         rows,
				CreatedAt:    threadpage.ISOTime(stamp),
			}})
			if err != nil {
				return nil, err
			}
			s.lastPersistedMs = stamp
			return batch, nil
		})
	return batch, err
}

// AppendItemMessages commits a started item's nonterminal rows — the
// assistant call groups a run writes between its turns — in the item's execution
// thread, journaling them as one message_committed event. The row
// identities ride the event, so no second record describes the same row.
func (s *RunService) AppendItemMessages(ctx context.Context, agentID, itemID string, msgs []ThreadMessageDraft) (*JournalBatch, error) {
	return s.appendItemMessageRows(ctx, "append item messages", agentID, itemID, msgs, nil)
}

// AppendHostMessages commits one batch of host-written subagent result
// rows or plain user notices into a started item's execution thread and
// hands over the named task runs in the same transaction, journaling the
// rows as one message_committed event.
func (s *RunService) AppendHostMessages(ctx context.Context, agentID, itemID string, msgs []ThreadMessageDraft, tasks []SubagentTask) (*JournalBatch, error) {
	if len(msgs) == 0 {
		return nil, nil
	}
	if err := validateHostDeliveryDrafts(msgs); err != nil {
		return nil, fmt.Errorf("append host messages: %w", err)
	}
	return s.appendItemMessageRows(ctx, "append host messages", agentID, itemID, msgs, tasks)
}

// appendItemMessageRows is the one message_committed write behind both
// appenders: the item's execution thread receives the rows, the named
// task runs (host commits) are handed over in the same transaction, and
// the row identities ride the event.
func (s *RunService) appendItemMessageRows(ctx context.Context, label, agentID, itemID string,
	msgs []ThreadMessageDraft, handOver []SubagentTask) (*JournalBatch, error) {
	if len(msgs) == 0 {
		return nil, nil
	}
	batch, err := journalTx(ctx, s, agentID, label,
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			item, err := qtx.GetQueueItem(ctx, db.GetQueueItemParams{AgentID: agentID, ID: itemID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errItemNotStarted
			} else if err != nil {
				return nil, err
			}
			if item.State != "started" || !item.ThreadID.Valid {
				return nil, fmt.Errorf("%s: %w", itemID, errItemNotStarted)
			}
			rows, err := s.writeHandOverRows(ctx, qtx, agentOwner(agentID), item.ThreadID.String, stamp, msgs, handOver)
			if err != nil {
				return nil, err
			}
			batch, err := s.appendEvents(ctx, qtx, agentID, itemID, head, stamp, []apitypes.LifecycleEvent{{
				Kind:      apitypes.LifecycleMessageCommitted,
				ItemID:    itemID,
				ItemKind:  item.Kind,
				ThreadID:  item.ThreadID.String,
				Rows:      rows,
				CreatedAt: threadpage.ISOTime(stamp),
			}})
			if err != nil {
				return nil, err
			}
			s.lastPersistedMs = stamp + int64(len(msgs)) - 1
			return batch, nil
		})
	return batch, err
}

// FinishItem settles a started item: its final rows (an answer, a
// persisted error, or nothing for a quiet stop) commit in the item's
// execution thread and the item reaches exactly one terminal outcome.
func (s *RunService) FinishItem(ctx context.Context, agentID, itemID, outcome, reason string, msgs []ThreadMessageDraft) (*JournalBatch, error) {
	switch outcome {
	case apitypes.ItemCompleted, apitypes.ItemFailed, apitypes.ItemStopped,
		apitypes.ItemCancelled, apitypes.ItemInterrupted:
	default:
		return nil, fmt.Errorf("finish item: unknown outcome %q", outcome)
	}
	batch, err := journalTx(ctx, s, agentID, "finish item",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			item, err := qtx.GetQueueItem(ctx, db.GetQueueItemParams{AgentID: agentID, ID: itemID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errItemNotStarted
			} else if err != nil {
				return nil, err
			}
			if !item.ThreadID.Valid {
				return nil, fmt.Errorf("%s: %w", itemID, errItemNotStarted)
			}
			rows, err := s.insertRows(ctx, qtx, agentOwner(agentID), item.ThreadID.String, stamp, msgs)
			if err != nil {
				return nil, err
			}
			if n, err := qtx.SetQueueItemTerminal(ctx, db.SetQueueItemTerminalParams{
				State:      outcome,
				FinishedMs: sql.NullInt64{Int64: stamp, Valid: true},
				Reason:     sql.NullString{String: reason, Valid: reason != ""},
				AgentID:    agentID,
				ID:         itemID,
			}); err != nil {
				return nil, err
			} else if n != 1 {
				return nil, fmt.Errorf("%s: %w", itemID, errItemNotStarted)
			}
			// A terminal outcome closes every invocation the item still
			// had open: the run is over, so nothing finishes them later.
			if _, err := qtx.InterruptOpenToolInvocations(ctx, db.InterruptOpenToolInvocationsParams{
				AgentID: agentID,
				ItemID:  itemID,
			}); err != nil {
				return nil, err
			}
			batch, err := s.appendEvents(ctx, qtx, agentID, itemID, head, stamp, []apitypes.LifecycleEvent{{
				Kind:      apitypes.LifecycleItemFinished,
				ItemID:    itemID,
				ItemKind:  item.Kind,
				ThreadID:  item.ThreadID.String,
				Rows:      rows,
				Outcome:   outcome,
				Reason:    reason,
				CreatedAt: threadpage.ISOTime(stamp),
			}})
			if err != nil {
				return nil, err
			}
			if len(msgs) > 0 {
				s.lastPersistedMs = stamp + int64(len(msgs)) - 1
			}
			return batch, nil
		})
	return batch, err
}

// ActivatedThread is the committed outcome of ExecuteThreadSwitch:
// the identity the display record keys on, carried by the batch's
// thread_changed event.
type ActivatedThread struct {
	ID         string
	PreviousID string // formerly active thread; empty only if the pointer read found none
}

// ExecuteThreadSwitch runs a command item's durable thread switch: a fresh
// thread linked to the formerly active one, the pointer swap, the item's
// completion, and a two-event batch — thread_changed then
// item_finished(completed) — so a committed switch can never be
// misclassified after a restart. The new identity is returned only after
// commit.
func (s *RunService) ExecuteThreadSwitch(ctx context.Context, agentID, itemID string) (*ActivatedThread, *JournalBatch, error) {
	var activated *ActivatedThread
	batch, err := journalTx(ctx, s, agentID, "switch thread",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			item, err := qtx.GetQueueItem(ctx, db.GetQueueItemParams{AgentID: agentID, ID: itemID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errItemNotStarted
			} else if err != nil {
				return nil, err
			}
			threadID := uuid.NewString()
			// The predecessor comes back from the insert itself: the
			// thread record names exactly the pointer the same statement
			// read, and the composite FK keeps it inside this agent.
			row, err := qtx.CreateThreadFromActive(ctx, db.CreateThreadFromActiveParams{
				ThreadID:  threadID,
				CreatedMs: stamp,
				AgentID:   agentID,
				Kind:      threadKindNew,
			})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrUnknownAgent
			} else if err != nil {
				return nil, err
			}
			if n, err := qtx.UpdateActiveThread(ctx, db.UpdateActiveThreadParams{
				ActiveThreadID: threadID,
				ID:             agentID,
			}); err != nil {
				return nil, err
			} else if n == 0 {
				return nil, ErrUnknownAgent
			}
			if n, err := qtx.SetQueueItemTerminal(ctx, db.SetQueueItemTerminalParams{
				State:      apitypes.ItemCompleted,
				FinishedMs: sql.NullInt64{Int64: stamp, Valid: true},
				AgentID:    agentID,
				ID:         itemID,
			}); err != nil {
				return nil, err
			} else if n != 1 {
				return nil, fmt.Errorf("%s: %w", itemID, errItemNotStarted)
			}
			createdAt := threadpage.ISOTime(row.CreatedAt)
			divider := threadpage.Divider(threadID, row.CreatedAt, threadpage.DividerText)
			// The divider carries this transaction's stamp, so the
			// watermark must cover it: a later batch may not mint a
			// timestamp at or below rows this one wrote.
			s.lastPersistedMs = stamp
			return s.appendEvents(ctx, qtx, agentID, itemID, head, stamp, []apitypes.LifecycleEvent{
				{
					Kind:             apitypes.LifecycleThreadChanged,
					ItemID:           itemID,
					ItemKind:         item.Kind,
					ThreadID:         threadID,
					PreviousThreadID: row.PreviousThreadID.String,
					Divider:          &divider,
					CreatedAt:        createdAt,
				},
				{
					Kind:      apitypes.LifecycleItemFinished,
					ItemID:    itemID,
					ItemKind:  item.Kind,
					ThreadID:  threadID,
					Outcome:   apitypes.ItemCompleted,
					CreatedAt: createdAt,
				},
			})
		})
	if err != nil {
		return nil, batch, err
	}
	if batch != nil {
		for i := range batch.Events {
			if ev := batch.Events[i]; ev.Kind == apitypes.LifecycleThreadChanged {
				activated = &ActivatedThread{
					ID:         ev.ThreadID,
					PreviousID: ev.PreviousThreadID,
				}
				break
			}
		}
	}
	return activated, batch, nil
}

// seedCompactionSummary seeds a compaction successor's first rows for
// either owner kind: the summary row with its marker, then ordered
// references to the retained tail.
func (s *RunService) seedCompactionSummary(ctx context.Context, qtx *db.Queries, owner threadOwner,
	threadID, runID, summary string, retainedIDs []string, stamp int64) ([]apitypes.ThreadMessage, error) {
	// The seed is one whole user message carrying the summary text —
	// already scrubbed by the summarizer — and the summary marker the
	// replay-side rules key on. The user role keeps a Messages request
	// starting at a user turn.
	seed := &schema.AgenticMessage{
		Role:          schema.AgenticRoleTypeUser,
		ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.UserInputText{Text: summary})},
	}
	seed.Extra = map[string]any{ExtraIsSummary: true}
	rows, err := s.insertRows(ctx, qtx, owner, threadID, stamp, []ThreadMessageDraft{{
		ID:        uuid.NewString(),
		RunID:     runID,
		Message:   seed,
		IsSummary: true,
	}})
	if err != nil {
		return nil, err
	}
	agentCol, taskCol := owner.cols()
	for position, id := range retainedIDs {
		if err := qtx.InsertThreadContextRef(ctx, db.InsertThreadContextRefParams{
			AgentID:   agentCol,
			TaskID:    taskCol,
			ThreadID:  threadID,
			Position:  int64(position),
			MessageID: id,
		}); err != nil {
			return nil, fmt.Errorf("reference row %d: %w", position, err)
		}
	}
	return rows, nil
}

// seedCompactionSuccessor is the rotation core the three compaction paths
// share, inside the caller's journal transaction: create the compact-kind
// successor linked to the active thread, seed the summary as its first
// user row (carrying runID — the convention every row an item mints
// follows), attach the caller's retained context references in order, and
// activate the successor. Item settlement, rebinding, and events stay with
// the callers: their lifecycle contracts differ.
func (s *RunService) seedCompactionSuccessor(ctx context.Context, qtx *db.Queries,
	agentID, runID, summary string, retainedIDs []string, inheritBinding bool, stamp int64,
) (db.CreateThreadFromActiveRow, []apitypes.ThreadMessage, string, error) {
	threadID := uuid.NewString()
	row, err := qtx.CreateThreadFromActive(ctx, db.CreateThreadFromActiveParams{
		ThreadID:  threadID,
		CreatedMs: stamp,
		AgentID:   agentID,
		Kind:      threadpage.CompactedKind,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return db.CreateThreadFromActiveRow{}, nil, "", ErrUnknownAgent
	} else if err != nil {
		return db.CreateThreadFromActiveRow{}, nil, "", err
	}
	rows, err := s.seedCompactionSummary(ctx, qtx, agentOwner(agentID), threadID, runID, summary, retainedIDs, stamp)
	if err != nil {
		return db.CreateThreadFromActiveRow{}, nil, "", err
	}
	// Automatic rotations inherit the predecessor's binding —
	// compaction continues a thread, it is not a user-requested reset.
	// Manual /compact leaves the successor unbound: its next prompt
	// binds to whatever protocol the user selects then.
	if inheritBinding {
		if _, err := qtx.CopyThreadBinding(ctx, db.CopyThreadBindingParams{
			AgentID:   agentOwner(agentID).agentCol(),
			ID:        row.PreviousThreadID.String,
			AgentID_2: agentOwner(agentID).agentCol(),
			ID_2:      threadID,
		}); err != nil {
			return db.CreateThreadFromActiveRow{}, nil, "", fmt.Errorf("inherit thread binding: %w", err)
		}
	}
	if n, err := qtx.UpdateActiveThread(ctx, db.UpdateActiveThreadParams{
		ActiveThreadID: threadID,
		ID:             agentID,
	}); err != nil {
		return db.CreateThreadFromActiveRow{}, nil, "", err
	} else if n == 0 {
		return db.CreateThreadFromActiveRow{}, nil, "", ErrUnknownAgent
	}
	// Exactly one seeded row shares the transaction's stamp span; the
	// watermark covers it, as FinishItem's row-carrying batches do.
	s.lastPersistedMs = stamp
	return row, rows, threadID, nil
}

// ExecuteCompaction runs a compact item's durable rotation: a successor
// thread linked to the formerly active one, the summary seeded as its
// first user message, the pointer swap, and the item's completion —
// one transaction, so a half-seeded successor can never be observed.
// The two-event batch mirrors a thread switch, with the seeded row
// riding item_finished so live and replayed clients render the summary
// in the new segment. The summarization itself is the gateway's model
// call; this is only its committed effect.
func (s *RunService) ExecuteCompaction(ctx context.Context, agentID, itemID, summary string) (*ActivatedThread, *JournalBatch, error) {
	var activated *ActivatedThread
	batch, err := journalTx(ctx, s, agentID, "compact thread",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			item, err := qtx.GetQueueItem(ctx, db.GetQueueItemParams{AgentID: agentID, ID: itemID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errItemNotStarted
			} else if err != nil {
				return nil, err
			}
			if item.Kind != itemKindCompact {
				return nil, fmt.Errorf("compact thread: item %s has kind %q", itemID, item.Kind)
			}
			if summary == "" {
				return nil, errors.New("compact thread: empty summary")
			}
			row, rows, threadID, err := s.seedCompactionSuccessor(ctx, qtx, agentID, itemID, summary, nil, false, stamp)
			if err != nil {
				return nil, err
			}
			if n, err := qtx.SetQueueItemTerminal(ctx, db.SetQueueItemTerminalParams{
				State:      apitypes.ItemCompleted,
				FinishedMs: sql.NullInt64{Int64: stamp, Valid: true},
				AgentID:    agentID,
				ID:         itemID,
			}); err != nil {
				return nil, err
			} else if n != 1 {
				return nil, fmt.Errorf("%s: %w", itemID, errItemNotStarted)
			}
			createdAt := threadpage.ISOTime(row.CreatedAt)
			divider := threadpage.Divider(threadID, row.CreatedAt, threadpage.CompactedText)
			return s.appendEvents(ctx, qtx, agentID, itemID, head, stamp, []apitypes.LifecycleEvent{
				{
					Kind:             apitypes.LifecycleThreadChanged,
					ItemID:           itemID,
					ItemKind:         item.Kind,
					ThreadID:         threadID,
					PreviousThreadID: row.PreviousThreadID.String,
					Divider:          &divider,
					CreatedAt:        createdAt,
				},
				{
					Kind:      apitypes.LifecycleItemFinished,
					ItemID:    itemID,
					ItemKind:  item.Kind,
					ThreadID:  threadID,
					Rows:      rows,
					Outcome:   apitypes.ItemCompleted,
					CreatedAt: createdAt,
				},
			})
		})
	if err != nil {
		return nil, batch, err
	}
	if batch != nil {
		for i := range batch.Events {
			if ev := batch.Events[i]; ev.Kind == apitypes.LifecycleThreadChanged {
				activated = &ActivatedThread{
					ID:         ev.ThreadID,
					PreviousID: ev.PreviousThreadID,
				}
				break
			}
		}
	}
	return activated, batch, nil
}

// RotateThreadCompacted is the pre-prompt automation's rotation: the
// committed half of ExecuteCompaction without its item settlement —
// the tagged prompt item is accepted, not started, and settles when
// its own run finishes. tagItemID must name an accepted queue item
// of this agent (the journal's item FK requires it).
func (s *RunService) RotateThreadCompacted(ctx context.Context, agentID, tagItemID, summary string) (*ActivatedThread, *JournalBatch, error) {
	var activated *ActivatedThread
	batch, err := journalTx(ctx, s, agentID, "rotate thread compacted",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			if summary == "" {
				return nil, errors.New("rotate thread compacted: empty summary")
			}
			// The tag names the claim's preparing prompt — still
			// accepted, because the rotation runs during prep before
			// its start. Enforced, not assumed: every sibling mutation
			// re-reads its item, and the journal's FK proves only
			// existence.
			item, err := qtx.GetQueueItem(ctx, db.GetQueueItemParams{AgentID: agentID, ID: tagItemID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errItemNotAccepted
			} else if err != nil {
				return nil, err
			}
			if item.State != "accepted" {
				return nil, fmt.Errorf("%s: %w", tagItemID, errItemNotAccepted)
			}
			if item.Kind != itemKindPrompt && item.Kind != ItemKindHost {
				return nil, fmt.Errorf("rotate thread compacted: item %s has kind %q", tagItemID, item.Kind)
			}
			row, rows, threadID, err := s.seedCompactionSuccessor(ctx, qtx, agentID, tagItemID, summary, nil, true, stamp)
			if err != nil {
				return nil, err
			}
			createdAt := threadpage.ISOTime(row.CreatedAt)
			divider := threadpage.Divider(threadID, row.CreatedAt, threadpage.CompactedText)
			// The seeded row rides the thread_changed event itself —
			// there is no item_finished to carry it, so live and
			// replayed clients render the summary in the new segment.
			return s.appendEvents(ctx, qtx, agentID, tagItemID, head, stamp, []apitypes.LifecycleEvent{{
				Kind:             apitypes.LifecycleThreadChanged,
				ItemID:           tagItemID,
				ItemKind:         item.Kind,
				ThreadID:         threadID,
				PreviousThreadID: row.PreviousThreadID.String,
				Divider:          &divider,
				Rows:             rows,
				CreatedAt:        createdAt,
			}})
		})
	if err != nil {
		return nil, batch, err
	}
	if batch != nil {
		for i := range batch.Events {
			if ev := batch.Events[i]; ev.Kind == apitypes.LifecycleThreadChanged {
				activated = &ActivatedThread{
					ID:         ev.ThreadID,
					PreviousID: ev.PreviousThreadID,
				}
				break
			}
		}
	}
	return activated, batch, nil
}

// MidRunRetainMode selects which of the running item's committed rows
// a mid-loop rotation carries into the successor as ordered references.
type MidRunRetainMode int

const (
	// RetainCurrentRun keeps the whole current prompt: the user row
	// and every completed assistant/tool turn of the running item.
	RetainCurrentRun MidRunRetainMode = iota
	// RetainLatestBatch keeps only the trailing native batch — the
	// latest assistant call group and its tool outcomes — so the
	// summarizer may fold the prompt and earlier turns into the
	// summary.
	RetainLatestBatch
)

// midRunRefreshPageLimit is the display page a committed mid-loop
// rotation carries on its refresh event — the same newest-page budget
// the synchronization snapshot serves.
const midRunRefreshPageLimit = 20

// RotateThreadMidRun is the mid-loop automation's rotation: between
// two completed turns of one running prompt item, it creates the
// linked successor, seeds the summary, stores the retained tail as
// ordered references to the source rows, activates the successor, and
// rebinds the item's subsequent writes there — one transaction, so a
// half-rotated run can never be observed. The item stays started and
// unsettled: its own run settles it, in the successor. The single
// refresh event carries the post-activation display page; no
// thread_changed is minted, because the page is its superset and replay
// applies journal order.
func (s *RunService) RotateThreadMidRun(ctx context.Context, agentID, itemID, summary string, retain MidRunRetainMode) (*ActivatedThread, *JournalBatch, error) {
	var activated *ActivatedThread
	batch, err := journalTx(ctx, s, agentID, "rotate thread mid-run",
		func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
			if summary == "" {
				return nil, errors.New("rotate thread mid-run: empty summary")
			}
			item, err := qtx.GetQueueItem(ctx, db.GetQueueItemParams{AgentID: agentID, ID: itemID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errItemNotStarted
			} else if err != nil {
				return nil, err
			}
			if item.Kind != itemKindPrompt && item.Kind != ItemKindHost {
				return nil, fmt.Errorf("rotate thread mid-run: item %s has kind %q", itemID, item.Kind)
			}
			if !item.ThreadID.Valid {
				return nil, fmt.Errorf("%s: %w", itemID, errItemNotStarted)
			}
			source := item.ThreadID.String
			// The rotation must land on the thread the run is
			// actually writing: a stale active pointer means another
			// boundary moved underneath the checkpoint.
			active, err := qtx.GetActiveThreadID(ctx, agentID)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil, ErrUnknownAgent
				}
				return nil, err
			}
			if active != source {
				return nil, fmt.Errorf("rotate thread mid-run: active thread %q is not item %s's thread %q", active, itemID, source)
			}
			// Between turns only: a checkpoint with an invocation
			// still open is not a boundary the rotation may cross.
			open, err := qtx.CountOpenItemInvocations(ctx, db.CountOpenItemInvocationsParams{
				AgentID: agentID, ItemID: itemID,
			})
			if err != nil {
				return nil, err
			}
			if open != 0 {
				return nil, fmt.Errorf("rotate thread mid-run: item %s has %d open invocations", itemID, open)
			}
			runRows, err := qtx.ListItemRunRows(ctx, db.ListItemRunRowsParams{
				AgentID: agentOwner(agentID).agentCol(), TaskID: sql.NullString{}, ThreadID: source, RunID: itemID,
			})
			if err != nil {
				return nil, err
			}
			ids, err := retainedTail(runRows, retain, itemID)
			if err != nil {
				return nil, err
			}
			row, _, threadID, err := s.seedCompactionSuccessor(ctx, qtx, agentID, itemID, summary, ids, true, stamp)
			if err != nil {
				return nil, err
			}
			// The running item's writes follow it: the expected-source
			// predicate makes a racing or stale rebind fail closed.
			if n, err := qtx.RebindQueueItemThread(ctx, db.RebindQueueItemThreadParams{
				ThreadID:   sql.NullString{String: threadID, Valid: true},
				AgentID:    agentID,
				ID:         itemID,
				ThreadID_2: sql.NullString{String: source, Valid: true},
			}); err != nil {
				return nil, err
			} else if n != 1 {
				return nil, fmt.Errorf("%s: rebind did not match the started item in its source thread", itemID)
			}
			// The refresh page reads the committed shape inside this
			// transaction: divider, seeded summary, referenced rows.
			page, err := threadpage.Read(ctx, qtx, agentID, "", midRunRefreshPageLimit)
			if err != nil {
				return nil, err
			}
			ev := apitypes.LifecycleEvent{
				Kind:             apitypes.LifecycleConversationRefresh,
				ItemID:           itemID,
				ItemKind:         item.Kind,
				ThreadID:         threadID,
				PreviousThreadID: row.PreviousThreadID.String,
				Page:             page,
				CreatedAt:        threadpage.ISOTime(row.CreatedAt),
			}
			if batch, err := s.appendEvents(ctx, qtx, agentID, itemID, head, stamp, []apitypes.LifecycleEvent{ev}); err != nil {
				return nil, err
			} else {
				activated = &ActivatedThread{ID: threadID, PreviousID: row.PreviousThreadID.String}
				return batch, nil
			}
		})
	if err != nil {
		return nil, batch, err
	}
	return activated, batch, nil
}

// retainedTail selects the source rows a mid-run rotation carries into
// its successor as ordered references: the whole run, or — rolling —
// the trailing batch (the last assistant row whose payload declares
// calls plus everything after it, its outcomes in native order,
// parallel batch included). One selection for both lane kinds; itemID
// names the run in errors.
func retainedTail(runRows []db.ListItemRunRowsRow, retain MidRunRetainMode, itemID string) ([]string, error) {
	retainFrom := 0
	if retain == RetainLatestBatch {
		// The trailing batch is the last assistant row whose
		// payload declares calls plus everything after it — its
		// outcomes in native order, parallel batch included.
		retainFrom = -1
		for i := len(runRows) - 1; i >= 0; i-- {
			row := runRows[i]
			if row.Error.Valid {
				continue
			}
			msg, err := decodeMessage(row.ID, row.Payload.String)
			if err != nil {
				return nil, err
			}
			if msg.Role != schema.AgenticRoleTypeAssistant {
				continue
			}
			calls, err := declaredCallIDs(msg)
			if err != nil {
				return nil, err
			}
			if len(calls) == 0 {
				continue
			}
			retainFrom = i
			break
		}
		if retainFrom < 0 {
			return nil, fmt.Errorf("rotate thread mid-run: item %s has no complete assistant/tool batch to retain", itemID)
		}
		tools := 0
		for _, row := range runRows[retainFrom+1:] {
			if row.FunctionToolResultCallID.Valid {
				tools++
			}
		}
		if tools == 0 {
			return nil, fmt.Errorf("rotate thread mid-run: item %s's latest batch has no tool outcomes", itemID)
		}
	}
	if len(runRows[retainFrom:]) == 0 {
		return nil, fmt.Errorf("rotate thread mid-run: item %s retained no rows", itemID)
	}

	ids := make([]string, len(runRows[retainFrom:]))
	for i, src := range runRows[retainFrom:] {
		ids[i] = src.ID
	}
	return ids, nil
}

// agentCoords reads one agent's journal coordinates on the caller's
// transaction — the shared head of every cursor validation, replay page,
// and snapshot read, so classification and the events it classifies can
// never come from different snapshots. An agent whose journal is empty
// reports head and floor zero.
func (s *RunService) agentCoords(ctx context.Context, q *db.Queries, agentID string) (head, floor int64, err error) {
	state, err := q.GetAgentSyncState(ctx, agentID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	} else if err != nil {
		return 0, 0, fmt.Errorf("journal coords: %w", err)
	}
	return state.HeadPos, state.FloorPos, nil
}

// JournalStatus reports the database's history identity and one agent's
// committed journal coordinates; historyID is immutable, so the single
// SELECT is atomic by itself.
func (s *RunService) JournalStatus(ctx context.Context, agentID string) (string, int64, int64, error) {
	head, floor, err := s.agentCoords(ctx, s.queries, agentID)
	if err != nil {
		return "", 0, 0, fmt.Errorf("journal status: %w", err)
	}
	return s.historyID, head, floor, nil
}

// ReplayAfter answers one bounded replay page: complete transaction
// batches after afterPos, never a partial one. Scope validation, the
// coordinates it classifies against, and the events themselves are one
// read transaction, so a concurrent append can never split the answer.
// A cursor from another history, below the retention floor, or above
// the committed head cannot resume — the caller recovers from a
// snapshot instead.
func (s *RunService) ReplayAfter(ctx context.Context, agentID, historyID string, afterPos int64, limit int) (*JournalPage, error) {
	if limit < 1 {
		limit = 1
	}
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("replay journal: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)

	head, floor, err := s.agentCoords(ctx, qtx, agentID)
	if err != nil {
		return nil, fmt.Errorf("replay journal: %w", err)
	}
	if s.historyID != historyID {
		return nil, fmt.Errorf("replay journal: %w", ErrReplayForeign)
	}
	if afterPos > head {
		return nil, fmt.Errorf("replay journal: %w", ErrReplayAhead)
	}
	// A cursor at the head is caught up even when retention emptied the
	// journal. The floor names the oldest retained position, so a cursor
	// one below it has lost nothing — the page starts exactly at the
	// floor — while anything older has lost events.
	if afterPos < floor-1 && afterPos != head {
		return nil, fmt.Errorf("replay journal: %w", ErrReplayExpired)
	}

	page, err := s.readEventsAfter(ctx, qtx, agentID, afterPos, limit)
	if err != nil {
		return nil, fmt.Errorf("replay journal: %w", err)
	}
	return page, nil
}

// readEventsAfter reads complete transaction batches after afterPos on
// the caller's transaction, journal payloads verbatim. A page never
// splits a transaction: reading continues until a batch boundary lands
// inside the answer, and a journal whose tail ends inside a batch is
// corrupt — the read fails rather than return a partial page.
func (s *RunService) readEventsAfter(ctx context.Context, qtx *db.Queries, agentID string, afterPos int64, limit int) (*JournalPage, error) {
	rows, err := qtx.ListLifecycleEventsAfter(ctx, db.ListLifecycleEventsAfterParams{
		AgentID: agentID,
		Pos:     afterPos,
		Limit:   int64(limit),
	})
	if err != nil {
		return nil, err
	}
	for len(rows) > 0 && rows[len(rows)-1].BatchEnd == 0 {
		if len(rows) > maxReplayPageRows {
			return nil, fmt.Errorf("replay page exceeded %d rows without a batch boundary", maxReplayPageRows)
		}
		next, err := qtx.ListLifecycleEventsAfter(ctx, db.ListLifecycleEventsAfterParams{
			AgentID: agentID,
			Pos:     rows[len(rows)-1].Pos,
			Limit:   int64(limit),
		})
		if err != nil {
			return nil, err
		}
		if len(next) == 0 {
			return nil, fmt.Errorf("journal tail ends inside a batch at position %d", rows[len(rows)-1].Pos)
		}
		rows = append(rows, next...)
	}
	if len(rows) > maxReplayPageRows {
		return nil, fmt.Errorf("replay page exceeded %d rows without a batch boundary", maxReplayPageRows)
	}
	page := &JournalPage{Events: make([]json.RawMessage, 0, len(rows))}
	for _, row := range rows {
		page.Events = append(page.Events, json.RawMessage(row.Payload))
	}
	if len(rows) > 0 {
		page.LastPos = rows[len(rows)-1].Pos
	}
	return page, nil
}

// readbackBatch resolves an ambiguous commit: the store reported the
// transaction failed, so the outcome is re-read from storage before the
// caller classifies it. Events past preHead mean the transaction
// applied — the committed batch is reconstructed and returned — while
// an unmoved head means nothing landed. nil always means "not applied".
func (s *RunService) readbackBatch(ctx context.Context, agentID string, preHead int64) *JournalBatch {
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return nil
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	head, _, err := s.agentCoords(ctx, qtx, agentID)
	if err != nil || head <= preHead {
		return nil
	}
	page, err := s.readEventsAfter(ctx, qtx, agentID, preHead, 64)
	if err != nil || len(page.Events) == 0 {
		return nil
	}
	// Live publication needs the typed events; replay serves the raw
	// bytes, so the readback decodes its own copy.
	events := make([]apitypes.LifecycleEvent, 0, len(page.Events))
	for _, raw := range page.Events {
		var ev apitypes.LifecycleEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil
		}
		events = append(events, ev)
	}
	return &JournalBatch{
		Cursor: FormatCursor(s.historyID, page.LastPos),
		Events: events,
	}
}

// SyncSnapshot answers the authoritative baseline: the cursor at the
// committed head and the active thread's newest display page, read in
// one transaction so a separately fetched page can never be paired
// with a newer head.
func (s *RunService) SyncSnapshot(ctx context.Context, agentID string, pageLimit int64) (*SyncSnapshot, error) {
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("sync snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)

	head, _, err := s.agentCoords(ctx, qtx, agentID)
	if err != nil {
		return nil, fmt.Errorf("sync snapshot: %w", err)
	}
	page, err := threadpage.Read(ctx, qtx, agentID, "", pageLimit)
	if err != nil {
		if errors.Is(err, threadpage.ErrUnknownAgent) {
			return nil, fmt.Errorf("sync snapshot: %w", ErrUnknownAgent)
		}
		return nil, fmt.Errorf("sync snapshot: %w", err)
	}
	// A cancellation mints no transcript row, so the baseline carries the
	// retained cancellation notices itself: a fresh projection learns
	// which submissions never ran without replaying the whole window.
	// The notice ids match the ones the live reducer mints, so a client
	// that later replays the same event never renders it twice.
	cancelled, err := qtx.ListRecentCancelledEvents(ctx, db.ListRecentCancelledEventsParams{
		AgentID: agentID,
		Limit:   20,
	})
	if err != nil {
		return nil, fmt.Errorf("sync snapshot: %w", err)
	}
	for i := len(cancelled) - 1; i >= 0; i-- {
		var ev apitypes.LifecycleEvent
		if err := json.Unmarshal([]byte(cancelled[i]), &ev); err != nil {
			return nil, fmt.Errorf("sync snapshot: decode cancelled notice: %w", err)
		}
		if ev.ItemID == "" || ev.ItemKind == ItemKindHost {
			continue
		}
		notice := apitypes.ThreadMessage{
			ID:        "cancelled-" + ev.ItemID,
			Role:      apitypes.ThreadRoleError,
			Content:   "cancelled (" + ev.Reason + "): " + ev.Content,
			CreatedAt: ev.CreatedAt,
		}
		// The page's own order is the authoritative placement — with
		// references it is not timestamp order — so each notice splices
		// after the newest row it postdates instead of timestamp-sorting
		// the whole baseline. Page items keep their relative order, and
		// notices keep journal order among themselves.
		at := len(page.Items)
		for at > 0 && page.Items[at-1].CreatedAt > notice.CreatedAt {
			at--
		}
		page.Items = append(page.Items, notice)
		if at < len(page.Items)-1 {
			copy(page.Items[at+1:], page.Items[at:len(page.Items)-1])
			page.Items[at] = notice
		}
	}
	return &SyncSnapshot{Cursor: FormatCursor(s.historyID, head), Page: page}, nil
}

// recoverUnfinished settles every item the previous process left without a
// terminal outcome: an accepted item becomes cancelled (it never ran) —
// its submission rides the outcome so a recovering client can name what
// was cancelled, and no transcript row exists or is created — while a
// started one is interrupted with one display-only notice in its
// recorded thread and no assistant output synthesized. Nothing is
// re-executed and nothing is guessed — the second run of this function
// is a no-op because the transitions are guarded. An item that cannot
// be settled is logged and skipped — it retries next boot, and it never
// blocks the remaining items. Once every item is settled, retention
// runs: a journal that filled its budget before shutdown is trimmed at
// boot, not after the next hundred appends.
func (s *RunService) recoverUnfinished(ctx context.Context) error {
	items, err := s.queries.ListUnfinishedItems(ctx)
	if err != nil {
		return fmt.Errorf("recover unfinished items: %w", err)
	}
	for _, item := range items {
		var err error
		switch item.State {
		case "accepted":
			_, err = journalTx(ctx, s, item.AgentID, "recover accepted item",
				func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
					n, err := qtx.CancelAcceptedQueueItem(ctx, db.CancelAcceptedQueueItemParams{
						FinishedMs: sql.NullInt64{Int64: stamp, Valid: true},
						Reason:     sql.NullString{String: restartReason, Valid: true},
						AgentID:    item.AgentID,
						ID:         item.ID,
					})
					if err != nil {
						return nil, err
					}
					if n == 0 {
						// Another recovery pass settled it first:
						// nothing to write.
						return nil, nil
					}
					var model *apitypes.ModelEntry
					if item.Model.Valid {
						var entry apitypes.ModelEntry
						if err := json.Unmarshal([]byte(item.Model.String), &entry); err == nil {
							model = &entry
						}
					}
					return s.appendEvents(ctx, qtx, item.AgentID, item.ID, head, stamp, []apitypes.LifecycleEvent{{
						Kind:      apitypes.LifecycleItemFinished,
						ItemID:    item.ID,
						ItemKind:  item.Kind,
						Content:   item.Content,
						Model:     model,
						Outcome:   apitypes.ItemCancelled,
						Reason:    restartReason,
						CreatedAt: threadpage.ISOTime(stamp),
					}})
				})
		case "started":
			_, err = journalTx(ctx, s, item.AgentID, "recover started item",
				func(qtx *db.Queries, stamp, head int64) (*JournalBatch, error) {
					var rows []apitypes.ThreadMessage
					if item.ThreadID.Valid {
						inserted, err := s.insertRows(ctx, qtx, agentOwner(item.AgentID), item.ThreadID.String, stamp, []ThreadMessageDraft{{
							RunID:     item.ID,
							ErrorText: interruptedNotice,
						}})
						if err != nil {
							return nil, err
						}
						rows = inserted
					}
					n, err := qtx.SetQueueItemTerminal(ctx, db.SetQueueItemTerminalParams{
						State:      apitypes.ItemInterrupted,
						FinishedMs: sql.NullInt64{Int64: stamp, Valid: true},
						Reason:     sql.NullString{String: restartReason, Valid: true},
						AgentID:    item.AgentID,
						ID:         item.ID,
					})
					if err != nil {
						return nil, err
					}
					if n == 0 {
						return nil, nil
					}
					// Still-open invocations settle here: 'finished'
					// with no recorded result is the honest
					// bookkeeping for an outcome nobody observed.
					if _, err := qtx.InterruptOpenToolInvocations(ctx, db.InterruptOpenToolInvocationsParams{
						AgentID: item.AgentID,
						ItemID:  item.ID,
					}); err != nil {
						return nil, err
					}
					batch, err := s.appendEvents(ctx, qtx, item.AgentID, item.ID, head, stamp, []apitypes.LifecycleEvent{{
						Kind:      apitypes.LifecycleItemFinished,
						ItemID:    item.ID,
						ItemKind:  item.Kind,
						ThreadID:  item.ThreadID.String,
						Rows:      rows,
						Outcome:   apitypes.ItemInterrupted,
						Reason:    restartReason,
						CreatedAt: threadpage.ISOTime(stamp),
					}})
					if err != nil {
						return nil, err
					}
					if len(rows) > 0 {
						s.lastPersistedMs = stamp
					}
					return batch, nil
				})
		}
		if err != nil {
			// One unsettleable item must not strand the rest: it stays
			// unresolved and the next boot retries it.
			s.logger.Warn().Err(err).Str("agent_id", item.AgentID).Str("item_id", item.ID).
				Msg("recover unfinished item")
		}
	}
	agents, err := s.queries.ListJournalAgents(ctx)
	if err != nil {
		return fmt.Errorf("recover unfinished items: list agents: %w", err)
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	for _, agentID := range agents {
		if err := s.pruneJournalLocked(ctx, agentID); err != nil {
			s.logger.Warn().Err(err).Str("agent_id", agentID).
				Msg("prune lifecycle journal after recovery")
		}
	}
	return nil
}

// pruneJournalLocked applies retention for one agent: delete the oldest
// journal prefix that ends on a transaction boundary, advance the replay
// floor, then drop terminal item bookkeeping no retained event needs.
// Unresolved items survive — restart recovery still depends on them.
// Caller holds persistMu.
func (s *RunService) pruneJournalLocked(ctx context.Context, agentID string) error {
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	qtx := s.queries.WithTx(tx)
	state, err := qtx.GetAgentSyncState(ctx, agentID)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	cutoff, err := qtx.MaxLifecycleBatchEnd(ctx, db.MaxLifecycleBatchEndParams{
		AgentID: agentID,
		Pos:     state.HeadPos - journalRetainPerAgent,
	})
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if cutoff > 0 {
		if err := qtx.DeleteLifecycleEventsUpTo(ctx, db.DeleteLifecycleEventsUpToParams{
			AgentID: agentID,
			Pos:     cutoff,
		}); err != nil {
			_ = tx.Rollback()
			return err
		}
		// Positions are dense and deletes are prefix-only, so the
		// oldest retained position is exactly the one past the cutoff
		// — including the emptied journal, whose cutoff is the head.
		floor := cutoff + 1
		if err := qtx.SetAgentSyncFloor(ctx, db.SetAgentSyncFloorParams{
			FloorPos: floor,
			AgentID:  agentID,
		}); err != nil {
			_ = tx.Rollback()
			return err
		}
		// The deleted prefix may hold an item's only events: terminal
		// bookkeeping nothing retained names goes with them.
		if _, err := qtx.DeleteOrphanTerminalItems(ctx, agentID); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := s.commitTx(tx); err != nil {
		return err
	}
	return nil
}
