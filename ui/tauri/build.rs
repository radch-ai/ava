fn main() {
    tauri_build::try_build(tauri_build::Attributes::new().app_manifest(
        tauri_build::AppManifest::new().commands(&[
            "server_origin",
            "set_server_origin",
            "api_request",
            "socket_open",
            "socket_send",
            "socket_close",
        ]),
    ))
    .expect("failed to run tauri-build")
}
