//! Desktop notification delivery, activation, and badges.

use tauri::{AppHandle, Manager};

#[cfg(target_os = "macos")]
mod macos;
#[cfg(target_os = "linux")]
mod linux;
#[cfg(any(test, not(any(target_os = "macos", target_os = "linux"))))]
mod unsupported;

#[cfg(target_os = "linux")]
pub(crate) use linux::present_main_window;

#[cfg(target_os = "macos")]
type PlatformNotifications = macos::MacosNotifications;
#[cfg(target_os = "linux")]
type PlatformNotifications = linux::LinuxNotifications;
#[cfg(not(any(target_os = "macos", target_os = "linux")))]
type PlatformNotifications = unsupported::UnsupportedNotifications;

pub(crate) const ACTIVATED_EVENT: &str = "notifications://activated";

#[derive(Debug, Clone, Copy, serde::Serialize)]
#[serde(rename_all = "snake_case")]
pub(crate) enum PresentationOwner {
    #[cfg(any(target_os = "linux", test))]
    Native,
    Renderer,
}

#[derive(Debug, Clone, serde::Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ActivatedPayload {
    pub session_id: Option<String>,
    pub presentation: PresentationOwner,
}

/// Why a notification request failed. Commands report its text; adapters and
/// their tests use the variant.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum NotificationError {
    /// This platform or build has no native notification delivery.
    Unavailable,
    /// Notification delivery stopped with the app.
    #[cfg_attr(not(target_os = "linux"), allow(dead_code))]
    Stopped,
    /// The main window is gone, so its badge cannot change.
    MainWindowMissing,
    /// The service did not answer before the request deadline.
    #[cfg_attr(not(target_os = "linux"), allow(dead_code))]
    TimedOut,
    /// The service dropped the request without answering.
    #[cfg_attr(not(any(target_os = "macos", target_os = "linux")), allow(dead_code))]
    NoResponse,
    /// The platform refused or failed the request; the text is its description.
    Platform(String),
}

impl std::fmt::Display for NotificationError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Unavailable => f.write_str("Native desktop notifications are unavailable"),
            Self::Stopped => f.write_str("Desktop notifications have stopped"),
            Self::MainWindowMissing => f.write_str("Main window is unavailable"),
            Self::TimedOut => f.write_str("The desktop notification request timed out"),
            Self::NoResponse => f.write_str("The notification service did not answer"),
            Self::Platform(detail) => f.write_str(detail),
        }
    }
}

#[cfg_attr(target_os = "linux", allow(dead_code))]
pub(crate) trait BadgeHost: Sync {
    fn set_main_window_badge_count(&self, count: Option<i64>) -> Result<(), NotificationError>;
}

impl BadgeHost for AppHandle {
    fn set_main_window_badge_count(&self, count: Option<i64>) -> Result<(), NotificationError> {
        let Some(window) = self.get_webview_window("main") else {
            return Err(NotificationError::MainWindowMissing);
        };
        window
            .set_badge_count(count)
            .map_err(|e| NotificationError::Platform(e.to_string()))
    }
}

#[cfg_attr(target_os = "linux", allow(dead_code))]
pub(crate) fn normalized_badge_count(count: i64) -> Option<i64> {
    (count > 0).then_some(count)
}

#[tauri::command]
pub(crate) async fn den_notify_permission_state(app: AppHandle) -> Result<String, String> {
    PlatformNotifications::permission_state(&app)
        .await
        .map_err(|e| e.to_string())
}

#[tauri::command]
pub(crate) async fn den_notify_request_permission(app: AppHandle) -> Result<String, String> {
    PlatformNotifications::request_permission(&app)
        .await
        .map_err(|e| e.to_string())
}

/// Resolves to `delivered`, or `inhibited` when the service accepted the
/// notification while withholding banners.
#[tauri::command]
pub(crate) async fn den_notify_send(
    app: AppHandle,
    title: String,
    body: String,
    session_id: Option<String>,
) -> Result<String, String> {
    PlatformNotifications::send(&app, title, body, session_id)
        .await
        .map_err(|e| e.to_string())
}

/// Nonpositive counts clear the dock badge.
#[tauri::command]
pub(crate) async fn den_set_badge_count(app: AppHandle, count: i64) -> Result<(), String> {
    PlatformNotifications::set_badge_count(&app, count)
        .await
        .map_err(|e| e.to_string())
}

#[tauri::command]
pub(crate) async fn den_notify_cancel_sessions(
    app: AppHandle,
    session_ids: Vec<String>,
) -> Result<(), String> {
    PlatformNotifications::cancel_sessions(&app, session_ids)
        .await
        .map_err(|e| e.to_string())
}

pub(crate) fn setup(app: AppHandle) -> Result<(), String> {
    PlatformNotifications::setup(app)
}

pub(crate) fn shutdown(app: &AppHandle) {
    PlatformNotifications::shutdown(app);
}

#[cfg(test)]
mod activation_contract_tests {
    use std::sync::Mutex;

    use super::{
        unsupported::UnsupportedNotifications, ActivatedPayload, BadgeHost, NotificationError,
        PresentationOwner,
    };

    #[derive(Default)]
    struct FakeBadgeHost {
        counts: Mutex<Vec<Option<i64>>>,
        missing_window: bool,
    }

    impl BadgeHost for FakeBadgeHost {
        fn set_main_window_badge_count(
            &self,
            count: Option<i64>,
        ) -> Result<(), NotificationError> {
            if self.missing_window {
                return Err(NotificationError::MainWindowMissing);
            }
            self.counts.lock().unwrap().push(count);
            Ok(())
        }
    }

    #[test]
    fn activation_wire_keeps_session_and_presentation_responsibility_together() {
        let native = ActivatedPayload {
            session_id: Some("session".into()),
            presentation: PresentationOwner::Native,
        };
        assert_eq!(
            serde_json::to_value(native).unwrap(),
            serde_json::json!({
                "sessionId": "session", "presentation": "native"
            })
        );
        let fallback = ActivatedPayload {
            session_id: None,
            presentation: PresentationOwner::Renderer,
        };
        assert_eq!(
            serde_json::to_value(fallback).unwrap(),
            serde_json::json!({
                "sessionId": null, "presentation": "renderer"
            })
        );
    }

    #[tokio::test]
    async fn unsupported_adapter_reports_unavailable_notifications_and_keeps_main_window_badges() {
        let host = FakeBadgeHost::default();
        assert_eq!(
            UnsupportedNotifications::permission_state(&host)
                .await
                .unwrap(),
            "unavailable"
        );
        assert_eq!(
            UnsupportedNotifications::request_permission(&host)
                .await
                .unwrap(),
            "unavailable"
        );
        assert_eq!(
            UnsupportedNotifications::send(&host, "Title".into(), "Body".into(), Some("s1".into()))
                .await,
            Err(NotificationError::Unavailable)
        );
        assert_eq!(
            UnsupportedNotifications::cancel_sessions(&host, vec!["s1".into()]).await,
            Err(NotificationError::Unavailable)
        );
        UnsupportedNotifications::set_badge_count(&host, 3)
            .await
            .unwrap();
        UnsupportedNotifications::set_badge_count(&host, 0)
            .await
            .unwrap();
        UnsupportedNotifications::set_badge_count(&host, -4)
            .await
            .unwrap();
        assert_eq!(*host.counts.lock().unwrap(), vec![Some(3), None, None]);

        let missing = FakeBadgeHost {
            counts: Mutex::default(),
            missing_window: true,
        };
        assert_eq!(
            UnsupportedNotifications::set_badge_count(&missing, 2).await,
            Err(NotificationError::MainWindowMissing)
        );
    }
}
