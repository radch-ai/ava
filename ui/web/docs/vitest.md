# Vitest Coverage

`bun run test:unit` runs two Vitest projects from `vite.config.ts`:

- `client`: browser-mode Svelte tests under `tests/unit/**/*.svelte.{test,spec}.ts` (launches the local Chromium via Playwright)
- `server`: Node-based tests under `tests/unit/**/*.{test,spec}.ts`

## Testing Conventions

- Unit tests run against the mock API, never a real backend.
- Service and handler tests intercept HTTP with `msw/node` against `createHandlers(createSeedData())` from `src/lib/mocks` — the same handlers the dev server mounts in mock mode.
- No env configuration is needed: node-mode tests load `tests/setup/fetch-base.ts`, which resolves relative request URLs against a fixed base (Node's fetch cannot construct them), so the api client's same-origin `/api` default works unchanged.
- The vitest browser server mounts the same `ava-api-mocks` middleware as `VITE_USE_MOCKS=true` dev, so fetches that component tests don't `vi.mock` (e.g. the model catalog) are still answered by the mock API instead of the dead backend proxy.
- Component tests mock the `api` module directly.
- End-to-end integration belongs in Playwright against the real backend — see `docs/playwright.md`.

## Coverage Model

- Vitest covers logic closer to the unit/component boundary than Playwright.
- Browser-mode tests validate Svelte UI behavior; server-mode tests validate non-DOM logic (services, mock handlers, utilities).

- `tests/unit/lib/mocks/handlers.test.ts`: the mock API contract — agent listing, cursor pagination, configuration CRUD, provider catalog CRUD (key masking, opaque ids, opaque uuid ids, user-convention model ids (provider-prefixed), released model references), and error responses (400/404/409).
- `tests/unit/lib/services/catalog.test.ts`: the MCP catalog service — one-page shapes and cursor traversal against the mock `/api/catalog/servers` endpoint (45 registry + 45 featured seeds → 20/20/5), search narrowing, the featured listing's own dataset, unknown-source/malformed-cursor rejection, and one entry's detail (published version, fuller description, 404 for a miss).
- `tests/unit/routes/(app)/plugins/catalog/page.svelte.test.ts`: the plugins catalog page — the component-owned first fetch (the grid is the composition rule's one exception: its whole surface is a browsing session), cursor paging, the 300ms debounce with the ≥3-character gate, stale-response and source-switch resets, error + Retry, the + → prefilled setup dialog flow (cancel preserves browsing; save invalidates the installed sidebar), and the history snapshot restoring a captured view without refetching.
- `tests/unit/routes/(app)/plugins/CatalogEntry.svelte.test.ts`: the catalog row — the shared fallback icon for missing and broken icons, the entry-specific add label, the busy state, and the identity link to the detail page staying independent of +.
- `tests/unit/lib/utils/catalog-slug.test.ts`: the catalog route ids — unpadded base64url round-trips for slash-bearing and unicode names, with malformed and noncanonical (padded) spellings rejected.
- `tests/unit/routes/(app)/plugins/catalog/[slugid]/page.svelte.test.ts`: the catalog plugin detail — identity/description/information rendering, absent facts and the entire Tools section omitted, the + → prefilled dialog flow, failed template lookups, cancel preserving the page, and save carrying `catalogName` then landing on the installed server page.
- `tests/unit/lib/services/oauth.test.ts` and `tests/unit/routes/(app)/plugins/oauth-flow.test.ts`: the sign-in service and flow — prepare/start request paths and payloads, the failure banner per allowlisted reason (including inherited property names), and the https-only provider navigation guard.
- `tests/unit/routes/(app)/plugins/CatalogActions.svelte.test.ts`, `OAuthNotice.svelte.test.ts`, `OAuthSetupDialog.svelte.test.ts`, and `catalog/layout.svelte.test.ts`: the shared Connect actions, the outcome banner, the advanced-setup dialog (reset on reopen, inline 400, failure notice), and the catalog layout's URL-derived and in-page failure feedback.
- `tests/unit/routes/(app)/plugins/installed/[kind]/[id]/page.svelte.test.ts`: the merged installed page — kind discrimination (`mcp` gets the snapshot, server gate, Remove/Edit/Refresh and definition inspection; `builtin` gets the single tool switch and Type row only), and the invalidation split (tool toggles refresh the page; the server switch and built-in toggle also refresh the sidebar).
- `tests/unit/routes/(app)/plugins/McpServerDialog.svelte.test.ts` also covers catalog template prefill: http/stdio drafts, blank credential lines through the create payload, the stdio acknowledgement, the edit-mode override, and the blank draft after reopening without a template.
- `tests/unit/routes/(app)/settings/providers/page.svelte.test.ts`: the providers page — catalog rows with model ids, the add-form open/cancel flow, the PATCH payload on save (provider-prefixed model ids, blank key withheld), and surfaced save errors.
- `tests/unit/lib/auth/store.test.ts`: covers session restore from `GET /auth/me`, unauthenticated start on 401, token exchange via `POST /auth/exchange`, invalid-token rejection with the server's message, logout via `POST /auth/logout`, and session-expiry clearing without network.
- `tests/unit/lib/services/api.test.ts` and `tests/unit/lib/services/agent/agents.test.ts`: cover API client construction, the 401 auth signal with the server's error message, agent list fetching, backend response shapes, and surfaced errors.
- Route/page rendering tests such as `tests/unit/routes/agent/[agentId]/page.svelte.test.ts` (common page surfaces and lazy activity), `tests/unit/routes/agent/[agentId]/superagent.page.svelte.test.ts` (conversation/gateway behavior), `tests/unit/routes/agent/[agentId]/page.load.test.ts` (one persisted-detail path and error policy for every id), `tests/unit/routes/(app)/page.load.test.ts` (the `/` redirect), and `tests/unit/routes/agent/new/page.svelte.test.ts`: cover what each route renders, which controls appear, and how key user interactions work.
- `tests/unit/routes/(app)/settings/providers/page.svelte.test.ts`: the providers page — catalog rows with model ids, the add-form open/cancel flow, the PATCH payload on save (qualified model ids, blank key withheld), and surfaced save errors.
- Agent configuration tests such as `tests/unit/routes/agent/[agentId]/ConfigSheet.svelte.test.ts` and `tests/unit/components/agent-config/AgentConfigEditor.svelte.test.ts`: cover editor layout, field switching, the one agent field list (cron omitted before creation), save/cancel flows, unsaved-change dialogs, retry behavior after API failure, and post-save callbacks.
- Subagent management tests such as `tests/unit/routes/(app)/subagents/layout.svelte.test.ts`, `tests/unit/routes/(app)/subagents/new/page.svelte.test.ts`, `tests/unit/routes/(app)/subagents/[id]/page.svelte.test.ts`, `tests/unit/routes/(app)/subagents/[id]/page.load.test.ts`, `tests/unit/components/agent-config/SubagentConfigEditor.svelte.test.ts`, and `tests/unit/lib/services/subagent/config.test.ts`: cover the management sidebar (rows, search, delete confirmation), in-page creation and validation, detail prefill and changed-field-only PATCHes, the member section's immediate Available to toggles (including the unsaved-draft and rollback paths), the team read's section-level failure isolation, the Calling agents panel (inherit/override/clear, model selection, dirty marker), and the subagent service's method/path/payload contract.
- `tests/unit/lib/services/subagent/membership.test.ts`: drives the membership services against a fresh mock store per test — the complete agent membership list (superagent included), desired-state persistence read back in both directions, explicit disables, pair isolation, missing-parent errors, and deletion cascades.
- `tests/unit/lib/services/subagent/tools.test.ts`: drives the subagent tool services against a fresh mock store per test — inherited defaults, persisted per-tool opt-outs and MCP gates (a gate flip keeps tool choices), unknown-owner errors, disjoint preferences for an agent and a subagent with the same display name, and a recreated subagent starting clean.
- `tests/unit/components/agent-config/ToolsEditor.svelte.test.ts`: the shared panel over injected owner operations rather than a service import — listing, debounced live writes, rollback, gates, and global blockers stay owner-agnostic; the subagent detail/new page suites cover the child-owned wiring (live toggles with no config PATCH, and no ownerless read before creation).
- `tests/unit/components/unsaved-changes/index.svelte.test.ts`: covers the shared unsaved-changes guards used by both the create page and the config sheet — beforeunload prevention, in-app navigation cancel with dialog, discard (cleanup + resume) vs keep-editing, leave-navigation pass-through, and `bypassNavigation` re-arming.
- `tests/unit/components/unsaved-changes/SheetCloseGuard.svelte.test.ts`: drives the sheet-close guard's exported escape/outside handlers directly (the bits-ui dismissible layer dispatches only trusted pointer input, which a fixture cannot aim outside a sheet that fills its viewport) — prevention + dialog while dirty, no-op while clean, discard closes, keep-editing stays. The real backdrop click is covered end-to-end in Playwright.
- Supporting UI tests such as `tests/unit/components/agent-config/AgentIconPicker.svelte.test.ts`, `tests/unit/routes/agent/[agentId]/AgentHeader.svelte.test.ts`, `tests/unit/lib/components/AppSidebar.svelte.test.ts`, `tests/unit/lib/components/TextArea.svelte.test.ts`, and model-selector specs: cover smaller presentation and control-level behaviors that are too granular for Playwright.
- `tests/unit/routes/agent/[agentId]/SubagentsMenu.svelte.test.ts`: the agent header's subagent membership control — one read per menu opening shared by the enabled list and the attach submenu (no read before opening, none on submenu open, refetch on reopen, stale-read guard), name navigation versus the separate removal control, pair-specific attach/remove confirmation with cancel-writes-nothing, pending writes rejecting duplicates and staying open on failure, and distinct loading/error/empty states.
- Agent-page subagent surfaces: `tests/unit/routes/agent/[agentId]/ReportCard.svelte.test.ts` (the host-written report card's header parsing and failed-status body), `tests/unit/routes/agent/[agentId]/SubagentsPill.svelte.test.ts` (the running-subagents trigger's count, one stop per row, the singular label), `tests/unit/routes/agent/[agentId]/StopDrawer.svelte.test.ts` (the post-Stop drawer names the running subagents and stops them all), and `tests/unit/routes/agent/[agentId]/ThreadContent.svelte.test.ts`'s subagent report cards (a host report row renders as a card, never a user bubble).
- Agent conversation tests: `tests/unit/lib/services/agent/ws.test.ts` covers the synchronization handshake (the greeting's cursor-less `sync`, snapshot/batch advancement, `sync_ready` as the only path to `live`), cursor retention across reconnects, mutation rejection while syncing, request-correlated prompt/`send_now` operations settled by `queue_result`, unconfirmed settlement on connection loss, the never-buffered mutation rule, and backoff growth/cap; chunk-sequence handling drops duplicates and closes the socket on a gap so the stored cursor replays instead of showing torn text. `tests/unit/lib/services/agent/live-run.test.ts` covers the live tail keyed by server identities — user rows by `user_message_id`, tool rows by the server's invocation id, the runtime `replaceWith` snapshot, and id-based settlement. `tests/unit/lib/services/agent/lifecycle.test.ts` covers the durable event validator. The superagent page suite's composer and `queue surface` describes cover snapshot-driven queue rendering, send-immediately targeting, paused labeling, the status strip's queue count, and the lifecycle reducer's row placement (started prompts, tool turns, terminal rows, thread boundaries) with no refetch.

## Main Logic Areas Covered

- Auth logic: session restore, token exchange, logout, and session-expiry clearing.
- Service logic: correct API path usage (`agent/{id}` addressing, `agent/{id}/thread`), name validation and create-response handling, error propagation, and shape handling for agent configuration responses.
- Mock API logic: pagination, persistence, and error semantics of the handlers in `src/lib/mocks` (navigation list filters the `_` system prefix while seeded identities stay stored, POST collection with 400/409, per-agent thread).
- Route/component logic: rendering the new-agent experience, the merged agent page layout, the `/` redirect, and config editor interactions.
- Helper logic: cursor-based pagination and date formatting.

## What It Is Best For

- Fast feedback on isolated rendering and state changes.
- Verifying service and mock contracts without a full backend/browser stack.

## What It Does Not Try To Replace

- Vitest does not prove the app works end-to-end in a real browser against a real backend — that is Playwright's job.

## Overlap With Playwright

- There is intentional overlap in feature areas like agent pages and configuration editing.
- The difference is boundary: Vitest checks component/service correctness in isolation, while Playwright checks that the same areas work together in the running app.
- If both files mention the same feature, that is not necessarily duplication; duplication only becomes a problem when both suites assert the same thing at the same level.

## Current Scope Snapshot

- Vitest currently spans browser-mode Svelte specs and Node-based unit tests.
- The suite is broad on component and helper behavior, especially around auth state, mock handlers, editor interactions, and route rendering.
- `tests/unit/lib/components/AppSidebar.svelte.test.ts`: covers the sidebar's persisted open state (localStorage, including the Cmd/Ctrl+B shortcut persisting like the header button) and the route-keyed policy for management views — collapse on entry without writing the store, no change when switching between subagents and plugins, restoring the persisted preference on leave, and respecting a mid-view manual toggle.
