#![cfg(target_os = "linux")]
use desktop_settings_observer::file_chooser::{
    read_response, FileChooserFilter, FileChooserRequest, FileChooserResponse, FileChooserStatus,
    FileChooserTarget, FILE_CHOOSER_FLAG,
};
use glib::{prelude::ToVariant, Variant, VariantDict};
use std::{
    collections::BTreeMap,
    io::{BufRead, BufReader},
    process::{Child, Command, Stdio},
    sync::{
        atomic::{AtomicBool, Ordering},
        mpsc, Arc, Mutex,
    },
    thread,
    time::Duration,
};

struct Bus {
    child: Child,
    address: String,
    root: std::path::PathBuf,
}

impl Bus {
    fn new() -> Self {
        static NEXT: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);
        let root = std::env::temp_dir().join(format!(
            "pw-chooser-bus-{}-{}",
            std::process::id(),
            NEXT.fetch_add(1, Ordering::Relaxed)
        ));
        std::fs::create_dir(&root).unwrap();
        let config = root.join("bus.conf");
        std::fs::write(
            &config,
            format!(
                "<busconfig><type>session</type><listen>unix:tmpdir={}</listen><auth>EXTERNAL</auth><policy context='default'><allow own='*'/><allow send_destination='*'/><allow receive_sender='*'/></policy></busconfig>",
                root.display()
            ),
        )
        .unwrap();
        let mut child = Command::new("dbus-daemon")
            .arg(format!("--config-file={}", config.display()))
            .args(["--nofork", "--print-address=1"])
            .stdout(Stdio::piped())
            .stderr(Stdio::null())
            .spawn()
            .unwrap();
        let mut address = String::new();
        BufReader::new(child.stdout.take().unwrap())
            .read_line(&mut address)
            .unwrap();
        Self {
            child,
            address: address.trim().into(),
            root,
        }
    }

    fn run_chooser(&self, request: &FileChooserRequest) -> FileChooserResponse {
        let mut child = self.spawn_chooser(request);
        let response = read_response(&mut BufReader::new(child.stdout.take().unwrap())).unwrap();
        assert!(child.wait().unwrap().success());
        response
    }

    fn spawn_chooser(&self, request: &FileChooserRequest) -> Child {
        let mut child = Command::new(env!("CARGO_BIN_EXE_pw-desktop-settings"))
            .arg(FILE_CHOOSER_FLAG)
            .env_clear()
            .env("DBUS_SESSION_BUS_ADDRESS", &self.address)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .unwrap();
        request.write(child.stdin.as_mut().unwrap()).unwrap();
        child
    }
}

impl Drop for Bus {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
        let _ = std::fs::remove_dir_all(&self.root);
    }
}

#[derive(Clone)]
enum MockBehavior {
    Select(String),
    Cancel,
    Deny,
    Hang,
}

#[derive(Debug, Default)]
struct RecordedCall {
    method: String,
    parent_window: String,
    title: String,
    directory: Option<bool>,
    current_name: Option<String>,
    has_filters: bool,
}

struct MockPortal {
    stop: Arc<AtomicBool>,
    worker: Option<thread::JoinHandle<()>>,
    recorded: Arc<Mutex<Option<RecordedCall>>>,
}

impl MockPortal {
    fn new(bus: &Bus, behavior: MockBehavior) -> Self {
        Self::with_call_notifier(bus, behavior, || {})
    }

    fn with_call_notifier(
        bus: &Bus,
        behavior: MockBehavior,
        on_call: impl Fn() + Send + 'static,
    ) -> Self {
        let address = bus.address.clone();
        let stop = Arc::new(AtomicBool::new(false));
        let requested = stop.clone();
        let recorded = Arc::new(Mutex::new(None));
        let recorded_slot = recorded.clone();
        let (ready_tx, ready_rx) = mpsc::channel();
        let worker = thread::spawn(move || {
            let context = glib::MainContext::new();
            context
                .with_thread_default(|| {
                    let connection = gio::DBusConnection::for_address_sync(
                        &address,
                        gio::DBusConnectionFlags::AUTHENTICATION_CLIENT
                            | gio::DBusConnectionFlags::MESSAGE_BUS_CONNECTION,
                        None::<&gio::DBusAuthObserver>,
                        None::<&gio::Cancellable>,
                    )
                    .unwrap();
                    let xml = "<node><interface name='org.freedesktop.portal.FileChooser'>\
                        <method name='OpenFile'>\
                            <arg type='s' direction='in'/>\
                            <arg type='s' direction='in'/>\
                            <arg type='a{sv}' direction='in'/>\
                            <arg type='o' direction='out'/>\
                        </method>\
                        <method name='SaveFile'>\
                            <arg type='s' direction='in'/>\
                            <arg type='s' direction='in'/>\
                            <arg type='a{sv}' direction='in'/>\
                            <arg type='o' direction='out'/>\
                        </method>\
                    </interface></node>";
                    let info = gio::DBusNodeInfo::for_xml(xml)
                        .unwrap()
                        .lookup_interface("org.freedesktop.portal.FileChooser")
                        .unwrap();
                    let conn_for_cb = connection.clone();
                    let _reg = connection
                        .register_object("/org/freedesktop/portal/desktop", &info)
                        .method_call(move |_, sender, _, _, method, args, invocation| {
                            let parent_window = args.child_value(0).str().unwrap_or("").to_owned();
                            let title = args.child_value(1).str().unwrap_or("").to_owned();
                            let opts = VariantDict::new(Some(&args.child_value(2)));
                            let token = opts
                                .lookup::<String>("handle_token")
                                .ok()
                                .flatten()
                                .unwrap_or_else(|| "tok".into());
                            *recorded_slot.lock().unwrap() = Some(RecordedCall {
                                method: method.to_owned(),
                                parent_window,
                                title,
                                directory: opts.lookup::<bool>("directory").ok().flatten(),
                                current_name: opts.lookup::<String>("current_name").ok().flatten(),
                                has_filters: opts.contains("filters"),
                            });
                            on_call();
                            if matches!(behavior, MockBehavior::Deny) {
                                invocation.return_dbus_error(
                                    "org.freedesktop.DBus.Error.AccessDenied",
                                    "Portal operation not allowed",
                                );
                                return;
                            }
                            let sender = sender.unwrap();
                            let clean_sender = sender.trim_start_matches(':').replace('.', "_");
                            let handle = format!(
                                "/org/freedesktop/portal/desktop/request/{clean_sender}/{token}"
                            );
                            let obj_path = glib::variant::ObjectPath::try_from(handle.as_str())
                                .unwrap();
                            invocation.return_value(Some(&(obj_path,).to_variant()));
                            match &behavior {
                                MockBehavior::Select(uri) => {
                                    let mut results: BTreeMap<&str, Variant> = BTreeMap::new();
                                    results.insert("uris", vec![uri.clone()].to_variant());
                                    let _ = conn_for_cb.emit_signal(
                                        Some(sender),
                                        &handle,
                                        "org.freedesktop.portal.Request",
                                        "Response",
                                        Some(&(0u32, results).to_variant()),
                                    );
                                    let _ = conn_for_cb.flush_sync(None::<&gio::Cancellable>);
                                }
                                MockBehavior::Cancel => {
                                    let results: BTreeMap<&str, Variant> = BTreeMap::new();
                                    let _ = conn_for_cb.emit_signal(
                                        Some(sender),
                                        &handle,
                                        "org.freedesktop.portal.Request",
                                        "Response",
                                        Some(&(1u32, results).to_variant()),
                                    );
                                    let _ = conn_for_cb.flush_sync(None::<&gio::Cancellable>);
                                }
                                MockBehavior::Deny | MockBehavior::Hang => {}
                            }
                        })
                        .build()
                        .unwrap();
                    connection
                        .call_sync(
                            Some("org.freedesktop.DBus"),
                            "/org/freedesktop/DBus",
                            "org.freedesktop.DBus",
                            "RequestName",
                            Some(&("org.freedesktop.portal.Desktop", 0u32).to_variant()),
                            None,
                            gio::DBusCallFlags::NONE,
                            i32::MAX,
                            None::<&gio::Cancellable>,
                        )
                        .unwrap();
                    ready_tx.send(()).unwrap();
                    while !requested.load(Ordering::Acquire) {
                        context.iteration(false);
                        thread::sleep(Duration::from_millis(5));
                    }
                    let _ = connection.close_sync(None::<&gio::Cancellable>);
                })
                .unwrap();
        });
        ready_rx.recv().unwrap();
        Self {
            stop,
            worker: Some(worker),
            recorded,
        }
    }
}

impl Drop for MockPortal {
    fn drop(&mut self) {
        self.stop.store(true, Ordering::Release);
        if let Some(worker) = self.worker.take() {
            let _ = worker.join();
        }
    }
}

#[test]
fn missing_portal_reports_unavailable_without_crashing() {
    let bus = Bus::new();
    let response = bus.run_chooser(&FileChooserRequest {
        schema_version: 1,
        parent_window: String::new(),
        title: "Open Folder".into(),
        target: FileChooserTarget::Folder,
    });
    assert_eq!(response.status, FileChooserStatus::Unavailable);
    assert!(response.path.is_none());
}

#[test]
fn denied_portal_reports_denied() {
    let bus = Bus::new();
    let _portal = MockPortal::new(&bus, MockBehavior::Deny);
    let response = bus.run_chooser(&FileChooserRequest {
        schema_version: 1,
        parent_window: String::new(),
        title: "Open Folder".into(),
        target: FileChooserTarget::Folder,
    });
    assert_eq!(response.status, FileChooserStatus::Denied);
    assert!(response.path.is_none());
}

#[test]
fn open_folder_selects_path_via_portal_request_response() {
    let bus = Bus::new();
    let portal = MockPortal::new(&bus, MockBehavior::Select("file:///tmp/my%20folder".into()));
    let response = bus.run_chooser(&FileChooserRequest {
        schema_version: 1,
        parent_window: "x11:2a00042".into(),
        title: "Select Workspace Folder".into(),
        target: FileChooserTarget::Folder,
    });
    assert_eq!(response.status, FileChooserStatus::Selected);
    assert_eq!(response.path.as_deref(), Some("/tmp/my folder"));
    let call = portal.recorded.lock().unwrap().take().unwrap();
    assert_eq!(call.method, "OpenFile");
    assert_eq!(call.parent_window, "x11:2a00042");
    assert_eq!(call.title, "Select Workspace Folder");
    assert_eq!(call.directory, Some(true));
}

#[test]
fn open_file_with_filter_and_save_file_pass_expected_portal_options() {
    let bus = Bus::new();
    {
        let portal = MockPortal::new(&bus, MockBehavior::Select("file:///tmp/note.md".into()));
        let response = bus.run_chooser(&FileChooserRequest {
            schema_version: 1,
            parent_window: String::new(),
            title: "Open Markdown".into(),
            target: FileChooserTarget::File {
                filter: Some(FileChooserFilter {
                    name: "Markdown".into(),
                    extensions: vec!["md".into(), "markdown".into()],
                }),
                multiple: false,
            },
        });
        assert_eq!(response.status, FileChooserStatus::Selected);
        assert_eq!(response.path.as_deref(), Some("/tmp/note.md"));
        let call = portal.recorded.lock().unwrap().take().unwrap();
        assert_eq!(call.method, "OpenFile");
        assert!(call.has_filters);
    }
    {
        let portal = MockPortal::new(&bus, MockBehavior::Select("file:///tmp/export.json".into()));
        let response = bus.run_chooser(&FileChooserRequest {
            schema_version: 1,
            parent_window: String::new(),
            title: "Save Export".into(),
            target: FileChooserTarget::Save {
                file_name: "export.json".into(),
            },
        });
        assert_eq!(response.status, FileChooserStatus::Selected);
        assert_eq!(response.path.as_deref(), Some("/tmp/export.json"));
        let call = portal.recorded.lock().unwrap().take().unwrap();
        assert_eq!(call.method, "SaveFile");
        assert_eq!(call.current_name.as_deref(), Some("export.json"));
    }
}

#[test]
fn user_cancel_returns_cancelled() {
    let bus = Bus::new();
    let _portal = MockPortal::new(&bus, MockBehavior::Cancel);
    let response = bus.run_chooser(&FileChooserRequest {
        schema_version: 1,
        parent_window: String::new(),
        title: "Open Folder".into(),
        target: FileChooserTarget::Folder,
    });
    assert_eq!(response.status, FileChooserStatus::Cancelled);
    assert!(response.path.is_none());
}

#[test]
fn portal_owner_loss_mid_dialog_reports_disconnected() {
    enum Event {
        PortalCalled,
        ChooserFinished(std::io::Result<FileChooserResponse>),
    }

    let bus = Bus::new();
    let (tx, rx) = mpsc::channel();
    let portal = MockPortal::with_call_notifier(&bus, MockBehavior::Hang, {
        let tx = tx.clone();
        move || {
            let _ = tx.send(Event::PortalCalled);
        }
    });
    let mut child = bus.spawn_chooser(&FileChooserRequest {
        schema_version: 1,
        parent_window: String::new(),
        title: "Open Folder".into(),
        target: FileChooserTarget::Folder,
    });
    let stdout = child.stdout.take().unwrap();
    let reader = thread::spawn(move || {
        let result = read_response(&mut BufReader::new(stdout));
        let _ = tx.send(Event::ChooserFinished(result));
    });

    match rx.recv().unwrap() {
        Event::PortalCalled => {}
        Event::ChooserFinished(result) => {
            let status = child.wait().unwrap();
            reader.join().unwrap();
            panic!("chooser exited ({status}) before contacting portal: {result:?}");
        }
    }

    drop(portal);
    let response = match rx.recv().unwrap() {
        Event::ChooserFinished(result) => result.unwrap(),
        Event::PortalCalled => panic!("unexpected second portal call"),
    };
    reader.join().unwrap();
    assert_eq!(response.status, FileChooserStatus::Disconnected);
    assert!(child.wait().unwrap().success());
}
