//! Native panels accept the captured initiating window on macOS and Windows.
use super::{
    build_dialog_spec, choice_for_action, Choice, ConfirmationPrompt, DialogAction, DialogButton,
    DialogSpec,
};

#[cfg(any(target_os = "macos", test))]
const MACOS_FIRST_BUTTON_RETURN: isize = 1000;

#[cfg(any(target_os = "windows", test))]
const WINDOWS_BUTTON_BASE: i32 = 100;

#[cfg(any(target_os = "macos", test))]
fn macos_button_order(spec: &DialogSpec) -> Vec<DialogButton> {
    let mut ordered = Vec::with_capacity(spec.buttons.len());
    ordered.extend(spec.buttons.iter().copied().filter(|b| b.is_default));
    ordered.extend(spec.buttons.iter().copied().filter(|b| !b.is_default));
    ordered
}

#[cfg(any(target_os = "macos", test))]
fn choice_for_macos_response(
    ordered_buttons: &[DialogButton],
    response: isize,
    dont_ask_again: bool,
    prompt: &ConfirmationPrompt,
) -> Choice {
    let action = usize::try_from(response - MACOS_FIRST_BUTTON_RETURN)
        .ok()
        .and_then(|idx| ordered_buttons.get(idx))
        .map(|button| button.action)
        .unwrap_or(DialogAction::Cancel);
    choice_for_action(action, dont_ask_again, prompt)
}

#[cfg(any(target_os = "windows", test))]
fn choice_for_windows_button(
    buttons: &[DialogButton],
    button_id: i32,
    dont_ask_again: bool,
    prompt: &ConfirmationPrompt,
) -> Choice {
    let action = usize::try_from(button_id - WINDOWS_BUTTON_BASE)
        .ok()
        .and_then(|idx| buttons.get(idx))
        .map(|button| button.action)
        .unwrap_or(DialogAction::Cancel);
    choice_for_action(action, dont_ask_again, prompt)
}

#[cfg(target_os = "macos")]
pub(super) async fn show(
    parent: &tauri::WebviewWindow,
    prompt: &ConfirmationPrompt,
) -> Result<Choice, String> {
    use objc2_app_kit::{NSAlert, NSAlertStyle, NSControlStateValueOn, NSModalResponse, NSWindow};
    use objc2_foundation::{MainThreadMarker, NSString};

    let (send, receive) = tokio::sync::oneshot::channel();
    let owner = parent.clone();
    let prompt = prompt.clone();
    parent
        .run_on_main_thread(move || {
            let Some(mtm) = MainThreadMarker::new() else {
                let _ = send.send(Err(
                    "Exit confirmation could not run on the macOS main thread.".to_owned(),
                ));
                return;
            };
            let spec = build_dialog_spec(&prompt);
            let ordered_buttons = macos_button_order(&spec);
            let alert = NSAlert::new(mtm);
            alert.setAlertStyle(NSAlertStyle::Informational);
            alert.setMessageText(&NSString::from_str(spec.title));
            alert.setInformativeText(&NSString::from_str(&spec.description));
            for button in &ordered_buttons {
                let ns_button = alert.addButtonWithTitle(&NSString::from_str(button.label));
                if button.action == DialogAction::Cancel {
                    ns_button.setKeyEquivalent(&NSString::from_str("\u{1b}"));
                }
            }
            if let Some(label) = spec.dont_ask_again_label {
                alert.setShowsSuppressionButton(true);
                if let Some(checkbox) = alert.suppressionButton() {
                    checkbox.setTitle(&NSString::from_str(label));
                }
            }
            let ns_window = owner.ns_window().ok().and_then(|ptr| {
                // SAFETY: Tauri's `ns_window()` returns the live `NSWindow *` for `owner` on the main thread.
                unsafe { (ptr as *const NSWindow).as_ref() }
            });
            if let Some(window) = ns_window {
                let send_slot = std::cell::RefCell::new(Some(send));
                let alert_for_cb = alert.clone();
                let prompt_for_cb = prompt.clone();
                let handler = block2::RcBlock::new(move |response: NSModalResponse| {
                    let dont_ask_again = alert_for_cb
                        .suppressionButton()
                        .is_some_and(|b| b.state() == NSControlStateValueOn);
                    let choice = choice_for_macos_response(
                        &ordered_buttons,
                        response,
                        dont_ask_again,
                        &prompt_for_cb,
                    );
                    if let Some(tx) = send_slot.borrow_mut().take() {
                        let _ = tx.send(Ok(choice));
                    }
                });
                alert.beginSheetModalForWindow_completionHandler(window, Some(&handler));
            } else {
                let response = alert.runModal();
                let dont_ask_again = alert
                    .suppressionButton()
                    .is_some_and(|b| b.state() == NSControlStateValueOn);
                let choice = choice_for_macos_response(
                    &ordered_buttons,
                    response,
                    dont_ask_again,
                    &prompt,
                );
                let _ = send.send(Ok(choice));
            }
        })
        .map_err(|error| error.to_string())?;
    receive
        .await
        .map_err(|_| "Exit confirmation closed before returning its choice.".to_owned())?
}

#[cfg(target_os = "windows")]
pub(super) async fn show(
    parent: &tauri::WebviewWindow,
    prompt: &ConfirmationPrompt,
) -> Result<Choice, String> {
    use windows_sys::Win32::Foundation::HWND;
    use windows_sys::Win32::UI::Controls::{
        TaskDialogIndirect, TASKDIALOGCONFIG, TASKDIALOG_BUTTON, TDF_ALLOW_DIALOG_CANCELLATION,
    };

    fn to_wide(text: &str) -> Vec<u16> {
        text.encode_utf16().chain(std::iter::once(0)).collect()
    }

    let hwnd_raw = parent.hwnd().map(|h| h.0 as isize).unwrap_or(0);
    let prompt = prompt.clone();
    tokio::task::spawn_blocking(move || {
        let spec = build_dialog_spec(&prompt);
        let title_wide = to_wide(spec.title);
        let description_wide = to_wide(&spec.description);
        let button_wides: Vec<Vec<u16>> = spec.buttons.iter().map(|b| to_wide(b.label)).collect();
        let td_buttons: Vec<TASKDIALOG_BUTTON> = button_wides
            .iter()
            .enumerate()
            .map(|(idx, wide)| TASKDIALOG_BUTTON {
                nButtonID: WINDOWS_BUTTON_BASE + idx as i32,
                pszButtonText: wide.as_ptr(),
            })
            .collect();
        let default_id = spec
            .buttons
            .iter()
            .position(|b| b.is_default)
            .map(|idx| WINDOWS_BUTTON_BASE + idx as i32)
            .unwrap_or(WINDOWS_BUTTON_BASE);
        let verification_wide = spec.dont_ask_again_label.map(to_wide);

        // SAFETY: All pointers in `config` reference live stack/Vec buffers for the duration of `TaskDialogIndirect`.
        let mut config: TASKDIALOGCONFIG = unsafe { std::mem::zeroed() };
        config.cbSize = std::mem::size_of::<TASKDIALOGCONFIG>() as u32;
        config.hwndParent = hwnd_raw as HWND;
        config.dwFlags = TDF_ALLOW_DIALOG_CANCELLATION;
        config.pszWindowTitle = title_wide.as_ptr();
        config.pszMainInstruction = title_wide.as_ptr();
        config.pszContent = description_wide.as_ptr();
        config.cButtons = td_buttons.len() as u32;
        config.pButtons = td_buttons.as_ptr();
        config.nDefaultButton = default_id;
        if let Some(ref wide) = verification_wide {
            config.pszVerificationText = wide.as_ptr();
        }

        let mut clicked_button: i32 = 0;
        let mut verification_checked: i32 = 0;
        let hr = unsafe {
            TaskDialogIndirect(
                &config,
                &mut clicked_button,
                std::ptr::null_mut(),
                &mut verification_checked,
            )
        };
        if hr < 0 {
            return Err(format!(
                "Exit confirmation task dialog failed with HRESULT 0x{:08x}.",
                hr as u32
            ));
        }
        Ok(choice_for_windows_button(
            &spec.buttons,
            clicked_button,
            verification_checked != 0,
            &prompt,
        ))
    })
    .await
    .map_err(|_| "Exit confirmation closed before returning its choice.".to_owned())?
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::app_exit::confirmation::{
        plan_confirmation, BackgroundCommandFact, WorkFacts, CANCEL, DONT_ASK_AGAIN, KEEP_WORKING,
        OPEN_RUNNING, QUIT,
    };

    #[test]
    fn background_prompt_offers_open_running_and_dont_ask_again_on_macos_and_windows() {
        let facts = WorkFacts {
            active_work_count: 1,
            background_processes: vec![BackgroundCommandFact {
                project_id: "proj-1".into(),
                command: "npm run dev".into(),
                ..Default::default()
            }],
        };
        let prompt = plan_confirmation(Ok(&facts), false).expect("background warning");
        let spec = build_dialog_spec(&prompt);
        let labels: Vec<&str> = spec.buttons.iter().map(|b| b.label).collect();
        assert_eq!(labels, vec![QUIT, OPEN_RUNNING, CANCEL]);
        assert_eq!(spec.dont_ask_again_label, Some(DONT_ASK_AGAIN));

        // macOS places the safe default button first for NSAlertFirstButtonReturn.
        let mac_buttons = macos_button_order(&spec);
        let mac_labels: Vec<&str> = mac_buttons.iter().map(|b| b.label).collect();
        assert_eq!(mac_labels, vec![CANCEL, QUIT, OPEN_RUNNING]);
        assert_eq!(
            choice_for_macos_response(&mac_buttons, MACOS_FIRST_BUTTON_RETURN, false, &prompt),
            Choice::KeepWorking
        );
        assert_eq!(
            choice_for_macos_response(&mac_buttons, MACOS_FIRST_BUTTON_RETURN + 1, false, &prompt),
            Choice::Quit { dont_ask_again: false }
        );
        assert_eq!(
            choice_for_macos_response(&mac_buttons, MACOS_FIRST_BUTTON_RETURN + 1, true, &prompt),
            Choice::Quit { dont_ask_again: true }
        );
        assert_eq!(
            choice_for_macos_response(&mac_buttons, MACOS_FIRST_BUTTON_RETURN + 2, false, &prompt),
            Choice::OpenRunning
        );

        // Windows TaskDialogIndirect maps button IDs and verification checkbox.
        assert_eq!(
            choice_for_windows_button(&spec.buttons, WINDOWS_BUTTON_BASE, false, &prompt),
            Choice::Quit { dont_ask_again: false }
        );
        assert_eq!(
            choice_for_windows_button(&spec.buttons, WINDOWS_BUTTON_BASE, true, &prompt),
            Choice::Quit { dont_ask_again: true }
        );
        assert_eq!(
            choice_for_windows_button(&spec.buttons, WINDOWS_BUTTON_BASE + 1, false, &prompt),
            Choice::OpenRunning
        );
        assert_eq!(
            choice_for_windows_button(&spec.buttons, WINDOWS_BUTTON_BASE + 2, false, &prompt),
            Choice::KeepWorking
        );
        // Escape / close button (IDCANCEL = 2) keeps working.
        assert_eq!(
            choice_for_windows_button(&spec.buttons, 2, true, &prompt),
            Choice::KeepWorking
        );
    }

    #[test]
    fn foreground_only_prompt_omits_open_running_and_dont_ask_again() {
        let facts = WorkFacts {
            active_work_count: 1,
            background_processes: vec![BackgroundCommandFact {
                project_id: "proj-1".into(),
                ..Default::default()
            }],
        };
        let prompt = plan_confirmation(Ok(&facts), true).expect("foreground warning");
        let spec = build_dialog_spec(&prompt);
        let labels: Vec<&str> = spec.buttons.iter().map(|b| b.label).collect();
        assert_eq!(labels, vec![QUIT, KEEP_WORKING]);
        assert_eq!(spec.dont_ask_again_label, None);

        let mac_buttons = macos_button_order(&spec);
        assert_eq!(
            choice_for_macos_response(&mac_buttons, MACOS_FIRST_BUTTON_RETURN + 1, true, &prompt),
            Choice::Quit { dont_ask_again: false }
        );
        assert_eq!(
            choice_for_windows_button(&spec.buttons, WINDOWS_BUTTON_BASE, true, &prompt),
            Choice::Quit { dont_ask_again: false }
        );
    }
}
