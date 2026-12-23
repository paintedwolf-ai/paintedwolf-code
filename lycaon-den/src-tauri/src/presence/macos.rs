//! Native macOS user presence via LocalAuthentication.

use std::sync::mpsc;
use std::time::Duration;

use block2::RcBlock;
use objc2::runtime::Bool;
use objc2_foundation::{NSError, NSString};
use objc2_local_authentication::{LAContext, LAError, LAPolicy};

use super::{ConfirmationChallenge, PresenceCommandError, PresenceDenial};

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
    let reply = RcBlock::new(move |success: Bool, error: *mut NSError| {
        // SAFETY: LocalAuthentication passes null or a valid error for the reply's duration.
        let failure = unsafe { error.as_ref() }.map(|error| LAError(error.code()));
        let _ = tx.send(if success.as_bool() {
            Ok(())
        } else {
            Err(failure)
        });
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
    evaluation_result(result).map_err(PresenceCommandError::denied)
}

/// Maps the LocalAuthentication reply, or its absence within the prompt window.
fn evaluation_result(
    result: Result<Result<(), Option<LAError>>, mpsc::RecvTimeoutError>,
) -> Result<&'static str, PresenceDenial> {
    match result {
        Ok(Ok(())) => Ok(AUTHENTICATOR_MACOS),
        Ok(Err(Some(LAError::UserCancel | LAError::SystemCancel | LAError::AppCancel))) => {
            Err(PresenceDenial::Canceled)
        }
        Ok(Err(Some(LAError::AuthenticationFailed))) => Err(PresenceDenial::NotRecognized),
        Ok(Err(_)) => Err(PresenceDenial::NotConfirmed),
        Err(_) => Err(PresenceDenial::TimedOut),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn evaluation_outcomes_map_authorization_cancellation_and_timeout() {
        assert_eq!(confirmation_refusal(), None);
        assert_eq!(evaluation_result(Ok(Ok(()))).unwrap(), AUTHENTICATOR_MACOS);

        for (reply, denial) in [
            (Some(LAError::UserCancel), PresenceDenial::Canceled),
            (Some(LAError::SystemCancel), PresenceDenial::Canceled),
            (Some(LAError::AppCancel), PresenceDenial::Canceled),
            (
                Some(LAError::AuthenticationFailed),
                PresenceDenial::NotRecognized,
            ),
            (Some(LAError::PasscodeNotSet), PresenceDenial::NotConfirmed),
            (None, PresenceDenial::NotConfirmed),
        ] {
            assert_eq!(evaluation_result(Ok(Err(reply))), Err(denial));
        }
        assert_eq!(
            evaluation_result(Err(mpsc::RecvTimeoutError::Timeout)),
            Err(PresenceDenial::TimedOut)
        );
    }
}
