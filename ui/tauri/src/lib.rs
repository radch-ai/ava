mod connection;

use std::sync::Arc;
use tauri::Manager;
use tauri::webview::PageLoadEvent;

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    tauri::Builder::default()
        .setup(|app| {
            let config_file = app.path().app_config_dir()?.join("server-origin");
            let http = connection::http::build_client()?;
            let connection = Arc::new(connection::Connection::open(
                config_file,
                http,
                connection::credentials::platform(),
            ));
            app.manage(connection);
            Ok(())
        })
        .invoke_handler(tauri::generate_handler![
            connection::server_origin,
            connection::set_server_origin,
            connection::http::api_request,
            connection::socket::socket_open,
            connection::socket::socket_send,
            connection::socket::socket_close
        ])
        .on_page_load(|webview, payload| {
            if webview.label() == "main"
                && payload.event() == PageLoadEvent::Started
                && let Some(connection) = webview.try_state::<Arc<connection::Connection>>()
            {
                connection.close_sockets();
            }
        })
        .run(tauri::generate_context!())
        .expect("error while running tauri application");
}
