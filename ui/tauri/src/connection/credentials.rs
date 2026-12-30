use super::ConnectionError;
use keyring_core::{CredentialStore, Entry};
use std::sync::Arc;

/// Stores the `ava_session` value for one server origin.
pub(crate) trait Credentials: Send + Sync {
    fn load(&self, origin: &str) -> Option<String>;
    fn save(&self, origin: &str, session: &str) -> Result<(), ConnectionError>;
    fn delete(&self, origin: &str);
}

const SERVICE: &str = "ai.radch.ava";

pub(crate) struct StoreCredentials {
    store: Arc<CredentialStore>,
}

impl StoreCredentials {
    pub(crate) fn new(store: Arc<CredentialStore>) -> Self {
        Self { store }
    }
}

impl Credentials for StoreCredentials {
    fn load(&self, origin: &str) -> Option<String> {
        Entry::new_in_store(&self.store, SERVICE, origin)
            .ok()?
            .get_password()
            .ok()
    }

    fn save(&self, origin: &str, session: &str) -> Result<(), ConnectionError> {
        Entry::new_in_store(&self.store, SERVICE, origin)
            .and_then(|entry| entry.set_password(session))
            .map_err(|_| ConnectionError::new("storage_error", "Could not save the session."))
    }

    fn delete(&self, origin: &str) {
        if let Ok(entry) = Entry::new_in_store(&self.store, SERVICE, origin) {
            let _ = entry.delete_credential();
        }
    }
}

pub(crate) struct UnavailableCredentials;

impl Credentials for UnavailableCredentials {
    fn load(&self, _origin: &str) -> Option<String> {
        None
    }

    fn save(&self, _origin: &str, _session: &str) -> Result<(), ConnectionError> {
        Err(ConnectionError::new(
            "storage_error",
            "Could not save the session.",
        ))
    }

    fn delete(&self, _origin: &str) {}
}

fn store() -> Option<Arc<CredentialStore>> {
    #[cfg(target_os = "macos")]
    {
        let store: Arc<CredentialStore> =
            apple_native_keyring_store::keychain::Store::new().ok()?;
        Some(store)
    }
    #[cfg(not(target_os = "macos"))]
    {
        None
    }
}

pub(crate) fn platform() -> Arc<dyn Credentials> {
    match store() {
        Some(store) => Arc::new(StoreCredentials::new(store)),
        None => Arc::new(UnavailableCredentials),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use keyring_core::{Entry, Error, mock};

    fn mock_store() -> Arc<keyring_core::CredentialStore> {
        mock::Store::new().unwrap()
    }

    #[test]
    fn store_credentials_round_trip_and_delete() {
        let credentials = StoreCredentials::new(mock_store());
        assert_eq!(credentials.load("https://a.example"), None);
        credentials.save("https://a.example", "session-a").unwrap();
        assert_eq!(
            credentials.load("https://a.example").as_deref(),
            Some("session-a")
        );
        credentials.save("https://a.example", "session-b").unwrap();
        assert_eq!(
            credentials.load("https://a.example").as_deref(),
            Some("session-b")
        );
        credentials.delete("https://a.example");
        assert_eq!(credentials.load("https://a.example"), None);
        credentials.delete("https://missing.example");
    }

    #[test]
    fn store_credentials_isolates_origins() {
        let credentials = StoreCredentials::new(mock_store());
        credentials.save("https://a.example", "session-a").unwrap();
        assert_eq!(credentials.load("https://b.example"), None);
    }

    #[test]
    fn store_credentials_maps_save_failure_to_storage_error() {
        let store = mock_store();
        let credentials = StoreCredentials::new(store.clone());
        let entry = Entry::new_in_store(&store, SERVICE, "https://a.example").unwrap();
        entry
            .as_any()
            .downcast_ref::<mock::Cred>()
            .unwrap()
            .set_error(Error::Invalid(
                "mock".to_string(),
                "write denied".to_string(),
            ));
        let error = credentials
            .save("https://a.example", "session-a")
            .unwrap_err();
        assert_eq!(error.code, "storage_error");
        assert_eq!(error.message, "Could not save the session.");
        credentials.save("https://a.example", "session-a").unwrap();
        assert_eq!(
            credentials.load("https://a.example").as_deref(),
            Some("session-a")
        );
    }

    #[test]
    fn unavailable_credentials_never_persists() {
        let credentials = UnavailableCredentials;
        credentials.delete("https://a.example");
        assert_eq!(credentials.load("https://a.example"), None);
        let error = credentials
            .save("https://a.example", "session-a")
            .unwrap_err();
        assert_eq!(error.code, "storage_error");
        assert_eq!(error.message, "Could not save the session.");
    }

    #[cfg(target_os = "macos")]
    #[test]
    #[ignore = "touches the OS credential store"]
    fn keyring_round_trip() {
        let account = format!("https://keyring-test.invalid/{}", std::process::id());
        let credentials = platform();
        credentials.delete(&account);
        credentials.save(&account, "session-a").unwrap();
        assert_eq!(credentials.load(&account).as_deref(), Some("session-a"));
        credentials.delete(&account);
        assert_eq!(credentials.load(&account), None);
    }
}
