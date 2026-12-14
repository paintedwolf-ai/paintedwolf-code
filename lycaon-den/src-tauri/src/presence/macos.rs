//! Native macOS user presence via LocalAuthentication.

use std::sync::mpsc;
use std::time::Duration;

use block2::RcBlock;
use objc2::runtime::Bool;
use objc2_foundation::{NSError, NSString};
use objc2_local_authentication::{LAContext, LAPolicy};

use super::{ConfirmationChallenge, PresenceCommandError};

const AUTHENTICATOR_MACOS: &str = "macos_user_presence";
const PROMPT_TIMEOUT: Duration = Duration::from_secs(120);

pub(super) fn confirmation_refusal() -> Option<&'static str> {
    None
}

pub(super) fn verify_user_presence(
    _window: &tauri::Window,
    prompt: &str,
    _binding: &ConfirmationChallenge<'_>,
) -> Result<&'static str, PresenceCommandError> {
    let context = unsafe { LAContext::new() };
    unsafe { context.canEvaluatePolicy_error(LAPolicy::DeviceOwnerAuthentication) }.map_err(
        |_| {
            PresenceCommandError::unavailable(
                "Set up Touch ID or a login password so this Mac can confirm you.",
            )
            .with_suggested_action(
                "Set up Touch ID or a login password in System Settings, then try again.",
            )
        },
    )?;
    let reason = NSString::from_str(prompt);
    let (tx, rx) = mpsc::channel();
    let reply = RcBlock::new(move |success: Bool, _error: *mut NSError| {
        let _ = tx.send(success.as_bool());
    });
    unsafe {
        context.evaluatePolicy_localizedReason_reply(
            LAPolicy::DeviceOwnerAuthentication,
            &reason,
            &reply,
        )
    };
    let result = rx.recv_timeout(PROMPT_TIMEOUT);
    if result.is_err() {
        unsafe { context.invalidate() };
    }
    evaluation_result(result)
}

fn evaluation_result(
    result: Result<bool, mpsc::RecvTimeoutError>,
) -> Result<&'static str, PresenceCommandError> {
    match result {
        Ok(true) => Ok(AUTHENTICATOR_MACOS),
        Ok(false) => Err(PresenceCommandError::denied(
            "Authentication was canceled or did not succeed.",
        )),
        Err(_) => Err(PresenceCommandError::denied(
            "Authentication did not finish in time.",
        )),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn evaluation_outcomes_map_authorization_cancellation_and_timeout() {
        assert_eq!(confirmation_refusal(), None);
        assert_eq!(evaluation_result(Ok(true)).unwrap(), AUTHENTICATOR_MACOS);

        let denied = evaluation_result(Ok(false)).unwrap_err();
        assert_eq!(denied.code, "presence_denied");
        assert_eq!(
            denied.message,
            "Authentication was canceled or did not succeed."
        );

        let timed_out = evaluation_result(Err(mpsc::RecvTimeoutError::Timeout)).unwrap_err();
        assert_eq!(timed_out.code, "presence_denied");
        assert_eq!(timed_out.message, "Authentication did not finish in time.");
    }
}
