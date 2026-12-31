# Memory runtime

Dev/runtime notes. User guide: [Memory plugin](../memory.md).

This file covers non-obvious contracts and limits. Exact tool arguments, retry
timings, update phases, and dependency pins live in the code and its tests.

## Configuration

- One config row selects `off`, `external`, or `local`. Switching mode clears
  the old mode's fields; Off also clears the external key.
- The external key is vault-encrypted and write-only. A blank key reuses it
  only for the same External server and is valid for keyless servers. Key
  deletion is immediate and independent of Save.
- `GET /api/memory` has no side effects. Test never saves. Save re-tests
  enabled modes; failure keeps the previous configuration and key.
- A probe authenticates, requires Hindsight API major `1`, and lists banks
  read-only. It never creates a bank or retains a fact. Hindsight `401`/`403`
  is a connection failure, never an ava session failure.
- A saved Local model resolves through the same provider/default-model rule
  as chat. External mode leaves model configuration to that server.
- Run assembly fixes memory status, tool registration, and the recalled
  block. Later tool calls resolve current config.

## Local runtime

- The path may be an executable, a user virtualenv with `hindsight-api`, or a
  receipt-owned root. Missing/empty paths install only with
  `installIfMissing`; unrelated non-empty directories are refused.
  `.ava-provisioning` marks an interrupted ava install that may be rebuilt.
- The installer verifies its code-pinned uv artifact, keeps toolchain and
  caches inside the root, and does not use system Python, pip, package
  managers, or shell profiles. The child binds loopback with a generated
  tenant token, isolated `HOME`/PG0 directories, MCP disabled, and an
  allowlisted environment.
- The Local runtime is Linux-only: other platforms refuse Test, Save, Start,
  and updates before touching any state. A state-directory lock prevents two
  owners. ava supervises only its own child and never adopts by port or PID.
  `runtime-process.json` identifies the previous runtime; a confirmed stop
  removes it and an unconfirmed stop retains it for reconciliation. **Stopped**
  means no process carries `AVA_MEMORY_LAUNCH_ID` and `postmaster.pid` names no
  live postmaster (PID and start time matched, 5 s tolerance; the start time
  is derived from the wall clock, so a clock step beyond the tolerance can
  make a live unowned postmaster read as absent — the marker scan still finds
  an owned one). Only marker-carrying processes are signalled; a postmaster
  without the marker is reported and left alone, and unprovable state requires
  manual verification before removing the record.
- Updates target only the saved receipt-owned installation. The candidate is
  installed beside the previous version, the database is snapshotted, and the
  candidate is probed before commit.
- `pending-update.json` makes update progress durable. Uncommitted work
  restores the previous runtime/database pair; a committed update only retries
  cleanup and is never rolled back for cleanup failure. A missing required
  snapshot is an error. Off/External restores on disk and validates on the next
  Local start.
- One transition has a 45-minute budget. Shutdown is bounded at 85 seconds for
  the Local runtime: a 60 s stop grace and a 20 s marker sweep; closing the
  supervisor then gives remaining MCP units up to 20 s. Unfinished recovery
  resumes at the next start. An enabled runtime runs under the `suture/v4`
  supervisor and restarts after a crash.

## Conversation memory

- Bank IDs derive from one persisted namespace: `<namespace>-user` and
  `<namespace>-<agentID>`. Recreated UUID agents get new banks; fixed IDs keep
  theirs. There is no mapping table, suffix, sanitization, or fallback.
- Before every recall, reflect, or retention operation, ava calls
  `CreateOrUpdateBank` with that bank's retain mission. There is no cache or
  scheduled repair. Hindsight extracts under the mission; ava keeps no second
  classifier.
- Production automatic retention currently uses `triggerUser`, which writes
  the user and agent banks. Agent/run triggers support agent-only delivery but
  have no production caller. Models never supply bank IDs.
- Tools register from memory being enabled, not runtime readiness. Reads report
  unavailable when the runtime is stopped; `retain` can still queue locally.
  Tool failures are result text, never turn errors.
- Automatic recall runs once per run after a bounded pending-work wait. Its
  block is request-local, re-fitted for each model call, never stored or
  retained again, and never fails the turn when unavailable.
- Retention starts only after `FinishItem` commits a successful answer. The
  committed `item_finished` thread ID is the document ID. Failed/stopped runs
  are not queued; enqueue failure is logged without failing the reply.
- The payload is original user input plus the terminal answer. Tool
  calls/results, reasoning, errors, and compaction summaries are excluded.
- Delivery rows are unique per `(bank, document, item)`. Only a document's
  oldest open row submits; later unattempted rows may coalesce. Unknown
  outcomes replay the same operation ID; closed operations get a new ID.
  Every attempt resolves current setup, and Off pauses the queue.
- There is no catch-up for a crash or queue-write failure between
  final-response commit and retention enqueue.

## Documents and persistence

- A Hindsight document only groups updates; recall remains bank-wide.
  Automatic retention freezes the final thread ID in its delivery row.
  Compaction and `/new` start new documents; explicit `retain` uses
  `save-<itemID>`. Append requires Hindsight document-text storage.
- Local data and runtime state live under
  `<AVA_DATA_DIR>/memory/hindsight` and survive path/version/update/mode
  changes. The default install root is `<AVA_DATA_DIR>/runtimes/hindsight`;
  receipts live under `<AVA_DATA_DIR>/memory/receipts`. No delete/uninstall
  path exists.
- External mode, including Docker, stores only URL and key in ava. Its
  database, volumes, backups, retention, and deletion are external.

## Accepted limits

- Recovery covers process crashes, not power loss. Record writes/removals,
  receipts, and database snapshots are not power-loss durable.
- A SIGKILLed ava leaves the Hindsight API and PostgreSQL running until the
  next start, which finds them by launch marker and stops them first.

## Verification

- `just memory-acceptance` is opt-in and outside the ordinary Playwright suite.
  It drives a real browser and Hindsight runtime, starting from an older
  fixture release and exercising the real updater; it does not test
  conversation ingestion or paid inference. All four `AVA_DEV_*` variables
  are required and both dev providers are seeded; each Memory run
  randomly uses one of the two keyed providers. Cleanup is verified on normal,
  failed, cancelled, and unexpected-exit paths, but a hard-killed runner can
  leave temp debris.
