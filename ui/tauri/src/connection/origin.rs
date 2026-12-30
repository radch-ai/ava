use super::ConnectionError;
use serde::Serialize;
use url::{Host, Url};

/// A validated origin for one Ava Server.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ServerOrigin {
    url: Url,
    text: String,
}

impl ServerOrigin {
    pub fn parse(raw: &str) -> Result<Self, ConnectionError> {
        let trimmed = raw.trim();
        // More slashes than the `://` separator mean the user typed a path,
        // including one that normalizes away (`/x/..`).
        if trimmed.trim_end_matches('/').matches('/').count() > 2 {
            return Err(ConnectionError::new(
                "invalid_origin",
                "Enter only the server address, without a path.",
            ));
        }
        let url = Url::parse(trimmed).map_err(|_| {
            ConnectionError::new(
                "invalid_origin",
                "Enter a valid server address like https://ava.example.com.",
            )
        })?;
        if !matches!(url.scheme(), "http" | "https") {
            return Err(ConnectionError::new(
                "invalid_origin",
                "Enter a server address with https:// or http://.",
            ));
        }
        if !url.username().is_empty() || url.password().is_some() {
            return Err(ConnectionError::new(
                "invalid_origin",
                "Enter a server address without credentials.",
            ));
        }
        if url.query().is_some() || url.fragment().is_some() {
            return Err(ConnectionError::new(
                "invalid_origin",
                "Enter a server address without a query or fragment.",
            ));
        }
        if url.path() != "/" {
            return Err(ConnectionError::new(
                "invalid_origin",
                "Enter only the server address, without a path.",
            ));
        }
        if url.port() == Some(0) {
            return Err(ConnectionError::new(
                "invalid_origin",
                "Enter a valid server port.",
            ));
        }
        let host = url.host().ok_or_else(|| {
            ConnectionError::new("invalid_origin", "Enter a server address with a host.")
        })?;
        if url.scheme() == "http" && !is_loopback_host(&host) {
            return Err(ConnectionError::new(
                "invalid_origin",
                "Use HTTPS for servers outside this computer.",
            ));
        }
        let text = url.origin().ascii_serialization();
        Ok(Self { url, text })
    }

    pub fn as_str(&self) -> &str {
        &self.text
    }

    pub fn ws_url(&self) -> Url {
        let mut url = self.url.clone();
        url.set_scheme(if self.url.scheme() == "https" {
            "wss"
        } else {
            "ws"
        })
        .expect("http/https origin maps to ws/wss");
        url.set_path("/ws");
        url
    }

    pub fn api_url(&self, target: &str) -> Result<Url, ConnectionError> {
        if !target.starts_with("/api/") {
            return Err(invalid_request_error());
        }
        let url = self.url.join(target).map_err(|_| invalid_request_error())?;
        if url.origin() != self.url.origin()
            || !url.path().starts_with("/api/")
            || url.fragment().is_some()
        {
            return Err(invalid_request_error());
        }
        Ok(url)
    }
}

fn invalid_request_error() -> ConnectionError {
    ConnectionError::new("invalid_request", "Invalid API request.")
}

fn is_loopback_host(host: &Host<&str>) -> bool {
    match host {
        Host::Domain(domain) => domain.eq_ignore_ascii_case("localhost"),
        Host::Ipv4(ip) => ip.is_loopback(),
        Host::Ipv6(ip) => ip.is_loopback(),
    }
}

#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct Selection {
    pub origin: String,
    pub changed: bool,
}

#[cfg(test)]
mod tests {
    use super::ServerOrigin;
    use crate::connection::Connection;
    use std::fs;
    use tempfile::tempdir;

    #[test]
    fn parses_canonical_origin_and_derives_transport_urls() {
        let origin = ServerOrigin::parse(" https://ava.example.com:8443/ ").unwrap();
        assert_eq!(origin.ws_url().as_str(), "wss://ava.example.com:8443/ws");
        assert_eq!(
            origin.api_url("/api/auth/me").unwrap().as_str(),
            "https://ava.example.com:8443/api/auth/me"
        );
        assert_eq!(origin.as_str(), "https://ava.example.com:8443");
    }

    #[test]
    fn accepts_cleartext_only_on_loopback_hosts() {
        for (raw, http, ws) in [
            (
                "http://localhost:8080",
                "http://localhost:8080/api/agent/a?x=1",
                "ws://localhost:8080/ws",
            ),
            (
                "http://127.0.0.1:8080",
                "http://127.0.0.1:8080/api/agent/a?x=1",
                "ws://127.0.0.1:8080/ws",
            ),
            (
                "http://[::1]:8080",
                "http://[::1]:8080/api/agent/a?x=1",
                "ws://[::1]:8080/ws",
            ),
        ] {
            let origin = ServerOrigin::parse(raw).unwrap();
            assert_eq!(origin.as_str(), raw);
            assert_eq!(origin.api_url("/api/agent/a?x=1").unwrap().as_str(), http);
            assert_eq!(origin.ws_url().as_str(), ws);
        }
    }

    #[test]
    fn rejects_non_origins_and_cleartext_non_loopback() {
        for raw in [
            "http://192.168.1.8:8080",
            "http://100.64.0.1",
            "http://localhost.example.com",
            "ftp://localhost",
            "ava.example.com",
            "https://user@ava.example.com",
            "https://ava.example.com/path",
            "https://ava.example.com/x/..",
            "https://ava.example.com\\path",
            "https://ava.example.com?",
            "https://ava.example.com#",
            "https://ava.example.com:0",
            "",
        ] {
            assert!(
                ServerOrigin::parse(raw).is_err(),
                "expected rejection for {raw:?}"
            );
        }
    }

    #[test]
    fn validates_api_targets_stay_on_origin_and_under_api() {
        let origin = ServerOrigin::parse("https://ava.example.com:8443").unwrap();
        for target in [
            "/api/../other",
            "/api/%2e%2e/other",
            "//other/api/x",
            "https://other.example/api/x",
            "/not-api",
            "/api/agent#frag",
        ] {
            assert!(
                origin.api_url(target).is_err(),
                "expected rejection for {target:?}"
            );
        }
        assert_eq!(
            origin
                .api_url("/api/agent/a%2Fb?cursor=one%20two")
                .unwrap()
                .as_str(),
            "https://ava.example.com:8443/api/agent/a%2Fb?cursor=one%20two"
        );
    }

    #[test]
    fn persists_only_the_selected_origin_and_ignores_invalid_edits() {
        let dir = tempdir().unwrap();
        let path = dir.path().join("server-origin");
        let connection = Connection::open(path.clone(), crate::connection::tests::http_client());
        assert_eq!(connection.server_origin().unwrap(), None);
        let selected = connection
            .set_server_origin("https://ava.example.com:8443/")
            .unwrap();
        assert_eq!(selected.origin, "https://ava.example.com:8443");
        assert!(selected.changed);
        assert!(
            connection
                .set_server_origin("http://192.168.1.8:8080")
                .is_err()
        );
        assert_eq!(
            connection.server_origin().unwrap().as_deref(),
            Some("https://ava.example.com:8443")
        );
        let reopened = Connection::open(path.clone(), crate::connection::tests::http_client());
        assert_eq!(
            reopened.server_origin().unwrap().as_deref(),
            Some("https://ava.example.com:8443")
        );
        assert_eq!(
            fs::read_to_string(&path).unwrap(),
            "https://ava.example.com:8443"
        );
        fs::remove_file(&path).unwrap();
        let cleared = Connection::open(path, crate::connection::tests::http_client());
        assert_eq!(cleared.server_origin().unwrap(), None);
        let nested = dir.path().join("nested/server-origin");
        Connection::open(nested.clone(), crate::connection::tests::http_client())
            .set_server_origin("http://127.0.0.1:8080")
            .unwrap();
        assert_eq!(
            fs::read_to_string(&nested).unwrap(),
            "http://127.0.0.1:8080"
        );
    }

    #[test]
    fn reports_an_invalid_stored_origin_and_allows_replacement() {
        let dir = tempdir().unwrap();
        let path = dir.path().join("server-origin");
        fs::write(&path, "not a server URL").unwrap();
        let connection = Connection::open(path.clone(), crate::connection::tests::http_client());
        assert!(connection.server_origin().is_err());
        assert_eq!(
            connection.server_origin().unwrap_err().code,
            "invalid_origin"
        );
        let selected = connection
            .set_server_origin("http://127.0.0.1:8080")
            .unwrap();
        assert_eq!(selected.origin, "http://127.0.0.1:8080");
        assert!(selected.changed);
        assert_eq!(
            connection.server_origin().unwrap().as_deref(),
            Some("http://127.0.0.1:8080")
        );
        assert_eq!(
            Connection::open(path, crate::connection::tests::http_client())
                .server_origin()
                .unwrap()
                .as_deref(),
            Some("http://127.0.0.1:8080")
        );
    }
}
