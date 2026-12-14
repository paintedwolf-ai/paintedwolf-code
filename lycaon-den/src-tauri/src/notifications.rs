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
    Native,
    Renderer,
}

#[derive(Debug, Clone, serde::Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ActivatedPayload {
    pub session_id: Option<String>,
    pub presentation: PresentationOwner,
}

#[cfg_attr(target_os = "linux", allow(dead_code))]
pub(crate) trait BadgeHost: Sync {
    fn set_main_window_badge_count(&self, count: Option<i64>) -> Result<(), String>;
}

impl BadgeHost for AppHandle {
    fn set_main_window_badge_count(&self, count: Option<i64>) -> Result<(), String> {
        let Some(window) = self.get_webview_window("main") else {
            return Err("Main window is unavailable".into());
        };
        window.set_badge_count(count).map_err(|e| e.to_string())
    }
}

#[cfg_attr(target_os = "linux", allow(dead_code))]
pub(crate) fn normalized_badge_count(count: i64) -> Option<i64> {
    (count > 0).then_some(count)
}

#[tauri::command]
pub(crate) async fn den_notify_permission_state(app: AppHandle) -> Result<String, String> {
    PlatformNotifications::permission_state(&app).await
}

#[tauri::command]
pub(crate) async fn den_notify_request_permission(app: AppHandle) -> Result<String, String> {
    PlatformNotifications::request_permission(&app).await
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
    PlatformNotifications::send(&app, title, body, session_id).await
}

/// Nonpositive counts clear the dock badge.
#[tauri::command]
pub(crate) async fn den_set_badge_count(app: AppHandle, count: i64) -> Result<(), String> {
    PlatformNotifications::set_badge_count(&app, count).await
}

#[tauri::command]
pub(crate) async fn den_notify_cancel_sessions(
    app: AppHandle,
    session_ids: Vec<String>,
) -> Result<(), String> {
    PlatformNotifications::cancel_sessions(&app, session_ids).await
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
        unsupported::UnsupportedNotifications, ActivatedPayload, BadgeHost, PresentationOwner,
    };

    #[derive(Default)]
    struct FakeBadgeHost {
        counts: Mutex<Vec<Option<i64>>>,
        missing_window: bool,
    }

    impl BadgeHost for FakeBadgeHost {
        fn set_main_window_badge_count(&self, count: Option<i64>) -> Result<(), String> {
            if self.missing_window {
                return Err("Main window is unavailable".into());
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
            UnsupportedNotifications::send(
                &host,
                "Title".into(),
                "Body".into(),
                Some("s1".into()),
            )
            .await
            .unwrap_err(),
            "Native desktop notifications are unavailable"
        );
        assert_eq!(
            UnsupportedNotifications::cancel_sessions(&host, vec!["s1".into()])
                .await
                .unwrap_err(),
            "Native desktop notifications are unavailable"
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
            UnsupportedNotifications::set_badge_count(&missing, 2)
                .await
                .unwrap_err(),
            "Main window is unavailable"
        );
    }
}
