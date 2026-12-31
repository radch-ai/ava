-- Agents: identity (name, icon) and the five prompt-text fields,
-- one typed column each; user_context is NULL until set. Heartbeat
-- and cron jobs live in their own
-- agent-keyed tables, tool opt-outs in agent_disabled_tools,
-- user-installed MCP servers in mcp_servers -- parent of the
-- catalog's kind='mcp' rows.
--   - user agents carry UUID ids minted at creation; "_"-prefixed ids
--     are system agents seeded by migration, and names are unique
--     ignoring case
--   - timestamps are BIGINT micros since epoch, stamped by the
--     database on insert
--   - active_thread_id names the thread the sink resolves when
--     writing and replay resolves when reading for the next
--     executing prompt; the deferred FK lets agent + initial thread
--     land in one transaction, agent first
CREATE TABLE IF NOT EXISTS agents (
    id                     TEXT NOT NULL PRIMARY KEY,
    name                   TEXT NOT NULL UNIQUE COLLATE NOCASE,
    icon                   TEXT NOT NULL,
    soul_personality       TEXT NOT NULL,
    soul_identity          TEXT NOT NULL,
    user_context           TEXT NULL,
    operating_instructions TEXT NOT NULL,
    tools_context          TEXT NOT NULL,
    created_at             BIGINT NOT NULL
        DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000000 AS INTEGER)),
    active_thread_id       TEXT NOT NULL,
    FOREIGN KEY (id, active_thread_id) REFERENCES threads(agent_id, id)
        DEFERRABLE INITIALLY DEFERRED
);

-- Subagents: reusable, non-conversational worker configurations --
-- identity plus the prompt-text fields, one typed column each.
--   - no thread of its own (a task's thread is task-owned), heartbeat,
--     cron jobs, or user_context: subagents are configurations, not
--     conversational agents
--   - ids are UUIDs minted at creation; names are unique ignoring case
--   - calling_agent_description is the caller-facing routing text (what
--     this subagent does and when to invoke it), separate from the
--     child-facing prompt columns
--   - model/provider_id are the optional explicit override; both
--     NULL means inherit the invoking agent's model. The pair is
--     stored as two columns (the heartbeat convention) and the CHECK
--     keeps it all-or-nothing. No provider FK: deleting a provider
--     must not silently turn a stored override into inheritance.
--   - timestamps are BIGINT micros since epoch, stamped by the
--     database on insert (the agents convention, 0001)
CREATE TABLE IF NOT EXISTS subagents (
    id                     TEXT NOT NULL PRIMARY KEY,
    name                   TEXT NOT NULL UNIQUE COLLATE NOCASE,
    icon                   TEXT NOT NULL,
    calling_agent_description TEXT NOT NULL,
    soul_personality       TEXT NOT NULL,
    soul_identity          TEXT NOT NULL,
    operating_instructions TEXT NOT NULL,
    tools_context          TEXT NOT NULL,
    model                  TEXT,
    provider_id            TEXT,
    created_at             BIGINT NOT NULL
        DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000000 AS INTEGER)),
    CHECK ((model IS NULL) = (provider_id IS NULL))
);

-- One row per conversation boundary, owned by exactly one conversation
-- owner: an agent (agent_id) or a subagent task (task_id, the
-- subagent_tasks header below) -- never both, never neither. The
-- owner's active pointer names one of these. created_at is DB-stamped
-- epoch millis -- the conversation-record convention (0009/0010), not
-- agents' micros. The owner id is immediate: an unknown owner fails at
-- the thread insert. Each owner's composite unique key is the FK
-- parent for that owner's pointer, messages, and predecessor link, so
-- a message or a predecessor can never name another owner's thread.
--   - previous_thread_id names the thread this one replaced: the
--     display chain that turns /new into a divider. NULL on an
--     owner's initial thread.
--   - agent deletion still cascades in one statement: the cascade
--     follows the child FKs (agent -> threads, agent -> messages),
--     so parent and predecessor vanish together and the self-FK's
--     no-action default is never evaluated against a surviving row.
--     Task deletion cascades the same way over task_id.
CREATE TABLE IF NOT EXISTS threads (
    id                  TEXT NOT NULL,
    agent_id            TEXT REFERENCES agents(id) ON DELETE CASCADE,
    task_id             TEXT REFERENCES subagent_tasks(task_id) ON DELETE CASCADE,
    created_at          BIGINT NOT NULL
        DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    previous_thread_id  TEXT,
    -- The provider protocol this thread's history is bound to: the
    -- first prompt stores the resolved model's protocol here, and
    -- every later prompt or /compact must resolve to it. NULL means
    -- unbound — either protocol may start the thread. The protocol, not
    -- the provider, model, or URL, is the binding.
    provider_protocol TEXT
        CHECK (provider_protocol IN ('openai-responses', 'anthropic')),
    -- Which of the two chain-growth ways this boundary is: a plain
    -- /new or a compaction successor, so a divider can label itself
    -- honestly instead of every rotation claiming "New session".
    kind              TEXT NOT NULL DEFAULT 'new'
        CHECK (kind IN ('new', 'compact')),
    PRIMARY KEY (id),
    CHECK ((agent_id IS NULL) <> (task_id IS NULL)),
    UNIQUE (agent_id, id),
    UNIQUE (task_id, id),
    FOREIGN KEY (agent_id, previous_thread_id) REFERENCES threads(agent_id, id),
    FOREIGN KEY (task_id, previous_thread_id) REFERENCES threads(task_id, id)
);

-- Subagent task execution: the durable bookkeeping of one child task
-- -- its header, each child run, and each tool invocation. The task's
-- conversation lives in thread_messages under the task owner
-- (threads.task_id); these rows never enter the agent lifecycle
-- journal or sync feed. The block lives here, not in 0014:
-- threads.task_id references the header, and SQLite refuses DML on a
-- child table while an FK parent is missing (the superagent seed in
-- 0006 inserts threads).
--   - task_id is the stable parent-visible reference; thread_id
--     names the task's current thread (deferred, like the agent
--     pointer: header and first thread land in one transaction)
--   - parent_item_id / parent_invocation_id are plain references on
--     purpose: parent queue-item pruning must never cascade away a
--     retained child conversation. parent_agent_id does cascade.
--   - subagent_id cascades too: deleting either the calling agent or
--     the subagent removes the task and its private conversation.
--     Both parents are defined here so the full FK graph exists
--     during earlier seeds and the populated down stack.
CREATE TABLE IF NOT EXISTS subagent_tasks (
    task_id              TEXT NOT NULL PRIMARY KEY,
    parent_agent_id      TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    parent_item_id       TEXT NOT NULL,
    parent_invocation_id TEXT NOT NULL,
    subagent_id          TEXT NOT NULL REFERENCES subagents(id) ON DELETE CASCADE,
    thread_id            TEXT NOT NULL,
    created_ms           INTEGER NOT NULL,
    FOREIGN KEY (task_id, thread_id) REFERENCES threads(task_id, id)
        DEFERRABLE INITIALLY DEFERRED
);

CREATE INDEX IF NOT EXISTS idx_subagent_tasks_subagent
    ON subagent_tasks (subagent_id);

-- One child run on a task: the request the parent supplied, the
-- parent call that asked for it, and, once the child has finished, the
-- final report it wrote. run_id is database-assigned and increases
-- across tasks; it orders runs within a task and is never exposed.
CREATE TABLE IF NOT EXISTS subagent_task_runs (
    run_id        INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id       TEXT NOT NULL REFERENCES subagent_tasks(task_id) ON DELETE CASCADE,
    state         TEXT NOT NULL CHECK (state IN
                   ('running', 'completed', 'failed', 'stopped', 'interrupted')),
    request       TEXT NOT NULL,
    -- Which parent call asked for this run. Plain references, like the
    -- header's, so parent queue-item pruning cannot erase the child
    -- conversation.
    parent_item_id       TEXT NOT NULL,
    parent_invocation_id TEXT NOT NULL,
    final_report  TEXT,
    started_ms    INTEGER NOT NULL,
    finished_ms   INTEGER,
    reason        TEXT
);

CREATE INDEX IF NOT EXISTS idx_subagent_task_runs_task
    ON subagent_task_runs (task_id, run_id);

-- Accepted follow-up prompts awaiting the child's next model request:
-- keyed by task, in acceptance order. A pending prompt is not a
-- transcript row until the child drains it.
CREATE TABLE IF NOT EXISTS subagent_task_inbox (
    task_id              TEXT NOT NULL REFERENCES subagent_tasks(task_id) ON DELETE CASCADE,
    position             INTEGER NOT NULL CHECK (position >= 0),
    request              TEXT NOT NULL,
    parent_item_id       TEXT NOT NULL,
    parent_invocation_id TEXT NOT NULL,
    accepted_ms          INTEGER NOT NULL,
    PRIMARY KEY (task_id, position)
);

-- Tool-call bookkeeping: the intent row precedes dispatch, the
-- outcome precedes the next model request. 'finished' with no
-- recorded result is an outcome nobody observed.
CREATE TABLE IF NOT EXISTS subagent_task_tool_invocations (
    run_id        INTEGER NOT NULL,
    invocation_id TEXT NOT NULL,
    call_id       TEXT NOT NULL,
    name          TEXT NOT NULL,
    args          TEXT NOT NULL,
    state         TEXT NOT NULL CHECK (state IN ('open', 'finished')),
    started_ms    INTEGER NOT NULL,
    PRIMARY KEY (run_id, invocation_id),
    FOREIGN KEY (run_id)
        REFERENCES subagent_task_runs(run_id) ON DELETE CASCADE
);

-- The inspection scan's intent stream: ListSubagentTaskIntents' exact
-- predicate and keyset order.
CREATE INDEX IF NOT EXISTS idx_subagent_task_tool_invocations_scan
    ON subagent_task_tool_invocations (run_id, started_ms, invocation_id);

-- User-installed MCP servers: the parent entity of kind='mcp' catalog
-- rows. Ids are UUIDs minted at creation and never change while the
-- name is editable; the name itself is unique ignoring case.
-- Two transports: an http endpoint, or a stdio process ava spawns.
-- Secrets never touch this table: header and env VALUES live sealed in the
-- runtime vault under mcp-server/{id}; only key NAMES are recorded, so
-- the wire can render them redacted. A disabled server's tools resolve to
-- nothing at run time (ResolveAgentToolsDetailed joins this switch) --
-- same inertness as the global tool switch.
CREATE TABLE IF NOT EXISTS mcp_servers (
    id           TEXT NOT NULL PRIMARY KEY,
    name         TEXT NOT NULL UNIQUE COLLATE NOCASE,
    -- The model-facing tool prefix, generated from the name when the
    -- name is saved (mcp.ServerPrefix). Unique ignoring case, so two
    -- servers never advertise tools under one prefix.
    tool_prefix  TEXT NOT NULL UNIQUE COLLATE NOCASE,
    -- The initialize reply's instructions, scrubbed at capture; '' when
    -- the server publishes none. Written with each valid publication.
    instructions TEXT NOT NULL DEFAULT '',
    -- The tools the last listing read to the end left out, and why:
    -- {"total": N, "tools": [{"position": 1, "name": "…", "message": "…"}]}.
    -- At most 32 entries are kept; total counts every skipped tool.
    skipped_tools TEXT NOT NULL DEFAULT '{"total":0,"tools":[]}',
    -- "http" (streamable HTTP endpoint) or "stdio" (local process).
    transport    TEXT NOT NULL DEFAULT 'http'
        CHECK (transport IN ('http', 'stdio')),
    -- stdio: executable command; required for stdio rows.
    command      TEXT NULL
        CHECK (transport = 'http' OR command IS NOT NULL),
    -- stdio: JSON array of arguments.
    args         TEXT NOT NULL DEFAULT '[]',
    -- stdio: JSON array of sealed env key names (values in the vault).
    env_keys     TEXT NOT NULL DEFAULT '[]',
    -- stdio: inherit ava's environment into the child (default: minimal env).
    inherit_env  INTEGER NOT NULL DEFAULT 0,
    -- stdio: sha256 hex of the acknowledged command+args; NULL = unacknowledged.
    process_ack  TEXT NULL,
    -- Streamable HTTP endpoint (http(s), validated in the API).
    url          TEXT NULL,
    -- JSON array of secret key names; values sealed in the vault.
    header_keys  TEXT NOT NULL DEFAULT '[]',
    -- Per-call deadline; NULL = global default.
    timeout_ms   INTEGER NULL,
    -- Server-level kill switch.
    enabled      INTEGER NOT NULL DEFAULT 1,
    -- Catalog admission state: 'paused' after a listing the catalog
    -- rejects as a whole (over its bounds, a repeated cursor, or every
    -- tool rejected) -- prior metadata stays readable, new calls are
    -- denied until a valid refresh succeeds.
    catalog_state TEXT NOT NULL DEFAULT 'active'
        CHECK (catalog_state IN ('active', 'paused')),
    -- Destination authority: administrator-approved
    -- exceptions for one server's canonical endpoint. Both default
    -- deny; a destination change resets them.
    allow_private_network INTEGER NOT NULL DEFAULT 0,
    allow_plaintext       INTEGER NOT NULL DEFAULT 0,
    -- Discovery diagnostics, so inert tools are explainable.
    last_error   TEXT NULL,
    -- Catalog provenance: the display metadata of the registry entry a
    -- catalog-origin install started from. Every column is NULL for a
    -- manual addition; a connection-target edit clears the whole
    -- snapshot, because it names the service installed, not whatever
    -- the row points at later. Transports uses the JSON array form of
    -- args/env_keys/header_keys.
    catalog_name           TEXT NULL,
    catalog_title          TEXT NULL,
    catalog_description    TEXT NULL,
    catalog_icon_url       TEXT NULL,
    catalog_transports     TEXT NOT NULL DEFAULT '[]',
    catalog_repository_url TEXT NULL,
    catalog_website_url    TEXT NULL,
    catalog_version        TEXT NULL,
    created_at   BIGINT NOT NULL
        DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000000 AS INTEGER)),
    -- auth_mode names the owner of the connection's Authorization
    -- header: 'manual' (the sealed static headers) or 'oauth' (the
    -- managed grant sealed at runtime/mcp-oauth/{id}); never both
    auth_mode    TEXT NOT NULL DEFAULT 'manual'
        CHECK (auth_mode IN ('manual', 'oauth')),
    -- oauth_generation is the opaque generation the managed grant was
    -- activated under. Every sign-in mints a fresh one, so a delayed
    -- refresh or a reused id cannot write over a newer grant. The
    -- CHECK ties the two: only an oauth row carries a generation
    oauth_generation TEXT NOT NULL DEFAULT ''
        CHECK ((auth_mode = 'oauth') = (oauth_generation <> '')),
    -- A name-less row has no provenance to display: every snapshot
    -- fact stays absent unless the registry name is set. Optional
    -- facts may remain absent on a catalog row.
    CHECK (catalog_name IS NOT NULL
        OR (catalog_title IS NULL AND catalog_description IS NULL
            AND catalog_icon_url IS NULL AND catalog_repository_url IS NULL
            AND catalog_website_url IS NULL AND catalog_version IS NULL))
);

-- The installed-tool catalog with its global switch. Built-ins ship
-- with the app and default ON; entries are synced from the gateway's
-- registry at boot, which never overwrites a saved switch.
CREATE TABLE IF NOT EXISTS tools (
    id          TEXT NOT NULL PRIMARY KEY,
    name        TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    -- Global availability: the outer permission gate.
    enabled     INTEGER NOT NULL DEFAULT 1,
    -- Provenance: shipped built-in vs MCP-discovered; a tool dies
    -- with its owning server (delete cascades rows and opt-outs).
    kind      TEXT NOT NULL DEFAULT 'builtin',
    server_id TEXT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
    -- The advertised definition exactly as discovered (bounded,
    -- sanitized): the UI's definition source. Never executed.
    definition_json   TEXT NOT NULL DEFAULT '',
    -- Definition review: sha256 of the canonical definition JSON (key
    -- order and formatting never count as a change). definition_digest
    -- tracks the latest published definition; reviewed_digest is the
    -- last one the operator viewed. Equal digests = nothing changed
    -- since the last review.
    definition_digest TEXT NOT NULL DEFAULT '',
    reviewed_digest   TEXT NOT NULL DEFAULT '',
    created_at  BIGINT NOT NULL
        DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000000 AS INTEGER))
);

-- Server-owned rows by parent.
CREATE INDEX IF NOT EXISTS idx_tools_server_id ON tools (server_id);

-- row presence = this agent explicitly disabled this tool; absence = inherit
CREATE TABLE IF NOT EXISTS agent_disabled_tools (
    agent_id TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    tool_id  TEXT NOT NULL REFERENCES tools(id) ON DELETE CASCADE,
    PRIMARY KEY (agent_id, tool_id)
);

-- Per-agent MCP server gate: the parent switch over a server's tools.
-- absent = off; enabled = agent uses this server's globally enabled tools.
CREATE TABLE IF NOT EXISTS agent_mcp_preferences (
    agent_id  TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    server_id TEXT NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
    enabled   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (agent_id, server_id)
);

CREATE INDEX IF NOT EXISTS idx_agent_mcp_preferences_server
    ON agent_mcp_preferences (server_id);

-- One definition of the effective-tool predicate: (tool x agent) rows
-- with the folded gate/opt-out columns. Both consumers bind the agent
-- in the outer WHERE; SQLite inlines views into the caller's plan.
CREATE VIEW IF NOT EXISTS agent_effective_tools AS
SELECT t.id, t.server_id,
       t.enabled AS tool_enabled,
       CAST(COALESCE(s.enabled, 1) AS INTEGER) AS server_enabled,
       CAST(COALESCE(s.catalog_state, 'active') AS TEXT) AS catalog_state,
       CAST(CASE WHEN t.server_id IS NULL THEN 1 ELSE COALESCE(ap.enabled, 0) END AS INTEGER) AS gate_on,
       EXISTS(SELECT 1 FROM agent_disabled_tools d
              WHERE d.agent_id = a.id AND d.tool_id = t.id) AS locally_disabled,
       a.id AS agent_id
FROM tools t
CROSS JOIN agents a
LEFT JOIN mcp_servers s ON s.id = t.server_id
LEFT JOIN agent_mcp_preferences ap ON ap.server_id = t.server_id AND ap.agent_id = a.id;

-- Durable, payload-free security audit. Columns are validated
-- identifiers, timestamps, decisions, static reason codes
-- and bounded counts -- there is deliberately no payload column, so
-- arguments, results, credentials, URLs and schemas cannot be stored
-- here even by mistake. 'admitted' rows are the pre-dispatch record
-- (protected until terminal); 'terminal' rows are outcomes and
-- point-in-time decisions.
CREATE TABLE IF NOT EXISTS tool_audit_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    occurred_at BIGINT NOT NULL,
    event TEXT NOT NULL CHECK (event IN (
        'admission', 'outcome', 'approval_change',
        'plaintext_exception', 'denial', 'redaction')),
    -- One owner subject per row: an agent event names agent_id, a
    -- subagent event names subagent_id. A subagent is never recorded
    -- in agent_id, so equal textual ids stay distinguishable.
    agent_id   TEXT,
    subagent_id TEXT,
    server_id  TEXT,
    tool_id    TEXT,
    tool_call_id TEXT,
    decision    TEXT NOT NULL,
    reason_code TEXT NOT NULL,
    count       INTEGER,
    state TEXT NOT NULL CHECK (state IN ('admitted', 'terminal')),
    CHECK (agent_id IS NULL OR subagent_id IS NULL)
);

CREATE INDEX IF NOT EXISTS idx_tool_audit_occurred ON tool_audit_events (occurred_at);
CREATE INDEX IF NOT EXISTS idx_tool_audit_agent ON tool_audit_events (agent_id, occurred_at);
