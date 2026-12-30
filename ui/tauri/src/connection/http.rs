use super::{Connection, ConnectionError, ServerOrigin};
use cookie::Cookie;
use reqwest::header::{self, HeaderValue};
use reqwest::{Client, Method, StatusCode};
use serde::{Deserialize, Serialize};
use std::time::Duration;

const REQUEST_TIMEOUT: Duration = Duration::from_secs(30);
const NO_SESSION_BODY: &str = r#"{"message":"No session"}"#;

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ApiRequest {
    pub method: String,
    pub target: String,
    pub content_type: Option<String>,
    pub accept: Option<String>,
    pub body: Option<String>,
}

#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct ApiResponse {
    pub status: u16,
    pub content_type: Option<String>,
    pub body: Option<String>,
}

pub(crate) fn build_client() -> Result<Client, ConnectionError> {
    Client::builder()
        .redirect(reqwest::redirect::Policy::none())
        .no_proxy()
        .timeout(REQUEST_TIMEOUT)
        .tcp_nodelay(true)
        .build()
        .map_err(|_| {
            ConnectionError::new("internal_error", "Could not prepare the server connection.")
        })
}

#[derive(Clone)]
struct Snapshot {
    origin: ServerOrigin,
    http: Client,
    generation: u64,
    cookie: Option<String>,
}

struct BuiltRequest<'a> {
    method: Method,
    target: &'a str,
    content_type: Option<&'a str>,
    accept: Option<&'a str>,
    body: Option<&'a str>,
}

fn parse_method(raw: &str) -> Result<Method, ConnectionError> {
    match raw.to_ascii_uppercase().as_str() {
        "GET" => Ok(Method::GET),
        "POST" => Ok(Method::POST),
        "PUT" => Ok(Method::PUT),
        "PATCH" => Ok(Method::PATCH),
        "DELETE" => Ok(Method::DELETE),
        "HEAD" => Ok(Method::HEAD),
        _ => Err(invalid_request()),
    }
}

fn is_exchange(method: &Method, target: &str) -> bool {
    *method == Method::POST && target == "/api/auth/exchange"
}

fn is_logout(method: &Method, target: &str) -> bool {
    *method == Method::POST && target == "/api/auth/logout"
}

fn is_probe(method: &Method, target: &str) -> bool {
    *method == Method::GET && target == "/api/auth/me"
}

fn session_changed() -> ConnectionError {
    ConnectionError::new(
        "session_changed",
        "The server connection changed. Try again.",
    )
}

fn invalid_request() -> ConnectionError {
    ConnectionError::new("invalid_request", "Invalid API request.")
}

fn request_error(error: reqwest::Error) -> ConnectionError {
    if error.is_timeout() {
        ConnectionError::new("timeout", "The server timed out.")
    } else {
        ConnectionError::new("network_error", "Server is unreachable.")
    }
}

fn bodyless_status(status: StatusCode, is_head: bool) -> bool {
    status == StatusCode::NO_CONTENT
        || status == StatusCode::NOT_MODIFIED
        || is_head
        || (status.as_u16() >= 100 && status.as_u16() < 200)
}

fn no_session_response() -> ApiResponse {
    ApiResponse {
        status: 401,
        content_type: Some("application/json".to_owned()),
        body: Some(NO_SESSION_BODY.to_owned()),
    }
}

fn response_from_parts(
    status: StatusCode,
    content_type: Option<String>,
    body: String,
    is_head: bool,
) -> ApiResponse {
    ApiResponse {
        status: status.as_u16(),
        content_type,
        body: if bodyless_status(status, is_head) {
            None
        } else {
            Some(body)
        },
    }
}

fn header_text(value: &HeaderValue) -> Option<String> {
    value.to_str().ok().map(str::to_owned)
}

fn valid_cookie_value(value: &str) -> bool {
    !value.is_empty()
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.'))
}

fn session_cookie(headers: &reqwest::header::HeaderMap) -> Option<String> {
    for value in headers.get_all(header::SET_COOKIE) {
        let Ok(text) = value.to_str() else {
            continue;
        };
        let Ok(cookie) = Cookie::parse(text) else {
            continue;
        };
        if cookie.name() == "ava_session" && valid_cookie_value(cookie.value()) {
            return Some(cookie.value().to_owned());
        }
    }
    None
}

fn header_value(value: Option<&str>) -> Result<Option<HeaderValue>, ConnectionError> {
    match value {
        Some(text) => HeaderValue::from_str(text)
            .map(Some)
            .map_err(|_| invalid_request()),
        None => Ok(None),
    }
}

fn build_http_request(
    http: &Client,
    origin: &ServerOrigin,
    request: BuiltRequest<'_>,
    cookie: Option<&str>,
) -> Result<reqwest::RequestBuilder, ConnectionError> {
    let url = origin.api_url(request.target)?;
    let mut builder = http.request(request.method, url);
    if let Some(cookie) = cookie {
        let header_value = HeaderValue::from_str(&format!("ava_session={cookie}"))
            .map_err(|_| invalid_request())?;
        builder = builder.header(header::COOKIE, header_value);
    }
    if let Some(content_type) = header_value(request.content_type)? {
        builder = builder.header(header::CONTENT_TYPE, content_type);
    }
    if let Some(accept) = header_value(request.accept)? {
        builder = builder.header(header::ACCEPT, accept);
    }
    if let Some(body) = request.body {
        builder = builder.body(body.to_owned());
    }
    Ok(builder)
}

struct RawResponse {
    status: StatusCode,
    headers: reqwest::header::HeaderMap,
    text: String,
}

async fn send(builder: reqwest::RequestBuilder) -> Result<RawResponse, ConnectionError> {
    let response = builder.send().await.map_err(request_error)?;
    let status = response.status();
    let headers = response.headers().clone();
    let text = response.text().await.map_err(request_error)?;
    Ok(RawResponse {
        status,
        headers,
        text,
    })
}

impl Connection {
    fn snapshot(&self) -> Result<Snapshot, ConnectionError> {
        let state = self.state.lock().expect("connection state lock");
        if let Some(error) = &state.load_error {
            return Err(error.clone());
        }
        let origin = state.origin.clone().ok_or_else(|| {
            ConnectionError::new("origin_not_selected", "Select an Ava Server first.")
        })?;
        Ok(Snapshot {
            origin,
            http: state.http.clone(),
            generation: state.generation,
            cookie: state.session.clone(),
        })
    }

    pub(crate) fn invalidate_if_current(&self, generation: u64) -> bool {
        let mut state = self.state.lock().expect("connection state lock");
        if state.generation == generation {
            state.rotate();
            true
        } else {
            false
        }
    }

    pub async fn api_request(&self, request: ApiRequest) -> Result<ApiResponse, ConnectionError> {
        let method = parse_method(&request.method)?;
        if is_logout(&method, &request.target) {
            return self.logout().await;
        }
        let is_head = method == Method::HEAD;
        let is_exchange = is_exchange(&method, &request.target);
        let is_probe = is_probe(&method, &request.target);
        let build = BuiltRequest {
            method,
            target: &request.target,
            content_type: request.content_type.as_deref(),
            accept: request.accept.as_deref(),
            body: request.body.as_deref(),
        };

        if is_exchange {
            return self.exchange(build).await;
        }

        let snapshot = self.snapshot()?;
        let Some(cookie) = snapshot.cookie else {
            return Ok(no_session_response());
        };

        let builder = build_http_request(&snapshot.http, &snapshot.origin, build, Some(&cookie))?;
        let response = send(builder).await?;
        let status = response.status;
        let content_type = response
            .headers
            .get(header::CONTENT_TYPE)
            .and_then(header_text);
        let api_response = response_from_parts(status, content_type, response.text, is_head);

        let malformed_probe =
            is_probe && !(status == StatusCode::OK && api_response.body.as_deref() == Some(""));
        let mut state = self.state.lock().expect("connection state lock");
        if state.generation != snapshot.generation {
            return Err(session_changed());
        }
        if status == StatusCode::UNAUTHORIZED || malformed_probe {
            state.rotate();
        }
        drop(state);
        Ok(api_response)
    }

    async fn exchange(&self, build: BuiltRequest<'_>) -> Result<ApiResponse, ConnectionError> {
        let (origin, http, generation) = {
            let mut state = self.state.lock().expect("connection state lock");
            if let Some(error) = &state.load_error {
                return Err(error.clone());
            }
            let origin = state.origin.clone().ok_or_else(|| {
                ConnectionError::new("origin_not_selected", "Select an Ava Server first.")
            })?;
            let http = state.http.clone();
            state.rotate();
            let generation = state.generation;
            (origin, http, generation)
        };
        let builder = build_http_request(&http, &origin, build, None)?;
        let response = send(builder).await?;
        let status = response.status;
        let content_type = response
            .headers
            .get(header::CONTENT_TYPE)
            .and_then(header_text);
        if status != StatusCode::OK {
            let state = self.state.lock().expect("connection state lock");
            if state.generation != generation {
                return Err(session_changed());
            }
            drop(state);
            return Ok(response_from_parts(
                status,
                content_type,
                response.text,
                false,
            ));
        }
        let cookie = session_cookie(&response.headers);
        let malformed = !response.text.is_empty() || cookie.is_none();
        let mut state = self.state.lock().expect("connection state lock");
        if state.generation != generation {
            return Err(session_changed());
        }
        if malformed {
            return Err(ConnectionError::new(
                "unexpected_response",
                "Unexpected response from the server",
            ));
        }
        state.session = Some(cookie.expect("checked above"));
        drop(state);
        Ok(response_from_parts(
            status,
            content_type,
            response.text,
            false,
        ))
    }

    async fn logout(&self) -> Result<ApiResponse, ConnectionError> {
        let detached = {
            let mut state = self.state.lock().expect("connection state lock");
            if let Some(error) = &state.load_error {
                return Err(error.clone());
            }
            let Some(origin) = state.origin.clone() else {
                return Err(ConnectionError::new(
                    "origin_not_selected",
                    "Select an Ava Server first.",
                ));
            };
            let http = state.http.clone();
            let Some(cookie) = state.session.take() else {
                state.rotate();
                return Ok(ApiResponse {
                    status: 204,
                    content_type: None,
                    body: None,
                });
            };
            state.rotate();
            (origin, http, cookie)
        };
        let (origin, http, cookie) = detached;
        let builder = build_http_request(
            &http,
            &origin,
            BuiltRequest {
                method: Method::POST,
                target: "/api/auth/logout",
                content_type: None,
                accept: Some("application/json"),
                body: None,
            },
            Some(&cookie),
        )?;
        let response = send(builder).await?;
        let content_type = response
            .headers
            .get(header::CONTENT_TYPE)
            .and_then(header_text);
        Ok(response_from_parts(
            response.status,
            content_type,
            response.text,
            false,
        ))
    }
}

#[tauri::command]
pub async fn api_request(
    connection: tauri::State<'_, std::sync::Arc<Connection>>,
    request: ApiRequest,
) -> Result<ApiResponse, ConnectionError> {
    connection.api_request(request).await
}
