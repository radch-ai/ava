# Tauri server selection and native transport

Part of the [cross-platform client design](2026-12-28-cross-platform-client-design.md). This slice connects the macOS client to one independently running Ava Server before iOS work starts. It does not bundle or start a server.

## Server selection and sign-in

Reuse one sign-in page. The browser form is unchanged. In Tauri, a bottom-center control reads **Logging into server:** followed by the selected address (or **Not set**) and an upward chevron. It opens an upward menu:

- **Enter server URL…** opens an editor on the same sign-in page. Accept one Ava Server origin: scheme, host, and optional port, with no credentials, path prefix, query, or fragment. Require HTTPS for non-loopback addresses, including LAN and VPN addresses. Save the validated address across app launches and show it in the footer. Saving selects the destination; it does not sign in.
- **Embedded server · Coming soon** is visible but disabled. It cannot change the destination.

A missing, unreadable, or invalid saved address counts as no selection: the footer shows **Not set**, sign-in waits for a URL, and no error is shown.

Native **Sign in** requires a selected address and sends the token to that server through Rust. There is no separate server-selection page.

## Browser origin and native transport

The browser keeps same-origin `/api` and `/ws` requests with its existing HttpOnly session cookie. The packaged WebView has a local origin that serves the bundled UI, not the Go backend. A relative `/api` request there can return the UI's HTML fallback rather than an Ava Server response.

Use one narrow Rust adapter beneath the shared ky client and WebSocket chat client, not a Rust command per application endpoint. Tauri dev and packaged builds use the same adapter. Vite serves the UI in Tauri dev but does not proxy its API or WebSocket traffic.

Derive both destinations from the selected address. For `https://ava.example.com:8443`, HTTP uses `https://ava.example.com:8443/api/...` and the WebSocket uses `wss://ava.example.com:8443/ws`. Plain HTTP and WS are allowed only on loopback, where both still require authentication. The existing HTTP/JSON and WebSocket protocols are unchanged. The native adapter ignores system and environment proxies: every request connects to the selected address directly.

## Session lifecycle

The adapter sends `POST /api/auth/exchange` and `GET /api/auth/me` to the selected origin. The exchange must return an empty `200 OK` and the `ava_session` cookie; the session probe still requires an empty `200 OK`.

Rust saves the `ava_session` cookie value in the OS credential store for the selected origin when storage is available. Rust attaches the session to API requests and the WebSocket handshake without exposing it to the WebView. A saved session can resume on relaunch. A rejected session is discarded and returns the user to sign-in. Never persist the sign-in token.

The server does not expire sessions today, so a saved session lasts until sign-out or server-side revocation.

One connection context owns the destination and session for both transports. Never forward credentials to a different server, including on redirects. On server switch, delete the stored credential, cancel or invalidate old requests, close old sockets, and clear server-specific UI state. On logout, revoke the server session, delete the stored credential, and close associated sockets. Return to the same sign-in page without automatically reconnecting.

## Credential store

Use one shared adapter backed by `keyring-core`. Declare each store crate under its own `[target.'cfg(...)'.dependencies]` section in `ui/tauri/Cargo.toml` so only its target builds and packages it.

macOS is the only wired store. The other rows describe the stores to use when adding session persistence on those targets.

| Target | Store crate | Feature |
|---|---|---|
| macOS | `apple-native-keyring-store` | `keychain` |
| iOS | `apple-native-keyring-store` | `protected` |
| Android | `android-native-keyring-store` | — |
| Windows | `windows-native-keyring-store` | — |
| Linux | `zbus-secret-service-keyring-store` | `crypto-rust` |

The store is created once at startup and wrapped by the `Credentials` trait object (`load`, `save`, `delete`), keyed by service `ai.radch.ava` and the selected origin. When the store cannot be created or a write fails, sign-in still succeeds for the current launch and the session is not persisted. Follow the [credential-store guide](../dev/credential-store.md) when adding a target.

Platform notes:

- iOS has only the protected data store. `Store::new()` selects the local store (no iCloud sync). Items live in the app's access group; full features need a provisioning profile; the default access policy is accessible while the device is unlocked.
- Android encrypts a SharedPreferences file with an Android Keystore key and needs an application context (`Store::new_with_context`, or an initialized `ndk-context`).
- Linux talks to the Secret Service over D-Bus, so a running GNOME Keyring or KWallet is required.

## Acceptance before iOS

1. **Tauri dev:** Save and change the server address, reject an invalid address without changing the selection, and confirm **Embedded server** is disabled. Sign in to the selected Ava Server, verify `GET /api/auth/me`, and stream a reply over the native WebSocket. An invalid token, an HTML fallback, or an unreachable server must leave the user signed out.
2. **Packaged Mac app, Vite stopped:** Relaunch resumes the saved session without sign-in. A rejected session returns to sign-in with the address still selected. Stream a reply, load Activity, save a settings change, reload a nested route, and sign out. After sign-out, relaunch shows sign-in with the address selected.
3. **Browser:** Sign-in and session restore still work. No server picker appears.
