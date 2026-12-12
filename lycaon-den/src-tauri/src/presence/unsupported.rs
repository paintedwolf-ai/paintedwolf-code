//! Fallback user presence for operating systems without native confirmation.

use super::{ConfirmationChallenge, PresenceCommandError};

#[cfg_attr(
    all(
        test,
        any(target_os = "macos", target_os = "windows", target_os = "linux")
    ),
    allow(dead_code)
)]
pub(super) fn confirmation_refusal() -> Option<&'static str> {
    None
}

#[cfg_attr(
    all(
        test,
        any(target_os = "macos", target_os = "windows", target_os = "linux")
    ),
    allow(dead_code)
)]
pub(super) fn verify_user_presence(
    _window: &tauri::Window,
    _prompt: &str,
    _binding: &ConfirmationChallenge<'_>,
) -> Result<&'static str, PresenceCommandError> {
    unavailable_result()
}

pub(super) fn unavailable_result() -> Result<&'static str, PresenceCommandError> {
    Err(
        PresenceCommandError::unavailable("This operating system cannot confirm you.")
            .with_suggested_action(
                "Use the installed desktop app for values you gave Painted Wolf Code.",
            ),
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn unsupported_platform_reports_presence_unavailable() {
        assert_eq!(confirmation_refusal(), None);
        let error = unavailable_result().unwrap_err();
        assert_eq!(error.code, "presence_unavailable");
        assert_eq!(error.message, "This operating system cannot confirm you.");
        assert_eq!(
            error.suggested_action.as_deref(),
            Some("Use the installed desktop app for values you gave Painted Wolf Code.")
        );
    }
}
