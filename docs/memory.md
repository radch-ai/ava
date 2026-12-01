# Memory plugin

Plugins → Memory configures the Hindsight service ava uses for long-term
memory. This page covers configuration, authenticated connection testing, and
the ava-supervised local runtime. It does not create memory banks, retain or
recall conversations, or import history — a successful connection means the
service is reachable and compatible, not that memory is active.

## Modes

- **Off** (default) — no memory work. Saving Off writes only the mode; the other
  mode's settings and the stored API key stay for the next switch.
- **External HTTP** — Hindsight Cloud or a self-run server. The API key is
  write-only and sealed in the runtime vault; responses only report whether one
  is stored. A Hindsight `401` is shown as a connection failure, never as an ava
  session expiry. A stored key is removed only by the explicit trash action:
  confirmed once, deleted immediately through `DELETE /api/memory/api-key` with
  no connection test — removal works while the server is unreachable, leaves
  the saved configuration untouched, and never affects the local runtime's
  tenant token. A blank field still keeps the stored key.
- **Local runtime** — ava starts and stops a Hindsight process on this machine.
  The memory model is the extraction/reflect LLM, resolved through the same
  provider rows and default-model rule as chat.

An enabled Save is connection-tested again server-side before anything
persists. The test reads the Hindsight API version, checks it is `1.x`, and
lists banks with the configured key: public health alone proves neither
credentials nor database readiness. Testing never creates a bank or retains a
test fact.

## Data paths

`AVA_DATA_DIR` is the writable root (default:
`${XDG_DATA_HOME:-$HOME/.local/share}/ava`).

- Runtime prefill and owned installations: `<dataDir>/runtimes/hindsight`
- Installation receipts: `<dataDir>/memory/receipts/`
- Local runtime state (embedded PostgreSQL, Python/uv caches, logs):
  `<dataDir>/memory/hindsight/`
- External/local settings and the sealed key: the ava database and runtime vault

## Local runtime

The runtime path accepts an existing Hindsight executable, an existing
virtualenv containing `bin/hindsight-api`, or an ava-provisioned installation
root. A missing or empty dedicated directory is provisioned only when **Install
if missing** is checked; an unrelated non-empty directory is refused, never
repaired.

Provisioning downloads a pinned uv release, verifies a code-pinned SHA-256,
creates a private Python environment, and installs the locked wheel set — every
package pinned with its hashes — under the installation root. It does not use
the system Python, pip, or shell profiles. The first install downloads packages
and local model weights, so it is slow and needs disk space.

Startup never installs or upgrades. A saved local runtime that is missing or
broken leaves chat and the API available while memory reports the failure.

The child binds loopback with an ava-generated tenant API key, an isolated
`HOME`/`PG0_HOME`, MCP disabled, and an allowlisted environment. Only processes
ava started are supervised; a process found by port or PID is never adopted.
One ava process owns a runtime state directory at a time.

Every launch is recorded in `runtime-process.json` beside the runtime lock:
launch id, kernel boot id, and the leader's PID/start time. When a later ava
holds the lock and finds verified leftovers of a dead ava's launch — matched by
the launch marker and the state directory, never by name, port, or PID alone —
it stops them and starts exactly one replacement. Unprovable states (a corrupt
record, a recycled PID, an unstoppable tree) produce an actionable error: no
blind kill, no second runtime. A confirmed stop removes the record; an
unconfirmed one leaves it for the next start to reconcile.

## Updates

Check for updates and Update apply only to the saved installation that carries
an ava receipt. User-managed runtimes and unsaved drafts are refused. The
approved release set is code-owned: updates never follow a package index's
`latest`. Update installs the new version alongside the old one, stops the
runtime, snapshots the local database state, starts and tests the new version,
and only then keeps it. A failed update restores the previous version and its
pre-update state.

Update progress is durable: `pending-update.json` records each completed step
(snapshot taken, candidate started, committed) after the filesystem fact it
names. A crash at any point is reconciled at the next local start — an
uncommitted update is rolled back to the recorded previous runtime and its
matching database state (validated, never the failed candidate), while a
committed one only has its cleanup retried (a failed cleanup keeps the record
and is retried again; it never rolls back a working runtime). The restore uses
same-filesystem renames and is resumable across interruptions; recovery
artifacts are removed only after restoration succeeds, and Off/External
configurations restore on disk without starting a runtime, keeping validation
pending. Reconciliation holds the exclusive state-directory lock from the
first check through the replacement start. A pre-update snapshot that has
gone missing is an explicit error rather than a silent rollback, and an
update that began with no database restores that absence.

One memory transition is bounded by a 45-minute operation budget covering
serialization, install, startup, and any rollback (the response-write deadline
is 46 minutes, the browser ceiling 47). A cancelled request stops forward work;
required recovery runs to its own bounded completion instead of inheriting the
cancellation.

An available update replaces **Check for updates** with **Update to VERSION**.
The helper shows the installed and target versions and links to the official
release notes; it does not fetch or render remote notes.

## Pinned versions

The installation recipe is code-owned (`backend/internal/memory/install.go`
and its `lock/` directory): every approved release is pinned there, never
resolved from a package index at runtime.

- Hindsight server: `hindsight-api 1.3.0` (the full distribution)
- Embedded PostgreSQL: `pg0-embedded 0.18.1`
- LLM SDK bound to `openai <3`: 3.x builds clients on httpx2 while this
  Hindsight passes a plain-httpx `Timeout` into them, breaking startup
- Wheel set: `lock/requirements-<version>.txt`, a universal lockfile with
  per-package hashes, installed with `--require-hashes --no-deps`
- Installer: `uv 0.13.10` (release artifact, SHA-256 pinned in code)
- Interpreter: Python `3.13` (uv-managed, inside the installation root)
- Go client: `github.com/vectorize-io/hindsight/hindsight-clients/go v0.0.0-20261127174016-c828c7e41527`

Update checks compare an installed receipt against this list only.

## Platform notes

The one-ava-process-per-runtime lock uses `flock` and is enforced on
Unix. Windows can run a user-installed runtime, but concurrent ava
processes against the same state are not serialized there, and
automatic installation is refused (no supported uv artifact).

Verified crash-leftover recovery needs `/proc`: it is Linux-only. On other
platforms a leftover launch record after a hard crash is an actionable error
naming the manual step (verify no Hindsight processes, remove
`runtime-process.json`); ava never guesses a cleanup there.

Stopping ava's own runtime is confirmed for the whole process group only on
Linux. Elsewhere the leader's exit is the only confirmation ava can observe,
so a surviving descendant is settled by that launch record at the next start
(or by the manual step above).

## Real-runtime acceptance

Run `just memory-acceptance` from the repository root to exercise a real
Hindsight installation and browser, independently of the developer's app.
The journey is not part of any ordinary suite: `bun run test:e2e` cannot
discover it (it lives outside that suite's test directory), and loading
its configuration without the runner fails loudly — Go build-tag
semantics, opt-in by targeting it through the runner.
This opt-in command requires the existing Go/Bun/sqlc/tygo tools, installed
Playwright Chromium, supported Linux runtime packaging, and network access
to the pinned installer, Python, packages and packaged local model weights.
It never installs missing host tools or substitutes a mock on failure.

The acceptance-only build installs 1.2.3 first and then exercises the normal
approved update to 1.3.0. Normal builds still install the current approved
version. The same resulting executable is reused with separate private state
for trusted keyless and protected loopback HTTP Test/Save journeys.

Keys are optional only when the selected server permits keyless access.
An authenticated server must reject absent or wrong keys, even on loopback.
A blank field after a successful keyed Save reuses the vault-sealed key;
that is not keyless access. The suite checks both genuinely absent credentials
and encrypted vault storage, with no memory ingestion or paid inference.

All acceptance runtime installations, databases, credentials and caches live
under a unique OS-temp root, not normal ava data. The runner checks cleanup
on success, failure, catchable cancellation and unexpected ava exit. A
hard-killed runner or host failure cannot run teardown; OS-temp placement
contains leftovers but does not guarantee reclamation or terminate processes.
