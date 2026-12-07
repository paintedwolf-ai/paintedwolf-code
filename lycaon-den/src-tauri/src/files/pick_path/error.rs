//! Public native picker refusals keep their category across the Tauri boundary.
use serde::Serialize;

#[derive(Debug, PartialEq, Serialize)]
#[serde(untagged)]
pub enum PathPickError {
    #[cfg(target_os = "linux")]
    Portal { code: PortalNotice },
    Other(String),
}

#[cfg(target_os = "linux")]
#[derive(Debug, PartialEq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum PortalNotice {
    FileChooserDenied,
    FileChooserUnavailable,
}

impl From<String> for PathPickError {
    fn from(message: String) -> Self {
        Self::Other(message)
    }
}

impl From<&str> for PathPickError {
    fn from(message: &str) -> Self {
        Self::Other(message.to_owned())
    }
}
