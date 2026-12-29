//! Native panels accept the captured initiating window on macOS and Windows.
use super::{
    build_dialog_spec, choice_for_action, Choice, ConfirmationPrompt, DialogAction, DialogButton,
    DialogSpec,
};

#[cfg(any(target_os = "macos", test))]
const MACOS_FIRST_BUTTON_RETURN: isize = 1000;

#[cfg(any(target_os = "macos", test))]
const MACOS_KEYCODE_ESCAPE: u16 = 53;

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
fn is_plain_escape_key(key_code: u16, modifier_flags: usize) -> bool {
    // Reject Escape with Command (1<<20), Control (1<<18), or Option (1<<19).
    const DISALLOWED_MODIFIERS: usize = (1 << 18) | (1 << 19) | (1 << 20);
    key_code == MACOS_KEYCODE_ESCAPE && (modifier_flags & DISALLOWED_MODIFIERS) == 0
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
fn build_macos_alert(
    mtm: objc2_foundation::MainThreadMarker,
    spec: &DialogSpec,
) -> (
    objc2::rc::Retained<objc2_app_kit::NSAlert>,
    Vec<DialogButton>,
    Option<objc2::rc::Retained<objc2_app_kit::NSButton>>,
) {
    use objc2_app_kit::{NSAlert, NSAlertStyle};
    use objc2_foundation::NSString;

    let ordered_buttons = macos_button_order(spec);
    let alert = NSAlert::new(mtm);
    alert.setAlertStyle(NSAlertStyle::Informational);
    alert.setMessageText(&NSString::from_str(spec.title));
    alert.setInformativeText(&NSString::from_str(&spec.description));
    let mut cancel_button = None;
    for button in &ordered_buttons {
        let ns_button = alert.addButtonWithTitle(&NSString::from_str(button.label));
        // Keep the first (default Cancel) button's native Return ("\r") key equivalent;
        // Escape is routed to `cancel_button` separately so both Return and Escape keep working.
        if button.action == DialogAction::Cancel {
            cancel_button = Some(ns_button);
        }
    }
    if let Some(label) = spec.dont_ask_again_label {
        alert.setShowsSuppressionButton(true);
        if let Some(checkbox) = alert.suppressionButton() {
            checkbox.setTitle(&NSString::from_str(label));
        }
    }
    (alert, ordered_buttons, cancel_button)
}

#[cfg(target_os = "macos")]
fn install_escape_monitor(
    mtm: objc2_foundation::MainThreadMarker,
    alert: &objc2_app_kit::NSAlert,
    cancel_button: Option<objc2::rc::Retained<objc2_app_kit::NSButton>>,
) -> Option<objc2::rc::Retained<objc2::runtime::AnyObject>> {
    use objc2_app_kit::{NSEvent, NSEventMask};
    use std::ptr::NonNull;

    let cancel_button = cancel_button?;
    let alert_window = alert.window();
    let block = block2::RcBlock::new(move |event: NonNull<NSEvent>| -> *mut NSEvent {
        // SAFETY: AppKit passes a valid non-null `NSEvent` pointer to the local monitor handler on the main thread.
        let event_ref = unsafe { event.as_ref() };
        let on_alert_window = event_ref
            .window(mtm)
            .is_some_and(|w| &*w == &*alert_window);
        if on_alert_window && is_plain_escape_key(event_ref.keyCode(), event_ref.modifierFlags().0)
        {
            // SAFETY: `cancel_button` is a live `NSButton` on the main thread.
            unsafe { cancel_button.performClick(None) };
            return std::ptr::null_mut();
        }
        event.as_ptr()
    });
    // SAFETY: `block` is a valid local event monitor block installed and later removed on the main thread.
    unsafe { NSEvent::addLocalMonitorForEventsMatchingMask_handler(NSEventMask::KeyDown, &block) }
}

#[cfg(target_os = "macos")]
pub(super) async fn show(
    parent: &tauri::WebviewWindow,
    prompt: &ConfirmationPrompt,
) -> Result<Choice, String> {
    use objc2_app_kit::{NSControlStateValueOn, NSEvent, NSModalResponse, NSWindow};
    use objc2_foundation::MainThreadMarker;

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
            let (alert, ordered_buttons, cancel_button) = build_macos_alert(mtm, &spec);
            let escape_monitor = install_escape_monitor(mtm, &alert, cancel_button);
            let ns_window = owner.ns_window().ok().and_then(|ptr| {
                // SAFETY: Tauri's `ns_window()` returns the live `NSWindow *` for `owner` on the main thread.
                unsafe { (ptr as *const NSWindow).as_ref() }
            });
            if let Some(window) = ns_window {
                let send_slot = std::cell::RefCell::new(Some(send));
                let monitor_slot = std::cell::RefCell::new(escape_monitor);
                let alert_for_cb = alert.clone();
                let prompt_for_cb = prompt.clone();
                let handler = block2::RcBlock::new(move |response: NSModalResponse| {
                    if let Some(monitor) = monitor_slot.borrow_mut().take() {
                        // SAFETY: `monitor` was returned by `addLocalMonitorForEventsMatchingMask_handler`.
                        unsafe { NSEvent::removeMonitor(&monitor) };
                    }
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
                if let Some(monitor) = escape_monitor {
                    // SAFETY: `monitor` was returned by `addLocalMonitorForEventsMatchingMask_handler`.
                    unsafe { NSEvent::removeMonitor(&monitor) };
                }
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
    use windows_sys::core::{BOOL, HRESULT};
    use windows_sys::Win32::Foundation::HWND;
    use windows_sys::Win32::System::LibraryLoader::{GetProcAddress, LoadLibraryW};
    use windows_sys::Win32::UI::Controls::{
        TASKDIALOGCONFIG, TASKDIALOG_BUTTON, TDF_ALLOW_DIALOG_CANCELLATION,
    };

    type TaskDialogIndirectFn = unsafe extern "system" fn(
        *const TASKDIALOGCONFIG,
        *mut i32,
        *mut i32,
        *mut BOOL,
    ) -> HRESULT;

    fn to_wide(text: &str) -> Vec<u16> {
        text.encode_utf16().chain(std::iter::once(0)).collect()
    }

    let hwnd_raw = parent.hwnd().map(|h| h.0 as isize).unwrap_or(0);
    let prompt = prompt.clone();
    tokio::task::spawn_blocking(move || {
        // Resolve TaskDialogIndirect dynamically so binaries without a ComCtl32 v6 manifest
        // (such as test executables) never fail at process startup.
        let comctl32 = to_wide("comctl32.dll");
        // SAFETY: `comctl32` is a NUL-terminated UTF-16 string.
        let module = unsafe { LoadLibraryW(comctl32.as_ptr()) };
        if module.is_null() {
            return Err("Exit confirmation could not load comctl32.dll.".to_owned());
        }
        // SAFETY: `module` is a valid loaded HMODULE and symbol name is NUL-terminated ASCII.
        let proc = unsafe { GetProcAddress(module, b"TaskDialogIndirect\0".as_ptr()) };
        let Some(proc) = proc else {
            return Err(
                "Exit confirmation requires Common Controls v6 (TaskDialogIndirect unavailable)."
                    .to_owned(),
            );
        };
        // SAFETY: `TaskDialogIndirect` in comctl32.dll v6 matches `TaskDialogIndirectFn`.
        let task_dialog_indirect: TaskDialogIndirectFn = unsafe { std::mem::transmute(proc) };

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
        let mut verification_checked: BOOL = 0;
        let hr = unsafe {
            task_dialog_indirect(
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
        assert!(is_plain_escape_key(MACOS_KEYCODE_ESCAPE, 0));
        assert!(!is_plain_escape_key(MACOS_KEYCODE_ESCAPE, 1 << 20));
        assert!(!is_plain_escape_key(36, 0));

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

    #[cfg(target_os = "macos")]
    #[test]
    fn macos_nsalert_keeps_return_default_on_cancel_and_offers_open_running_and_checkbox() {
        if std::env::var("PW_MACOS_NSALERT_FIXTURE").as_deref() != Ok("1") {
            let exe = std::env::current_exe().expect("current test exe");
            let output = std::process::Command::new(exe)
                .args([
                    "--exact",
                    "app_exit::confirmation::dialog::tests::macos_nsalert_keeps_return_default_on_cancel_and_offers_open_running_and_checkbox",
                    "--test-threads=1",
                    "--nocapture",
                ])
                .env("PW_MACOS_NSALERT_FIXTURE", "1")
                .output()
                .expect("run macOS NSAlert main-thread fixture");
            let stdout = String::from_utf8_lossy(&output.stdout);
            assert!(
                output.status.success(),
                "macOS NSAlert fixture failed:\nstdout:\n{stdout}\nstderr:\n{}",
                String::from_utf8_lossy(&output.stderr)
            );
            assert!(
                stdout.contains("1 passed; 0 failed"),
                "macOS NSAlert child must execute 1 test (not 0), got:\n{stdout}"
            );
            return;
        }

        let mtm = objc2_foundation::MainThreadMarker::new()
            .expect("single-threaded fixture must run on macOS main thread");
        let facts = WorkFacts {
            active_work_count: 1,
            background_processes: vec![BackgroundCommandFact {
                project_id: "proj-1".into(),
                command: "npm run dev".into(),
                ..Default::default()
            }],
        };

        let bg_prompt = plan_confirmation(Ok(&facts), false).expect("background warning");
        let bg_spec = build_dialog_spec(&bg_prompt);
        let (bg_alert, _, bg_cancel) = build_macos_alert(mtm, &bg_spec);
        let bg_buttons = bg_alert.buttons();
        let bg_titles: Vec<String> = (0..bg_buttons.count())
            .map(|i| bg_buttons.objectAtIndex(i).title().to_string())
            .collect();
        assert_eq!(bg_titles, vec![CANCEL, QUIT, OPEN_RUNNING]);
        assert_eq!(
            bg_buttons.objectAtIndex(0).keyEquivalent().to_string(),
            "\r",
            "default Cancel button must retain Return key equivalent"
        );
        assert!(bg_cancel.is_some());
        assert!(bg_alert.showsSuppressionButton());
        assert_eq!(
            bg_alert
                .suppressionButton()
                .expect("suppression checkbox")
                .title()
                .to_string(),
            DONT_ASK_AGAIN
        );

        let fg_prompt = plan_confirmation(Ok(&facts), true).expect("foreground warning");
        let fg_spec = build_dialog_spec(&fg_prompt);
        let (fg_alert, _, fg_cancel) = build_macos_alert(mtm, &fg_spec);
        let fg_buttons = fg_alert.buttons();
        let fg_titles: Vec<String> = (0..fg_buttons.count())
            .map(|i| fg_buttons.objectAtIndex(i).title().to_string())
            .collect();
        assert_eq!(fg_titles, vec![KEEP_WORKING, QUIT]);
        assert_eq!(
            fg_buttons.objectAtIndex(0).keyEquivalent().to_string(),
            "\r",
            "default Keep working button must retain Return key equivalent"
        );
        assert!(fg_cancel.is_some());
        assert!(!fg_alert.showsSuppressionButton());
    }
}
