-- The per-bank delivery queue. A row's payload is immutable while it is
-- in flight: it is minted at insert, so a replay of an unknown outcome
-- sends the same content. The operation id is minted with it and changes
-- only when Hindsight closes the operation and refuses to retry it.
-- Ordering within one (bank, document) is the row's created_ms; only
-- the head row may be in flight at a time.

-- name: InsertMemoryDelivery :exec
INSERT INTO memory_deliveries
    (id, agent_id, bank_id, destination, document_id, trigger_kind, source_kind,
     item_id, messages, retain_context, source_timestamp, operation_id, state,
     created_ms, updated_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)
ON CONFLICT (bank_id, document_id, item_id) DO NOTHING;

-- name: ListSubmittableDeliveries :many
-- Pending rows whose backoff has elapsed, oldest first so the head of
-- each document goes before its successors.
SELECT * FROM memory_deliveries
WHERE state = 'pending'
  AND (next_attempt_ms IS NULL OR next_attempt_ms <= ?)
ORDER BY created_ms, id;

-- name: ListPendingForDocument :many
-- Every pending row for one (bank, document), oldest first. The first
-- is the head; the rest are unsent successors that may coalesce into it.
SELECT * FROM memory_deliveries
WHERE state = 'pending' AND bank_id = ? AND document_id = ?
ORDER BY created_ms, id;

-- name: ListDueAcceptedDeliveries :many
-- Accepted rows whose next status check is due. Slowed rows carry a
-- future next_attempt_ms; their documents stay ordered behind them.
SELECT * FROM memory_deliveries
WHERE state = 'accepted'
  AND (next_attempt_ms IS NULL OR next_attempt_ms <= ?)
ORDER BY created_ms, id;

-- name: ListLostAckHeads :many
-- Pending rows whose submission was attempted but never acknowledged.
-- Startup reconciliation asks Hindsight for the operation; an unknown
-- outcome schedules the frozen payload for replay under the same id.
SELECT * FROM memory_deliveries
WHERE state = 'pending' AND submit_attempts > 0
ORDER BY created_ms, id;

-- name: LatestProgressableDeliveryQueuedAt :one
-- The newest progressable batch's original queue time: accepted work,
-- or a pending head due now. Work in outage backoff and successors
-- blocked behind a head never trigger the wait.
SELECT m.created_ms FROM memory_deliveries m
WHERE m.agent_id = ?
  AND (
    m.state = 'accepted'
    OR (m.state = 'pending'
        AND (m.next_attempt_ms IS NULL OR m.next_attempt_ms <= ?)
        AND NOT EXISTS (
            SELECT 1 FROM memory_deliveries earlier
            WHERE earlier.bank_id = m.bank_id
              AND earlier.document_id = m.document_id
              AND earlier.id <> m.id
              AND earlier.state IN ('pending', 'accepted')
              AND (earlier.created_ms < m.created_ms
                   OR (earlier.created_ms = m.created_ms AND earlier.id < m.id))
        ))
  )
ORDER BY m.created_ms DESC, m.id DESC
LIMIT 1;

-- name: MarkDeliveryAccepted :exec
UPDATE memory_deliveries
SET state = 'accepted', next_attempt_ms = NULL, updated_ms = ?
WHERE id = ? AND state = 'pending';

-- name: MarkDeliveryDone :exec
UPDATE memory_deliveries
SET state = 'done', last_error = NULL, updated_ms = ?
WHERE id = ? AND state IN ('pending', 'accepted');

-- name: MarkDeliveryRetryPending :exec
-- A failed or cancelled operation that was re-queued upstream resumes
-- normal fast polling, clearing any slow schedule; retry_attempts bounds
-- provider-side retries. A lost-ack head is admitted too: the status
-- answer proves the append was received, so only its acknowledgement
-- went missing. The poll counter restarts with the retry.
UPDATE memory_deliveries
SET state = 'accepted', retry_attempts = retry_attempts + 1,
    poll_attempts = 0, next_attempt_ms = NULL, updated_ms = ?
WHERE id = ? AND state IN ('pending', 'accepted');

-- name: MarkDeliveryFailed :execrows
UPDATE memory_deliveries
SET state = 'failed', last_error = ?, updated_ms = ?
WHERE id = ? AND state IN ('pending', 'accepted');

-- name: MergeDeliveryMessages :exec
UPDATE memory_deliveries
SET messages = ?, updated_ms = ?
WHERE id = ? AND state = 'pending';

-- name: MarkDeliveryCoalesced :exec
UPDATE memory_deliveries
SET state = 'done', coalesced_into = ?, updated_ms = ?
WHERE id = ? AND state = 'pending';

-- name: ReopenCoalescedDeliveries :exec
-- The batch that carried these rows failed before Hindsight confirmed
-- it: they return to the queue as if never packed, to travel in a later
-- batch.
UPDATE memory_deliveries
SET state = 'pending', coalesced_into = NULL, updated_ms = ?
WHERE coalesced_into = ? AND state = 'done';

-- name: GetOpenHeadForDocument :one
-- The oldest not-yet-finished row for one (bank, document). Only the
-- head may submit; later rows wait so updates stay ordered.
SELECT * FROM memory_deliveries
WHERE bank_id = ? AND document_id = ?
  AND state IN ('pending', 'accepted')
ORDER BY created_ms, id
LIMIT 1;

-- name: MarkDeliveryAttempted :exec
-- Records the attempt before the HTTP call. A crash or a failed
-- acknowledgement write after the request was sent must leave the row
-- visibly attempted, so coalescing never rewrites a payload Hindsight
-- may already hold under the frozen operation id. destination records
-- the base URL of this attempt; nothing compares it.
UPDATE memory_deliveries
SET submit_attempts = submit_attempts + 1, destination = ?, updated_ms = ?
WHERE id = ? AND state = 'pending';

-- name: MarkDeliverySubmitRetry :exec
-- A submit that did not reach Hindsight (or hit a transient refusal)
-- stays pending under the same operation id; outages never expire
-- work. The attempt is already recorded, so this only schedules the
-- backoff.
UPDATE memory_deliveries
SET next_attempt_ms = ?, last_error = ?, updated_ms = ?
WHERE id = ? AND state = 'pending';

-- name: GetDeliveryBySource :one
-- The row a repeat enqueue collides with; its state is the status a
-- native retain reports.
SELECT * FROM memory_deliveries
WHERE bank_id = ? AND document_id = ? AND item_id = ?;

-- name: MarkDeliveryReplayPending :exec
-- A missing operation is retried under the frozen payload and original
-- operation id after a backoff: Hindsight returns the existing
-- operation or records the first one. The poll counter restarts with
-- the replay, and submit_attempts grows the backoff while keeping the
-- row's payload frozen; neither expires work or replays an operation
-- that is still known.
UPDATE memory_deliveries
SET state = 'pending', submit_attempts = submit_attempts + 1,
    poll_attempts = 0,
    next_attempt_ms = ?, last_error = ?, updated_ms = ?
WHERE id = ? AND state IN ('pending', 'accepted');

-- name: MarkDeliveryResubmitted :exec
-- Hindsight closed this operation and refused to retry it, so its id can
-- never run again. The frozen payload goes out once more under a new id,
-- persisted here before any submit. submit_attempts stays, so the row is
-- never merged into and a crash before the send reconciles like a lost
-- acknowledgement.
UPDATE memory_deliveries
SET state = 'pending', operation_id = ?,
    retry_attempts = retry_attempts + 1, poll_attempts = 0,
    next_attempt_ms = NULL, updated_ms = ?
WHERE id = ? AND state IN ('pending', 'accepted');

-- name: ScheduleDeliveryPoll :exec
-- Record one non-terminal status observation and schedule the next
-- status check. Fast observations leave next_attempt_ms NULL so the
-- normal worker cadence polls them. Slowed observations set a future
-- due time; poll_attempts never expires or replays a known operation.
UPDATE memory_deliveries
SET poll_attempts = ?, next_attempt_ms = ?, updated_ms = ?
WHERE id = ? AND state = 'accepted';
