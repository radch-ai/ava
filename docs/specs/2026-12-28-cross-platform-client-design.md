# Tauri client design for macOS and iOS

Working design for the first development slice. Neither client bundles, starts, or manages a Go server in this slice.

## One frontend, two delivery targets

`ui/web` remains the single SvelteKit frontend for chat, activity, agent configuration, providers, tools, and settings. The Go binary serves it in the browser; Tauri bundles it for installed clients. Adapt shared layouts and navigation for smaller screens rather than creating parallel pages, state stores, or data-fetching code.

Installed-client development targets macOS and iOS. Mac App Store distribution is not required. Release packaging, production signing, and distribution decisions are deferred.

The Go service owns agent execution, business rules, persistence, and APIs. `ui/tauri` owns packaging, OS integration, and the installed client's authenticated transport. Shared TypeScript services own API calls, chat message handling, reconnect, and synchronization. Expose native-only controls according to the capabilities of the current build, not merely whether it runs in Tauri.

Mobile chat behavior is a development requirement. Verify on real mobile devices: the composer and send button stay above the keyboard, system bars don't cover controls or create duplicate padding, and dismissing the keyboard leaves no gap or unexpected jump. Streaming follows the bottom only when the reader is already there; loading older messages preserves their reading position. Verify text selection and accessibility on the same surface.

## First-slice acceptance

- Run the shared `ui/web` frontend in Tauri on macOS and iOS and connect by URL to an independently running Ava Server.
- Verify native sign-in and streamed chat on both platforms, including the iPhone keyboard and scrolling checks.
- In both clients, verify that Activity loads, the existing agent, provider, and tool settings load, and a test change saves through the Go API.

### macOS baseline before iOS

**Done:** Browser session restore and token exchange now accept only an empty `200 OK`, with a 30-second deadline through the body read. Tests cover valid sign-in and reload, HTML fallbacks, and failed or stalled responses. The Go API is unchanged.

**Remaining:** Complete the [Tauri server connection acceptance checks](2026-12-30-tauri-server-connection-design.md#acceptance-before-ios) before starting iOS work.

## ConnectRPC, gRPC, and Protobuf

Keep the current HTTP/JSON + `tygo` + `ky` + WebSocket architecture. Do not migrate to ConnectRPC, gRPC, or Protobuf for the current scope.

Why the current approach fits better:

- **Wire types are already generated from one source:** `tygo` generates TypeScript contracts directly from `backend/apitypes` and `gateway/wstypes`. Introducing `.proto` adds a third schema layer and Go struct mapping rather than solving an existing type-drift problem.
- **Small client surface and same Tauri transport seam:** The hand-written `ky` wrappers are small (~1,000 lines) with uniform timeouts, 401 handling, and `{message}` error extraction. Tauri requires the same custom native `fetch` adapter under Connect as under `ky`.
- **No meaningful network gain for current clients:** Browser and Tauri both run the shared TypeScript UI over the network, with no measured speed requirement justifying a protocol rewrite.
- **High migration churn for partial coverage:** Rewriting ~46 existing Go `http.ServeMux` handlers and their tests adds proto3 patch/null friction, while WebSocket chat sync, auth cookie endpoints, and the MCP OAuth callback still remain outside unary RPCs.

Revisit only if Ava needs external multi-language clients (such as a CLI or third-party SDK). If Connect is ever adopted, use one shared generated TypeScript client—browser `fetch` for the website and authenticated native HTTP through IPC for Tauri—replacing `ky` for those calls. Do not add a second Rust RPC client or a per-method IPC bridge, and treat any chat protocol change as a separate decision.

## Separate specs

- [Bundled Mac server](2026-12-28-bundled-mac-server-design.md): the next development slice, after the client-only app works.
- [Mini-app SPA and dashboards](2026-12-28-mini-app-dashboards-design.md): deferred.
