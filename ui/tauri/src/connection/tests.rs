mod http;
mod socket;

use super::ConnectionError;
use super::credentials::Credentials;
use axum::{
    Json, Router,
    body::{Body, Bytes},
    extract::{
        State as AxumState,
        ws::{Message as WsMessage, WebSocket, WebSocketUpgrade},
    },
    http::{HeaderMap, Method, StatusCode, Uri, header},
    response::{IntoResponse, Response},
    routing::{get, patch, post},
};
use serde_json::{Value, json};
use std::{
    collections::{HashMap, HashSet},
    sync::{
        Arc, Mutex,
        atomic::{AtomicBool, Ordering},
    },
};
use tokio::{net::TcpListener, sync::Notify, task::JoinHandle};

pub(crate) fn http_client() -> reqwest::Client {
    crate::connection::http::build_client().expect("reqwest client")
}

#[derive(Default)]
pub struct MemoryCredentials {
    entries: Mutex<HashMap<String, String>>,
    fail_saves: AtomicBool,
}

impl MemoryCredentials {
    pub fn entries(&self) -> HashMap<String, String> {
        self.entries.lock().unwrap().clone()
    }

    pub fn insert(&self, origin: &str, session: &str) {
        self.entries
            .lock()
            .unwrap()
            .insert(origin.to_owned(), session.to_owned());
    }

    pub fn fail_saves(&self) {
        self.fail_saves.store(true, Ordering::SeqCst);
    }
}

impl Credentials for MemoryCredentials {
    fn load(&self, origin: &str) -> Option<String> {
        self.entries.lock().unwrap().get(origin).cloned()
    }

    fn save(&self, origin: &str, session: &str) -> Result<(), ConnectionError> {
        if self.fail_saves.load(Ordering::SeqCst) {
            return Err(ConnectionError::new(
                "storage_error",
                "Could not save the session.",
            ));
        }
        self.insert(origin, session);
        Ok(())
    }

    fn delete(&self, origin: &str) {
        self.entries.lock().unwrap().remove(origin);
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ExchangeMode {
    Normal,
    Html,
    MissingCookie,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ProbeMode {
    Normal,
    Html,
    Empty204,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Recorded {
    pub method: String,
    pub path: String,
    pub cookie: Option<String>,
    pub content_type: Option<String>,
    pub accept: Option<String>,
    pub body: String,
}

pub struct TestServer {
    pub origin: String,
    pub state: Arc<ServerState>,
    task: JoinHandle<()>,
}

pub struct ServerState {
    pub token: String,
    pub cookie: String,
    pub sessions: Mutex<HashSet<String>>,
    pub requests: Mutex<Vec<Recorded>>,
    pub exchange_mode: Mutex<ExchangeMode>,
    pub probe_mode: Mutex<ProbeMode>,
    pub hold_path: Mutex<Option<String>>,
    pub started: Notify,
    pub release: Notify,
    pub logout_error: Mutex<bool>,
    pub redirect_target: Mutex<Option<String>>,
    pub ws_redirect: Mutex<Option<String>>,
}

impl TestServer {
    pub async fn start(token: &str, cookie: &str) -> Self {
        let state = Arc::new(ServerState {
            token: token.to_owned(),
            cookie: cookie.to_owned(),
            sessions: Mutex::new(HashSet::new()),
            requests: Mutex::new(Vec::new()),
            exchange_mode: Mutex::new(ExchangeMode::Normal),
            probe_mode: Mutex::new(ProbeMode::Normal),
            hold_path: Mutex::new(None),
            redirect_target: Mutex::new(None),
            started: Notify::new(),
            release: Notify::new(),
            logout_error: Mutex::new(false),
            ws_redirect: Mutex::new(None),
        });
        let app = Router::new()
            .route("/api/auth/exchange", post(exchange))
            .route("/api/auth/me", get(me))
            .route("/api/auth/logout", post(logout))
            .route("/api/agent/a", patch(patch_agent))
            .route("/api/agent/hold", get(hold_agent))
            .route("/api/agent/landed", get(landed))
            .route("/api/redirect", get(redirect))
            .route("/ws", get(ws_handler))
            .with_state(state.clone());
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let origin = format!("http://{addr}");
        let task = tokio::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });
        Self {
            origin,
            state,
            task,
        }
    }

    pub fn requests(&self) -> Vec<Recorded> {
        self.state.requests.lock().unwrap().clone()
    }

    pub fn set_exchange_mode(&self, mode: ExchangeMode) {
        *self.state.exchange_mode.lock().unwrap() = mode;
    }

    pub fn set_probe_mode(&self, mode: ProbeMode) {
        *self.state.probe_mode.lock().unwrap() = mode;
    }

    pub fn set_hold(&self, path: &str) {
        *self.state.hold_path.lock().unwrap() = Some(path.to_owned());
    }

    pub fn mark_logout_error(&self) {
        *self.state.logout_error.lock().unwrap() = true;
    }

    pub fn set_redirect_target(&self, target: &str) {
        *self.state.redirect_target.lock().unwrap() = Some(target.to_owned());
    }

    pub fn set_ws_redirect(&self, target: &str) {
        *self.state.ws_redirect.lock().unwrap() = Some(target.to_owned());
    }

    pub fn clear_sessions(&self) {
        self.state.sessions.lock().unwrap().clear();
    }

    pub fn has_session(&self) -> bool {
        !self.state.sessions.lock().unwrap().is_empty()
    }

    pub fn abort(&self) {
        self.task.abort();
    }
}

impl Drop for TestServer {
    fn drop(&mut self) {
        self.task.abort();
    }
}

fn request_cookie(headers: &HeaderMap) -> Option<String> {
    headers
        .get(header::COOKIE)
        .and_then(|value| value.to_str().ok())
        .and_then(|value| {
            value.split(';').find_map(|part| {
                let (name, value) = part.trim().split_once('=')?;
                (name == "ava_session").then(|| value.to_owned())
            })
        })
}

fn has_session(state: &ServerState, headers: &HeaderMap) -> bool {
    request_cookie(headers).is_some_and(|value| state.sessions.lock().unwrap().contains(&value))
}

fn record(
    state: &ServerState,
    method: &Method,
    uri: &Uri,
    headers: &HeaderMap,
    body: &[u8],
) -> bool {
    let path = uri
        .path_and_query()
        .map(|value| value.as_str().to_owned())
        .unwrap_or_else(|| uri.path().to_owned());
    state.requests.lock().unwrap().push(Recorded {
        method: method.as_str().to_owned(),
        path,
        cookie: request_cookie(headers),
        content_type: headers
            .get(header::CONTENT_TYPE)
            .and_then(|value| value.to_str().ok())
            .map(str::to_owned),
        accept: headers
            .get(header::ACCEPT)
            .and_then(|value| value.to_str().ok())
            .map(str::to_owned),
        body: String::from_utf8_lossy(body).into_owned(),
    });
    state
        .hold_path
        .lock()
        .unwrap()
        .as_deref()
        .is_some_and(|hold| hold == uri.path())
}

async fn maybe_hold(state: &ServerState, held: bool) {
    if held {
        state.started.notify_one();
        state.release.notified().await;
    }
}

fn unauthorized() -> Response {
    (
        StatusCode::UNAUTHORIZED,
        Json(json!({ "message": "No session" })),
    )
        .into_response()
}

async fn exchange(
    AxumState(state): AxumState<Arc<ServerState>>,
    method: Method,
    uri: Uri,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let held = record(&state, &method, &uri, &headers, &body);
    maybe_hold(&state, held).await;
    let parsed: Value = match serde_json::from_slice(&body) {
        Ok(value) => value,
        Err(_) => {
            return (
                StatusCode::BAD_REQUEST,
                Json(json!({ "message": "Invalid request body" })),
            )
                .into_response();
        }
    };
    if parsed.get("token").and_then(Value::as_str) != Some(state.token.as_str()) {
        return (
            StatusCode::UNAUTHORIZED,
            Json(json!({ "message": "Invalid token" })),
        )
            .into_response();
    }
    let mode = *state.exchange_mode.lock().unwrap();
    if mode == ExchangeMode::MissingCookie {
        return StatusCode::OK.into_response();
    }
    state.sessions.lock().unwrap().insert(state.cookie.clone());
    let cookie = format!(
        "ava_session={}; Path=/; HttpOnly; SameSite=Strict",
        state.cookie
    );
    if mode == ExchangeMode::Html {
        Response::builder()
            .status(StatusCode::OK)
            .header(header::SET_COOKIE, cookie)
            .header(header::CONTENT_TYPE, "text/html")
            .body(Body::from("<!doctype html><html><body>app</body></html>"))
            .unwrap()
    } else {
        Response::builder()
            .status(StatusCode::OK)
            .header(header::SET_COOKIE, cookie)
            .body(Body::empty())
            .unwrap()
    }
}

async fn me(
    AxumState(state): AxumState<Arc<ServerState>>,
    method: Method,
    uri: Uri,
    headers: HeaderMap,
) -> Response {
    let held = record(&state, &method, &uri, &headers, &[]);
    maybe_hold(&state, held).await;
    if !has_session(&state, &headers) {
        return unauthorized();
    }
    match *state.probe_mode.lock().unwrap() {
        ProbeMode::Normal => StatusCode::OK.into_response(),
        ProbeMode::Html => Response::builder()
            .status(StatusCode::OK)
            .header(header::CONTENT_TYPE, "text/html")
            .body(Body::from("<!doctype html><html><body>app</body></html>"))
            .unwrap(),
        ProbeMode::Empty204 => StatusCode::NO_CONTENT.into_response(),
    }
}

async fn logout(
    AxumState(state): AxumState<Arc<ServerState>>,
    method: Method,
    uri: Uri,
    headers: HeaderMap,
) -> Response {
    record(&state, &method, &uri, &headers, &[]);
    if *state.logout_error.lock().unwrap() {
        return (
            StatusCode::INTERNAL_SERVER_ERROR,
            Json(json!({ "message": "Internal server error" })),
        )
            .into_response();
    }
    if let Some(cookie) = request_cookie(&headers) {
        state.sessions.lock().unwrap().remove(&cookie);
    }
    Response::builder()
        .status(StatusCode::NO_CONTENT)
        .header(
            header::SET_COOKIE,
            "ava_session=; Path=/; HttpOnly; SameSite=Strict; Max-Age=0",
        )
        .body(Body::empty())
        .unwrap()
}

async fn patch_agent(
    AxumState(state): AxumState<Arc<ServerState>>,
    method: Method,
    uri: Uri,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let held = record(&state, &method, &uri, &headers, &body);
    maybe_hold(&state, held).await;
    if !has_session(&state, &headers) {
        return unauthorized();
    }
    let value: Value = serde_json::from_slice(&body).unwrap_or(Value::Null);
    (StatusCode::OK, Json(value)).into_response()
}

async fn hold_agent(
    AxumState(state): AxumState<Arc<ServerState>>,
    method: Method,
    uri: Uri,
    headers: HeaderMap,
) -> Response {
    let held = record(&state, &method, &uri, &headers, &[]);
    maybe_hold(&state, held).await;
    if !has_session(&state, &headers) {
        return unauthorized();
    }
    (StatusCode::OK, Json(json!({ "name": "Held" }))).into_response()
}

async fn landed(
    AxumState(state): AxumState<Arc<ServerState>>,
    method: Method,
    uri: Uri,
    headers: HeaderMap,
) -> Response {
    record(&state, &method, &uri, &headers, &[]);
    if !has_session(&state, &headers) {
        return unauthorized();
    }
    (StatusCode::OK, Json(json!({ "landed": true }))).into_response()
}

async fn redirect(
    AxumState(state): AxumState<Arc<ServerState>>,
    method: Method,
    uri: Uri,
    headers: HeaderMap,
) -> Response {
    record(&state, &method, &uri, &headers, &[]);
    let target = state
        .redirect_target
        .lock()
        .unwrap()
        .clone()
        .unwrap_or_default();
    Response::builder()
        .status(StatusCode::TEMPORARY_REDIRECT)
        .header(header::LOCATION, target)
        .body(Body::empty())
        .unwrap()
}

async fn ws_handler(
    AxumState(state): AxumState<Arc<ServerState>>,
    method: Method,
    uri: Uri,
    headers: HeaderMap,
    ws: WebSocketUpgrade,
) -> Response {
    let held = record(&state, &method, &uri, &headers, &[]);
    maybe_hold(&state, held).await;
    if let Some(target) = state.ws_redirect.lock().unwrap().clone() {
        return Response::builder()
            .status(StatusCode::TEMPORARY_REDIRECT)
            .header(header::LOCATION, target)
            .body(Body::empty())
            .unwrap();
    }
    if !has_session(&state, &headers) {
        return unauthorized();
    }
    ws.on_upgrade(echo_socket).into_response()
}

async fn echo_socket(mut socket: WebSocket) {
    while let Some(Ok(message)) = socket.recv().await {
        match message {
            WsMessage::Text(text) => {
                let reply = format!("echo:{text}");
                if socket.send(WsMessage::Text(reply.into())).await.is_err() {
                    break;
                }
            }
            WsMessage::Close(_) => break,
            _ => {}
        }
    }
}
