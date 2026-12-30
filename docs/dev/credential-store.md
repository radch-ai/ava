# Tauri credential store

The native client stores the `ava_session` cookie value in the OS credential store through one shared adapter (`ui/tauri/src/connection/credentials.rs`). The sign-in token is never stored.

## Shared setup

- `ui/tauri/Cargo.toml` depends on `keyring-core`, never the `keyring` umbrella crate or its `v1`/`cli` features. `v1` rejects iOS and Android at compile time, and `cli`'s `use_native_store` falls back to the non-secure sample store on iOS.
- One store crate per target sits under `[target.'cfg(...)'.dependencies]`, so a store is compiled and packaged only for its own operating system.
- `store()` in `credentials.rs` builds the target store behind `#[cfg(target_os = "...")]`; `platform()` wraps it in `StoreCredentials`, and returns `UnavailableCredentials` when store creation fails or the target has no store wired (no persistence; sign-in still works for that launch).
- `StoreCredentials` keys entries by service `ai.radch.ava` and the selected origin, and implements `Credentials` (`load`, `save`, `delete`).

## Wired stores

| Target | Crate | Features |
|---|---|---|
| macOS | `apple-native-keyring-store = "1"` | `keychain` |

## Adding a target

1. Add the store crate under the matching `[target.'cfg(...)'.dependencies]` section in `ui/tauri/Cargo.toml`, using the table below.
2. Add a `#[cfg(target_os = "...")]` block in `store()` that constructs the store and returns it as `Option<Arc<CredentialStore>>` (`None` on failure).
3. Extend the `#[cfg(...)]` list on the ignored `keyring_round_trip` test in `credentials.rs`.
4. Run `cargo test`, `cargo test keyring_round_trip -- --ignored`, and `just tauri-check` on that target.

| Target | Crate | Features | Notes |
|---|---|---|---|
| iOS | `apple-native-keyring-store = "1"` | `protected` | Only store on iOS. `Store::new()` is the local store (no iCloud); items live in the app's access group; full features need a provisioning profile; default access policy is accessible while the device is unlocked. |
| Android | `android-native-keyring-store = "2"` | — | SharedPreferences encrypted by an Android Keystore key. Needs an application context: `Store::new_with_context(AndroidContext)` or an initialized `ndk-context`. |
| Windows | `windows-native-keyring-store = "1"` | default (`search`) | Credential Manager. |
| Linux | `zbus-secret-service-keyring-store = "1"` | `crypto-rust` | Talks to the Secret Service over D-Bus; a running GNOME Keyring or KWallet is required. Keep defaults on, as `keyring`'s `v1` did. |

## Platform notes

- macOS uses the legacy keychain store (`keychain`). The protected store on macOS needs sandboxing and a provisioning profile.
- A missing or failing store never blocks sign-in: `save` returns `storage_error` and the session lasts for that launch only.
