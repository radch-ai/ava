use super::{ExchangeMode, MemoryCredentials, ProbeMode, TestServer, http_client};
use crate::connection::http::ApiRequest;
use crate::connection::{Connection, ConnectionError};
use serde_json::json;
use std::fs;
use std::sync::Arc;
use tempfile::tempdir;

fn connection_with(credentials: &Arc<MemoryCredentials>) -> (tempfile::TempDir, Arc<Connection>) {
    let dir = tempdir().unwrap();
    let path = dir.path().join("server-origin");
    let connection = Arc::new(Connection::open(path, http_client(), credentials.clone()));
    (dir, connection)
}

fn connection() -> (tempfile::TempDir, Arc<Connection>) {
    connection_with(&Arc::new(MemoryCredentials::default()))
}

fn select(connection: &Connection, origin: &str) {
    connection.set_server_origin(origin).unwrap();
}

fn get(target: &str) -> ApiRequest {
    ApiRequest {
        method: "GET".to_owned(),
        target: target.to_owned(),
        content_type: None,
        accept: Some("application/json".to_owned()),
        body: None,
    }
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

fn patch_agent(name: &str) -> ApiRequest {
    ApiRequest {
        method: "PATCH".to_owned(),
        target: "/api/agent/a".to_owned(),
        content_type: Some("application/json".to_owned()),
        accept: Some("application/json".to_owned()),
        body: Some(json!({ "name": name }).to_string()),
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

fn code(result: Result<impl Sized, ConnectionError>) -> String {
    result.err().expect("expected an error").code
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn exchanges_token_and_authenticates_api_requests() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);

    let exchange_response = connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    assert_eq!(exchange_response.status, 200);
    assert_eq!(exchange_response.body.as_deref(), Some(""));

    let probe = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(probe.status, 200);
    assert_eq!(probe.body.as_deref(), Some(""));

    let patched = connection.api_request(patch_agent("One")).await.unwrap();
    assert_eq!(patched.status, 200);
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(patched.body.as_deref().unwrap()).unwrap(),
        json!({ "name": "One" })
    );

    let requests = server.requests();
    assert_eq!(requests.len(), 3);
    assert_eq!(requests[0].method, "POST");
    assert_eq!(requests[0].path, "/api/auth/exchange");
    assert_eq!(requests[0].cookie, None);
    assert_eq!(
        requests[0].content_type.as_deref(),
        Some("application/json")
    );
    assert_eq!(requests[1].path, "/api/auth/me");
    assert_eq!(requests[1].cookie.as_deref(), Some("session-a"));
    assert_eq!(requests[2].method, "PATCH");
    assert_eq!(requests[2].path, "/api/agent/a");
    assert_eq!(requests[2].cookie.as_deref(), Some("session-a"));
    assert_eq!(requests[2].body, json!({ "name": "One" }).to_string());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn rejects_html_exchange_and_missing_session_cookie() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);

    server.set_exchange_mode(ExchangeMode::Html);
    assert_eq!(
        code(connection.api_request(exchange("good-token")).await),
        "unexpected_response"
    );
    let blocked = connection.api_request(patch_agent("One")).await.unwrap();
    assert_eq!(blocked.status, 401);
    assert_eq!(server.requests().len(), 1);

    server.set_exchange_mode(ExchangeMode::MissingCookie);
    assert_eq!(
        code(connection.api_request(exchange("good-token")).await),
        "unexpected_response"
    );
    let still_blocked = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(still_blocked.status, 401);
    assert_eq!(server.requests().len(), 2);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn rejects_invalid_token_without_installing_a_session() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);

    let response = connection
        .api_request(exchange("wrong-token"))
        .await
        .unwrap();
    assert_eq!(response.status, 401);
    assert!(response.body.as_deref().unwrap().contains("Invalid token"));
    let blocked = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(blocked.status, 401);
    assert_eq!(server.requests().len(), 1);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn rejects_malformed_probe_and_clears_session() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);

    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    server.set_probe_mode(ProbeMode::Html);
    let html = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(html.status, 200);
    assert!(html.body.as_deref().unwrap().contains("<html>"));
    let after_html = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(after_html.status, 401);
    assert_eq!(server.requests().len(), 2);

    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    server.set_probe_mode(ProbeMode::Empty204);
    let empty = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(empty.status, 204);
    let after_empty = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(after_empty.status, 401);
    assert_eq!(server.requests().len(), 4);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn probe_without_session_returns_401_without_io() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);

    let probe = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(probe.status, 401);
    let protected = connection.api_request(patch_agent("One")).await.unwrap();
    assert_eq!(protected.status, 401);
    assert!(server.requests().is_empty());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn logout_revokes_session_and_clears_local_state_even_offline() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);
    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    assert!(server.has_session());

    let response = connection.api_request(logout()).await.unwrap();
    assert_eq!(response.status, 204);
    assert!(!server.has_session());
    let requests = server.requests();
    assert_eq!(
        requests.last().unwrap().cookie.as_deref(),
        Some("session-a")
    );
    let before = requests.len();
    let after = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(after.status, 401);
    assert_eq!(server.requests().len(), before);

    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    server.abort();
    let offline = connection.api_request(logout()).await;
    assert_eq!(code(offline), "network_error");
    let cleared = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(cleared.status, 401);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn logout_server_failure_still_clears_local_state() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);
    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    server.mark_logout_error();
    let response = connection.api_request(logout()).await.unwrap();
    assert_eq!(response.status, 500);
    let after = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(after.status, 401);
    assert_eq!(server.requests().len(), 2);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn switch_invalidates_inflight_get_and_does_not_reuse_old_cookie() {
    let server_a = TestServer::start("token-a", "session-a").await;
    let server_b = TestServer::start("token-b", "session-b").await;
    let (_dir, connection) = connection();
    select(&connection, &server_a.origin);
    connection.api_request(exchange("token-a")).await.unwrap();

    server_a.set_hold("/api/agent/hold");
    let in_flight = {
        let connection = connection.clone();
        tokio::spawn(async move { connection.api_request(get("/api/agent/hold")).await })
    };
    server_a.state.started.notified().await;
    select(&connection, &server_b.origin);
    server_a.state.release.notify_one();
    let result = in_flight.await.unwrap();
    assert_eq!(code(result), "session_changed");

    connection.api_request(exchange("token-b")).await.unwrap();
    let probe = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(probe.status, 200);
    let requests_b = server_b.requests();
    assert_eq!(requests_b.len(), 2);
    assert_eq!(requests_b[0].cookie, None);
    assert_eq!(requests_b[1].cookie.as_deref(), Some("session-b"));
    assert!(
        !requests_b
            .iter()
            .any(|request| request.cookie.as_deref() == Some("session-a"))
    );
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn switch_during_exchange_rejects_late_cookie() {
    let server_a = TestServer::start("token-a", "session-a").await;
    let server_b = TestServer::start("token-b", "session-b").await;
    let credentials = Arc::new(MemoryCredentials::default());
    let (_dir, connection) = connection_with(&credentials);
    select(&connection, &server_a.origin);
    server_a.set_hold("/api/auth/exchange");

    let in_flight = {
        let connection = connection.clone();
        tokio::spawn(async move { connection.api_request(exchange("token-a")).await })
    };
    server_a.state.started.notified().await;
    select(&connection, &server_b.origin);
    server_a.state.release.notify_one();
    let result = in_flight.await.unwrap();
    assert_eq!(code(result), "session_changed");
    assert!(server_b.requests().is_empty());
    assert!(credentials.entries().is_empty());

    connection.api_request(exchange("token-b")).await.unwrap();
    let probe = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(probe.status, 200);
    let requests_b = server_b.requests();
    assert_eq!(requests_b.len(), 2);
    assert_eq!(requests_b[1].cookie.as_deref(), Some("session-b"));
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn redirect_and_invalid_targets_never_reach_other_server() {
    let server_a = TestServer::start("token-a", "session-a").await;
    let server_b = TestServer::start("token-b", "session-b").await;
    let (_dir, connection) = connection();
    select(&connection, &server_a.origin);
    connection.api_request(exchange("token-a")).await.unwrap();
    server_a.set_redirect_target(&format!("{}/api/agent/landed", server_b.origin));
    let redirected = connection.api_request(get("/api/redirect")).await.unwrap();
    assert_eq!(redirected.status, 307);
    assert!(server_b.requests().is_empty());

    let before = server_a.requests().len();
    for target in [
        "/api/../other",
        "/api/%2e%2e/other",
        "//other/api/x",
        "https://other.example/api/x",
        "/not-api",
    ] {
        assert_eq!(
            code(connection.api_request(get(target)).await),
            "invalid_request"
        );
    }
    assert_eq!(server_a.requests().len(), before);
    assert!(server_b.requests().is_empty());

    let probe = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(probe.status, 200);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn exchange_unreachable_leaves_client_signed_out() {
    let server = TestServer::start("good-token", "session-a").await;
    let (_dir, connection) = connection();
    select(&connection, &server.origin);
    server.abort();
    assert_eq!(
        code(connection.api_request(exchange("good-token")).await),
        "network_error"
    );
    let probe = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(probe.status, 401);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn relaunch_resumes_the_stored_session() {
    let server = TestServer::start("good-token", "session-a").await;
    let credentials = Arc::new(MemoryCredentials::default());
    let dir = tempdir().unwrap();
    let path = dir.path().join("server-origin");
    {
        let connection = Arc::new(Connection::open(
            path.clone(),
            http_client(),
            credentials.clone(),
        ));
        select(&connection, &server.origin);
        connection
            .api_request(exchange("good-token"))
            .await
            .unwrap();
    }
    assert_eq!(
        credentials
            .entries()
            .get(&server.origin)
            .map(String::as_str),
        Some("session-a")
    );

    let relaunched = Arc::new(Connection::open(path, http_client(), credentials));
    let response = relaunched.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(response.status, 200);
    assert_eq!(
        server.requests().last().unwrap().cookie.as_deref(),
        Some("session-a")
    );
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn rejected_session_deletes_the_stored_credential() {
    let server = TestServer::start("good-token", "session-a").await;
    let credentials = Arc::new(MemoryCredentials::default());
    let dir = tempdir().unwrap();
    let path = dir.path().join("server-origin");
    let connection = Arc::new(Connection::open(
        path.clone(),
        http_client(),
        credentials.clone(),
    ));
    select(&connection, &server.origin);
    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    server.clear_sessions();

    let relaunched = Arc::new(Connection::open(
        path.clone(),
        http_client(),
        credentials.clone(),
    ));
    let response = relaunched.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(response.status, 401);
    assert!(credentials.entries().is_empty());

    let recorded = server.requests().len();
    let again = Arc::new(Connection::open(path, http_client(), credentials));
    let response = again.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(response.status, 401);
    assert_eq!(server.requests().len(), recorded);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn logout_and_server_switch_delete_the_stored_credential() {
    let server = TestServer::start("good-token", "session-a").await;
    let credentials = Arc::new(MemoryCredentials::default());
    let (_dir, connection) = connection_with(&credentials);
    select(&connection, &server.origin);
    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    connection.api_request(logout()).await.unwrap();
    assert!(credentials.entries().is_empty());

    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    select(&connection, "https://other.example");
    assert!(credentials.entries().is_empty());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn failed_credential_save_keeps_the_session_for_this_launch() {
    let server = TestServer::start("good-token", "session-a").await;
    let credentials = Arc::new(MemoryCredentials::default());
    credentials.fail_saves();
    let dir = tempdir().unwrap();
    let path = dir.path().join("server-origin");
    let connection = Arc::new(Connection::open(
        path.clone(),
        http_client(),
        credentials.clone(),
    ));
    select(&connection, &server.origin);
    connection
        .api_request(exchange("good-token"))
        .await
        .unwrap();
    let response = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(response.status, 200);
    assert!(credentials.entries().is_empty());

    let relaunched = Arc::new(Connection::open(path, http_client(), credentials));
    let response = relaunched.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(response.status, 401);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn credential_stored_for_another_origin_is_not_loaded() {
    let server = TestServer::start("good-token", "session-a").await;
    let credentials = Arc::new(MemoryCredentials::default());
    credentials.insert("https://other.example", "session-b");
    let dir = tempdir().unwrap();
    let path = dir.path().join("server-origin");
    fs::write(&path, &server.origin).unwrap();
    let connection = Arc::new(Connection::open(path, http_client(), credentials.clone()));

    let response = connection.api_request(get("/api/auth/me")).await.unwrap();
    assert_eq!(response.status, 401);
    assert!(server.requests().is_empty());
    assert_eq!(credentials.entries().len(), 1);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn invalid_saved_address_counts_as_no_selection() {
    let dir = tempdir().unwrap();
    let path = dir.path().join("server-origin");
    fs::write(&path, "not a url").unwrap();
    let connection = Arc::new(Connection::open(
        path,
        http_client(),
        Arc::new(MemoryCredentials::default()),
    ));

    assert_eq!(connection.server_origin(), None);
    assert_eq!(
        code(connection.api_request(get("/api/auth/me")).await),
        "origin_not_selected"
    );
}
