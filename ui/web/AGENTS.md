# AGENTS.md

**Scope: `ui/web/`** — ava-webui, the web client of the ava monorepo (`radch-ai/ava`).

## ava-webui

**ava-webui** — SvelteKit web app in SPA mode (`adapter-static`), Tailwind CSS 4, shadcn-svelte/bits-ui components. Talks to the platform API via a ky client (`src/lib/services/api.ts`) at same-origin `/api`, and to the gateway (`src/lib/services/agent/ws.ts`) at same-origin `/ws` — the vite dev/preview servers proxy both to the ava binary's `AVA_ADDR` (see the repo-root `.env.example`; `just run-dev` reads it, defaults to `:8080`); production serves UI, API, and gateway from the single ava binary (`ava web`).

### Commands

Run from `ui/web/` with [bun](https://bun.sh):

- `bun install` — installs deps; the postinstall hook provisions the local test Chromium. Prerequisite once per system (root, usually baked into the dev image): `sudo bunx playwright install-deps chromium`
- Wire types come from `backend/apitypes` via tygo into gitignored `src/lib/types/gen/` — `dev`/`check`/`check:watch`/`test:unit`/`test:e2e`/`build` regenerate them automatically (`bun run typegen` alone also works). Requires `tygo` on PATH from the root `just install-tools`; edit `backend/apitypes/*.go`, never the generated file
- `bun run dev` — dev server
- `bun run build` — production build
- `bun run check` — svelte-check
- `bun run biome-check` — biome (lint + format check; `bun run biome-write` auto-fixes)
- `bun run test:unit` — backend-free Vitest (unit + component); prefer `just test-ui-unit` from the repo root — see `docs/vitest.md`
- `bun run test:e2e` — Playwright against the owned real stack; use `just test-ui-e2e` — see `docs/playwright.md`

### UI tests

From the repository root, `just` owns the public test commands; the e2e Process Compose config owns the coordinated test stack and supplies its fixed test inputs, ignoring `.env` files but not scrubbing inherited environment variables:

- `just test-ui-unit` — backend-free Vitest only; starts neither ava nor the registry and needs no Process Compose on `PATH`
- `just test-ui-e2e` — real ava (`-tags dev`, `:memory:`, fixed test token/key and `/tmp` scratch paths), owned registry stub on `127.0.0.1:13519`, built preview on `127.0.0.1:4173`, Playwright, owned readiness checks, and ordered teardown on success, failure, partial startup, or signals. ava seeds providers from inherited `AVA_DEV_*` (see `.env.example`); a seed that cannot complete exits ava at boot, so the whole stack fails readiness.
- `just test-ui` — Vitest first; starts the e2e stack only if Vitest passes

Fixed ports fail rather than reuse another server. The MCP OAuth spec needs no origin setting: the preview's `/api` proxy preserves the browser's Host, so each sign-in's callback follows the page the test drives, and the stack points ava at the committed loopback fixture certificate through `SSL_CERT_FILE`. The OAuth spec starts its own TLS authorization server and Bearer-protected MCP resource (`ui/web/tests/e2e/fixtures/oauth-provider.ts`, ephemeral ports) and installs it with "Allow non-public destinations", the approval ava requires before reaching a loopback sign-in provider. The certificate is loopback-only test material, committed on purpose so ava can trust it at launch; regenerate it with the `openssl` command in the fixture's header.

### UI verification

After changing anything user-facing (routes, components, styles, interactions), verify in a real browser before reporting done: open the changed surface and confirm the behavior visually. Run `just run-dev` from the repo root: it starts the backend (`ava serve`) and the dev server (`bun run dev`) together, both reading `AVA_ADDR` (defaults to `:8080`), and the dev server proxies `/api` and `/ws` to the backend. Use whatever agentic browser tooling your environment provides to drive and inspect the page. Unit and component tests are not a substitute for this check. OAuth sign-in uses the preview proxy above; when exercising it manually set `AVA_ADDR` to the backend's listen address and start ava with `SSL_CERT_FILE` pointing at the loopback fixture certificate.

## Svelte MCP

`.mcp.json` registers the official Svelte MCP server, run locally over stdio via `npx -y @sveltejs/mcp` ([local setup](https://svelte.dev/docs/ai/local-setup)). You are able to use it, giving you access to comprehensive Svelte 5 and SvelteKit documentation. Here's how to use the available tools effectively:

### 1. list-sections

Use this FIRST to discover all available documentation sections. Returns a structured list with titles, use_cases, and paths.
When asked about Svelte or SvelteKit topics, ALWAYS use this tool at the start of the chat to find relevant sections.

### 2. get-documentation

Retrieves full documentation content for specific sections. Accepts single or multiple sections.
After calling the list-sections tool, you MUST analyze the returned documentation sections (especially the use_cases field) and then use the get-documentation tool to fetch ALL documentation sections that are relevant for the user's task.

### 3. svelte-autofixer

Analyzes Svelte code and returns issues and suggestions.
You MUST use this tool whenever writing Svelte code before sending it to the user. Keep calling it until no issues or suggestions are returned.

### 4. playground-link

Generates a Svelte Playground link with the provided code.
After completing the code, ask the user if they want a playground link. Only call this tool after user confirmation and NEVER if code was written to files in their project.
