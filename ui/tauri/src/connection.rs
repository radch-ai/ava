pub(crate) mod http;
mod origin;
pub(crate) mod socket;
#[cfg(test)]
mod tests;

use serde::Serialize;
use std::collections::HashMap;
use std::fmt;
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use tauri::State as TauriState;
use tokio::sync::mpsc;
use tokio_util::sync::CancellationToken;

pub use origin::{Selection, ServerOrigin};

#[derive(Debug, Clone, Serialize)]
pub struct ConnectionError {
    pub code: String,
    pub message: String,
}

impl ConnectionError {
    pub fn new(code: impl Into<String>, message: impl Into<String>) -> Self {
        Self {
            code: code.into(),
            message: message.into(),
        }
    }
}

impl fmt::Display for ConnectionError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for ConnectionError {}

struct SocketHandle {
    cancel: CancellationToken,
    sender: mpsc::Sender<String>,
}

struct ConnectionState {
    origin: Option<ServerOrigin>,
    http: reqwest::Client,
    load_error: Option<ConnectionError>,
    session: Option<String>,
    generation: u64,
    sockets: HashMap<String, SocketHandle>,
}

impl ConnectionState {
    fn cancel_sockets(&mut self) {
        for (_, handle) in self.sockets.drain() {
            handle.cancel.cancel();
        }
    }

    fn rotate(&mut self) {
        self.generation = self.generation.wrapping_add(1);
        self.session = None;
        self.cancel_sockets();
    }
}

pub struct Connection {
    config_file: PathBuf,
    state: Mutex<ConnectionState>,
}

impl Connection {
    pub fn open(config_file: PathBuf, http: reqwest::Client) -> Self {
        let mut state = ConnectionState {
            origin: None,
            http,
            load_error: None,
            session: None,
            generation: 0,
            sockets: HashMap::new(),
        };
        match fs::read_to_string(&config_file) {
            Ok(contents) => match ServerOrigin::parse(&contents) {
                Ok(origin) => state.origin = Some(origin),
                Err(_) => {
                    state.load_error = Some(ConnectionError::new(
                        "invalid_origin",
                        "The saved server address is invalid. Choose a server URL.",
                    ));
                }
            },
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
            Err(_) => {
                state.load_error = Some(ConnectionError::new(
                    "storage_error",
                    "Could not read the saved server address.",
                ));
            }
        }
        Self {
            config_file,
            state: Mutex::new(state),
        }
    }

    pub fn close_sockets(&self) {
        let mut state = self.state.lock().expect("connection state lock");
        state.cancel_sockets();
    }

    pub fn server_origin(&self) -> Result<Option<String>, ConnectionError> {
        let state = self.state.lock().expect("connection state lock");
        if let Some(error) = &state.load_error {
            return Err(error.clone());
        }
        Ok(state
            .origin
            .as_ref()
            .map(|origin| origin.as_str().to_owned()))
    }

    pub fn set_server_origin(&self, address: &str) -> Result<Selection, ConnectionError> {
        let parsed = ServerOrigin::parse(address)?;
        let mut state = self.state.lock().expect("connection state lock");
        if state.origin.as_ref() == Some(&parsed) {
            return Ok(Selection {
                origin: parsed.as_str().to_owned(),
                changed: false,
            });
        }

        write_origin_file(&self.config_file, parsed.as_str())?;

        state.rotate();
        state.origin = Some(parsed.clone());
        state.load_error = None;
        Ok(Selection {
            origin: parsed.as_str().to_owned(),
            changed: true,
        })
    }
}

#[tauri::command]
pub fn server_origin(
    connection: TauriState<'_, Arc<Connection>>,
) -> Result<Option<String>, ConnectionError> {
    connection.server_origin()
}

#[tauri::command(async)]
pub fn set_server_origin(
    connection: TauriState<'_, Arc<Connection>>,
    address: String,
) -> Result<Selection, ConnectionError> {
    connection.set_server_origin(&address)
}

fn write_origin_file(path: &Path, origin: &str) -> Result<(), ConnectionError> {
    let parent = path.parent().unwrap_or_else(|| Path::new("."));
    fs::create_dir_all(parent)
        .map_err(|_| ConnectionError::new("storage_error", "Could not save the server address."))?;
    fs::write(path, origin)
        .map_err(|_| ConnectionError::new("storage_error", "Could not save the server address."))?;
    Ok(())
}
