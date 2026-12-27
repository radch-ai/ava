# AGENTS.md

**Scope: repo root** — monorepo: ava Go services + its web UI.

## ava

**ava** — personal superagent. One app, one `ava` binary: `ava web` serves the web client, the API and the gateway from one origin; `ava serve` serves the API and the gateway only. `just build ava` packs the web client into the binary (build tag `ava_webui`); `just build web-ui` builds only the client. Env vars use the `AVA_*` prefix.

## ava-webui

The web client (SvelteKit). Details live in `ui/web/` — see `ui/web/AGENTS.md`.

## Environment

Use `.env.example` as the variable reference. For agent-run commands, set the needed `AVA_*` values in the command's environment; do not create or edit `.env`. `just run-dev` gives those values precedence over an existing `.env` and defaults `AVA_DB` to `:memory:` when unset.

With a file database, keep `AVA_SECRETS_MASTER_KEY` stable across restarts. OAuth sign-in needs no server setting; callbacks must be HTTPS outside loopback, and a reverse proxy must preserve the browser's Host.

## Go

Single module `github.com/radch-ai/ava`. The justfile is the only way to build and run binaries (output: `bin/`, gitignored) and covers test/validate — run `just --list`. `just build ava` builds the web client and compiles with `-tags ava_webui`; `just test` and `just validate` stay untagged. `utils/` holds shared helpers (env access, logger setup); env binding lives in `cmd/ava` (`loadConfig`).

**SQL tests** — `backend/internal/schema` tests cover SQL-level invariants only: seed guarantees and DB-enforced rules (e.g. `superagent_test.go`: seed row + delete trigger), named by concern, not by migration number. All other DB behavior is verified through `internal/api` endpoint tests — never re-pinned in schema.

**Migrations** — handwritten SQL in `backend/internal/schema/migrations/` is the source of truth for schema, seed, and data changes; ava applies it at startup with golang-migrate, and there is no manual rollback recipe. After editing, run `just generate`: it regenerates the sqlc layer (gitignored) and the review snapshot `docs/schema.sql` (generated, never hand-edit it). Commit the snapshot with the migration. Every new up migration is exercised against the populated `0014` checkpoint in `upgrade_test.go`; add a targeted populated fixture for any new relationship whose rows must survive, and assert the intended values for every backfill, copy, or intentional deletion.

**Cross-pkg** — the gateway consumes backend through `package backend`'s exported surface (e.g. `RunService.ResolveModel`), never `backend/internal/*` — internal stays backend-private.

## Vocabulary

- **run** — one prompt through its final answer: every model call and tool call it took. A scheduler execution (heartbeat, cron) is also called a run; its records live in `agent_activity`.
- **turn** — one model call plus the tool calls it requests. A run is made of turns.
- **tool call** — one tool execution.

Use these words in new names and prose.

## Layout

```
ava/
├── go.mod / go.sum       # single Go module
├── justfile              # task runner — build/run/test/validate
├── .env.example          # wired env vars
├── utils/                # shared helpers (env access, logger setup, serve incl. healthz probe)
├── cmd/ava/              # the ava binary; binds AVA_* envs, mounts backend + gateway
├── backend/              # control plane; apitypes = wire contract, UI types generate from it (public surface: backend.go)
├── gateway/              # realtime component — WebSocket run engine: lanes, model/tools seams, tool capture (public surface: gateway.go)
└── ui/web/               # ava-webui — client of the generated wire types (lib/types/gen, via `just typegen`); also the Go package (web.go, embed.go) serving the packed build
```
