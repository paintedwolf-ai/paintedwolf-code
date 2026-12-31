//! Linux user presence. polkit confirms the person through the desktop's
//! authentication agent for a packaged action; the shell is the subject, so
//! the agent's prompt belongs to this process and no webview. Missing system
//! authentication refuses presence independently of the credential vault custodian.

use std::collections::HashMap;
use std::time::Duration;

use gtk::glib::prelude::*;
use gtk::{gio, glib};

use super::{ConfirmationChallenge, PresenceCommandError, PresenceDenial};

mod attempt;
use crate::linux_desktop::bus as linux_bus;

pub(super) const AUTHENTICATOR_POLKIT: &str = "linux_user_presence";

/// The packaged polkit action for an application identifier; its defaults
/// are `auth_self`.
pub(super) fn action_id(identifier: &str) -> String {
    format!("{identifier}.confirm-presence")
}
const AUTHORITY_NAME: &str = "org.freedesktop.PolicyKit1";
const AUTHORITY_PATH: &str = "/org/freedesktop/PolicyKit1/Authority";
const AUTHORITY_INTERFACE: &str = "org.freedesktop.PolicyKit1.Authority";
const BUS_NAME: &str = "org.freedesktop.DBus";
const BUS_PATH: &str = "/org/freedesktop/DBus";
const NO_USER_INTERACTION: u32 = 0;
const ALLOW_USER_INTERACTION: u32 = 1;
const PROMPT_TIMEOUT: Duration = Duration::from_secs(120);
const BUS_CALL_TIMEOUT: Duration = Duration::from_secs(10);
const BUS_CONNECT_TIMEOUT: Duration = Duration::from_millis(1500);

/// Why polkit did not confirm the person.
#[derive(Debug, PartialEq, Eq)]
pub(super) enum PolkitRefusal {
    /// A prerequisite for fresh system authentication is unavailable.
    Unavailable(UnavailableReason, String),
    /// Polkit answers only "not authorized", so a dismissed prompt and refused
    /// credentials are both `NotConfirmed`.
    Denied(PresenceDenial),
    Failed(String),
}

/// The failed prerequisite, chosen at the observing branch rather than from prose.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum UnavailableReason {
    SystemBus,
    AuthorityUnavailable,
    AuthorityUntrusted,
    ActionMissing,
    FreshAuthenticationRequired,
    AgentMissing,
}

impl UnavailableReason {
    pub(super) const ALL: [Self; 6] = [
        Self::SystemBus,
        Self::AuthorityUnavailable,
        Self::AuthorityUntrusted,
        Self::ActionMissing,
        Self::FreshAuthenticationRequired,
        Self::AgentMissing,
    ];

    fn suggested_action(&self) -> &'static str {
        match self {
            Self::SystemBus => "Restore access to the system D-Bus service, then try again.",
            Self::AuthorityUnavailable => "Restore access to the system polkit authentication service, then try again.",
            Self::AuthorityUntrusted => "Ask your administrator to repair the system polkit service's ownership, then try again.",
            Self::ActionMissing => "Repair or reinstall the installed Painted Wolf Code package to restore its presence action, then try again.",
            Self::FreshAuthenticationRequired => "Ask your administrator to restore this action's policy requiring fresh authentication. Do not use unconditional or retained authorization.",
            Self::AgentMissing => "Start the system authentication agent for this desktop, then try again.",
        }
    }
}

/// Maps the authority's answer. With user interaction allowed, an unmet
/// challenge means no agent in this session could ask.
pub(super) fn outcome(is_authorized: bool, is_challenge: bool) -> Result<(), PolkitRefusal> {
    match (is_authorized, is_challenge) {
        (true, _) => Ok(()),
        (false, true) => Err(PolkitRefusal::Unavailable(
            UnavailableReason::AgentMissing,
            "No authentication agent is running in this desktop session.".into(),
        )),
        (false, false) => Err(PolkitRefusal::Denied(PresenceDenial::NotConfirmed)),
    }
}

/// Maps the authority's answer to a check that may not interact. Presence needs
/// a challenge the person answers: a host policy that grants the action without
/// one, or retains an earlier answer, cannot witness that someone is here now.
pub(super) fn preflight(is_authorized: bool, is_challenge: bool) -> Result<(), PolkitRefusal> {
    match (is_authorized, is_challenge) {
        (true, _) => Err(PolkitRefusal::Unavailable(
            UnavailableReason::FreshAuthenticationRequired,
            "This computer's polkit policy grants the presence check without asking, so it cannot confirm you are here.".into(),
        )),
        (false, true) => Ok(()),
        (false, false) => Err(PolkitRefusal::Denied(PresenceDenial::PolicyRefused)),
    }
}

/// The authority may be owned by root or by polkit's own service user.
pub(super) fn authority_owner_accepted(owner_uid: u32, polkitd_uid: Option<u32>) -> bool {
    owner_uid == 0 || Some(owner_uid) == polkitd_uid
}

/// Whether an `EnumerateActions` reply lists the action.
pub(super) fn lists_action(actions: &glib::Variant, action_id: &str) -> bool {
    (0..actions.n_children()).any(|index| {
        let action = actions.child_value(index);
        action.n_children() > 0 && action.child_value(0).str() == Some(action_id)
    })
}

/// Reads one `(bba{ss})` authorization result.
pub(super) fn authorization_flags(reply: &glib::Variant) -> Option<(bool, bool)> {
    let result = reply.child_value(0);
    if result.n_children() < 2 {
        return None;
    }
    Some((
        result.child_value(0).get::<bool>()?,
        result.child_value(1).get::<bool>()?,
    ))
}

pub(super) fn confirm_with_polkit(identifier: &str, binding: &ConfirmationChallenge<'_>) -> Result<(), PolkitRefusal> {
    let action = action_id(identifier);
    let context = glib::MainContext::new();
    context
        .with_thread_default(|| confirm_on(&context, &action, binding))
        .map_err(|_| PolkitRefusal::Failed("the bus context is in use".into()))?
}

fn confirm_on(context: &glib::MainContext, action: &str, binding: &ConfirmationChallenge<'_>) -> Result<(), PolkitRefusal> {
    let bus = linux_bus::connect(context, linux_bus::SYSTEM_BUS_ADDRESS, BUS_CONNECT_TIMEOUT)
        .map_err(|error| {
            PolkitRefusal::Unavailable(
                UnavailableReason::SystemBus,
                format!("The system bus is unavailable: {error}"),
            )
        })?;
    let owner = authority_owner(context, &bus, action)?;
    let subject = own_subject()?;
    let probe_id = uuid::Uuid::new_v4().to_string();
    let probe = attempt::call(binding, &subject, action, &owner, &probe_id, attempt::Phase::Probe, &bus, || linux_bus::call(
        context,
        &bus,
        Some(&owner),
        AUTHORITY_PATH,
        AUTHORITY_INTERFACE,
        "CheckAuthorization",
        Some(&check_parameters(
            subject.clone(),
            action,
            NO_USER_INTERACTION,
            &probe_id,
        )),
        BUS_CALL_TIMEOUT,
    ))
    .map_err(|error| PolkitRefusal::Failed(format!("The authority refused the check: {error}")))?;
    let (authorized, challenge) = authorization_flags(&probe).ok_or_else(|| {
        PolkitRefusal::Failed("the authority answered in an unknown shape".into())
    })?;
    preflight(authorized, challenge)?;
    let cancellation_id = uuid::Uuid::new_v4().to_string();
    let parameters = check_parameters(subject.clone(), action, ALLOW_USER_INTERACTION, &cancellation_id);
    let reply = attempt::call(binding, &subject, action, &owner, &cancellation_id, attempt::Phase::Interactive, &bus, || linux_bus::call(
        context,
        &bus,
        Some(&owner),
        AUTHORITY_PATH,
        AUTHORITY_INTERFACE,
        "CheckAuthorization",
        Some(&parameters),
        PROMPT_TIMEOUT + Duration::from_secs(5),
    ));
    match reply {
        Ok(reply) => {
            let (authorized, challenge) = authorization_flags(&reply).ok_or_else(|| {
                PolkitRefusal::Failed("the authority answered in an unknown shape".into())
            })?;
            outcome(authorized, challenge)
        }
        Err(error) if error.matches(gio::IOErrorEnum::TimedOut) => {
            let _ = linux_bus::call(
                context,
                &bus,
                Some(&owner),
                AUTHORITY_PATH,
                AUTHORITY_INTERFACE,
                "CancelCheckAuthorization",
                Some(&(cancellation_id,).to_variant()),
                BUS_CALL_TIMEOUT,
            );
            Err(PolkitRefusal::Denied(PresenceDenial::TimedOut))
        }
        Err(error) => Err(PolkitRefusal::Failed(format!(
            "The authority refused the check: {error}"
        ))),
    }
}

/// `CheckAuthorization` arguments. polkit refuses details from a caller that
/// is neither root nor the action's owner, so the agent shows the packaged
/// action's own message.
fn check_parameters(
    subject: HashMap<String, glib::Variant>,
    action: &str,
    flags: u32,
    cancellation_id: &str,
) -> glib::Variant {
    (
        ("unix-process".to_string(), subject),
        action.to_string(),
        HashMap::<String, String>::new(),
        flags,
        cancellation_id.to_string(),
    )
        .to_variant()
}

/// Resolves the authority's unique connection name, confirms the system owns
/// it, and confirms the packaged action is registered. Later calls address
/// the unique name, so a name that changes hands mid-flight is not followed.
fn authority_owner(
    context: &glib::MainContext,
    bus: &gio::DBusConnection,
    action: &str,
) -> Result<String, PolkitRefusal> {
    let owner = linux_bus::call(
        context,
        bus,
        Some(BUS_NAME),
        BUS_PATH,
        BUS_NAME,
        "GetNameOwner",
        Some(&(AUTHORITY_NAME.to_string(),).to_variant()),
        BUS_CALL_TIMEOUT,
    )
    .map_err(|_| {
        PolkitRefusal::Unavailable(
            UnavailableReason::AuthorityUnavailable,
            "The system polkit authority is unavailable.".into(),
        )
    })?
    .child_value(0)
    .str()
    .map(str::to_owned)
    .ok_or_else(|| PolkitRefusal::Failed("the bus named no authority owner".into()))?;
    let owner_uid = linux_bus::call(
        context,
        bus,
        Some(BUS_NAME),
        BUS_PATH,
        BUS_NAME,
        "GetConnectionUnixUser",
        Some(&(owner.clone(),).to_variant()),
        BUS_CALL_TIMEOUT,
    )
    .ok()
    .and_then(|reply| reply.child_value(0).get::<u32>())
    .ok_or_else(|| PolkitRefusal::Failed("the authority owner's user is unknown".into()))?;
    if !authority_owner_accepted(owner_uid, user_id("polkitd")) {
        return Err(PolkitRefusal::Unavailable(
            UnavailableReason::AuthorityUntrusted,
            "The polkit authority is not owned by the system.".into(),
        ));
    }
    let actions = linux_bus::call(
        context,
        bus,
        Some(&owner),
        AUTHORITY_PATH,
        AUTHORITY_INTERFACE,
        "EnumerateActions",
        Some(&(String::new(),).to_variant()),
        BUS_CALL_TIMEOUT,
    )
    .map_err(|error| {
        PolkitRefusal::Failed(format!("The authority could not list its actions: {error}"))
    })?;
    if !lists_action(&actions.child_value(0), action) {
        return Err(PolkitRefusal::Unavailable(
            UnavailableReason::ActionMissing,
            "The Painted Wolf Code presence action is not installed.".into(),
        ));
    }
    Ok(owner)
}

/// This process as a polkit `unix-process` subject.
fn own_subject() -> Result<HashMap<String, glib::Variant>, PolkitRefusal> {
    let start = linux_bus::own_start_time().map_err(PolkitRefusal::Failed)?;
    let mut subject = HashMap::new();
    subject.insert("pid".to_string(), std::process::id().to_variant());
    subject.insert("start-time".to_string(), start.to_variant());
    // SAFETY: getuid has no preconditions and cannot fail.
    subject.insert(
        "uid".to_string(),
        (unsafe { libc::getuid() } as i32).to_variant(),
    );
    Ok(subject)
}

/// The uid of a named account, from the system user database.
fn user_id(name: &str) -> Option<u32> {
    let name = std::ffi::CString::new(name).ok()?;
    let mut entry: libc::passwd = unsafe { std::mem::zeroed() };
    let mut buffer = vec![0u8; 4096];
    let mut result: *mut libc::passwd = std::ptr::null_mut();
    // SAFETY: every pointer names a live buffer of the stated size; the
    // reentrant lookup writes only within them.
    let status = unsafe {
        libc::getpwnam_r(
            name.as_ptr(),
            &mut entry,
            buffer.as_mut_ptr().cast(),
            buffer.len(),
            &mut result,
        )
    };
    if status != 0 || result.is_null() {
        return None;
    }
    Some(entry.pw_uid)
}

/// Checks whether the desktop session state currently refuses presence confirmation.
pub(super) fn confirmation_refusal() -> Option<&'static str> {
    crate::vault_lock::confirmation_refusal()
}

/// The system authentication agent confirms the person independently of vault custody.
pub(super) fn verify_user_presence(
    window: &tauri::Window,
    _prompt: &str,
    binding: &ConfirmationChallenge<'_>,
) -> Result<&'static str, PresenceCommandError> {
    use tauri::Manager;
    let identifier = window.app_handle().config().identifier.clone();
    confirmation_result(confirm_with_polkit(&identifier, binding))
}

/// Only the operating system's authentication can confirm presence.
pub(super) fn confirmation_result(
    result: Result<(), PolkitRefusal>,
) -> Result<&'static str, PresenceCommandError> {
    match result {
        Ok(()) => Ok(AUTHENTICATOR_POLKIT),
        Err(PolkitRefusal::Denied(denial)) => Err(PresenceCommandError::denied(denial)),
        Err(PolkitRefusal::Failed(message)) => Err(PresenceCommandError::failed(message)),
        Err(PolkitRefusal::Unavailable(reason, message)) => Err(
            PresenceCommandError::unavailable(message).with_suggested_action(reason.suggested_action()),
        ),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn system_authentication_is_required_independently_of_vault_custody() {
        assert_eq!(confirmation_result(Ok(())).unwrap(), AUTHENTICATOR_POLKIT);
        for (refusal, expected) in [
            (
                PolkitRefusal::Unavailable(UnavailableReason::AgentMissing, "no agent".into()),
                "presence_unavailable",
            ),
            (PolkitRefusal::Denied(PresenceDenial::NotConfirmed), "presence_denied"),
            (PolkitRefusal::Failed("bus failed".into()), "presence_failed"),
        ] {
            assert_eq!(confirmation_result(Err(refusal)).unwrap_err().code, expected);
        }
        for retained in [false, true] {
            let unavailable = confirmation_result(preflight(true, retained)).unwrap_err();
            assert_eq!(unavailable.code, "presence_unavailable");
            assert_eq!(
                unavailable.suggested_action.as_deref(),
                Some(UnavailableReason::FreshAuthenticationRequired.suggested_action())
            );
        }
        let no_agent = confirmation_result(outcome(false, true)).unwrap_err();
        assert_eq!(
            no_agent.suggested_action.as_deref(),
            Some(UnavailableReason::AgentMissing.suggested_action())
        );
    }

    #[test]
    fn unavailable_repair_follows_the_structured_cause_not_the_error_message() {
        let reasons = UnavailableReason::ALL;
        let repairs: std::collections::HashSet<_> = reasons.iter().map(UnavailableReason::suggested_action).collect();
        assert_eq!(repairs.len(), reasons.len(), "each cause has its own repair");
        for reason in reasons {
            let expected = reason.suggested_action();
            // A deliberately misleading diagnostic cannot select the repair.
            let refusal =
                PolkitRefusal::Unavailable(reason, "No authentication agent is running.".into());
            let error = confirmation_result(Err(refusal)).unwrap_err();
            assert_eq!(error.code, "presence_unavailable");
            assert_eq!(error.suggested_action.as_deref(), Some(expected));
            assert!(error.actions.is_empty());
            assert_eq!(error.resolution, None);
        }
    }

    #[test]
    fn polkit_outcomes_map_to_presence_results() {
        assert_eq!(outcome(true, false), Ok(()));
        assert_eq!(outcome(true, true), Ok(()));
        assert!(matches!(
            outcome(false, true),
            Err(PolkitRefusal::Unavailable(_, _))
        ));
        assert!(matches!(
            outcome(false, false),
            Err(PolkitRefusal::Denied(PresenceDenial::NotConfirmed))
        ));
    }

    #[test]
    fn only_a_challenged_policy_can_witness_presence() {
        assert!(matches!(
            preflight(true, false),
            Err(PolkitRefusal::Unavailable(_, _))
        ));
        assert!(matches!(
            preflight(true, true),
            Err(PolkitRefusal::Unavailable(_, _))
        ));
        assert_eq!(preflight(false, true), Ok(()));
        assert!(matches!(
            preflight(false, false),
            Err(PolkitRefusal::Denied(PresenceDenial::PolicyRefused))
        ));
    }

    #[test]
    fn the_authority_must_be_owned_by_the_system() {
        assert!(authority_owner_accepted(0, None));
        assert!(authority_owner_accepted(998, Some(998)));
        assert!(!authority_owner_accepted(1000, Some(998)));
        assert!(!authority_owner_accepted(1000, None));
    }

    #[test]
    fn the_action_listing_is_searched_by_id() {
        let action = |id: &str| {
            let empty: HashMap<String, String> = HashMap::new();
            (
                id.to_string(),
                String::new(),
                String::new(),
                String::new(),
                String::new(),
                String::new(),
                0u32,
                0u32,
                0u32,
                empty,
            )
                .to_variant()
        };
        let listing = glib::Variant::array_from_iter_with_type(
            glib::VariantTy::new("(ssssssuuua{ss})").unwrap(),
            [
                action("org.example.other"),
                action("dev.paintedwolf.code.confirm-presence"),
            ],
        );
        assert!(lists_action(
            &listing,
            "dev.paintedwolf.code.confirm-presence"
        ));
        assert!(!lists_action(&listing, "org.example.absent"));
        let empty = glib::Variant::array_from_iter_with_type(
            glib::VariantTy::new("(ssssssuuua{ss})").unwrap(),
            std::iter::empty::<glib::Variant>(),
        );
        assert!(!lists_action(
            &empty,
            "dev.paintedwolf.code.confirm-presence"
        ));
    }

    #[test]
    fn the_packaged_action_is_named_for_the_app_identifier() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR"));
        let conf: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(root.join("tauri.conf.json")).unwrap())
                .unwrap();
        let identifier = conf["identifier"].as_str().unwrap();
        let policy_path = root.join(format!("../../packaging/linux/polkit/{identifier}.policy"));
        let policy = std::fs::read_to_string(&policy_path).unwrap();
        // Strip XML comments before parsing so commented-out actions or defaults cannot satisfy the check.
        let mut stripped = String::with_capacity(policy.len());
        let mut rest = policy.as_str();
        while let Some(start) = rest.find("<!--") {
            stripped.push_str(&rest[..start]);
            let end = rest[start + 4..]
                .find("-->")
                .expect("unterminated XML comment in polkit policy");
            rest = &rest[start + 4 + end + 3..];
        }
        stripped.push_str(rest);

        let expected_id = action_id(identifier);
        let mut actions = Vec::new();
        let mut cursor = stripped.as_str();
        while let Some(pos) = cursor.find("<action") {
            let after = &cursor[pos + "<action".len()..];
            if !after.starts_with(|c: char| c.is_ascii_whitespace() || c == '>') {
                cursor = after;
                continue;
            }
            let close = after
                .find("</action>")
                .expect("polkit <action> must close");
            actions.push(&after[..close]);
            cursor = &after[close + "</action>".len()..];
        }
        assert_eq!(
            actions.len(),
            1,
            "packaged polkit policy must declare exactly one <action>, found {}",
            actions.len()
        );
        let action_xml = actions[0];
        let open_end = action_xml
            .find('>')
            .expect("polkit <action> opening tag must close");
        let attrs = &action_xml[..open_end];
        assert_eq!(
            attrs.trim(),
            format!(r#"id="{expected_id}""#),
            "polkit <action> id must match app identifier"
        );
        let defaults_start = action_xml
            .find("<defaults>")
            .expect("polkit <action> must declare <defaults>");
        let defaults_rest = &action_xml[defaults_start + "<defaults>".len()..];
        let defaults_end = defaults_rest
            .find("</defaults>")
            .expect("polkit <defaults> must close");
        let defaults_xml = &defaults_rest[..defaults_end];
        assert!(
            !defaults_rest[defaults_end + "</defaults>".len()..].contains("<defaults>"),
            "polkit <action> must declare only one <defaults> block"
        );
        let extract_single_tag = |xml: &str, tag: &str| -> String {
            let open = format!("<{tag}>");
            let close = format!("</{tag}>");
            let mut values = Vec::new();
            let mut rem = xml;
            while let Some(s) = rem.find(&open) {
                let after = &rem[s + open.len()..];
                let e = after
                    .find(&close)
                    .unwrap_or_else(|| panic!("unclosed <{tag}> in polkit policy"));
                values.push(after[..e].trim().to_string());
                rem = &after[e + close.len()..];
            }
            assert_eq!(
                values.len(),
                1,
                "polkit <defaults> must contain exactly one <{tag}> element"
            );
            values.pop().unwrap()
        };
        assert_eq!(extract_single_tag(defaults_xml, "allow_any"), "auth_self");
        assert_eq!(
            extract_single_tag(defaults_xml, "allow_inactive"),
            "auth_self"
        );
        assert_eq!(
            extract_single_tag(defaults_xml, "allow_active"),
            "auth_self"
        );
        // The shell passes no details, so nothing in the message can be substituted.
        assert!(!action_xml.contains("$("));
    }

    #[test]
    fn the_check_carries_no_details() {
        let mut subject = HashMap::new();
        subject.insert("pid".to_string(), 42u32.to_variant());
        let parameters = check_parameters(
            subject.clone(),
            "dev.paintedwolf.code.confirm-presence",
            ALLOW_USER_INTERACTION,
            "c1",
        );
        assert!(parameters.is_type(glib::VariantTy::new("((sa{sv})sa{ss}us)").unwrap()));
        assert_eq!(parameters.child_value(2).n_children(), 0);
        assert_eq!(
            parameters.child_value(3).get::<u32>(),
            Some(ALLOW_USER_INTERACTION)
        );
        assert_eq!(parameters.child_value(4).str(), Some("c1"));
        let probe = check_parameters(
            subject,
            "dev.paintedwolf.code.confirm-presence",
            NO_USER_INTERACTION,
            "c2",
        );
        assert_eq!(probe.child_value(3).get::<u32>(), Some(NO_USER_INTERACTION));
    }

    #[test]
    fn authorization_results_are_read_from_the_reply_tuple() {
        let details: HashMap<String, String> = HashMap::new();
        let reply = ((true, false, details.clone()),).to_variant();
        assert_eq!(authorization_flags(&reply), Some((true, false)));
        let reply = ((false, true, details),).to_variant();
        assert_eq!(authorization_flags(&reply), Some((false, true)));
        assert_eq!(authorization_flags(&(("x",),).to_variant()), None);
    }

    #[test]
    fn root_is_a_known_user_and_nonsense_is_not() {
        assert_eq!(user_id("root"), Some(0));
        assert_eq!(user_id("no-such-user-painted-wolf"), None);
    }
}
