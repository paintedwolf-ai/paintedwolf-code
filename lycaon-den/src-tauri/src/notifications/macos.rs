//! Native macOS notifications.
//!
//! Packaged builds support foreground banners and click routing. Development
//! binaries are not app bundles, so notification setup reports `unavailable`.

use std::ptr::NonNull;
use std::sync::mpsc;
use std::sync::Mutex;
use std::time::{SystemTime, UNIX_EPOCH};

use block2::RcBlock;
use objc2::rc::Retained;
use objc2::runtime::{Bool, ProtocolObject};
use objc2::{define_class, msg_send, AnyThread};
use objc2_foundation::{
    NSArray, NSBundle, NSDictionary, NSError, NSObject, NSObjectProtocol, NSString,
};
use objc2_user_notifications::{
    UNAuthorizationOptions, UNAuthorizationStatus, UNMutableNotificationContent, UNNotification,
    UNNotificationPresentationOptions, UNNotificationRequest, UNNotificationResponse,
    UNNotificationSettings, UNUserNotificationCenter, UNUserNotificationCenterDelegate,
};
use serde::Serialize;
use tauri::{AppHandle, Emitter};

use super::{
    normalized_badge_count, ActivatedPayload, BadgeHost, NotificationError, PresentationOwner,
    ACTIVATED_EVENT,
};
const SESSION_KEY: &str = "sessionId";

pub(super) struct MacosNotifications;

/// Runs notification work off the main thread.
async fn await_un<T, F>(work: F) -> Result<T, NotificationError>
where
    T: Send + 'static,
    F: FnOnce() -> Result<T, NotificationError> + Send + 'static,
{
    tauri::async_runtime::spawn_blocking(work)
        .await
        .map_err(|e| {
            NotificationError::Platform(format!("notification request did not complete: {e}"))
        })?
}

impl MacosNotifications {
    pub(super) fn setup(app: AppHandle) -> Result<(), String> {
        setup(app)
    }

    pub(super) fn shutdown(_app: &AppHandle) {}

    pub(super) async fn permission_state(
        _host: &impl BadgeHost,
    ) -> Result<String, NotificationError> {
        await_un(|| authorization_state().map(|s| s.as_str().to_string())).await
    }

    pub(super) async fn request_permission(
        _host: &impl BadgeHost,
    ) -> Result<String, NotificationError> {
        await_un(|| request_authorization().map(|s| s.as_str().to_string())).await
    }

    pub(super) async fn send(
        _host: &impl BadgeHost,
        title: String,
        body: String,
        session_id: Option<String>,
    ) -> Result<String, NotificationError> {
        await_un(move || send(&title, &body, session_id.as_deref()))
            .await
            .map(|()| "delivered".to_string())
    }

    pub(super) async fn set_badge_count(
        host: &impl BadgeHost,
        count: i64,
    ) -> Result<(), NotificationError> {
        host.set_main_window_badge_count(normalized_badge_count(count))
    }

    pub(super) async fn cancel_sessions(
        _host: &impl BadgeHost,
        session_ids: Vec<String>,
    ) -> Result<(), NotificationError> {
        await_un(move || cancel_sessions(&session_ids)).await
    }
}

#[derive(Debug, Clone, Copy, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum AuthState {
    NotDetermined,
    Denied,
    Authorized,
    Provisional,
    Ephemeral,
    /// Process has no application bundle, so notification APIs stay disabled.
    Unavailable,
}

impl AuthState {
    pub fn as_str(self) -> &'static str {
        match self {
            AuthState::NotDetermined => "not_determined",
            AuthState::Denied => "denied",
            AuthState::Authorized => "authorized",
            AuthState::Provisional => "provisional",
            AuthState::Ephemeral => "ephemeral",
            AuthState::Unavailable => "unavailable",
        }
    }
}

impl From<UNAuthorizationStatus> for AuthState {
    fn from(s: UNAuthorizationStatus) -> Self {
        match s {
            UNAuthorizationStatus::NotDetermined => AuthState::NotDetermined,
            UNAuthorizationStatus::Denied => AuthState::Denied,
            UNAuthorizationStatus::Authorized => AuthState::Authorized,
            UNAuthorizationStatus::Provisional => AuthState::Provisional,
            UNAuthorizationStatus::Ephemeral => AuthState::Ephemeral,
            _ => AuthState::NotDetermined,
        }
    }
}

static APP_HANDLE: Mutex<Option<AppHandle>> = Mutex::new(None);
static DELEGATE: Mutex<Option<Retained<DenNotificationDelegate>>> = Mutex::new(None);

define_class!(
    #[unsafe(super(NSObject))]
    #[name = "DenNotificationDelegate"]
    struct DenNotificationDelegate;

    unsafe impl UNUserNotificationCenterDelegate for DenNotificationDelegate {
        #[unsafe(method(userNotificationCenter:willPresentNotification:withCompletionHandler:))]
        fn user_notification_center_will_present_notification_with_completion_handler(
            &self,
            _center: &UNUserNotificationCenter,
            _notification: &UNNotification,
            completion_handler: &block2::DynBlock<dyn Fn(UNNotificationPresentationOptions)>,
        ) {
            // Show banner + list while the app is foregrounded (test button,
            // and any emit that races focus). Sound stays off.
            completion_handler
                .call((UNNotificationPresentationOptions::Banner
                    | UNNotificationPresentationOptions::List,));
        }

        #[unsafe(method(userNotificationCenter:didReceiveNotificationResponse:withCompletionHandler:))]
        fn user_notification_center_did_receive_notification_response_with_completion_handler(
            &self,
            _center: &UNUserNotificationCenter,
            response: &UNNotificationResponse,
            completion_handler: &block2::DynBlock<dyn Fn()>,
        ) {
            let session_id = session_id_from_response(response);
            emit_activated(session_id);
            completion_handler.call(());
        }
    }

    unsafe impl NSObjectProtocol for DenNotificationDelegate {}
);

impl DenNotificationDelegate {
    fn new() -> Retained<Self> {
        unsafe { msg_send![Self::alloc(), init] }
    }
}

fn session_id_from_response(response: &UNNotificationResponse) -> Option<String> {
    let user_info = response.notification().request().content().userInfo();
    let key = NSString::from_str(SESSION_KEY);
    let value = user_info.objectForKey(&key)?;
    let as_string: Option<Retained<NSString>> = value.downcast().ok();
    as_string.map(|s| s.to_string()).filter(|s| !s.is_empty())
}

fn emit_activated(session_id: Option<String>) {
    let guard = APP_HANDLE.lock().unwrap_or_else(|e| e.into_inner());
    if let Some(app) = guard.as_ref() {
        let _ = app.emit(
            ACTIVATED_EVENT,
            ActivatedPayload {
                session_id,
                presentation: PresentationOwner::Renderer,
            },
        );
    }
}

/// The completion handler's error; null means success.
fn ns_error_result(error: *mut NSError) -> Result<(), NotificationError> {
    // SAFETY: null or a valid error for the completion handler's duration.
    match unsafe { error.as_ref() } {
        None => Ok(()),
        Some(error) => Err(NotificationError::Platform(
            error.localizedDescription().to_string(),
        )),
    }
}

/// Reports whether the process has an application bundle for notifications.
pub fn process_supports_un() -> bool {
    let bundle = NSBundle::mainBundle();
    let path = bundle.bundlePath().to_string();
    if !path.ends_with(".app") {
        return false;
    }
    bundle
        .bundleIdentifier()
        .map(|id| !id.to_string().is_empty())
        .unwrap_or(false)
}

/// Retains the app handle for clicks even when native notifications are unavailable.
pub fn setup(app: AppHandle) -> Result<(), String> {
    {
        let mut guard = APP_HANDLE.lock().unwrap_or_else(|e| e.into_inner());
        *guard = Some(app);
    }

    if !process_supports_un() {
        return Ok(());
    }

    let delegate = DenNotificationDelegate::new();
    let center = UNUserNotificationCenter::currentNotificationCenter();
    center.setDelegate(Some(ProtocolObject::from_ref(&*delegate)));

    let mut guard = DELEGATE.lock().unwrap_or_else(|e| e.into_inner());
    *guard = Some(delegate);
    Ok(())
}

/// Prompt once (macOS caches the decision). Returns the resulting state.
pub fn request_authorization() -> Result<AuthState, NotificationError> {
    if !process_supports_un() {
        return Ok(AuthState::Unavailable);
    }

    let center = UNUserNotificationCenter::currentNotificationCenter();
    let options = UNAuthorizationOptions::Alert
        | UNAuthorizationOptions::Sound
        | UNAuthorizationOptions::Badge;

    let (tx, rx) = mpsc::channel::<Result<(), NotificationError>>();
    let tx_clone = tx.clone();
    let handler = RcBlock::new(move |_granted: Bool, error: *mut NSError| {
        let _ = tx_clone.send(ns_error_result(error));
    });

    center.requestAuthorizationWithOptions_completionHandler(options, &handler);
    drop(tx);

    rx.recv().map_err(|_| NotificationError::NoResponse)??;

    authorization_state()
}

/// Query state without prompting.
pub fn authorization_state() -> Result<AuthState, NotificationError> {
    if !process_supports_un() {
        return Ok(AuthState::Unavailable);
    }

    let center = UNUserNotificationCenter::currentNotificationCenter();

    let (tx, rx) = mpsc::channel::<AuthState>();
    let tx_clone = tx.clone();
    let handler = RcBlock::new(move |settings: NonNull<UNNotificationSettings>| {
        // SAFETY: UN guarantees a non-null settings object.
        let state = unsafe { settings.as_ref().authorizationStatus() }.into();
        let _ = tx_clone.send(state);
    });

    center.getNotificationSettingsWithCompletionHandler(&handler);
    drop(tx);

    rx.recv().map_err(|_| NotificationError::NoResponse)
}

/// Deliver a notification immediately. Optional sessionId is carried in
/// userInfo for click routing.
pub fn send(title: &str, body: &str, session_id: Option<&str>) -> Result<(), NotificationError> {
    if !process_supports_un() {
        return Err(NotificationError::Unavailable);
    }

    let center = UNUserNotificationCenter::currentNotificationCenter();

    let content = UNMutableNotificationContent::new();
    content.setTitle(&NSString::from_str(title));
    content.setBody(&NSString::from_str(body));

    let normalized_session = normalize_session_id(session_id);
    if let Some(sid) = normalized_session {
        let key = NSString::from_str(SESSION_KEY);
        let val = NSString::from_str(sid);
        let info = NSDictionary::from_slices(&[&*key], &[&*val]);
        // SAFETY: plain string userInfo; erase typed NSDictionary to the
        // unparameterized form UNMutableNotificationContent expects.
        unsafe {
            let erased: &NSDictionary =
                &*(&*info as *const NSDictionary<NSString, NSString> as *const NSDictionary);
            content.setUserInfo(erased);
        }
    }

    let id_str = notification_identifier(normalized_session);
    let id_ns = NSString::from_str(&id_str);
    let request =
        UNNotificationRequest::requestWithIdentifier_content_trigger(&id_ns, &content, None);

    let (tx, rx) = mpsc::channel::<Result<(), NotificationError>>();
    let tx_clone = tx.clone();
    let handler = RcBlock::new(move |error: *mut NSError| {
        let _ = tx_clone.send(ns_error_result(error));
    });

    center.addNotificationRequest_withCompletionHandler(&request, Some(&handler));
    drop(tx);

    rx.recv().map_err(|_| NotificationError::NoResponse)?
}

fn normalize_session_id(session_id: Option<&str>) -> Option<&str> {
    session_id.map(str::trim).filter(|s| !s.is_empty())
}

fn session_notification_identifier(session_id: &str) -> Option<String> {
    normalize_session_id(Some(session_id)).map(|sid| format!("den-session-{sid}"))
}

fn notification_identifier(session_id: Option<&str>) -> String {
    match session_id.and_then(session_notification_identifier) {
        Some(ident) => ident,
        None => format!("den-{}", monotonic_nanos()),
    }
}

/// Cancel delivered and pending banners for these sessions.
pub fn cancel_sessions(session_ids: &[String]) -> Result<(), NotificationError> {
    if !process_supports_un() {
        return Ok(());
    }
    let idents: Vec<Retained<NSString>> = session_ids
        .iter()
        .filter_map(|s| session_notification_identifier(s))
        .map(|ident| NSString::from_str(&ident))
        .collect();
    if idents.is_empty() {
        return Ok(());
    }
    let refs: Vec<&NSString> = idents.iter().map(|s| &**s).collect();
    let array = NSArray::from_slice(&refs);
    let center = UNUserNotificationCenter::currentNotificationCenter();
    center.removeDeliveredNotificationsWithIdentifiers(&array);
    center.removePendingNotificationRequestsWithIdentifiers(&array);
    Ok(())
}

fn monotonic_nanos() -> u128 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_nanos())
        .unwrap_or(0)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Mutex as StdMutex;

    #[derive(Default)]
    struct FakeBadgeHost {
        counts: StdMutex<Vec<Option<i64>>>,
        missing_window: bool,
    }

    impl BadgeHost for FakeBadgeHost {
        fn set_main_window_badge_count(&self, count: Option<i64>) -> Result<(), NotificationError> {
            if self.missing_window {
                return Err(NotificationError::MainWindowMissing);
            }
            self.counts.lock().unwrap().push(count);
            Ok(())
        }
    }

    #[tokio::test]
    async fn macos_adapter_handles_off_bundle_notifications_and_badge_counts() {
        let host = FakeBadgeHost::default();
        assert!(!process_supports_un());
        assert_eq!(
            MacosNotifications::permission_state(&host).await.unwrap(),
            "unavailable"
        );
        assert_eq!(
            MacosNotifications::request_permission(&host).await.unwrap(),
            "unavailable"
        );
        assert_eq!(
            MacosNotifications::send(&host, "Title".into(), "Body".into(), Some("s1".into())).await,
            Err(NotificationError::Unavailable)
        );
        MacosNotifications::cancel_sessions(&host, vec!["s1".into()])
            .await
            .unwrap();
        MacosNotifications::set_badge_count(&host, 4).await.unwrap();
        MacosNotifications::set_badge_count(&host, 0).await.unwrap();
        MacosNotifications::set_badge_count(&host, -2)
            .await
            .unwrap();
        assert_eq!(*host.counts.lock().unwrap(), vec![Some(4), None, None]);

        let missing = FakeBadgeHost {
            counts: StdMutex::default(),
            missing_window: true,
        };
        assert_eq!(
            MacosNotifications::set_badge_count(&missing, 1).await,
            Err(NotificationError::MainWindowMissing)
        );
        assert_eq!(notification_identifier(Some("s1")), "den-session-s1");
        assert!(notification_identifier(None).starts_with("den-"));
    }

    #[test]
    fn notification_identifier_trims_session_id_consistently_with_cancel() {
        assert_eq!(
            session_notification_identifier("  s1  ").as_deref(),
            Some("den-session-s1")
        );
        assert_eq!(notification_identifier(Some("  s1  ")), "den-session-s1");
        assert_eq!(session_notification_identifier("   "), None);
        assert!(!notification_identifier(Some("   ")).starts_with("den-session-"));
    }
}
