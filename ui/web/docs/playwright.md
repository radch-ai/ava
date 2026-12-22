# Playwright Coverage

`bun run test:e2e` runs browser-level coverage from `tests/e2e/specs/` against the built app preview and the Chromium instance configured in `playwright.config.ts`.

## Testing Conventions

- E2E is integration testing: the specs run against the **real backend** through the preview server's `/api` proxy (derived from the backend's `AVA_ADDR`, like `AVA_UI_TOKEN` — the same env the backend reads) and a real browser, authenticated via `AVA_UI_TOKEN`. They never use mocks.
- Unit-level correctness against the mock API belongs in Vitest — see `docs/vitest.md`.
- The MCP lifecycle spec is self-contained in real-backend mode: it starts its own streamable-HTTP MCP fixture (`tests/e2e/fixtures/mcp-server.ts`) on an ephemeral port, including the `/__fixture/pause` control its paused-catalog flow drives. Set `AVA_E2E_MCP_URL` to point the suite at an external MCP server instead — it must serve the same `/__fixture/pause` and `/__fixture/ok` controls, which the paused-catalog test drives.
- The plugins catalog's registry surfaces (listing switch, detail lookups, install templates) resolve an upstream registry. A hermetic real-backend run starts the local registry stub (`tests/e2e/fixtures/registry-stub.ts`, port 3519) and points ava at it via `AVA_MCP_REGISTRY_URL` — the full procedure lives in `AGENTS.md` ("Real-backend e2e"). The specs require that env in real mode and fail with the setup instructions when it is absent — a quiet skip would hide the untested surface; against the live registry's publisher-controlled content the assertions would drift. The stub's install template remote is `127.0.0.1:3520`, where the install spec starts an MCP fixture for the connection check.
- The MCP OAuth spec is self-contained in real-backend mode too: `tests/e2e/fixtures/oauth-provider.ts` starts a TLS authorization server plus the Bearer-protected MCP resource it defends on ephemeral loopback ports, sharing token state in one process, so a browser run completes a real sign-in (consent page, redirects, code + PKCE exchange). ava must trust the fixture certificate (`SSL_CERT_FILE=$PWD/ui/web/tests/e2e/fixtures/oauth-provider.crt`). No OAuth origin is configured: the preview's `/api` proxy preserves the browser's Host, so the callback follows the page the test drives (including the localhost case); without the certificate the sign-in tests fail visibly. The catalog and banner cases run in both modes.

## Coverage Model

- The suite exercises browser routing, UI interaction, network requests, and backend-facing flows together.
- This is the place to check whether a user can actually complete a flow in the running app, not just whether a component or service behaves in isolation.
- Until the backend serves the API, the specs document the intended flows; they become executable as backend endpoints land.

## What It Covers

- `tests/e2e/specs/agent-create.spec.ts`: covers the create-agent journey from opening the page through name entry, section editing, submission, landing on `/agent/{id}` with the server-minted id, duplicate-name rejection, blank-name rejection, whitespace trimming, and failure handling when creation requests break.
- `tests/e2e/specs/agent-list.spec.ts`: checks that the sidebar reflects the current user agent list, shows newly created agents, supports navigation into agent detail pages, and tolerates empty or refreshed list states.
- `tests/e2e/specs/agent-detail.spec.ts`: covers user-created agent detail rendering, accessible header/config actions, the same conversation composer as every agent, the lazily opened activity-feed empty state, the removed hand-off CTA, icon rendering, and 404 behavior for missing agents.
- `tests/e2e/specs/agent-config.spec.ts`: exercises opening the configuration sheet, selecting editable sections, changing persisted fields, saving updates, and confirming saved values survive reload/navigation.
- `tests/e2e/specs/subagents.spec.ts`: covers the subagent management surface — the app-sidebar entry and Agents label, the management sidebar, in-page creation (never a sheet), prefill from the route, the Available to column beside (not above) the configuration box, its toggle persisting through a reload without a configuration save, persisted edits across a reload, sidebar deletion behind the confirmation dialog, the subagent Tools panel's live owner-local toggles (persisted without a save, independent of membership and of an agent with the same display name), the model override flow (inherit default, Save blocked until a model is picked, persistence across a reload, the unsaved-changes discard dialog, and clearing back to inherit), and the app sidebar staying stable when switching between plugins and subagents (manual expand preserved, collapse restored on leave).
- `tests/e2e/specs/navigation.spec.ts`: checks unsaved-changes guards on both editing surfaces — the create page and the config sheet — at both levels: the in-app `beforeNavigate` dialog (discard vs keep-editing, including back-button navigation away from a dirty sheet), the sheet-close protection on a real backdrop click, and the native `beforeunload` dialog on reload (leave on accept, stay on cancel, run through one shared surface definition). Also mobile sidebar interactions and deep-link loading directly into an agent page.
- `tests/e2e/specs/error-handling.spec.ts`: covers 404 behavior for missing agents, error banners when the agents API fails or is unreachable, concurrent-edit handling, and large-input tolerance.
- `tests/e2e/specs/api.spec.ts`: verifies the running app emits the expected list/create/update requests, JSON payloads, and content-type headers.
- `tests/e2e/specs/superagent.spec.ts`: checks the seeded agent page at `/agent/_superagent` (including the `/` redirect), composer and model selector presence, selected-model persistence across reloads, and navigation to it from the sidebar. The persistence scenario is skipped when no model is configured; backend-free runs use the seeded catalog.
- `tests/e2e/specs/plugins-catalog.spec.ts`: covers the Plugins catalog against the embedded Featured snapshot — offline cursor paging, catalog-only search, identity links with independent + buttons, and (in mock mode or against the registry stub behind `AVA_MCP_REGISTRY_URL`, where upstreams are deterministic) the + → prefilled setup dialog with cancel preserving browsing and the registry source switch, and the detail pages: row navigation, Back restoring page and rows, direct detail URLs, no Tools section on catalog details, and Add-from-detail landing on the installed server with its snapshot.
- `tests/e2e/specs/mcp-oauth.spec.ts`: covers Connect end to end — a manual Add with the destination approvals, **Connect OAuth**, the provider's same-tab consent page, the **Connected successfully** return on the same instance (and the fixture seeing the issued Bearer rather than the manual header), denial keeping the working grant, the advanced-setup dialog (and an exchange failure) against a provider without registration, the `/plugins` → `/plugins/catalog` redirect, Featured Connect buttons with the same action component on a detail header, and the named callback banners on the grid and a detail page, and the same advanced-setup sign-in from `http://localhost:4173` selecting that page's own callback.

## Main User Flows Covered

- Agent creation: open new agent page -> fill required or extended config -> submit -> land on `/agent/{id}` using the id the server minted (read from the create response).
- Agent editing: open config sheet from detail page -> edit fields -> save -> reload or revisit -> confirm persisted state.
- Agent navigation: move between sidebar, agent pages, the superagent page, and deep links while preserving correct route behavior.
- Failure recovery: broken or unreachable API responses keep the app understandable instead of silently failing.

## Shared Test Infrastructure

- `tests/e2e/setup/fixtures.ts` re-exports the base Playwright test so specs share a single import point.
- `playwright.config.ts` runs the built preview app in a locally launched Chromium; the preview server proxies `/api` to the backend (derived from its `AVA_ADDR`, default `:8080`).

## What This Does Not Try To Replace

- Playwright is for end-to-end confidence, not fine-grained component behavior.
- It does not replace Vitest coverage for component rendering details, local state transitions, or service-level unit contracts.

## Overlap With Vitest

- There is intentional overlap in feature areas like agent detail, agent creation, and agent configuration.
- The difference is level: Playwright proves the whole browser-to-backend flow works together, while Vitest proves smaller units and mocked boundaries behave correctly.
- If a check can be expressed without real browser routing, network interaction, or backend integration, it usually belongs in Vitest instead of being duplicated here.

## Current Scope Snapshot

- E2E specs live under `tests/e2e/specs/*.spec.ts`.
- Test count is intentionally not tracked here — it changes with every addition. Note that static `test(` counting undercounts the suite: the `guardSurfaces` loop in `navigation.spec.ts` generates tests at runtime for each editing surface.

## Opt-in Memory runtime acceptance

From the repository root run `just memory-acceptance`. This uses a separate
Playwright configuration and spec directory; `bun run test:e2e` does not
discover it. The runner owns its backend, browser and UI origins and never
borrows an existing developer server or credentials.

The journey asserts a real older-version install, local ModelEntry/process
ownership and saved-state restart, explicit upgrade with version/release-link
feedback, then keyless and protected External HTTP Test/Save using the same
installed executable. Private vault audits distinguish genuinely absent keys
from blank-input reuse of a stored, encrypted key. No Hindsight success
response is mocked and no memory/inference operations are requested.

The suite needs the existing project tools, Chromium and network access for
the real package/model downloads. Missing prerequisites fail explicitly.
All runtime state and private test artifacts are allocated under OS temp and
removed by independent runner teardown, including after application failure
or SIGINT/SIGTERM. Cleanup leaks fail the run. Hard-killing the runner or
losing the host prevents teardown; host temp policy is not a cleanup guarantee.
