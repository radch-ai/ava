package memories

// The durable deliverer: one row per (bank, document, item), submitted
// as an ordered append under a caller-minted operation id. A lost
// acknowledgement replays the same id; a restart reconciles before
// submitting anything new; every Hindsight call resolves the active
// setup, so queued work follows a setup change.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	hindsight "github.com/vectorize-io/hindsight/hindsight-clients/go"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/memory"
	"github.com/radch-ai/ava/backend/internal/security"
)

// Trigger kinds, fixed by the invocation wiring.
const (
	TriggerUser  = "user"
	TriggerAgent = "agent"
	TriggerRun   = "run"
)

// Source kinds a delivery can carry.
const (
	SourceConversation = "conversation"
	SourceSave         = "save"
)

// DeliveryStatus reports one bank's fate for a native save.
type DeliveryStatus struct {
	Scope string // user | agent
	State string // queued locally | accepted by Hindsight | failed
	Err   string
}

// EnqueueRequest is one immutable delivery.
type EnqueueRequest struct {
	AgentID    string
	Trigger    string
	ItemID     string
	Source     string
	DocumentID string
	Messages   string
	// RetainContext is the document-level category Hindsight sees. A
	// native save supplies the model's category; conversations use the
	// delivery default.
	RetainContext string
	// SourceTimestamp is the explicit event time of a save, ISO or "".
	// Conversations derive their time from the newest frozen message.
	SourceTimestamp string
}

// fastPollObservations is how many non-terminal status answers a newly
// accepted operation gets at the worker's normal cadence before its
// status checks back off. It never causes a replay or failure.
const fastPollObservations int64 = 5

// Deliverer owns the queue and the single background loop.
type Deliverer struct {
	sqlDB *sql.DB
	q     *db.Queries
	banks *Banks
	conn  ConnFunc
	log   zerolog.Logger

	pollEvery           time.Duration
	submitRetryBase     time.Duration
	maxOperationRetries int // second chances for a batch Hindsight reports failed

	mu      sync.Mutex
	lastMS  int64
	started bool
	cancel  context.CancelFunc
	wake    chan struct{}
	wg      sync.WaitGroup
	now     func() int64
}

func NewDeliverer(sqlDB *sql.DB, conn ConnFunc, log zerolog.Logger) *Deliverer {
	return &Deliverer{
		sqlDB:               sqlDB,
		q:                   db.New(sqlDB),
		banks:               NewBanks(sqlDB),
		conn:                conn,
		log:                 log,
		pollEvery:           2 * time.Second,
		submitRetryBase:     2 * time.Second,
		maxOperationRetries: 5,
		wake:                make(chan struct{}, 1),
		now:                 func() int64 { return time.Now().UnixMilli() },
	}
}

// Start launches the loop: one startup reconcile, then wake/timer
// cycles until Close or the parent context ends.
func (d *Deliverer) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	d.mu.Lock()
	if d.started {
		d.mu.Unlock()
		cancel()
		return
	}
	d.started = true
	d.cancel = cancel
	d.mu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.loop(runCtx)
	}()
}

// Close stops the loop and waits for the in-flight cycle.
func (d *Deliverer) Close(ctx context.Context) {
	d.mu.Lock()
	cancel := d.cancel
	d.started = false
	d.cancel = nil
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (d *Deliverer) loop(ctx context.Context) {
	_ = d.reconcile(ctx)
	ticker := time.NewTicker(d.pollEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-d.wake:
		}
		if err := d.runCycle(ctx); err != nil {
			d.log.Debug().Err(err).Msg("memory delivery cycle")
		}
	}
}

// memoryOff reports a setup that cannot deliver: an unknown mode, Off,
// or External with no endpoint.
func memoryOff(baseURL string, mode apitypes.MemoryMode) bool {
	return mode == "" || mode == apitypes.MemoryModeOff ||
		(mode == apitypes.MemoryModeExternal && baseURL == "")
}

// Enqueue records one delivery per destination bank. It is a no-op when
// memory is off, and idempotent per (bank, document, item).
func (d *Deliverer) Enqueue(ctx context.Context, req EnqueueRequest) error {
	if req.Trigger != TriggerUser && req.Trigger != TriggerAgent && req.Trigger != TriggerRun {
		return fmt.Errorf("unknown trigger %q", req.Trigger)
	}
	if req.Source != SourceConversation && req.Source != SourceSave {
		return fmt.Errorf("unknown source %q", req.Source)
	}
	if strings.TrimSpace(req.Messages) == "" {
		return errors.New("delivery without messages")
	}
	baseURL, _, mode, err := d.conn(ctx)
	// A stopped local runtime is not Off: the row is queued without a
	// destination and delivered once the process returns.
	if err != nil && !errors.Is(err, memory.ErrRuntimeUnavailable) {
		return err
	}
	_, err = d.record(ctx, req, baseURL, mode)
	return err
}

// record stores one delivery per destination bank for a setup the
// caller already resolved. It is a no-op while memory is off.
func (d *Deliverer) record(ctx context.Context, req EnqueueRequest, baseURL string, mode apitypes.MemoryMode) ([]DeliveryStatus, error) {
	if memoryOff(baseURL, mode) {
		return nil, nil
	}

	targets, err := d.destinations(ctx, req.AgentID, req.Trigger)
	if err != nil {
		return nil, err
	}
	statuses := make([]DeliveryStatus, 0, len(targets))
	for _, t := range targets {
		stamp := d.stamp()
		if err := d.q.InsertMemoryDelivery(ctx, db.InsertMemoryDeliveryParams{
			ID:              uuid.NewString(),
			AgentID:         req.AgentID,
			BankID:          t.bankID,
			Destination:     "",
			DocumentID:      req.DocumentID,
			TriggerKind:     req.Trigger,
			SourceKind:      req.Source,
			ItemID:          req.ItemID,
			Messages:        req.Messages,
			RetainContext:   req.RetainContext,
			SourceTimestamp: sql.NullString{String: req.SourceTimestamp, Valid: req.SourceTimestamp != ""},
			OperationID:     uuid.NewString(),
			CreatedMs:       stamp,
			UpdatedMs:       stamp,
		}); err != nil {
			return nil, fmt.Errorf("record delivery: %w", err)
		}
		statuses = append(statuses, d.statusFor(ctx, t, req))
	}
	d.signal()
	return statuses, nil
}

func (d *Deliverer) statusFor(ctx context.Context, t bankTarget, req EnqueueRequest) DeliveryStatus {
	status := DeliveryStatus{Scope: t.scope, State: "queued locally"}
	row, err := d.q.GetDeliveryBySource(ctx, db.GetDeliveryBySourceParams{
		BankID: t.bankID, DocumentID: req.DocumentID, ItemID: req.ItemID,
	})
	if err != nil {
		return status
	}
	switch row.State {
	case "accepted", "done":
		status.State = "accepted by Hindsight"
	case "failed":
		status.State = "failed"
		status.Err = row.LastError.String
	}
	return status
}

// destinations maps the trusted trigger to its banks. Only user
// triggers write the shared user bank; scheduled and delegated runs are
// not new user statements.
func (d *Deliverer) destinations(ctx context.Context, agentID, trigger string) ([]bankTarget, error) {
	agentBank, err := d.banks.AgentBankID(ctx, agentID)
	if err != nil {
		return nil, err
	}
	agent := bankTarget{scope: ScopeAgent, bankID: agentBank, mission: PrivateAgentRetainMission}
	if trigger != TriggerUser {
		return []bankTarget{agent}, nil
	}
	userBank, err := d.banks.UserBankID(ctx)
	if err != nil {
		return nil, err
	}
	return []bankTarget{
		{scope: ScopeUser, bankID: userBank, mission: SharedUserRetainMission},
		agent,
	}, nil
}

// EnqueueConversation builds the retention payload for one successful
// item and queues it for its destination banks under the supplied final
// thread document id.
func (d *Deliverer) EnqueueConversation(ctx context.Context, agentID, trigger, itemID, documentID string) error {
	if strings.TrimSpace(documentID) == "" {
		return errors.New("retention needs a document id")
	}
	baseURL, apiKey, mode, err := d.conn(ctx)
	// Local downtime must not lose capture: the row is queued without a
	// destination and delivered once the runtime returns.
	if err != nil && !errors.Is(err, memory.ErrRuntimeUnavailable) {
		return err
	}
	if memoryOff(baseURL, mode) {
		return nil
	}
	msgs, err := BuildPayload(ctx, d.q,
		security.NewScrubber([]string{apiKey}), agentID, itemID)
	if errors.Is(err, ErrNothingToLearn) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = d.record(ctx, EnqueueRequest{
		AgentID: agentID, Trigger: trigger, ItemID: itemID,
		Source: SourceConversation, DocumentID: documentID, Messages: msgs,
	}, baseURL, mode)
	return err
}

// EnqueueSave queues one explicit model-initiated save. Its document is
// a save-event identity, never the conversation document, and the saved
// text rides Hindsight's content field verbatim — a fact, not a
// fabricated conversation turn. An absent timestamp defers to
// Hindsight's ingestion-time default.
func (d *Deliverer) EnqueueSave(ctx context.Context, agentID, trigger, content, category, timestamp string) ([]DeliveryStatus, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, errors.New("retain needs content")
	}
	timestamp = strings.TrimSpace(timestamp)
	if timestamp != "" {
		parsed, ok := parseTimestamp(timestamp)
		if !ok {
			return nil, errors.New("timestamp must be ISO 8601")
		}
		timestamp = parsed
	}
	if category == "" {
		category = "general"
	}
	// The destination credential is a known secret for this deployment:
	// scrub it exactly like a conversation payload, plus the patterns.
	// The category rides the same outbound item, so it is scrubbed too.
	baseURL, apiKey, mode, err := d.conn(ctx)
	if err != nil && !errors.Is(err, memory.ErrRuntimeUnavailable) {
		return nil, err
	}
	scrubber := security.NewScrubber([]string{apiKey})
	scrubbed, _ := scrubber.ScrubString(content)
	category, _ = scrubber.ScrubString(category)
	if strings.TrimSpace(category) == "" {
		category = "general"
	}

	itemID := uuid.NewString()
	return d.record(ctx, EnqueueRequest{
		AgentID: agentID, Trigger: trigger, ItemID: itemID,
		Source: SourceSave, DocumentID: "save-" + itemID,
		Messages: scrubbed, RetainContext: category,
		SourceTimestamp: timestamp,
	}, baseURL, mode)
}

// LatestPendingQueuedAt returns the original queue time of the newest
// progressable batch for this agent: accepted work, or a due pending
// head. Outage backoff and successors blocked behind a head never
// trigger the wait. Zero time means there is no progressable work.
func (d *Deliverer) LatestPendingQueuedAt(ctx context.Context, agentID string) (time.Time, error) {
	ms, err := d.q.LatestProgressableDeliveryQueuedAt(ctx, db.LatestProgressableDeliveryQueuedAtParams{
		AgentID:       agentID,
		NextAttemptMs: sql.NullInt64{Int64: d.now(), Valid: true},
	})
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(ms), nil
}

func (d *Deliverer) signal() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// stamp returns a strictly increasing millisecond stamp, so rows
// enqueued back-to-back keep their order.
func (d *Deliverer) stamp() int64 {
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if now <= d.lastMS {
		now = d.lastMS + 1
	}
	d.lastMS = now
	return now
}

// backoff doubles the retry base up to 128s. Attempts are one-based:
// 1 gives 4s, 2 gives 8s, and 6 or more stay at 128s.
func (d *Deliverer) backoff(attempts int64) time.Duration {
	return d.submitRetryBase * time.Duration(1<<min(int(attempts), 6))
}

// retryNow clears submit backoff; tests use it to avoid sleeping.
func (d *Deliverer) retryNow(ctx context.Context) error {
	_, err := d.sqlDB.ExecContext(ctx,
		`UPDATE memory_deliveries SET next_attempt_ms = 0 WHERE state = 'pending'`)
	return err
}

// lookup resolves the setup for one Hindsight call. A nil client with a
// nil error means memory has no usable setup right now: Off, or a local
// runtime that is stopped. The row keeps waiting.
func (d *Deliverer) lookup(ctx context.Context) (*hindsight.APIClient, string, error) {
	client, baseURL, _, err := clientFrom(ctx, d.conn)
	if errors.Is(err, ErrMemoryOff) || errors.Is(err, memory.ErrRuntimeUnavailable) {
		return nil, "", nil
	}
	return client, baseURL, err
}

// runCycle performs one maintenance pass. A no-op while memory is off:
// pending rows stay durable and nothing is submitted.
func (d *Deliverer) runCycle(ctx context.Context) error {
	if err := d.submitDue(ctx); err != nil {
		return err
	}
	return d.pollAccepted(ctx)
}

// reconcile runs once at startup and resolves rows a previous process
// left unfinished, before anything new is submitted: accepted rows and
// attempted pending heads whose acknowledgement was lost. An unknown
// outcome is never a permanent park: the frozen payload is scheduled
// for replay under the same operation id, so the document makes
// progress while its successors stay ordered behind it.
func (d *Deliverer) reconcile(ctx context.Context) error {
	rows, err := d.q.ListDueAcceptedDeliveries(ctx, sql.NullInt64{Int64: d.now(), Valid: true})
	if err != nil {
		return err
	}
	lost, err := d.q.ListLostAckHeads(ctx)
	if err != nil {
		return err
	}
	rows = append(rows, lost...)
	return d.pollOperations(ctx, rows)
}

func (d *Deliverer) pollOperations(ctx context.Context, rows []db.MemoryDelivery) error {
	for _, row := range rows {
		client, _, err := d.lookup(ctx)
		if err != nil {
			return err
		}
		if client == nil {
			return nil
		}
		status, err := d.operationStatus(ctx, client, row)
		if err != nil {
			if errors.Is(err, errOperationMissing) {
				if err := d.replay(ctx, row, "operation outcome unknown (status lookup missing)"); err != nil {
					return err
				}
				continue
			}
			if err := d.rescheduleSlowedPoll(ctx, row); err != nil {
				return err
			}
			continue
		}
		if err := d.applyStatus(ctx, client, row, status); err != nil {
			return err
		}
	}
	return nil
}

func (d *Deliverer) submitDue(ctx context.Context) error {
	rows, err := d.q.ListSubmittableDeliveries(ctx, sql.NullInt64{
		Int64: d.now(), Valid: true,
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		head, err := d.q.GetOpenHeadForDocument(ctx, db.GetOpenHeadForDocumentParams{
			BankID: row.BankID, DocumentID: row.DocumentID,
		})
		if err != nil {
			continue
		}
		if head.ID != row.ID {
			continue // an earlier row for this document is still in flight
		}
		// Every submit resolves the setup itself: queued work follows a
		// settings switch, and this row's bank and payload land together.
		client, baseURL, err := d.lookup(ctx)
		if err != nil {
			return err
		}
		if client == nil {
			return nil
		}
		// The destination bank carries its mission before any retain
		// lands. A failure here is unavailability, not rejection: the
		// row stays pending for the next cycle.
		userBank, err := d.banks.UserBankID(ctx)
		if err != nil {
			return err
		}
		mission := PrivateAgentRetainMission
		if row.BankID == userBank {
			mission = SharedUserRetainMission
		}
		if err := d.banks.EnsureRemote(ctx, client, row.BankID, mission); err != nil {
			d.log.Debug().Err(err).Str("bank_id", row.BankID).
				Msg("memory bank unavailable; delivery stays queued")
			continue
		}
		merged, err := d.coalesce(ctx, row)
		if err != nil {
			return err
		}
		if err := d.submit(ctx, client, baseURL, merged); err != nil {
			return err
		}
	}
	return nil
}

// maxSubmissionBytes bounds one frozen submission. Coalescing stops
// before the combined conversation array grows past it, and the
// successors that did not fit wait for the next batch. A single turn
// larger than the bound still travels alone: Hindsight splits an
// oversized document server-side, and truncating here would lose text.
const maxSubmissionBytes = 256 << 10

// coalesce merges every later pending row for the same document into
// the head, preserving order — but only into a head that was never
// attempted: an in-flight payload is frozen for replay under its
// original operation id, and a successor must never overtake it. The
// merged payload and the successor markings commit in one transaction,
// so a crash can lose neither the payload nor the queued successors.
// Merged rows stay visible as done.
func (d *Deliverer) coalesce(ctx context.Context, head db.MemoryDelivery) (db.MemoryDelivery, error) {
	if head.SubmitAttempts > 0 {
		return head, nil
	}
	pending, err := d.q.ListPendingForDocument(ctx, db.ListPendingForDocumentParams{
		BankID: head.BankID, DocumentID: head.DocumentID,
	})
	if err != nil {
		return head, err
	}
	merged := head.Messages
	var successors []db.MemoryDelivery
	for _, row := range pending {
		if row.ID == head.ID {
			continue
		}
		combined, err := mergeMessages(merged, row.Messages)
		if err != nil {
			return head, err
		}
		if len(combined) > maxSubmissionBytes {
			break // this successor and everything after it wait for the next batch
		}
		successors = append(successors, row)
		merged = combined
	}
	if len(successors) == 0 {
		return head, nil
	}

	tx, err := d.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return head, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := d.q.WithTx(tx)
	// The head's frozen payload exists before any successor leaves the
	// queue, and both land only together.
	stamp := d.stamp()
	if err := qtx.MergeDeliveryMessages(ctx, db.MergeDeliveryMessagesParams{
		Messages: merged, UpdatedMs: stamp, ID: head.ID,
	}); err != nil {
		return head, err
	}
	for _, row := range successors {
		if err := qtx.MarkDeliveryCoalesced(ctx, db.MarkDeliveryCoalescedParams{
			CoalescedInto: sql.NullString{String: head.ID, Valid: true},
			UpdatedMs:     stamp,
			ID:            row.ID,
		}); err != nil {
			return head, err
		}
	}
	if err := tx.Commit(); err != nil {
		return head, err
	}
	head.Messages = merged
	return head, nil
}

func mergeMessages(a, b string) (string, error) {
	var first, second []json.RawMessage
	if err := json.Unmarshal([]byte(a), &first); err != nil {
		return "", fmt.Errorf("merge head messages: %w", err)
	}
	if err := json.Unmarshal([]byte(b), &second); err != nil {
		return "", fmt.Errorf("merge successor messages: %w", err)
	}
	combined, err := json.Marshal(append(first, second...))
	if err != nil {
		return "", err
	}
	return string(combined), nil
}

// submit sends one async append under the row's stored operation id.
// The id changes only in resubmit, after Hindsight closed the previous
// operation, so a lost acknowledgement always replays the same one.
func (d *Deliverer) submit(ctx context.Context, client *hindsight.APIClient, baseURL string, row db.MemoryDelivery) error {
	docID := row.DocumentID
	appendMode := "append"
	label := row.RetainContext
	if label == "" {
		label = deliveryContext(row)
	}
	async := true
	opID := row.OperationID

	// The wire content is always a string: the conversation array
	// serialized for conversation rows, the scrubbed fact for saves.
	// Hindsight rejects a raw content-block array on real servers.
	item := hindsight.MemoryItem{
		Content:    hindsight.TextContent(row.Messages),
		DocumentId: *hindsight.NewNullableString(&docID),
		UpdateMode: *hindsight.NewNullableString(&appendMode),
		Context:    *hindsight.NewNullableString(&label),
	}
	if ts := itemTimestamp(row); ts != "" {
		item.Timestamp = *hindsight.NewNullableTimestamp(&hindsight.Timestamp{String: &ts})
	}
	// Record the attempt before the wire: a crash or a failed
	// acknowledgement write after the request was sent must not make
	// the frozen payload look mergeable.
	if err := d.q.MarkDeliveryAttempted(ctx, db.MarkDeliveryAttemptedParams{
		Destination: baseURL, UpdatedMs: d.stamp(), ID: row.ID,
	}); err != nil {
		return fmt.Errorf("record delivery attempt: %w", err)
	}
	row.SubmitAttempts++
	_, httpResp, err := client.MemoryAPI.RetainMemories(ctx, row.BankID).
		RetainRequest(hindsight.RetainRequest{
			Items:       []hindsight.MemoryItem{item},
			Async:       &async,
			OperationId: *hindsight.NewNullableString(&opID),
		}).Execute()
	if err == nil {
		return d.q.MarkDeliveryAccepted(ctx, db.MarkDeliveryAcceptedParams{
			UpdatedMs: d.stamp(), ID: row.ID,
		})
	}
	if httpResp != nil && definitiveStatus(httpResp.StatusCode) {
		return d.fail(ctx, row.ID, fmt.Sprintf("retain rejected: HTTP %d", httpResp.StatusCode))
	}
	// Transient: a network failure, throttling, an auth hiccup, or a
	// server error. The row stays queued under the same operation id;
	// the counter only drives the capped backoff, and an outage of any
	// length never expires work.
	attempts := row.SubmitAttempts
	next := d.now() + d.backoff(attempts).Milliseconds()
	return d.q.MarkDeliverySubmitRetry(ctx, db.MarkDeliverySubmitRetryParams{
		NextAttemptMs: sql.NullInt64{Int64: next, Valid: true},
		LastError:     sql.NullString{String: err.Error(), Valid: true},
		UpdatedMs:     d.stamp(),
		ID:            row.ID,
	})
}

// definitiveStatus reports a rejection retrying cannot fix: the
// payload, operation id, or destination bank was refused outright.
// Everything else — a missing response, auth, throttling, or a server
// error — stays queued until the destination is reachable again.
func definitiveStatus(code int) bool {
	switch code {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// pollAccepted advances accepted rows whose status check is due.
func (d *Deliverer) pollAccepted(ctx context.Context) error {
	rows, err := d.q.ListDueAcceptedDeliveries(ctx, sql.NullInt64{Int64: d.now(), Valid: true})
	if err != nil {
		return err
	}
	return d.pollOperations(ctx, rows)
}

// schedulePoll persists one status observation. Observations past the
// fast window use the capped backoff via next_attempt_ms; the operation
// stays accepted under its id and its document stays ordered.
func (d *Deliverer) schedulePoll(ctx context.Context, row db.MemoryDelivery, observations int64) error {
	next := sql.NullInt64{}
	if observations > fastPollObservations {
		next = sql.NullInt64{
			Int64: d.now() + d.backoff(observations-fastPollObservations).Milliseconds(),
			Valid: true,
		}
	}
	if err := d.q.ScheduleDeliveryPoll(ctx, db.ScheduleDeliveryPollParams{
		PollAttempts:  observations,
		NextAttemptMs: next,
		UpdatedMs:     d.stamp(),
		ID:            row.ID,
	}); err != nil {
		return err
	}
	if row.PollAttempts <= fastPollObservations && observations > fastPollObservations {
		d.log.Warn().Str("delivery_id", row.ID).Str("operation_id", row.OperationID).
			Msg("memory operation still running; polling less often")
	}
	return nil
}

// rescheduleSlowedPoll keeps a slowed accepted row on its current
// interval after a transient status or retry error, without counting a
// new observation. Fast rows and pending lost-ack heads keep their
// existing next-cycle behavior.
func (d *Deliverer) rescheduleSlowedPoll(ctx context.Context, row db.MemoryDelivery) error {
	if row.State != "accepted" || row.PollAttempts <= fastPollObservations {
		return nil
	}
	return d.schedulePoll(ctx, row, row.PollAttempts)
}

var errOperationMissing = errors.New("operation missing")

func (d *Deliverer) operationStatus(ctx context.Context, client *hindsight.APIClient, row db.MemoryDelivery) (string, error) {
	status, httpResp, err := client.OperationsAPI.
		GetOperationStatus(ctx, row.BankID, row.OperationID).Execute()
	if err != nil {
		if httpResp != nil && httpResp.StatusCode == http.StatusNotFound {
			return "", errOperationMissing
		}
		return "", err
	}
	if status == nil {
		return "", errOperationMissing
	}
	return status.Status, nil
}

func (d *Deliverer) applyStatus(ctx context.Context, client *hindsight.APIClient, row db.MemoryDelivery, status string) error {
	switch status {
	case "completed":
		return d.q.MarkDeliveryDone(ctx, db.MarkDeliveryDoneParams{
			UpdatedMs: d.stamp(), ID: row.ID,
		})
	case "not_found":
		// The pinned server answers an absent operation with HTTP 200
		// and this status. It is an unknown outcome, not proof that the
		// append was received or rejected.
		return d.replay(ctx, row, "operation outcome unknown (status not found)")
	case "failed", "cancelled":
		if row.RetryAttempts >= int64(d.maxOperationRetries) {
			return d.fail(ctx, row.ID, "operation retries exhausted")
		}
		_, httpResp, err := client.OperationsAPI.RetryOperation(ctx, row.BankID, row.OperationID).Execute()
		switch {
		case err == nil:
			return d.q.MarkDeliveryRetryPending(ctx, db.MarkDeliveryRetryPendingParams{
				UpdatedMs: d.stamp(), ID: row.ID,
			})
		case httpResp != nil && httpResp.StatusCode == http.StatusNotFound:
			// The record is gone: an unknown outcome, not a failure.
			return d.replay(ctx, row, "retry refused: operation missing")
		case httpResp != nil && httpResp.StatusCode == http.StatusConflict:
			return d.resubmit(ctx, row)
		default:
			// Unreachable Hindsight or a server error: fast rows retry
			// next cycle; slowed rows keep their current interval.
			return d.rescheduleSlowedPoll(ctx, row)
		}
	default:
		// Non-terminal: pending or processing.
		if row.State == "pending" {
			// The operation exists, so the append was received; the
			// acknowledgement was what went missing.
			return d.q.MarkDeliveryAccepted(ctx, db.MarkDeliveryAcceptedParams{
				UpdatedMs: d.stamp(), ID: row.ID,
			})
		}
		return d.schedulePoll(ctx, row, row.PollAttempts+1)
	}
}

// replay schedules the frozen payload — same document, same operation
// id — for another submit after a backoff. Hindsight returns the
// existing operation when it already knows the id and records the
// append otherwise, so an unknown outcome always resolves instead of
// parking the document forever. Attempts only grow the backoff.
func (d *Deliverer) replay(ctx context.Context, row db.MemoryDelivery, reason string) error {
	d.log.Warn().Str("delivery_id", row.ID).Str("reason", reason).
		Msg("memory delivery outcome unknown; replaying the frozen payload under its operation id")
	attempts := row.SubmitAttempts + 1
	next := d.now() + d.backoff(attempts).Milliseconds()
	return d.q.MarkDeliveryReplayPending(ctx, db.MarkDeliveryReplayPendingParams{
		NextAttemptMs: sql.NullInt64{Int64: next, Valid: true},
		LastError:     sql.NullString{String: reason, Valid: true},
		UpdatedMs:     d.stamp(),
		ID:            row.ID,
	})
}

// resubmit answers a refused retry the way Hindsight's own refusal says
// to: the operation is closed for good, so the frozen payload travels
// again under a new operation id. Each resubmission spends a retry; the
// last refusal fails the row.
func (d *Deliverer) resubmit(ctx context.Context, row db.MemoryDelivery) error {
	if row.RetryAttempts+1 >= int64(d.maxOperationRetries) {
		return d.fail(ctx, row.ID, "Hindsight closed the operation and refused its retries")
	}
	d.log.Warn().Str("delivery_id", row.ID).
		Msg("Hindsight refused the retry; resubmitting the frozen payload as a new operation")
	return d.q.MarkDeliveryResubmitted(ctx, db.MarkDeliveryResubmittedParams{
		OperationID: uuid.NewString(), UpdatedMs: d.stamp(), ID: row.ID,
	})
}

// fail marks one batch failed. Its merged turns were never confirmed, so
// they return to the queue in the same transaction: a crash can leave
// neither half done. The reason is surfaced in the database and the log.
func (d *Deliverer) fail(ctx context.Context, id, reason string) error {
	tx, err := d.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := d.q.WithTx(tx)
	rows, err := qtx.MarkDeliveryFailed(ctx, db.MarkDeliveryFailedParams{
		LastError: sql.NullString{String: reason, Valid: true},
		UpdatedMs: d.stamp(),
		ID:        id,
	})
	if err != nil {
		return err
	}
	if rows == 1 {
		if err := qtx.ReopenCoalescedDeliveries(ctx, db.ReopenCoalescedDeliveriesParams{
			UpdatedMs:     d.stamp(),
			CoalescedInto: sql.NullString{String: id, Valid: true},
		}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if rows == 1 {
		d.log.Warn().Str("delivery_id", id).Str("reason", reason).Msg("memory delivery dropped")
	}
	return nil
}

// deliveryContext is the document-level category Hindsight sees. It is
// document metadata, never a per-message attribution.
func deliveryContext(row db.MemoryDelivery) string {
	if row.SourceKind == SourceSave {
		return "explicit save"
	}
	return "conversation"
}

// parseTimestamp reads a supported timestamp and returns the text ava
// stores and sends: its own RFC 3339 rendering. Supported forms: a
// date; a date-time at minute or second precision, "T", a lowercase
// "t", or a space between date and time; "Z" or a ±HH:MM, ±HHMM, or
// ±HH offset; optional fractional seconds; and "unset" in any case.
// Every other spelling fails the call with "timestamp must be ISO
// 8601". Hindsight therefore only ever receives a timestamp ava
// formatted, so a one-digit hour or an offset of 24 hours or more
// cannot fail a row; the placeholder years 1 and 9999 are rejected
// here too.
func parseTimestamp(ts string) (string, bool) {
	if strings.EqualFold(ts, "unset") {
		return "unset", true
	}
	if len(ts) > 10 && (ts[10] == ' ' || ts[10] == 't') {
		ts = ts[:10] + "T" + ts[11:]
	}
	for _, layout := range timestampLayouts {
		t, err := time.Parse(layout, ts)
		if err != nil {
			continue
		}
		if _, offset := t.Zone(); offset <= -24*60*60 || offset >= 24*60*60 {
			return "", false
		}
		if t.Year() <= 1 || t.Year() >= 9999 {
			return "", false
		}
		return t.Format(time.RFC3339Nano), true
	}
	return "", false
}

// timestampLayouts are the extended forms datetime.fromisoformat holds;
// a fractional second follows any seconds field.
var timestampLayouts = []string{
	"2006-01-02T15:04:05Z07:00",
	"2006-01-02T15:04:05-0700",
	"2006-01-02T15:04:05-07",
	"2006-01-02T15:04:05",
	"2006-01-02T15:04Z07:00",
	"2006-01-02T15:04-0700",
	"2006-01-02T15:04-07",
	"2006-01-02T15:04",
	"2006-01-02",
}

// itemTimestamp is the source event time the item carries: a save's
// supplied time, or the newest frozen conversation message's. Empty
// means the field is omitted, so Hindsight applies its ingestion-time
// default instead of a fabricated enqueue time.
func itemTimestamp(row db.MemoryDelivery) string {
	if row.SourceKind == SourceSave {
		return row.SourceTimestamp.String
	}
	var msgs []TurnMessage
	if err := json.Unmarshal([]byte(row.Messages), &msgs); err != nil || len(msgs) == 0 {
		return ""
	}
	return msgs[len(msgs)-1].Timestamp
}
