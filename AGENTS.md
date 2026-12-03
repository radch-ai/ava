# AGENTS.md

**Scope: repo root** — monorepo: ava Go services + its web UI.

## ava

**ava** — personal superagent. One app, one `ava` binary: `ava web` serves the web client, the API and the gateway from one origin; `ava serve` serves the API and the gateway only. The web client is packed at build time (`just build ava`, build tag `ava_webui`). Env vars use the `AVA_*` prefix.

## ava-webui

The web client (SvelteKit). Details live in `ui/web/` — see `ui/web/AGENTS.md`.

## Go

Single module `github.com/radch-ai/ava`. The justfile is the only way to build and run binaries (output: `bin/`, gitignored) and covers test/validate — run `just --list`. `just build ava` builds the web client and compiles with `-tags ava_webui`; `just test` and `just validate` stay untagged. `utils/` holds shared helpers (env access, logger setup); env binding lives in `cmd/ava` (`loadConfig`).

**SQL tests** — `backend/internal/schema` tests cover SQL-level invariants only: seed guarantees and DB-enforced rules (e.g. `superagent_test.go`: seed row + delete trigger), named by concern, not by migration number. All other DB behavior is verified through `internal/api` endpoint tests — never re-pinned in schema.

**Cross-pkg** — the gateway consumes backend through `package backend`'s exported surface (e.g. `TurnService.ResolveModel`), never `backend/internal/*` — internal stays backend-private.

## Layout

```
ava/
├── go.mod / go.sum       # single Go module
├── justfile              # task runner — build/run/test/validate
├── .env.example          # wired env vars
├── utils/                # shared helpers (env access, logger setup, serve incl. healthz probe)
├── cmd/ava/              # the ava binary; binds AVA_* envs, mounts backend + gateway
├── backend/              # control plane; apitypes = wire contract, UI types generate from it (public surface: backend.go)
├── gateway/              # realtime component — WebSocket turn engine: lanes, model/tools seams, tool capture (public surface: gateway.go)
└── ui/web/               # ava-webui — client of the generated wire types (lib/types/gen, via `just typegen`); also the Go package (web.go, embed.go) serving the packed build
```
