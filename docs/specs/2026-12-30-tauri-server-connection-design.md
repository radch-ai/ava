# Tauri server selection and native transport

Part of the [cross-platform client design](2026-12-28-cross-platform-client-design.md). This slice connects the macOS client to one independently running Ava Server before iOS work starts. It does not bundle or start a server.

## Server selection and sign-in

Reuse one sign-in page. The browser form is unchanged. In Tauri, a bottom-center control reads **Logging into server:** followed by the selected address (or **Not set**) and an upward chevron. It opens an upward menu:

- **Enter server URL…** opens an editor on the same sign-in page. Accept one Ava Server origin: scheme, host, and optional port, with no credentials, path prefix, query, or fragment. Require HTTPS for non-loopback addresses, including LAN and VPN addresses. Save the validated address across app launches and show it in the footer. Saving selects the destination; it does not sign in.
- **Embedded server · Coming soon** is visible but disabled. It cannot change the destination.

Native **Sign in** requires a selected address and sends the token to that server through Rust. There is no separate server-selection page.

## Browser origin and native transport

The browser keeps same-origin `/api` and `/ws` requests with its existing HttpOnly session cookie. The packaged WebView has a local origin that serves the bundled UI, not the Go backend. A relative `/api` request there can return the UI's HTML fallback rather than an Ava Server response.

Use one narrow Rust adapter beneath the shared ky client and WebSocket chat client, not a Rust command per application endpoint. Tauri dev and packaged builds use the same adapter. Vite serves the UI in Tauri dev but does not proxy its API or WebSocket traffic.

Derive both destinations from the selected address. For `https://ava.example.com:8443`, HTTP uses `https://ava.example.com:8443/api/...` and the WebSocket uses `wss://ava.example.com:8443/ws`. Plain HTTP and WS are allowed only on loopback, where both still require authentication. The existing HTTP/JSON and WebSocket protocols are unchanged. The native adapter ignores system and environment proxies: every request connects to the selected address directly.

## Session lifecycle

The adapter sends `POST /api/auth/exchange` and `GET /api/auth/me` to the selected origin. The exchange must return an empty `200 OK` and the `ava_session` cookie; the session probe still requires an empty `200 OK`.

Rust keeps the session credential in memory and attaches it to API requests and the WebSocket handshake without exposing it to the WebView. Reloading the UI can restore the session through the probe; relaunching the app requires sign-in again. Do not persist the sign-in token or session credential.

One connection context owns the destination and session for both transports. Never forward credentials to a different server, including on redirects. On server switch, discard the old credential, cancel or invalidate old requests, close old sockets, and clear server-specific UI state. On logout, revoke the server session, discard the in-memory credential, and close associated sockets. Return to the same sign-in page without automatically reconnecting.

## Acceptance before iOS

1. **Tauri dev:** Save and change the server address, reject an invalid address without changing the selection, and confirm **Embedded server** is disabled. Sign in to the selected Ava Server, verify `GET /api/auth/me`, and stream a reply over the native WebSocket. An invalid token, an HTML fallback, or an unreachable server must leave the user signed out.
2. **Packaged Mac app, Vite stopped:** Open to sign-in when disconnected and remember the selected address after relaunch. Sign in, stream a reply, load Activity, save a settings change, reload a nested route, and sign out.
3. **Browser:** Sign-in and session restore still work. No server picker appears.
