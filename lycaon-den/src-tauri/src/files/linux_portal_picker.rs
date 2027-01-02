//! Runs the desktop-owned `org.freedesktop.portal.FileChooser` via `pw-desktop-settings --file-chooser`.
//!
//! Under `pw-launch`, the helper starts through the launch broker outside the
//! protected desktop's Landlock domain and user namespace so `xdg-desktop-portal`
//! can identify the caller via `/proc/<pid>/root` and the desktop portal backend
//! runs `glycin`'s real `bwrap` decoder sandbox natively.
use crate::external_launch::brokered::{self, Call};
use crate::files::pick_path::{PickFilter, PickOptions, PickTarget};
use desktop_settings_observer::file_chooser::{
    read_response, FileChooserFilter, FileChooserRequest, FileChooserResponse, FileChooserStatus,
    FileChooserTarget, FILE_CHOOSER_FLAG,
};
use desktop_settings_observer::process::{chooser_environment, open_verified_image};
use gtk::glib::translate::ToGlibPtr;
use gtk::prelude::*;
use std::ffi::{c_char, c_void, CStr};
use std::fs::File;
use std::io::{self, BufReader};
use std::os::fd::{AsRawFd, OwnedFd, RawFd};
use std::path::PathBuf;
use std::process::{Child, Command, Stdio};
use std::sync::mpsc;
use std::time::Duration;

pub(super) enum PortalOutcome {
    Selected(Option<PathBuf>),
    Denied,
    Disconnected(String),
    Unavailable,
    Error(String),
}

pub(super) enum PortalManyOutcome {
    Selected(Vec<PathBuf>),
    Unavailable(String),
    Error(String),
}

enum HelperProcess {
    Brokered(Option<Call>),
    Local(Child),
}

impl HelperProcess {
    fn finish(&mut self) {
        match self {
            Self::Brokered(call) => {
                if let Some(call) = call.take() {
                    call.end();
                }
            }
            Self::Local(child) => {
                let _ = child.kill();
                let _ = child.wait();
            }
        }
    }
}

struct ParentWindowHandle {
    identifier: String,
    wayland_unexport: Option<tauri::WebviewWindow>,
}

impl Drop for ParentWindowHandle {
    fn drop(&mut self) {
        let Some(window) = self.wayland_unexport.take() else {
            return;
        };
        let target = window.clone();
        let _ = window.run_on_main_thread(move || {
            let Ok(gtk_window) = target.gtk_window() else {
                return;
            };
            let Some(gdk_window) = gtk_window.window() else {
                return;
            };
            if gdk_window.display().type_().name() == "GdkWaylandDisplay" {
                let raw: *mut gtk::gdk::ffi::GdkWindow = gdk_window.to_glib_none().0;
                // SAFETY: gdk_window is a live GdkWaylandWindow on the GTK main thread.
                unsafe { gdk_wayland_sys::gdk_wayland_window_unexport_handle(raw.cast()) };
            }
        });
    }
}

fn format_x11_handle(xid: u64) -> String {
    if xid == 0 {
        String::new()
    } else {
        format!("x11:{xid:x}")
    }
}

fn format_wayland_handle(handle: &str) -> String {
    if handle.is_empty() {
        String::new()
    } else {
        format!("wayland:{handle}")
    }
}

unsafe extern "C" fn wayland_export_callback(
    _window: *mut gdk_wayland_sys::GdkWaylandWindow,
    handle: *const c_char,
    user_data: *mut c_void,
) {
    if user_data.is_null() {
        return;
    }
    let slot = unsafe { &mut *(user_data as *mut Option<mpsc::Sender<Option<String>>>) };
    if let Some(sender) = slot.take() {
        let value = if handle.is_null() {
            None
        } else {
            unsafe { CStr::from_ptr(handle) }
                .to_str()
                .ok()
                .map(format_wayland_handle)
                .filter(|s| !s.is_empty())
        };
        let _ = sender.send(value);
    }
}

unsafe extern "C" fn wayland_export_destroy(user_data: *mut c_void) {
    if user_data.is_null() {
        return;
    }
    let mut slot = unsafe { Box::from_raw(user_data as *mut Option<mpsc::Sender<Option<String>>>) };
    if let Some(sender) = slot.take() {
        let _ = sender.send(None);
    }
}

fn export_parent_window(window: &tauri::WebviewWindow) -> ParentWindowHandle {
    enum ExportState {
        Immediate(String),
        WaylandPending(mpsc::Receiver<Option<String>>),
    }

    let (tx, rx) = mpsc::channel();
    let target = window.clone();
    let scheduled = window.run_on_main_thread(move || {
        let Ok(gtk_window) = target.gtk_window() else {
            let _ = tx.send(ExportState::Immediate(String::new()));
            return;
        };
        let Some(gdk_window) = gtk_window.window() else {
            let _ = tx.send(ExportState::Immediate(String::new()));
            return;
        };
        match gdk_window.display().type_().name() {
            "GdkX11Display" => {
                let id = gdk_window
                    .downcast::<gdkx11::X11Window>()
                    .ok()
                    .map(|x11| format_x11_handle(x11.xid() as u64))
                    .unwrap_or_default();
                let _ = tx.send(ExportState::Immediate(id));
            }
            "GdkWaylandDisplay" => {
                let (wl_tx, wl_rx) = mpsc::channel();
                let user_data = Box::into_raw(Box::new(Some(wl_tx))).cast::<c_void>();
                let raw: *mut gtk::gdk::ffi::GdkWindow = gdk_window.to_glib_none().0;
                // SAFETY: raw is a live GdkWaylandWindow on the GTK main thread;
                // wayland_export_destroy always frees user_data.
                let started = unsafe {
                    gdk_wayland_sys::gdk_wayland_window_export_handle(
                        raw.cast(),
                        Some(wayland_export_callback),
                        user_data,
                        Some(wayland_export_destroy),
                    )
                };
                if started != 0 {
                    let _ = tx.send(ExportState::WaylandPending(wl_rx));
                } else {
                    // GTK does not invoke destroy_notify when export fails to start.
                    unsafe {
                        drop(Box::from_raw(
                            user_data as *mut Option<mpsc::Sender<Option<String>>>,
                        ));
                    }
                    let _ = tx.send(ExportState::Immediate(String::new()));
                }
            }
            _ => {
                let _ = tx.send(ExportState::Immediate(String::new()));
            }
        }
    });
    if scheduled.is_err() {
        return ParentWindowHandle {
            identifier: String::new(),
            wayland_unexport: None,
        };
    }
    match rx.recv_timeout(Duration::from_millis(500)) {
        Ok(ExportState::Immediate(identifier)) => ParentWindowHandle {
            identifier,
            wayland_unexport: None,
        },
        Ok(ExportState::WaylandPending(wl_rx)) => {
            match wl_rx.recv_timeout(Duration::from_millis(500)) {
                Ok(Some(identifier)) => ParentWindowHandle {
                    identifier,
                    wayland_unexport: Some(window.clone()),
                },
                _ => ParentWindowHandle {
                    identifier: String::new(),
                    wayland_unexport: Some(window.clone()),
                },
            }
        }
        Err(_) => ParentWindowHandle {
            identifier: String::new(),
            wayland_unexport: None,
        },
    }
}

fn run_portal_request(
    window: &tauri::WebviewWindow,
    build: impl FnOnce(&str) -> FileChooserRequest,
) -> Result<FileChooserResponse, Result<String, String>> {
    let parent_handle = export_parent_window(window);
    let request = build(&parent_handle.identifier);
    let started = match crate::protected_launch::broker() {
        Some(broker) => start_brokered(broker),
        None => start_local(),
    };
    let (mut input, output, mut process) = match started {
        Ok(parts) => parts,
        Err(error) if error.kind() == io::ErrorKind::NotFound => {
            return Err(Ok(error.to_string()));
        }
        Err(error) => {
            return Err(Err(format!(
                "Could not start desktop file chooser helper: {error}"
            )));
        }
    };

    if let Err(error) = request.write(&mut input) {
        drop(input);
        process.finish();
        return Err(Err(format!("Could not send file chooser request: {error}")));
    }

    let mut reader = BufReader::new(output);
    let response = read_response(&mut reader);
    drop(input);
    process.finish();

    match response {
        Ok(resp) => Ok(resp),
        Err(error) => Err(Err(format!(
            "Desktop file chooser helper returned an invalid response: {error}"
        ))),
    }
}

pub(super) fn pick(window: &tauri::WebviewWindow, options: &PickOptions) -> PortalOutcome {
    match run_portal_request(window, |parent| to_request(parent, options)) {
        Ok(resp) => map_response(resp.status, resp.path, resp.detail),
        Err(Ok(_)) => PortalOutcome::Unavailable,
        Err(Err(message)) => PortalOutcome::Error(message),
    }
}

pub(super) fn pick_many(
    window: &tauri::WebviewWindow,
    title: &str,
    filter: Option<&PickFilter>,
) -> PortalManyOutcome {
    match run_portal_request(window, |parent| to_multi_request(parent, title, filter)) {
        Ok(resp) => map_many_response(resp),
        Err(Ok(reason)) => PortalManyOutcome::Unavailable(reason),
        Err(Err(message)) => PortalManyOutcome::Error(message),
    }
}

fn to_request(parent_window: &str, options: &PickOptions) -> FileChooserRequest {
    let target = match &options.target {
        PickTarget::Folder => FileChooserTarget::Folder,
        PickTarget::File { filter } => FileChooserTarget::File {
            filter: filter.as_ref().map(|f| FileChooserFilter {
                name: f.name.clone(),
                extensions: f.extensions.clone(),
            }),
            multiple: false,
        },
        PickTarget::Save { file_name } => FileChooserTarget::Save {
            file_name: file_name.clone(),
        },
    };
    FileChooserRequest {
        schema_version: 1,
        parent_window: parent_window.to_owned(),
        title: options.title.clone(),
        target,
    }
}

fn to_multi_request(
    parent_window: &str,
    title: &str,
    filter: Option<&PickFilter>,
) -> FileChooserRequest {
    FileChooserRequest {
        schema_version: 1,
        parent_window: parent_window.to_owned(),
        title: title.to_owned(),
        target: FileChooserTarget::File {
            filter: filter.map(|f| FileChooserFilter {
                name: f.name.clone(),
                extensions: f.extensions.clone(),
            }),
            multiple: true,
        },
    }
}

fn map_response(
    status: FileChooserStatus,
    path: Option<String>,
    detail: Option<String>,
) -> PortalOutcome {
    let reason = detail.unwrap_or_else(|| "portal service unavailable".to_owned());
    match status {
        FileChooserStatus::Selected => match path {
            Some(p) => PortalOutcome::Selected(Some(PathBuf::from(p))),
            None => PortalOutcome::Error("Desktop file chooser returned no path".to_owned()),
        },
        FileChooserStatus::Cancelled => PortalOutcome::Selected(None),
        FileChooserStatus::Unavailable => PortalOutcome::Unavailable,
        FileChooserStatus::Denied => PortalOutcome::Denied,
        FileChooserStatus::Disconnected => PortalOutcome::Disconnected(format!(
            "Desktop file chooser portal disconnected: {reason}"
        )),
        FileChooserStatus::Failed => PortalOutcome::Error(format!(
            "Desktop file chooser failed: {reason}"
        )),
    }
}

fn map_many_response(resp: FileChooserResponse) -> PortalManyOutcome {
    let paths = resp.selected_paths();
    let reason = resp
        .detail
        .unwrap_or_else(|| "portal service unavailable".to_owned());
    match resp.status {
        FileChooserStatus::Selected => {
            if paths.is_empty() {
                PortalManyOutcome::Error("Desktop file chooser returned no paths".to_owned())
            } else {
                PortalManyOutcome::Selected(paths.into_iter().map(PathBuf::from).collect())
            }
        }
        FileChooserStatus::Cancelled => PortalManyOutcome::Selected(Vec::new()),
        FileChooserStatus::Unavailable => PortalManyOutcome::Unavailable(reason),
        FileChooserStatus::Denied => PortalManyOutcome::Error(format!(
            "Desktop file chooser portal denied access: {reason}"
        )),
        FileChooserStatus::Disconnected => PortalManyOutcome::Error(format!(
            "Desktop file chooser portal disconnected: {reason}"
        )),
        FileChooserStatus::Failed => PortalManyOutcome::Error(format!(
            "Desktop file chooser failed: {reason}"
        )),
    }
}

fn start_brokered(broker: RawFd) -> io::Result<(File, File, HelperProcess)> {
    let shell = std::env::current_exe()?;
    let image = open_verified_image(&shell)?;
    let (input_read, input) = brokered::pipe()?;
    let (output, output_write) = brokered::pipe()?;
    let null = File::open("/dev/null")?;
    let env: Vec<String> = chooser_environment()
        .into_iter()
        .map(|(k, v)| format!("{k}={}", v.to_string_lossy()))
        .collect();
    let call = brokered::start(
        broker,
        &["/proc/self/fd/3".into(), FILE_CHOOSER_FLAG.into()],
        &env,
        [input_read.as_raw_fd(), output_write.as_raw_fd(), null.as_raw_fd()],
        &[image.as_raw_fd()],
    )?;
    Ok((input.into(), output.into(), HelperProcess::Brokered(Some(call))))
}

fn start_local() -> io::Result<(File, File, HelperProcess)> {
    let shell = std::env::current_exe()?;
    let Some(dir) = shell.parent() else {
        return Err(io::Error::new(
            io::ErrorKind::NotFound,
            "desktop executable directory unavailable",
        ));
    };
    let helper = dir.join("pw-desktop-settings");
    if !helper.is_file() {
        return Err(io::Error::new(
            io::ErrorKind::NotFound,
            "pw-desktop-settings helper is not staged beside executable",
        ));
    }
    let mut command = Command::new(&helper);
    command
        .arg(FILE_CHOOSER_FLAG)
        .env_clear()
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::null());
    for (key, value) in chooser_environment() {
        command.env(key, value);
    }
    let mut child = command.spawn()?;
    let input = child.stdin.take().map(OwnedFd::from);
    let output = child.stdout.take().map(OwnedFd::from);
    let (Some(input), Some(output)) = (input, output) else {
        let _ = child.kill();
        let _ = child.wait();
        return Err(io::Error::other("file chooser helper pipe unavailable"));
    };
    Ok((input.into(), output.into(), HelperProcess::Local(child)))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn formats_x11_and_wayland_parent_window_handles() {
        assert_eq!(format_x11_handle(0), "");
        assert_eq!(format_x11_handle(0x2a0_0042), "x11:2a00042");
        assert_eq!(format_wayland_handle(""), "");
        assert_eq!(format_wayland_handle("abc-123"), "wayland:abc-123");
    }

    #[test]
    fn to_request_forwards_parent_window_title_and_target_options() {
        let opts = PickOptions {
            title: "Save Export".into(),
            target: PickTarget::Save {
                file_name: "notes.json".into(),
            },
        };
        let req = to_request("x11:2a00042", &opts);
        assert_eq!(req.parent_window, "x11:2a00042");
        assert_eq!(req.title, "Save Export");
        assert_eq!(
            req.target,
            FileChooserTarget::Save {
                file_name: "notes.json".into()
            }
        );
    }

    #[test]
    fn maps_all_portal_statuses_cleanly() {
        match map_response(FileChooserStatus::Selected, Some("/tmp/a".into()), None) {
            PortalOutcome::Selected(Some(p)) => assert_eq!(p, PathBuf::from("/tmp/a")),
            _ => panic!("expected selected path"),
        }
        assert!(matches!(
            map_response(FileChooserStatus::Cancelled, None, None),
            PortalOutcome::Selected(None)
        ));
        assert!(matches!(
            map_response(FileChooserStatus::Unavailable, None, Some("missing".into())),
            PortalOutcome::Unavailable
        ));
        assert!(matches!(
            map_response(FileChooserStatus::Denied, None, Some("denied".into())),
            PortalOutcome::Denied
        ));
        assert!(matches!(
            map_response(FileChooserStatus::Disconnected, None, Some("gone".into())),
            PortalOutcome::Disconnected(_)
        ));
        assert!(matches!(
            map_response(FileChooserStatus::Failed, None, Some("portal error".into())),
            PortalOutcome::Error(_)
        ));
        assert!(matches!(
            map_response(FileChooserStatus::Selected, None, None),
            PortalOutcome::Error(_)
        ));
    }

    #[test]
    fn multi_request_and_many_response_preserve_all_paths_and_cancel() {
        let req = to_multi_request("wayland:tok", "Attach files", None);
        assert_eq!(req.parent_window, "wayland:tok");
        assert_eq!(req.title, "Attach files");
        assert_eq!(
            req.target,
            FileChooserTarget::File {
                filter: None,
                multiple: true,
            }
        );

        match map_many_response(FileChooserResponse::selected_many(vec![
            "/tmp/one.md".into(),
            "/tmp/two.png".into(),
        ])) {
            PortalManyOutcome::Selected(paths) => {
                assert_eq!(paths, vec![PathBuf::from("/tmp/one.md"), PathBuf::from("/tmp/two.png")]);
            }
            _ => panic!("expected multiple selected paths"),
        }

        match map_many_response(FileChooserResponse::cancelled()) {
            PortalManyOutcome::Selected(paths) => assert!(paths.is_empty()),
            _ => panic!("expected empty selection on cancel"),
        }
        let mut failed = FileChooserResponse::cancelled();
        failed.status = FileChooserStatus::Failed;
        failed.detail = Some("portal error".into());
        assert!(matches!(
            map_many_response(failed),
            PortalManyOutcome::Error(_)
        ));
        assert!(matches!(
            map_many_response(FileChooserResponse::selected_many(Vec::new())),
            PortalManyOutcome::Error(_)
        ));
    }
}
