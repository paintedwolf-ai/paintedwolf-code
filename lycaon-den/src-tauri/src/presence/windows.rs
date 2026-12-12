//! Native Windows user presence via Windows Hello.

use windows::core::{factory, HSTRING};
use windows::Foundation::IAsyncOperation;
use windows::Security::Credentials::UI::{UserConsentVerificationResult, UserConsentVerifier};
use windows::Win32::System::WinRT::IUserConsentVerifierInterop;

use super::{ConfirmationChallenge, PresenceCommandError};

pub(super) fn confirmation_refusal() -> Option<&'static str> {
    None
}

pub(super) fn verify_user_presence(
    window: &tauri::Window,
    prompt: &str,
    _binding: &ConfirmationChallenge<'_>,
) -> Result<&'static str, PresenceCommandError> {
    let hello_action =
        || "Set up Windows Hello in Windows Settings, restart the app, and try again.";
    let _apartment = windows::core::initialize_mta().map_err(|_| {
        PresenceCommandError::unavailable("Windows Hello could not be initialized.")
            .with_suggested_action(hello_action())
    })?;
    let interop = factory::<UserConsentVerifier, IUserConsentVerifierInterop>().map_err(|_| {
        PresenceCommandError::unavailable("Windows Hello is not available on this device.")
            .with_suggested_action(hello_action())
    })?;
    let hwnd = window.hwnd().map_err(|_| {
        PresenceCommandError::unavailable(
            "The current app window cannot host a Windows Hello prompt.",
        )
        .with_suggested_action("Close other app windows, reopen this one, and try again.")
    })?;
    let operation: IAsyncOperation<UserConsentVerificationResult> =
        unsafe { interop.RequestVerificationForWindowAsync(hwnd, &HSTRING::from(prompt)) }
            .map_err(|_| {
                PresenceCommandError::unavailable("Windows Hello could not start.")
                    .with_suggested_action(hello_action())
            })?;
    match operation.get() {
        Ok(result) if result == UserConsentVerificationResult::Verified => {
            Ok("windows_user_presence")
        }
        Ok(_) => Err(PresenceCommandError::denied(
            "Windows Hello was canceled or did not succeed.",
        )),
        Err(_) => Err(PresenceCommandError::denied(
            "Windows Hello could not confirm you.",
        )),
    }
}
