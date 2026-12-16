//! Native Windows user presence via Windows Hello.

use windows::core::{factory, HSTRING};
use windows::Security::Credentials::UI::{UserConsentVerificationResult, UserConsentVerifier};
use windows::Win32::Foundation::HWND;
use windows::Win32::System::WinRT::{
    IUserConsentVerifierInterop, RoInitialize, RoUninitialize, RO_INIT_MULTITHREADED,
};
use windows_future::IAsyncOperation;

use super::{ConfirmationChallenge, PresenceCommandError, PresenceDenial};

struct MtaGuard;

impl MtaGuard {
    fn enter() -> windows::core::Result<Self> {
        unsafe { RoInitialize(RO_INIT_MULTITHREADED) }.map(|()| Self)
    }
}

impl Drop for MtaGuard {
    fn drop(&mut self) {
        unsafe { RoUninitialize() };
    }
}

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
    // Keep the MTA guard declared first so COM objects release before RoUninitialize.
    let _apartment = MtaGuard::enter().map_err(|_| {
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
    let operation: IAsyncOperation<UserConsentVerificationResult> = unsafe {
        interop.RequestVerificationForWindowAsync(HWND(hwnd.0 as _), &HSTRING::from(prompt))
    }
    .map_err(|_| {
        PresenceCommandError::unavailable("Windows Hello could not start.")
            .with_suggested_action(hello_action())
    })?;
    match operation.join() {
        Ok(result) if result == UserConsentVerificationResult::Verified => {
            Ok("windows_user_presence")
        }
        Ok(result) if result == UserConsentVerificationResult::Canceled => {
            Err(PresenceCommandError::denied(PresenceDenial::Canceled))
        }
        Ok(result) if result == UserConsentVerificationResult::RetriesExhausted => {
            Err(PresenceCommandError::denied(PresenceDenial::NotRecognized))
        }
        Ok(result) if result == UserConsentVerificationResult::DisabledByPolicy => {
            Err(PresenceCommandError::denied(PresenceDenial::PolicyRefused))
        }
        Ok(_) | Err(_) => Err(PresenceCommandError::denied(PresenceDenial::NotConfirmed)),
    }
}
