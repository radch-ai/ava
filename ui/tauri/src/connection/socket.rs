use super::{Connection, ConnectionError, ServerOrigin};
use futures_util::{SinkExt, StreamExt};
use serde::{Deserialize, Serialize};
use std::net::{IpAddr, SocketAddr};
use std::sync::Arc;
use std::time::Duration;
use tauri::State as TauriState;
use tauri::ipc::Channel;
use tokio::net::TcpStream;
use tokio_tungstenite::tungstenite::client::IntoClientRequest;
use tokio_tungstenite::tungstenite::http::Uri;
use tokio_tungstenite::tungstenite::{ClientRequestBuilder, Error as WsError, Message};
use tokio_tungstenite::{MaybeTlsStream, WebSocketStream, client_async_tls_with_config};
use tokio_util::sync::CancellationToken;
use url::Host;

const HANDSHAKE_TIMEOUT: Duration = Duration::from_secs(30);
const CONNECT_TIMEOUT: Duration = Duration::from_secs(3);
const OUTGOING_QUEUE: usize = 64;

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum SocketEvent {
    Open,
    Text { text: String },
    Close { reason: CloseReason },
}

#[derive(Clone, Copy, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum CloseReason {
    Lost,
    Invalidated,
    Unauthorized,
}

struct SocketContext {
    connection: Arc<Connection>,
    socket_id: String,
    origin: ServerOrigin,
    session_generation: u64,
    cookie: String,
    cancel: CancellationToken,
    events: Channel<SocketEvent>,
    outgoing: tokio::sync::mpsc::Receiver<String>,
}

impl Connection {
    pub fn open_socket(
        self: &Arc<Self>,
        socket_id: String,
        events: Channel<SocketEvent>,
    ) -> Result<(), ConnectionError> {
        let context = {
            let mut state = self.state.lock().expect("connection state lock");
            if let Some(error) = &state.load_error {
                return Err(error.clone());
            }
            let origin = state.origin.clone().ok_or_else(|| {
                ConnectionError::new("origin_not_selected", "Select an Ava Server first.")
            })?;
            let cookie = state.session.clone().ok_or_else(|| {
                ConnectionError::new("not_authenticated", "Sign in to a server first.")
            })?;
            let session_generation = state.generation;
            let (sender, receiver) = tokio::sync::mpsc::channel(OUTGOING_QUEUE);
            let cancel = CancellationToken::new();
            state.sockets.insert(
                socket_id.clone(),
                super::SocketHandle {
                    cancel: cancel.clone(),
                    sender,
                },
            );
            SocketContext {
                connection: self.clone(),
                socket_id: socket_id.clone(),
                origin,
                session_generation,
                cookie,
                cancel,
                events,
                outgoing: receiver,
            }
        };
        tokio::spawn(run_socket(context));
        Ok(())
    }

    pub fn socket_close(&self, socket_id: &str) -> Result<(), ConnectionError> {
        let handle = {
            let mut state = self.state.lock().expect("connection state lock");
            state.sockets.remove(socket_id)
        };
        if let Some(handle) = handle {
            handle.cancel.cancel();
        }
        Ok(())
    }

    pub async fn socket_send(&self, socket_id: &str, text: String) -> Result<(), ConnectionError> {
        let sender = {
            let state = self.state.lock().expect("connection state lock");
            state
                .sockets
                .get(socket_id)
                .map(|handle| handle.sender.clone())
                .ok_or_else(|| ConnectionError::new("socket_closed", "Socket is closed."))?
        };
        sender
            .send(text)
            .await
            .map_err(|_| ConnectionError::new("socket_closed", "Socket is closed."))
    }
}

async fn run_socket(mut context: SocketContext) {
    let reason = run_connection(&mut context).await;
    let _ = context.events.send(SocketEvent::Close { reason });
    let mut state = context
        .connection
        .state
        .lock()
        .expect("connection state lock");
    state.sockets.remove(&context.socket_id);
}

enum HandshakeError {
    Unauthorized,
    Failed,
}

type WsStream = WebSocketStream<MaybeTlsStream<TcpStream>>;

async fn run_connection(context: &mut SocketContext) -> CloseReason {
    let handshake = tokio::select! {
        biased;
        _ = context.cancel.cancelled() => return CloseReason::Invalidated,
        result = tokio::time::timeout(HANDSHAKE_TIMEOUT, connect_ws(context)) => result,
    };
    let ws = match handshake {
        Ok(Ok(ws)) => ws,
        Ok(Err(HandshakeError::Unauthorized)) => {
            return if context
                .connection
                .invalidate_if_current(context.session_generation)
            {
                CloseReason::Unauthorized
            } else {
                CloseReason::Invalidated
            };
        }
        Ok(Err(HandshakeError::Failed)) | Err(_) => return CloseReason::Lost,
    };

    if context.events.send(SocketEvent::Open).is_err() {
        return CloseReason::Invalidated;
    }
    let (mut sink, mut stream) = ws.split();
    let cancel = &context.cancel;
    let events = &context.events;
    let outgoing = &mut context.outgoing;

    loop {
        tokio::select! {
            biased;
            _ = cancel.cancelled() => return CloseReason::Invalidated,
            message = stream.next() => {
                match message {
                    Some(Ok(Message::Text(text))) => {
                        if events.send(SocketEvent::Text { text: text.to_string() }).is_err() {
                            return CloseReason::Invalidated;
                        }
                    }
                    Some(Ok(Message::Ping(_)))
                    | Some(Ok(Message::Pong(_)))
                    | Some(Ok(Message::Binary(_)))
                    | Some(Ok(Message::Frame(_))) => {}
                    Some(Ok(Message::Close(_))) | None => return CloseReason::Lost,
                    Some(Err(_)) => return CloseReason::Lost,
                }
            }
            outgoing_text = outgoing.recv() => {
                match outgoing_text {
                    Some(text) => {
                        let sent = tokio::select! {
                            biased;
                            _ = cancel.cancelled() => return CloseReason::Invalidated,
                            result = sink.send(Message::Text(text.into())) => result,
                        };
                        if sent.is_err() {
                            return CloseReason::Lost;
                        }
                    }
                    None => return CloseReason::Invalidated,
                }
            }
        }
    }
}

async fn connect_ws(context: &SocketContext) -> Result<WsStream, HandshakeError> {
    let ws_url = context.origin.ws_url();
    let uri: Uri = ws_url
        .as_str()
        .parse()
        .map_err(|_| HandshakeError::Failed)?;
    let request = ClientRequestBuilder::new(uri)
        .with_header("Cookie", format!("ava_session={}", context.cookie))
        .into_client_request()
        .map_err(|_| HandshakeError::Failed)?;
    let tcp = connect_tcp(&ws_url)
        .await
        .map_err(|_| HandshakeError::Failed)?;
    let _ = tcp.set_nodelay(true);
    match client_async_tls_with_config(request, tcp, None, None).await {
        Ok((ws, _response)) => Ok(ws),
        Err(WsError::Http(response)) if response.status().as_u16() == 401 => {
            Err(HandshakeError::Unauthorized)
        }
        Err(_) => Err(HandshakeError::Failed),
    }
}

async fn connect_tcp(url: &url::Url) -> Result<TcpStream, ()> {
    let port = url.port_or_known_default().ok_or(())?;
    let host = url.host().ok_or(())?;
    let addrs: Vec<SocketAddr> = match host {
        Host::Ipv4(ip) => vec![SocketAddr::new(IpAddr::V4(ip), port)],
        Host::Ipv6(ip) => vec![SocketAddr::new(IpAddr::V6(ip), port)],
        Host::Domain(domain) => tokio::net::lookup_host((domain, port))
            .await
            .map_err(|_| ())?
            .collect(),
    };
    connect_first(addrs).await
}

pub(super) async fn connect_first(addrs: Vec<SocketAddr>) -> Result<TcpStream, ()> {
    for addr in addrs {
        if let Ok(Ok(stream)) =
            tokio::time::timeout(CONNECT_TIMEOUT, TcpStream::connect(addr)).await
        {
            return Ok(stream);
        }
    }
    Err(())
}

#[tauri::command]
pub async fn socket_open(
    connection: TauriState<'_, Arc<Connection>>,
    socket_id: String,
    events: Channel<SocketEvent>,
) -> Result<(), ConnectionError> {
    let connection: Arc<Connection> = connection.inner().clone();
    connection.open_socket(socket_id, events)
}

#[tauri::command]
pub async fn socket_send(
    connection: TauriState<'_, Arc<Connection>>,
    socket_id: String,
    text: String,
) -> Result<(), ConnectionError> {
    let connection: Arc<Connection> = connection.inner().clone();
    connection.socket_send(&socket_id, text).await
}

#[tauri::command]
pub fn socket_close(
    connection: TauriState<'_, Arc<Connection>>,
    socket_id: String,
) -> Result<(), ConnectionError> {
    connection.socket_close(&socket_id)
}
