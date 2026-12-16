//! Fallback notification adapter for platforms without native notification
//! delivery (including Windows), while preserving main-window badge counts.

use tauri::AppHandle;

use super::{normalized_badge_count, BadgeHost, NotificationError};

pub(super) struct UnsupportedNotifications;

impl UnsupportedNotifications {
    #[cfg_attr(
        all(test, any(target_os = "macos", target_os = "linux")),
        allow(dead_code)
    )]
    pub(super) fn setup(_app: AppHandle) -> Result<(), String> {
        Ok(())
    }

    #[cfg_attr(
        all(test, any(target_os = "macos", target_os = "linux")),
        allow(dead_code)
    )]
    pub(super) fn shutdown(_app: &AppHandle) {}

    pub(super) async fn permission_state(
        _host: &impl BadgeHost,
    ) -> Result<String, NotificationError> {
        Ok("unavailable".to_string())
    }

    pub(super) async fn request_permission(
        _host: &impl BadgeHost,
    ) -> Result<String, NotificationError> {
        Ok("unavailable".to_string())
    }

    pub(super) async fn send(
        _host: &impl BadgeHost,
        _title: String,
        _body: String,
        _session_id: Option<String>,
    ) -> Result<String, NotificationError> {
        Err(NotificationError::Unavailable)
    }

    pub(super) async fn set_badge_count(
        host: &impl BadgeHost,
        count: i64,
    ) -> Result<(), NotificationError> {
        host.set_main_window_badge_count(normalized_badge_count(count))
    }

    pub(super) async fn cancel_sessions(
        _host: &impl BadgeHost,
        _session_ids: Vec<String>,
    ) -> Result<(), NotificationError> {
        Err(NotificationError::Unavailable)
    }
}
