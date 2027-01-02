use std::{cell::RefCell, collections::HashMap, rc::Rc, time::Instant};

use gtk::{gio, glib, prelude::*};

use super::identity::Delivered;

const SERVICE: &str = "org.freedesktop.Notifications";
const PATH: &str = "/org/freedesktop/Notifications";
const BUS: &str = "org.freedesktop.DBus";
const BUS_PATH: &str = "/org/freedesktop/DBus";
const APPLICATION_NAME: &str = "Painted Wolf Code";
const SHELL_NOTIFICATIONS: &str = "org.gnome.Shell.Notifications";
const BANNER_SCHEMA: &str = "org.gnome.desktop.notifications";
const BANNER_KEY: &str = "show-banners";
const DO_NOT_DISTURB_MODE: &str = "do-not-disturb";

/// Properties a notification server exposes while it withholds banners.
/// A boolean is the paused state; a mode list is paused while it names
/// do-not-disturb.
const INHIBITION_PROPERTIES: &[(&str, &str, &str)] = &[
    (PATH, SERVICE, "Inhibited"),
    (PATH, "org.dunstproject.cmd0", "paused"),
    ("/fr/emersion/Mako", "fr.emersion.Mako", "Modes"),
];

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum Outcome {
    Delivered,
    /// The service accepted the notification but is withholding banners.
    Inhibited,
}

impl Outcome {
    pub(super) fn as_str(self) -> &'static str {
        match self {
            Outcome::Delivered => "delivered",
            Outcome::Inhibited => "inhibited",
        }
    }
}

pub(super) struct Delivery {
    connection: gio::DBusConnection,
    owner: String,
    desktop_entry: String,
    capabilities: Vec<String>,
    delivered: Rc<RefCell<Delivered>>,
    subscriptions: Vec<gio::SignalSubscriptionId>,
}

#[derive(Debug, PartialEq, Eq)]
pub(super) enum DeliveryInitError {
    ServiceNotInstalled,
    Other(String),
}

impl std::fmt::Display for DeliveryInitError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::ServiceNotInstalled => f.write_str("No desktop notification service is installed"),
            Self::Other(msg) => f.write_str(msg),
        }
    }
}

impl From<String> for DeliveryInitError {
    fn from(msg: String) -> Self {
        Self::Other(msg)
    }
}

impl From<&str> for DeliveryInitError {
    fn from(msg: &str) -> Self {
        Self::Other(msg.to_owned())
    }
}

impl Delivery {
    /// `desktop_entry` is the application identifier, which names the
    /// installed desktop entry the server uses for the icon and grouping.
    pub(super) fn new(
        connection: gio::DBusConnection,
        desktop_entry: String,
        activated: impl Fn(Option<String>, Option<String>) + 'static,
        deadline: Instant,
    ) -> Result<Self, DeliveryInitError> {
        let owner = resolve_owner(&connection, deadline)?;
        let reply = call(&connection, &owner, "GetCapabilities", None, deadline)?;
        let capabilities = decode_capabilities(&reply)?;
        let can_activate = capabilities
            .iter()
            .any(|capability| capability == "actions");
        let delivered = Rc::new(RefCell::new(Delivered::default()));
        let mut subscriptions = Vec::new();
        let entries = delivered.clone();
        subscriptions.push(connection.signal_subscribe(
            Some(&owner),
            Some(SERVICE),
            None,
            Some(PATH),
            None,
            gio::DBusSignalFlags::NONE,
            move |_, _, _, _, signal, parameters| {
                handle_notification_signal(signal, parameters, can_activate, &entries, &activated);
            },
        ));
        let entries = delivered.clone();
        subscriptions.push(connection.signal_subscribe(
            Some(BUS),
            Some(BUS),
            Some("NameOwnerChanged"),
            Some(BUS_PATH),
            Some(SERVICE),
            gio::DBusSignalFlags::NONE,
            move |_, _, _, _, _, parameters| {
                handle_name_owner_changed(parameters, &entries);
            },
        ));
        Ok(Self {
            connection,
            owner,
            desktop_entry,
            capabilities,
            delivered,
            subscriptions,
        })
    }

    pub(super) fn current(&self, deadline: Instant) -> bool {
        !self.connection.is_closed()
            && current_owner(&self.connection, deadline).is_ok_and(|owner| owner == self.owner)
    }

    pub(super) fn send(
        &self,
        title: String,
        body: String,
        session_id: Option<String>,
        deadline: Instant,
    ) -> Result<Outcome, String> {
        if title.len() > 4096
            || body.len() > 32 << 10
            || title.contains('\0')
            || body.contains('\0')
        {
            return Err("The notification content exceeded its limit".into());
        }
        let session_id = session_id.filter(|id| !id.is_empty());
        if session_id
            .as_ref()
            .is_some_and(|id| id.len() > 128 || id.contains(['\0', '\r', '\n']))
        {
            return Err("The notification chat identifier is invalid".into());
        }
        let replacement = self.delivered.borrow().replacement(session_id.as_deref());
        self.delivered.borrow().admit(replacement)?;
        let body = notification_body(&body, &self.capabilities);
        let hints = HashMap::from([
            ("desktop-entry", self.desktop_entry.to_variant()),
            ("suppress-sound", true.to_variant()),
        ]);
        let actions = if self
            .capabilities
            .iter()
            .any(|capability| capability == "actions")
        {
            vec!["default", "Open chat"]
        } else {
            Vec::new()
        };
        let parameters = (
            APPLICATION_NAME,
            replacement,
            "",
            title,
            body,
            actions,
            hints,
            -1i32,
        )
            .to_variant();
        let reply = call(
            &self.connection,
            &self.owner,
            "Notify",
            Some(&parameters),
            deadline,
        )?;
        let id = decode_notification_id(&reply)?;
        self.delivered
            .borrow_mut()
            .record(id, replacement, session_id)?;
        Ok(if self.inhibited(deadline) {
            Outcome::Inhibited
        } else {
            Outcome::Delivered
        })
    }

    pub(super) fn cancel(&self, sessions: &[String], deadline: Instant) -> Result<(), String> {
        if sessions.len() > 256 || sessions.iter().any(|id| id.len() > 128) {
            return Err("The notification cancellation exceeded its limit".into());
        }
        let ids = self.delivered.borrow_mut().cancel(sessions);
        let mut failure = None;
        for id in ids {
            match call(
                &self.connection,
                &self.owner,
                "CloseNotification",
                Some(&(id,).to_variant()),
                deadline,
            ) {
                Ok(_) => self.delivered.borrow_mut().closed(id),
                Err(error) => failure = Some(error),
            }
        }
        failure.map_or(Ok(()), Err)
    }

    /// Whether the service currently withholds banners. An unknown state is not
    /// inhibition.
    fn inhibited(&self, deadline: Instant) -> bool {
        for (path, interface, property) in INHIBITION_PROPERTIES {
            let Ok(remaining) = timeout(deadline) else {
                return false;
            };
            let Ok(reply) = self.connection.call_sync(
                Some(&self.owner),
                path,
                "org.freedesktop.DBus.Properties",
                "Get",
                Some(&(*interface, *property).to_variant()),
                None,
                gio::DBusCallFlags::NO_AUTO_START,
                remaining,
                gio::Cancellable::NONE,
            ) else {
                continue;
            };
            if let Some(paused) = decode_inhibition_property(&reply) {
                return paused;
            }
        }
        self.shell_banners_hidden(deadline)
    }

    /// GNOME Shell's server keeps its banner policy in a settings key rather
    /// than a bus property.
    fn shell_banners_hidden(&self, deadline: Instant) -> bool {
        let shell_owner = name_owner(&self.connection, SHELL_NOTIFICATIONS, deadline);
        if shell_owner.as_deref() != Ok(self.owner.as_str()) {
            return false;
        }
        let Some(source) = gio::SettingsSchemaSource::default() else {
            return false;
        };
        let Some(schema) = source.lookup(BANNER_SCHEMA, true) else {
            return false;
        };
        if !schema.has_key(BANNER_KEY) {
            return false;
        }
        let settings = gio::Settings::new_full(&schema, None::<&gio::SettingsBackend>, None);
        !settings.boolean(BANNER_KEY)
    }
}

impl Drop for Delivery {
    fn drop(&mut self) {
        self.delivered.borrow_mut().clear();
        for subscription in self.subscriptions.drain(..) {
            self.connection.signal_unsubscribe(subscription);
        }
        let context = glib::MainContext::ref_thread_default();
        let _ = context.block_on(glib::future_with_timeout(
            std::time::Duration::from_millis(500),
            self.connection.close_future(),
        ));
    }
}

/// The running owner, or the owner started from an installed service file.
fn resolve_owner(
    connection: &gio::DBusConnection,
    deadline: Instant,
) -> Result<String, DeliveryInitError> {
    if let Ok(owner) = current_owner(connection, deadline) {
        return Ok(owner);
    }
    let reply = bus_call(connection, "ListActivatableNames", None, timeout(deadline)?)?;
    let names = decode_activatable_names(&reply)?;
    if !names.iter().any(|name| name == SERVICE) {
        return Err(DeliveryInitError::ServiceNotInstalled);
    }
    bus_call(
        connection,
        "StartServiceByName",
        Some(&(SERVICE, 0u32).to_variant()),
        remaining(deadline)?,
    )?;
    current_owner(connection, deadline).map_err(DeliveryInitError::Other)
}

fn current_owner(connection: &gio::DBusConnection, deadline: Instant) -> Result<String, String> {
    name_owner(connection, SERVICE, deadline)
}

fn name_owner(
    connection: &gio::DBusConnection,
    name: &str,
    deadline: Instant,
) -> Result<String, String> {
    let reply = bus_call(
        connection,
        "GetNameOwner",
        Some(&(name,).to_variant()),
        timeout(deadline)?,
    )?;
    decode_service_owner(&reply)
}

fn bus_call(
    connection: &gio::DBusConnection,
    method: &str,
    parameters: Option<&glib::Variant>,
    timeout_ms: i32,
) -> Result<glib::Variant, String> {
    connection
        .call_sync(
            Some(BUS),
            BUS_PATH,
            BUS,
            method,
            parameters,
            None,
            gio::DBusCallFlags::NO_AUTO_START,
            timeout_ms,
            gio::Cancellable::NONE,
        )
        .map_err(|error| error.to_string())
}

fn call(
    connection: &gio::DBusConnection,
    owner: &str,
    method: &str,
    parameters: Option<&glib::Variant>,
    deadline: Instant,
) -> Result<glib::Variant, String> {
    connection
        .call_sync(
            Some(owner),
            PATH,
            SERVICE,
            method,
            parameters,
            None,
            gio::DBusCallFlags::NO_AUTO_START,
            timeout(deadline)?,
            gio::Cancellable::NONE,
        )
        .map_err(|error| error.to_string())
}

/// Service calls are capped well below the request deadline so one slow call
/// cannot consume the whole request.
fn timeout(deadline: Instant) -> Result<i32, String> {
    timeout_at(deadline, Instant::now())
}

fn timeout_at(deadline: Instant, now: Instant) -> Result<i32, String> {
    remaining_at(deadline, now).map(|remaining| remaining.min(500))
}

fn remaining(deadline: Instant) -> Result<i32, String> {
    remaining_at(deadline, Instant::now())
}

fn remaining_at(deadline: Instant, now: Instant) -> Result<i32, String> {
    let remaining = deadline
        .saturating_duration_since(now)
        .as_millis()
        .min(i32::MAX as u128);
    if remaining == 0 {
        return Err("The desktop notification request timed out".into());
    }
    Ok(remaining as i32)
}

fn notification_body(body: &str, capabilities: &[String]) -> String {
    if !capabilities.iter().any(|capability| capability == "body") {
        return String::new();
    }
    if capabilities
        .iter()
        .any(|capability| capability == "body-markup")
    {
        glib::markup_escape_text(body).to_string()
    } else {
        body.into()
    }
}

fn decode_capabilities(reply: &glib::Variant) -> Result<Vec<String>, DeliveryInitError> {
    let (capabilities,) = reply
        .get::<(Vec<String>,)>()
        .ok_or("Invalid desktop notification capabilities")?;
    if capabilities.len() > 64 || capabilities.iter().any(|capability| capability.len() > 128) {
        return Err("Desktop notification capabilities exceeded their limit".into());
    }
    Ok(capabilities)
}

fn decode_notification_id(reply: &glib::Variant) -> Result<u32, String> {
    let (id,) = reply
        .get::<(u32,)>()
        .ok_or("Invalid desktop notification identifier")?;
    Ok(id)
}

fn decode_service_owner(reply: &glib::Variant) -> Result<String, String> {
    let (owner,) = reply
        .get::<(String,)>()
        .ok_or("Invalid desktop service owner")?;
    Ok(owner)
}

fn decode_activatable_names(reply: &glib::Variant) -> Result<Vec<String>, DeliveryInitError> {
    let (names,) = reply
        .get::<(Vec<String>,)>()
        .ok_or("Invalid desktop service listing")?;
    Ok(names)
}

fn decode_inhibition_property(reply: &glib::Variant) -> Option<bool> {
    let (value,) = reply.get::<(glib::Variant,)>()?;
    if let Some(paused) = value.get::<bool>() {
        return Some(paused);
    }
    if let Some(modes) = value.get::<Vec<String>>() {
        return Some(modes.iter().any(|mode| mode == DO_NOT_DISTURB_MODE));
    }
    None
}

fn handle_notification_signal(
    signal: &str,
    parameters: &glib::Variant,
    can_activate: bool,
    delivered: &RefCell<Delivered>,
    activated: &impl Fn(Option<String>, Option<String>),
) {
    match signal {
        "NotificationClosed" => {
            if let Some((id, _reason)) = parameters.get::<(u32, u32)>() {
                delivered.borrow_mut().closed(id);
            }
        }
        "ActivationToken" => {
            if let Some((id, token)) = parameters.get::<(u32, String)>() {
                delivered.borrow_mut().token(id, token);
            }
        }
        "ActionInvoked" => {
            if !can_activate {
                return;
            }
            if let Some((id, action)) = parameters.get::<(u32, String)>() {
                let activation = delivered.borrow_mut().activate(id, &action);
                if let Some((session_id, token)) = activation {
                    activated(session_id, token);
                }
            }
        }
        _ => {}
    }
}

fn handle_name_owner_changed(parameters: &glib::Variant, delivered: &RefCell<Delivered>) {
    if let Some((name, old, new)) = parameters.get::<(String, String, String)>() {
        if name == SERVICE && old != new {
            delivered.borrow_mut().clear();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn notification_body_respects_server_markup_and_body_capabilities() {
        let content = "<secret> & \"text\"";
        assert_eq!(notification_body(content, &[]), "");
        assert_eq!(notification_body(content, &["body".into()]), content);
        assert_eq!(
            notification_body(content, &["body".into(), "body-markup".into()]),
            "&lt;secret&gt; &amp; &quot;text&quot;"
        );
    }

    #[test]
    fn request_deadline_bounds_each_service_call() {
        let now = Instant::now();
        assert!(timeout_at(now, now).is_err());
        assert!(remaining_at(now, now).is_err());
        let deadline = now + std::time::Duration::from_secs(10);
        assert_eq!(timeout_at(deadline, now).unwrap(), 500);
        assert_eq!(remaining_at(deadline, now).unwrap(), 10_000);
        let close = now + std::time::Duration::from_millis(200);
        assert_eq!(timeout_at(close, now).unwrap(), 200);
    }

    #[test]
    fn reply_decoders_accept_valid_and_reject_malformed_required_fields() {
        let empty = ().to_variant();

        assert_eq!(
            decode_capabilities(&(vec!["body".to_owned(), "actions".to_owned()],).to_variant()),
            Ok(vec!["body".to_owned(), "actions".to_owned()])
        );
        assert!(decode_capabilities(&empty).is_err());
        assert!(decode_capabilities(&(42u32,).to_variant()).is_err());
        assert!(decode_capabilities(&(vec!["a".to_owned(); 65],).to_variant()).is_err());

        assert_eq!(decode_notification_id(&(7u32,).to_variant()), Ok(7));
        assert!(decode_notification_id(&empty).is_err());
        assert!(decode_notification_id(&("7",).to_variant()).is_err());

        assert_eq!(
            decode_service_owner(&(":1.42",).to_variant()),
            Ok(":1.42".to_owned())
        );
        assert!(decode_service_owner(&empty).is_err());
        assert!(decode_service_owner(&(1u32,).to_variant()).is_err());

        assert_eq!(
            decode_activatable_names(&(vec![SERVICE.to_owned()],).to_variant()),
            Ok(vec![SERVICE.to_owned()])
        );
        assert!(decode_activatable_names(&empty).is_err());
        assert!(decode_activatable_names(&(true,).to_variant()).is_err());

        assert_eq!(
            decode_inhibition_property(&(true.to_variant(),).to_variant()),
            Some(true)
        );
        assert_eq!(
            decode_inhibition_property(&(false.to_variant(),).to_variant()),
            Some(false)
        );
        assert_eq!(
            decode_inhibition_property(&(vec![DO_NOT_DISTURB_MODE].to_variant(),).to_variant()),
            Some(true)
        );
        assert_eq!(
            decode_inhibition_property(&(vec!["default"].to_variant(),).to_variant()),
            Some(false)
        );
        assert_eq!(decode_inhibition_property(&empty), None);
        assert_eq!(decode_inhibition_property(&(true,).to_variant()), None);
        assert_eq!(
            decode_inhibition_property(&(42u32.to_variant(),).to_variant()),
            None
        );
    }

    #[test]
    fn signal_handlers_ignore_malformed_required_fields_and_process_valid_signals() {
        let delivered = RefCell::new(Delivered::default());
        delivered
            .borrow_mut()
            .record(9, 0, Some("sess-1".into()))
            .unwrap();
        let activations: RefCell<Vec<(Option<String>, Option<String>)>> = RefCell::new(Vec::new());
        let activated = |session, token| {
            activations.borrow_mut().push((session, token));
        };

        // Missing or mistyped required fields do not alter state or fire activation.
        handle_notification_signal(
            "NotificationClosed",
            &(9u32,).to_variant(),
            true,
            &delivered,
            &activated,
        );
        handle_notification_signal(
            "NotificationClosed",
            &("9", 1u32).to_variant(),
            true,
            &delivered,
            &activated,
        );
        handle_notification_signal(
            "ActivationToken",
            &(9u32,).to_variant(),
            true,
            &delivered,
            &activated,
        );
        handle_notification_signal(
            "ActivationToken",
            &(9u32, 123u32).to_variant(),
            true,
            &delivered,
            &activated,
        );
        handle_notification_signal(
            "ActionInvoked",
            &(9u32,).to_variant(),
            true,
            &delivered,
            &activated,
        );
        handle_notification_signal(
            "ActionInvoked",
            &(9u32, 1u32).to_variant(),
            true,
            &delivered,
            &activated,
        );
        handle_name_owner_changed(&(SERVICE, ":1.1").to_variant(), &delivered);
        handle_name_owner_changed(&(SERVICE, 1u32, 2u32).to_variant(), &delivered);
        assert!(activations.borrow().is_empty());
        assert_eq!(delivered.borrow().replacement(Some("sess-1")), 9);

        // Valid token + action fires activation with the recorded session and token.
        handle_notification_signal(
            "ActivationToken",
            &(9u32, "tok-1").to_variant(),
            true,
            &delivered,
            &activated,
        );
        handle_notification_signal(
            "ActionInvoked",
            &(9u32, "default").to_variant(),
            false,
            &delivered,
            &activated,
        );
        assert!(activations.borrow().is_empty());
        handle_notification_signal(
            "ActionInvoked",
            &(9u32, "default").to_variant(),
            true,
            &delivered,
            &activated,
        );
        assert_eq!(
            activations.borrow().as_slice(),
            &[(Some("sess-1".into()), Some("tok-1".into()))]
        );

        // Valid NotificationClosed removes the recorded notification.
        handle_notification_signal(
            "NotificationClosed",
            &(9u32, 2u32).to_variant(),
            true,
            &delivered,
            &activated,
        );
        assert_eq!(delivered.borrow().replacement(Some("sess-1")), 0);

        // Valid NameOwnerChanged clears tracked notifications on owner transition.
        delivered
            .borrow_mut()
            .record(11, 0, Some("sess-2".into()))
            .unwrap();
        handle_name_owner_changed(&(SERVICE, ":1.1", ":1.1").to_variant(), &delivered);
        assert_eq!(delivered.borrow().replacement(Some("sess-2")), 11);
        handle_name_owner_changed(&(SERVICE, ":1.1", ":1.2").to_variant(), &delivered);
        assert_eq!(delivered.borrow().replacement(Some("sess-2")), 0);
    }
}

#[cfg(test)]
#[path = "delivery_tests.rs"]
mod native_tests;
