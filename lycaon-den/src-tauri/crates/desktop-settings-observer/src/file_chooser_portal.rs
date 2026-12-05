//! Linux `org.freedesktop.portal.FileChooser` client run outside `pw-launch`'s Landlock domain.
use desktop_settings_observer::file_chooser::{
    read_request, FileChooserRequest, FileChooserResponse, FileChooserStatus, FileChooserTarget,
};
use glib::{prelude::ToVariant, Variant, VariantDict, VariantTy};
use std::{
    cell::RefCell,
    io::{self, BufReader, Read},
    rc::Rc,
    sync::{
        atomic::{AtomicBool, AtomicU64, Ordering},
        Arc,
    },
    time::Duration,
};

const BUS: &str = "org.freedesktop.portal.Desktop";
const PATH: &str = "/org/freedesktop/portal/desktop";
const INTERFACE: &str = "org.freedesktop.portal.FileChooser";
const REQUEST_INTERFACE: &str = "org.freedesktop.portal.Request";
const CONNECT_TIMEOUT: Duration = Duration::from_secs(3);

static TOKEN_COUNTER: AtomicU64 = AtomicU64::new(1);

pub fn run() -> io::Result<()> {
    // Portal caller detection opens /proc/<pid>/root, so this helper must remain
    // independently dumpable outside pw-launch's protected namespace.
    if unsafe { libc::prctl(libc::PR_GET_DUMPABLE) } != 1 {
        return write_out(FileChooserResponse::failure(
            FileChooserStatus::Denied,
            "file chooser helper must be independently dumpable",
        ));
    }
    let mut stdin = BufReader::new(io::stdin());
    let request = match read_request(&mut stdin) {
        Ok(req) => req,
        Err(error) => {
            return write_out(FileChooserResponse::failure(
                FileChooserStatus::Failed,
                error.to_string(),
            ));
        }
    };
    let stop = Arc::new(AtomicBool::new(false));
    let input_stop = stop.clone();
    std::thread::spawn(move || {
        let mut buf = [0u8; 1];
        let _ = stdin.read(&mut buf);
        input_stop.store(true, Ordering::Release);
    });

    let context = glib::MainContext::new();
    let response = context
        .with_thread_default(|| execute(&context, &request, stop))
        .unwrap_or_else(|_| {
            FileChooserResponse::failure(
                FileChooserStatus::Failed,
                "file chooser main context unavailable",
            )
        });
    write_out(response)
}

fn write_out(response: FileChooserResponse) -> io::Result<()> {
    response.write(&mut io::stdout().lock())
}

// GIO exposes the stable GDBus error domain and codes through its FFI.
#[derive(Clone, Copy)]
struct DbCode(i32);

impl glib::error::ErrorDomain for DbCode {
    fn domain() -> glib::Quark {
        unsafe { glib::translate::from_glib(gio::ffi::g_dbus_error_quark()) }
    }
    fn code(self) -> i32 {
        self.0
    }
    fn from(code: i32) -> Option<Self> {
        Some(Self(code))
    }
}

const UNAVAILABLE_DBUS_CODES: &[i32] = &[
    gio::ffi::G_DBUS_ERROR_SERVICE_UNKNOWN,
    gio::ffi::G_DBUS_ERROR_NAME_HAS_NO_OWNER,
    gio::ffi::G_DBUS_ERROR_NO_SERVER,
    gio::ffi::G_DBUS_ERROR_FILE_NOT_FOUND,
    gio::ffi::G_DBUS_ERROR_UNKNOWN_METHOD,
    gio::ffi::G_DBUS_ERROR_UNKNOWN_INTERFACE,
    gio::ffi::G_DBUS_ERROR_UNKNOWN_OBJECT,
    gio::ffi::G_DBUS_ERROR_NO_REPLY,
    gio::ffi::G_DBUS_ERROR_SPAWN_EXEC_FAILED,
    gio::ffi::G_DBUS_ERROR_SPAWN_FORK_FAILED,
    gio::ffi::G_DBUS_ERROR_SPAWN_CHILD_EXITED,
    gio::ffi::G_DBUS_ERROR_SPAWN_CHILD_SIGNALED,
    gio::ffi::G_DBUS_ERROR_SPAWN_FAILED,
    gio::ffi::G_DBUS_ERROR_SPAWN_SETUP_FAILED,
    gio::ffi::G_DBUS_ERROR_SPAWN_CONFIG_INVALID,
    gio::ffi::G_DBUS_ERROR_SPAWN_SERVICE_INVALID,
    gio::ffi::G_DBUS_ERROR_SPAWN_SERVICE_NOT_FOUND,
    gio::ffi::G_DBUS_ERROR_SPAWN_PERMISSIONS_INVALID,
    gio::ffi::G_DBUS_ERROR_SPAWN_FILE_INVALID,
    gio::ffi::G_DBUS_ERROR_SPAWN_NO_MEMORY,
];

fn classify_dbus_error(error: &glib::Error) -> (FileChooserStatus, String) {
    let remote = gio::DBusError::remote_error(error).map(|s| s.to_string());
    let message = error.message().to_string();
    let status = if error.matches(DbCode(gio::ffi::G_DBUS_ERROR_ACCESS_DENIED))
        || error.matches(DbCode(gio::ffi::G_DBUS_ERROR_AUTH_FAILED))
        || error.matches(gio::IOErrorEnum::PermissionDenied)
        || matches!(
            remote.as_deref(),
            Some("org.freedesktop.DBus.Error.AccessDenied" | "org.freedesktop.portal.Error.NotAllowed")
        )
    {
        FileChooserStatus::Denied
    } else if error.matches(DbCode(gio::ffi::G_DBUS_ERROR_DISCONNECTED))
        || error.matches(gio::IOErrorEnum::Closed)
    {
        FileChooserStatus::Disconnected
    } else if UNAVAILABLE_DBUS_CODES.iter().any(|&c| error.matches(DbCode(c)))
        || matches!(
            error.kind::<gio::IOErrorEnum>(),
            Some(
                gio::IOErrorEnum::NotFound
                    | gio::IOErrorEnum::ConnectionRefused
                    | gio::IOErrorEnum::NotConnected
                    | gio::IOErrorEnum::TimedOut
            )
        )
        || remote
            .as_deref()
            .is_some_and(|name| name.starts_with("org.freedesktop.DBus.Error.Spawn."))
    {
        FileChooserStatus::Unavailable
    } else {
        FileChooserStatus::Failed
    };
    (status, message)
}

fn build_options(token: &str, target: &FileChooserTarget) -> Variant {
    let dict = VariantDict::new(None);
    dict.insert("handle_token", token);
    dict.insert("modal", true);
    match target {
        FileChooserTarget::Folder => {
            dict.insert("directory", true);
        }
        FileChooserTarget::File { filter } => {
            if let Some(filter) = filter {
                let patterns: Vec<(u32, String)> = filter
                    .extensions
                    .iter()
                    .map(|ext| (0u32, format!("*.{ext}")))
                    .collect();
                let filters: Vec<(String, Vec<(u32, String)>)> =
                    vec![(filter.name.clone(), patterns)];
                dict.insert("filters", filters);
            }
        }
        FileChooserTarget::Save { file_name } => {
            dict.insert("current_name", file_name.as_str());
        }
    }
    dict.end()
}

fn parse_response(parameters: &Variant) -> FileChooserResponse {
    if parameters.type_().as_str() != "(ua{sv})" {
        return FileChooserResponse::failure(
            FileChooserStatus::Failed,
            "unexpected portal response signature",
        );
    }
    let code = parameters.child_value(0).get::<u32>().unwrap_or(2);
    if code != 0 {
        return FileChooserResponse::cancelled();
    }
    let results = VariantDict::new(Some(&parameters.child_value(1)));
    let uris = results.lookup_value("uris", Some(VariantTy::STRING_ARRAY));
    let Some(uris) = uris.and_then(|v| v.get::<Vec<String>>()) else {
        return FileChooserResponse::cancelled();
    };
    let Some(uri) = uris.into_iter().next() else {
        return FileChooserResponse::cancelled();
    };
    match glib::filename_from_uri(&uri) {
        Ok((path, _)) if path.is_absolute() => {
            FileChooserResponse::selected(path.to_string_lossy().into_owned())
        }
        Ok(_) => FileChooserResponse::failure(
            FileChooserStatus::Failed,
            "portal returned a non-absolute path",
        ),
        Err(error) => FileChooserResponse::failure(
            FileChooserStatus::Failed,
            format!("portal returned an invalid file URI: {error}"),
        ),
    }
}

fn execute(
    context: &glib::MainContext,
    request: &FileChooserRequest,
    stop: Arc<AtomicBool>,
) -> FileChooserResponse {
    let connection = match context.block_on(glib::future_with_timeout(
        CONNECT_TIMEOUT,
        gio::bus_get_future(gio::BusType::Session),
    )) {
        Ok(Ok(conn)) => conn,
        Ok(Err(error)) => {
            let (status, detail) = classify_dbus_error(&error);
            return FileChooserResponse::failure(status, detail);
        }
        Err(_) => {
            return FileChooserResponse::failure(
                FileChooserStatus::Unavailable,
                "timed out connecting to session D-Bus",
            );
        }
    };

    let Some(unique_name) = connection.unique_name() else {
        return FileChooserResponse::failure(
            FileChooserStatus::Unavailable,
            "session D-Bus connection has no unique name",
        );
    };
    let sender = unique_name.trim_start_matches(':').replace('.', "_");
    let token = format!(
        "pw_chooser_{}_{}",
        std::process::id(),
        TOKEN_COUNTER.fetch_add(1, Ordering::Relaxed)
    );
    let expected_path = format!("/org/freedesktop/portal/desktop/request/{sender}/{token}");

    let loop_ = glib::MainLoop::new(Some(context), false);
    let outcome: Rc<RefCell<Option<FileChooserResponse>>> = Rc::new(RefCell::new(None));

    let resp_outcome = outcome.clone();
    let resp_loop = loop_.clone();
    let _response_sub = connection.subscribe_to_signal(
        Some(BUS),
        Some(REQUEST_INTERFACE),
        Some("Response"),
        Some(&expected_path),
        None,
        gio::DBusSignalFlags::NONE,
        move |signal| {
            if resp_outcome.borrow().is_none() {
                *resp_outcome.borrow_mut() = Some(parse_response(signal.parameters));
                resp_loop.quit();
            }
        },
    );

    let owner_outcome = outcome.clone();
    let owner_loop = loop_.clone();
    let _owner_sub = connection.subscribe_to_signal(
        Some("org.freedesktop.DBus"),
        Some("org.freedesktop.DBus"),
        Some("NameOwnerChanged"),
        Some("/org/freedesktop/DBus"),
        Some(BUS),
        gio::DBusSignalFlags::NONE,
        move |signal| {
            if let Some((_, old, new)) = signal.parameters.get::<(String, String, String)>() {
                if !old.is_empty() && old != new && owner_outcome.borrow().is_none() {
                    *owner_outcome.borrow_mut() = Some(FileChooserResponse::failure(
                        FileChooserStatus::Disconnected,
                        "desktop file chooser portal disconnected",
                    ));
                    owner_loop.quit();
                }
            }
        },
    );

    let method = match &request.target {
        FileChooserTarget::Folder | FileChooserTarget::File { .. } => "OpenFile",
        FileChooserTarget::Save { .. } => "SaveFile",
    };
    let options = build_options(&token, &request.target);
    let args = Variant::tuple_from_iter([
        request.parent_window.to_variant(),
        request.title.to_variant(),
        options,
    ]);

    let call = context.block_on(glib::future_with_timeout(
        CONNECT_TIMEOUT,
        connection.call_future(
            Some(BUS),
            PATH,
            INTERFACE,
            method,
            Some(&args),
            Some(VariantTy::new("(o)").unwrap()),
            gio::DBusCallFlags::NONE,
            3000,
        ),
    ));

    let handle_path = match call {
        Ok(Ok(reply)) => reply
            .child_value(0)
            .str()
            .map(str::to_owned)
            .unwrap_or(expected_path.clone()),
        Ok(Err(error)) => {
            let (status, detail) = classify_dbus_error(&error);
            return FileChooserResponse::failure(status, detail);
        }
        Err(_) => {
            return FileChooserResponse::failure(
                FileChooserStatus::Unavailable,
                "timed out waiting for desktop file chooser portal",
            );
        }
    };

    // If the portal returned a different object path than predicted, subscribe to it too.
    let _alt_sub = if handle_path != expected_path {
        let alt_outcome = outcome.clone();
        let alt_loop = loop_.clone();
        Some(connection.subscribe_to_signal(
            Some(BUS),
            Some(REQUEST_INTERFACE),
            Some("Response"),
            Some(&handle_path),
            None,
            gio::DBusSignalFlags::NONE,
            move |signal| {
                if alt_outcome.borrow().is_none() {
                    *alt_outcome.borrow_mut() = Some(parse_response(signal.parameters));
                    alt_loop.quit();
                }
            },
        ))
    } else {
        None
    };

    if outcome.borrow().is_none() {
        let cancel_outcome = outcome.clone();
        let cancel_loop = loop_.clone();
        let cancel_conn = connection.clone();
        let cancel_handle = handle_path.clone();
        let timer = context.spawn_local(async move {
            loop {
                glib::timeout_future(Duration::from_millis(100)).await;
                if stop.load(Ordering::Acquire) {
                    let _ = cancel_conn
                        .call_future(
                            Some(BUS),
                            &cancel_handle,
                            REQUEST_INTERFACE,
                            "Close",
                            None,
                            None,
                            gio::DBusCallFlags::NONE,
                            1000,
                        )
                        .await;
                    if cancel_outcome.borrow().is_none() {
                        *cancel_outcome.borrow_mut() = Some(FileChooserResponse::cancelled());
                    }
                    cancel_loop.quit();
                    break;
                }
                if cancel_conn.is_closed() {
                    if cancel_outcome.borrow().is_none() {
                        *cancel_outcome.borrow_mut() = Some(FileChooserResponse::failure(
                            FileChooserStatus::Disconnected,
                            "session D-Bus connection closed",
                        ));
                    }
                    cancel_loop.quit();
                    break;
                }
            }
        });
        loop_.run();
        timer.abort();
    }

    let result = outcome
        .borrow_mut()
        .take()
        .unwrap_or_else(FileChooserResponse::cancelled);
    result
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn classifies_structured_dbus_and_io_errors_without_prose_heuristics() {
        let cases = [
            (glib::Error::new(DbCode(gio::ffi::G_DBUS_ERROR_SERVICE_UNKNOWN), "x"), FileChooserStatus::Unavailable),
            (glib::Error::new(DbCode(gio::ffi::G_DBUS_ERROR_NAME_HAS_NO_OWNER), "x"), FileChooserStatus::Unavailable),
            (glib::Error::new(DbCode(gio::ffi::G_DBUS_ERROR_UNKNOWN_METHOD), "x"), FileChooserStatus::Unavailable),
            (glib::Error::new(DbCode(gio::ffi::G_DBUS_ERROR_UNKNOWN_INTERFACE), "x"), FileChooserStatus::Unavailable),
            (glib::Error::new(DbCode(gio::ffi::G_DBUS_ERROR_UNKNOWN_OBJECT), "x"), FileChooserStatus::Unavailable),
            (glib::Error::new(DbCode(gio::ffi::G_DBUS_ERROR_SPAWN_FAILED), "x"), FileChooserStatus::Unavailable),
            (glib::Error::new(gio::IOErrorEnum::NotFound, "x"), FileChooserStatus::Unavailable),
            (glib::Error::new(gio::IOErrorEnum::ConnectionRefused, "x"), FileChooserStatus::Unavailable),
            (glib::Error::new(gio::IOErrorEnum::TimedOut, "x"), FileChooserStatus::Unavailable),
            (glib::Error::new(DbCode(gio::ffi::G_DBUS_ERROR_ACCESS_DENIED), "x"), FileChooserStatus::Denied),
            (glib::Error::new(gio::IOErrorEnum::PermissionDenied, "x"), FileChooserStatus::Denied),
            (glib::Error::new(DbCode(gio::ffi::G_DBUS_ERROR_DISCONNECTED), "x"), FileChooserStatus::Disconnected),
            (glib::Error::new(gio::IOErrorEnum::Closed, "x"), FileChooserStatus::Disconnected),
            (glib::Error::new(gio::IOErrorEnum::Failed, "DBUS_SESSION_BUS_ADDRESS"), FileChooserStatus::Failed),
        ];
        for (err, expected) in cases {
            assert_eq!(classify_dbus_error(&err).0, expected);
        }
    }
}
