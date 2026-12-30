use super::{MemoryCredentials, TestServer};
use crate::connection::Connection;
use crate::connection::http::ApiRequest;
use crate::connection::socket::{CloseReason, SocketEvent, connect_first};
use serde_json::json;
use socket2::{Domain, Protocol, Socket, Type};
use std::net::SocketAddr;
use std::sync::Arc;
use std::time::Duration;
use tauri::ipc::{Channel, InvokeResponseBody};
use tempfile::tempdir;
use tokio::net::TcpStream;
use tokio::sync::mpsc::{self, UnboundedReceiver};

fn connection_with(credentials: &Arc<MemoryCredentials>) -> (tempfile::TempDir, Arc<Connection>) {
    let dir = tempdir().unwrap();
    let path = dir.path().join("server-origin");
    let connection = Arc::new(Connection::open(
        path,
        crate::connection::tests::http_client(),
        credentials.clone(),
    ));
    (dir, connection)
}

fn connection() -> (tempfile::TempDir, Arc<Connection>) {
    connection_with(&Arc::new(MemoryCredentials::default()))
}

fn select(connection: &Connection, origin: &str) {
    connection.set_server_origin(origin).unwrap();
}

fn exchange(token: &str) -> ApiRequest {
    ApiRequest {
        method: "POST".to_owned(),
        target: "/api/auth/exchange".to_owned(),
        content_type: Some("application/json".to_owned()),
        accept: Some("application/json".to_owned()),
        body: Some(json!({ "token": token }).to_string()),
    }
}

fn get_me() -> ApiRequest {
    ApiRequest {
        method: "GET".to_owned(),
        target: "/api/auth/me".to_owned(),
        content_type: None,
        accept: Some("application/json".to_owned()),
        body: None,
    }
}

fn logout() -> ApiRequest {
    ApiRequest {
        method: "POST".to_owned(),
        target: "/api/auth/logout".to_owned(),
        content_type: None,
        accept: Some("application/json".to_owned()),
        body: None,
    }
}

fn event_channel() -> (Channel<SocketEvent>, UnboundedReceiver<SocketEvent>) {
    let (tx, rx) = mpsc::unbounded_channel();
    let channel = Channel::new(move |body| {
        if let InvokeResponseBody::Json(json) = body {
            if let Ok(event) = serde_json::from_str::<SocketEvent>(&json) {
                let _ = tx.send(event);
            }
        }
        Ok(())
    });
    (channel, rx)
}

async fn next_event(rx: &mut UnboundedReceiver<SocketEvent>) -> SocketEvent {
    tokio::time::timeout(Duration::from_secs(3), rx.recv())
        .await
        .expect("socket event timed out")
        .expect("socket event channel closed")
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn opens_with_session_and_roundtrips_text() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);
    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();

    let (events, mut rx) = event_channel();
    connection.open_socket("s1".to_owned(), events).unwrap();
    assert_eq!(next_event(&mut rx).await, SocketEvent::Open);
    connection
        .socket_send("s1", "hello".to_owned())
        .await
        .unwrap();
    assert_eq!(
        next_event(&mut rx).await,
        SocketEvent::Text {
            text: "echo:hello".to_owned()
        }
    );
    let requests = server.requests();
    let ws_request = requests
        .iter()
        .find(|request| request.path == "/ws")
        .expect("websocket request");
    assert_eq!(ws_request.cookie.as_deref(), Some("session-a"));
    assert!(connection.socket_close("s1").is_ok());
    assert_eq!(
        next_event(&mut rx).await,
        SocketEvent::Close {
            reason: CloseReason::Invalidated
        }
    );
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn unsigned_open_never_dials() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);
    let (events, _rx) = event_channel();
    let error = connection.open_socket("s1".to_owned(), events).unwrap_err();
    assert_eq!(error.code, "not_authenticated");
    assert!(server.requests().is_empty());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn redirect_upgrade_never_reaches_other_server() {
    let server_a = TestServer::start("token-a", "session-a").await;
    let server_b = TestServer::start("token-b", "session-b").await;
    let (_dir, connection) = connection();
    select(&connection, &server_a.origin);
    connection.api_request(exchange("token-a")).await.unwrap();
    server_a.set_ws_redirect(&format!("{}/ws", server_b.origin));
    let (events, mut rx) = event_channel();
    connection.open_socket("s1".to_owned(), events).unwrap();
    assert_eq!(
        next_event(&mut rx).await,
        SocketEvent::Close {
            reason: CloseReason::Lost
        }
    );
    assert!(server_b.requests().is_empty());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn unauthorized_upgrade_invalidates_session() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);
    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    server.clear_sessions();
    let before = server.requests().len();
    let (events, mut rx) = event_channel();
    connection.open_socket("s1".to_owned(), events).unwrap();
    assert_eq!(
        next_event(&mut rx).await,
        SocketEvent::Close {
            reason: CloseReason::Unauthorized
        }
    );
    let after_ws = server.requests().len();
    assert_eq!(after_ws, before + 1);
    let probe = connection.api_request(get_me()).await.unwrap();
    assert_eq!(probe.status, 401);
    assert_eq!(server.requests().len(), after_ws);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn logout_closes_live_socket() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);
    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    let (events, mut rx) = event_channel();
    connection.open_socket("s1".to_owned(), events).unwrap();
    assert_eq!(next_event(&mut rx).await, SocketEvent::Open);
    let response = connection.api_request(logout()).await.unwrap();
    assert_eq!(response.status, 204);
    assert_eq!(
        next_event(&mut rx).await,
        SocketEvent::Close {
            reason: CloseReason::Invalidated
        }
    );
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn switch_closes_live_socket() {
    let server_a = TestServer::start("token-a", "session-a").await;
    let server_b = TestServer::start("token-b", "session-b").await;
    let (_dir, connection) = connection();
    select(&connection, &server_a.origin);
    connection.api_request(exchange("token-a")).await.unwrap();
    let (events, mut rx) = event_channel();
    connection.open_socket("s1".to_owned(), events).unwrap();
    assert_eq!(next_event(&mut rx).await, SocketEvent::Open);
    select(&connection, &server_b.origin);
    assert_eq!(
        next_event(&mut rx).await,
        SocketEvent::Close {
            reason: CloseReason::Invalidated
        }
    );
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn switch_closes_pending_socket() {
    let server_a = TestServer::start("token-a", "session-a").await;
    let server_b = TestServer::start("token-b", "session-b").await;
    let (_dir, connection) = connection();
    select(&connection, &server_a.origin);
    connection.api_request(exchange("token-a")).await.unwrap();
    server_a.set_hold("/ws");
    let (events, mut rx) = event_channel();
    connection
        .open_socket("pending".to_owned(), events)
        .unwrap();
    server_a.state.started.notified().await;
    select(&connection, &server_b.origin);
    assert_eq!(
        next_event(&mut rx).await,
        SocketEvent::Close {
            reason: CloseReason::Invalidated
        }
    );
    server_a.state.release.notify_one();
    assert!(server_b.requests().is_empty());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn page_reload_closes_sockets_but_keeps_session() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);
    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    let (events, mut rx) = event_channel();
    connection.open_socket("s1".to_owned(), events).unwrap();
    assert_eq!(next_event(&mut rx).await, SocketEvent::Open);

    connection.close_sockets();
    assert_eq!(
        next_event(&mut rx).await,
        SocketEvent::Close {
            reason: CloseReason::Invalidated
        }
    );
    let probe = connection.api_request(get_me()).await.unwrap();
    assert_eq!(probe.status, 200);

    let (second_events, mut second_rx) = event_channel();
    connection
        .open_socket("s2".to_owned(), second_events)
        .unwrap();
    assert_eq!(next_event(&mut second_rx).await, SocketEvent::Open);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn dial_moves_past_an_address_that_does_not_answer() {
    // A listener whose accept queue is full drops new connections: a
    // stand-in for a black-holed route.
    let stalled = Socket::new(Domain::IPV4, Type::STREAM, Some(Protocol::TCP)).unwrap();
    stalled
        .bind(&"127.0.0.1:0".parse::<SocketAddr>().unwrap().into())
        .unwrap();
    stalled.listen(1).unwrap();
    stalled.set_nonblocking(true).unwrap();
    let stalled_addr = stalled.local_addr().unwrap().as_socket().unwrap();
    let mut fillers = Vec::new();
    for _ in 0..3 {
        if let Ok(Ok(stream)) =
            tokio::time::timeout(Duration::from_millis(500), TcpStream::connect(stalled_addr)).await
        {
            fillers.push(stream);
        }
    }
    let server = TestServer::start("good-token", "session-a").await;
    let server_addr: SocketAddr = server.origin.trim_start_matches("http://").parse().unwrap();
    let stream = tokio::time::timeout(
        Duration::from_secs(10),
        connect_first(vec![stalled_addr, server_addr]),
    )
    .await
    .expect("dial did not move past the stalled address")
    .unwrap();
    assert_eq!(stream.peer_addr().unwrap(), server_addr);
    drop(fillers);
}
