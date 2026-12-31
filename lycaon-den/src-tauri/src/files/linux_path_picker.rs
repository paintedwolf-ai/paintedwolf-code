//! Linux native chooser: prefers the desktop-owned `org.freedesktop.portal.FileChooser`
//! (launched via the broker outside `pw-launch`'s Landlock domain so `glycin`'s
//! real `bwrap` decoder sandbox works natively), with in-process GTK3 fallback
//! only outside `pw-launch`'s Landlock domain.
use gtk::{prelude::*, ResponseType};
use std::cell::Cell;
use std::path::PathBuf;
use std::rc::Rc;
use std::sync::mpsc;
use super::linux_portal_picker::{self, PortalManyOutcome, PortalOutcome};
use super::pick_path::{observe_selection, valid_selection, PathPickError, PickFilter, PickOptions, PickTarget, PortalNotice};
use super::picked_file::{observe_choice, SaveTarget};
type Selection = Option<SaveTarget>;

/// Runs the desktop-owned portal chooser first; falls back to in-process GTK3
/// only when outside `pw-launch`'s Landlock domain and no portal is available.
pub(super) fn pick(window: &tauri::WebviewWindow, options: PickOptions) -> Result<Selection, PathPickError> {
    match linux_portal_picker::pick(window, &options) {
        PortalOutcome::Selected(path) => return Ok(observe_selection(path)?),
        PortalOutcome::Error(message) | PortalOutcome::Disconnected(message) => {
            return Err(message.into())
        }
        PortalOutcome::Denied => return Err(PathPickError::Portal { code: PortalNotice::FileChooserDenied }),
        PortalOutcome::Unavailable => {
            if crate::protected_launch::broker().is_some() {
                return Err(PathPickError::Portal { code: PortalNotice::FileChooserUnavailable });
            }
        }
    }
    pick_in_process(window, options).map_err(PathPickError::from)
}

/// Multi-file variant of `pick`: prefers the desktop-owned portal chooser with
/// `multiple = true`, failing closed under `pw-launch` if unavailable.
pub(super) fn pick_many(
    window: &tauri::WebviewWindow,
    title: String,
    filter: Option<PickFilter>,
) -> Result<Vec<PathBuf>, String> {
    match linux_portal_picker::pick_many(window, &title, filter.as_ref()) {
        PortalManyOutcome::Selected(paths) => return Ok(paths),
        PortalManyOutcome::Error(message) => return Err(message),
        PortalManyOutcome::Unavailable(reason) => {
            if crate::protected_launch::broker().is_some() {
                return Err(format!(
                    "The desktop file chooser portal is unavailable ({reason}). Ensure xdg-desktop-portal and a desktop portal backend are running."
                ));
            }
        }
    }
    pick_many_in_process(window, title, filter)
}

fn pick_many_in_process(
    window: &tauri::WebviewWindow,
    title: String,
    filter: Option<PickFilter>,
) -> Result<Vec<PathBuf>, String> {
    let (send, receive) = mpsc::channel();
    let target = window.clone();
    window
        .run_on_main_thread(move || {
            let parent = match target.gtk_window() {
                Ok(parent) => parent,
                Err(error) => {
                    let _ = send.send(Err(error.to_string()));
                    return;
                }
            };
            show_many(parent.upcast_ref(), title, filter, send);
        })
        .map_err(|error| error.to_string())?;
    receive
        .recv()
        .map_err(|_| "The file chooser window closed".to_owned())?
}

fn show_many(
    parent: &gtk::Window,
    title: String,
    filter: Option<PickFilter>,
    send: mpsc::Sender<Result<Vec<PathBuf>, String>>,
) {
    let dialog = gtk::Dialog::builder()
        .title(title.as_str())
        .transient_for(parent)
        .modal(true)
        .destroy_with_parent(true)
        .use_header_bar(0)
        .build();
    dialog.add_buttons(&[("Cancel", ResponseType::Cancel), ("Open", ResponseType::Accept)]);
    dialog.set_default_response(ResponseType::Accept);
    let chooser = gtk::FileChooserWidget::new(gtk::FileChooserAction::Open);
    chooser.set_local_only(true);
    chooser.set_select_multiple(true);
    if let Some(filter) = filter {
        let selected = gtk::FileFilter::new();
        selected.set_name(Some(&filter.name));
        for extension in &filter.extensions {
            selected.add_pattern(&format!("*.{extension}"));
        }
        chooser.add_filter(selected);
    }
    let viewport = gtk::ScrolledWindow::new(gtk::Adjustment::NONE, gtk::Adjustment::NONE);
    viewport.set_policy(gtk::PolicyType::Automatic, gtk::PolicyType::Automatic);
    viewport.set_min_content_width(0);
    viewport.set_min_content_height(0);
    viewport.set_propagate_natural_width(false);
    viewport.set_propagate_natural_height(false);
    viewport.add(&chooser);
    dialog.content_area().pack_start(&viewport, true, true, 0);
    let display = WidgetExt::display(parent);
    let monitor = parent
        .window()
        .and_then(|surface| display.monitor_at_window(&surface))
        .or_else(|| display.primary_monitor());
    let (width, height) = monitor
        .map(|monitor| {
            let area = monitor.workarea();
            dimensions(area.width(), area.height())
        })
        .unwrap_or((464, 336));
    dialog.set_default_size(width, height);
    let selected = chooser.clone();
    let reply = send.clone();
    dialog.connect_response(move |dialog, response| {
        if response == ResponseType::Accept {
            let paths: Vec<PathBuf> = selected
                .filenames()
                .into_iter()
                .filter(|path| valid_selection(path, Some(super::picked_file::GrantMode::Read)))
                .collect();
            if paths.is_empty() {
                return;
            }
            let _ = reply.send(Ok(paths));
        } else {
            let _ = reply.send(Ok(Vec::new()));
        }
        unsafe {
            dialog.destroy();
        }
    });
    dialog.connect_destroy(move |_| {
        let _ = send.send(Ok(Vec::new()));
    });
    let weak_dialog = dialog.downgrade();
    chooser.connect_file_activated(move |_| {
        if let Some(dialog) = weak_dialog.upgrade() {
            dialog.response(ResponseType::Accept);
        }
    });
    dialog.show_all();
}

/// This worker waits for GTK response signals without nesting the shell's loop.
fn pick_in_process(window: &tauri::WebviewWindow, options: PickOptions) -> Result<Selection, String> {
    let (send, receive) = mpsc::channel();
    let target = window.clone();
    window
        .run_on_main_thread(move || {
            let parent = match target.gtk_window() {
                Ok(parent) => parent,
                Err(error) => {
                    let _ = send.send(Err(error.to_string()));
                    return;
                }
            };
            show(parent.upcast_ref(), options, send);
        })
        .map_err(|error| error.to_string())?;
    receive
        .recv()
        .map_err(|_| "The file chooser window closed".to_owned())?
}

fn dimensions(width: i32, height: i32) -> (i32, i32) {
    (760.min((width - 48).max(1)), 560.min((height - 48).max(1)))
}

/// The chooser dialog and the widget whose selection it returns.
struct Shown {
    #[cfg_attr(not(test), allow(dead_code))]
    dialog: gtk::Dialog,
    #[cfg_attr(not(test), allow(dead_code))]
    chooser: gtk::FileChooserWidget,
}

fn show(
    parent: &gtk::Window,
    options: PickOptions,
    send: mpsc::Sender<Result<Selection, String>>,
) -> Shown {
    // Keep actions in the bottom action area. A header containing both actions
    // and a long title can itself exceed a small monitor's logical width.
    let dialog = gtk::Dialog::builder()
        .title(options.title.as_str())
        .transient_for(parent)
        .modal(true)
        .destroy_with_parent(true)
        .use_header_bar(0)
        .build();
    let mode = options.target.grant_mode();
    let (action, accept) = match &options.target {
        PickTarget::Folder => (gtk::FileChooserAction::SelectFolder, "Open"),
        PickTarget::File { .. } => (gtk::FileChooserAction::Open, "Open"),
        PickTarget::Save { .. } => (gtk::FileChooserAction::Save, "Save"),
    };
    dialog.add_buttons(&[("Cancel", ResponseType::Cancel), (accept, ResponseType::Accept)]);
    dialog.set_default_response(ResponseType::Accept);
    let chooser = gtk::FileChooserWidget::new(action);
    chooser.set_local_only(true);
    chooser.set_select_multiple(false);
    match &options.target {
        PickTarget::Save { file_name } => {
            chooser.set_current_name(file_name);
            chooser.set_do_overwrite_confirmation(true);
        },
        PickTarget::File { filter: Some(filter) } => {
            let selected = gtk::FileFilter::new();
            selected.set_name(Some(&filter.name));
            for extension in &filter.extensions { selected.add_pattern(&format!("*.{extension}")); }
            chooser.add_filter(selected);
        },
        _ => {},
    }
    let viewport = gtk::ScrolledWindow::new(gtk::Adjustment::NONE, gtk::Adjustment::NONE);
    viewport.set_policy(gtk::PolicyType::Automatic, gtk::PolicyType::Automatic);
    viewport.set_min_content_width(0);
    viewport.set_min_content_height(0);
    viewport.set_propagate_natural_width(false);
    viewport.set_propagate_natural_height(false);
    viewport.add(&chooser);
    dialog.content_area().pack_start(&viewport, true, true, 0);
    let display = WidgetExt::display(parent);
    let monitor = parent
        .window()
        .and_then(|surface| display.monitor_at_window(&surface))
        .or_else(|| display.primary_monitor());
    let (width, height) = monitor
        .map(|monitor| {
            let area = monitor.workarea();
            dimensions(area.width(), area.height())
        })
        .unwrap_or((464, 336));
    dialog.set_default_size(width, height);
    let selected = chooser.clone();
    let reply = send.clone();
    let is_save = matches!(options.target, PickTarget::Save { .. });
    let confirming = Rc::new(Cell::new(false));
    dialog.connect_response(move |dialog, response| {
        if response == ResponseType::Accept {
            if confirming.get() {
                return;
            }
            let Some(path) = selected.filename().filter(|path| valid_selection(path, mode)) else {
                return;
            };
            // One look decides both whether to ask and what the answer covers.
            let choice = match observe_choice(&path) {
                Ok(choice) => choice,
                Err(message) => {
                    let _ = reply.send(Err(message));
                    unsafe {
                        dialog.destroy();
                    }
                    return;
                }
            };
            if is_save && choice.is_occupied() {
                confirming.set(true);
                let name = path
                    .file_name()
                    .map(|value| value.to_string_lossy().into_owned())
                    .unwrap_or_else(|| path.display().to_string());
                let confirm = gtk::MessageDialog::builder()
                    .transient_for(dialog)
                    .modal(true)
                    .destroy_with_parent(true)
                    .message_type(gtk::MessageType::Question)
                    .buttons(gtk::ButtonsType::None)
                    .text(format!("A file named \"{name}\" already exists. Do you want to replace it?"))
                    .secondary_text("Replacing it will overwrite its contents.")
                    .build();
                confirm.add_buttons(&[("Cancel", ResponseType::Cancel), ("Replace", ResponseType::Accept)]);
                confirm.set_default_response(ResponseType::Cancel);
                let confirming_response = confirming.clone();
                let reply_confirm = reply.clone();
                let weak_parent = dialog.downgrade();
                confirm.connect_response(move |confirm, confirm_response| {
                    confirming_response.set(false);
                    unsafe {
                        confirm.destroy();
                    }
                    if confirm_response == ResponseType::Accept {
                        let _ = reply_confirm.send(Ok(Some(choice.clone())));
                        if let Some(parent_dialog) = weak_parent.upgrade() {
                            unsafe {
                                parent_dialog.destroy();
                            }
                        }
                    }
                });
                let confirming_destroy = confirming.clone();
                confirm.connect_destroy(move |_| {
                    confirming_destroy.set(false);
                });
                confirm.show_all();
                return;
            }
            let _ = reply.send(Ok(Some(choice)));
        } else {
            let _ = reply.send(Ok(None));
        }
        // All results were read above; no callback queries this widget after destruction.
        unsafe {
            dialog.destroy();
        }
    });
    dialog.connect_destroy(move |_| {
        let _ = send.send(Ok(None));
    });
    let weak_dialog = dialog.downgrade();
    chooser.connect_file_activated(move |_| {
        if let Some(dialog) = weak_dialog.upgrade() {
            dialog.response(ResponseType::Accept);
        }
    });
    dialog.show_all();
    Shown { dialog, chooser }
}


#[cfg(test)]
mod display_tests;

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn default_size_fits_logical_workarea_including_two_hundred_percent_scale() {
        assert_eq!(dimensions(1024, 768), (760, 560));
        assert_eq!(dimensions(512, 384), (464, 336));
        assert_eq!(dimensions(1920, 1080), (760, 560));
    }
}
