//! Private display fixtures that drive the GTK adapter against independent
//! peers: Xvfb with `xclip`, and a headless sway compositor with
//! `wl-clipboard`, XWayland disabled.
//!
//! The owner runs in a child process so a private display never touches the
//! developer's session clipboard. Missing fixtures fail; they never skip.

use super::linux::{startup_facts, GlibMainThread, NativeClipboard};
use super::service::{ClipboardAdapter, ClipboardError, ClipboardService, DisplayProtocol, MainThread};
use crate::test_support::private_display::{
    fixture_command, run_fixture, start_sway, start_xvfb, OwnedChild,
};
use crate::test_support::TempDir;
use gtk::prelude::*;
use std::io::Write;
use std::process::{Command, Stdio};
use std::time::Duration;

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
enum Peer {
    X11,
    Wayland,
}

impl Peer {
    fn from_env() -> Self {
        match std::env::var("PW_CLIPBOARD_PEER").as_deref() {
            Ok("x11") => Self::X11,
            Ok("wayland") => Self::Wayland,
            other => panic!("unknown clipboard peer {other:?}"),
        }
    }

    fn protocol(self) -> DisplayProtocol {
        match self {
            Self::X11 => DisplayProtocol::X11,
            Self::Wayland => DisplayProtocol::Wayland,
        }
    }

    fn read_command(self) -> Command {
        let mut command = match self {
            Self::X11 => {
                let mut command = Command::new("xclip");
                command.args(["-selection", "clipboard", "-o"]);
                command
            }
            Self::Wayland => {
                let mut command = Command::new("wl-paste");
                command.arg("--no-newline");
                command
            }
        };
        command.stdin(Stdio::null());
        command
    }

    /// The peer's view of the clipboard: text, or `None` without an owner.
    fn read(self) -> Option<String> {
        let output = self
            .read_command()
            .output()
            .unwrap_or_else(|e| panic!("start clipboard peer reader for {self:?}: {e}"));
        let text = output
            .status
            .success()
            .then(|| String::from_utf8(output.stdout).expect("peer text is UTF-8"))?;
        // GTK serves the `text/plain` MIME types in their CRLF canonical form,
        // which GTK readers fold back; `wl-paste` shows the bytes as served.
        Some(match self {
            Self::Wayland => text.replace("\r\n", "\n"),
            Self::X11 => text,
        })
    }

    /// Returns once the peer reads `expected`.
    fn wait_for(self, expected: Option<&str>) {
        while self.read().as_deref() != expected {
            std::thread::sleep(Duration::from_millis(50));
        }
    }

    /// Takes ownership away from the adapter, as another application would.
    fn write(self, text: &str) {
        let mut command = match self {
            Self::X11 => {
                let mut command = Command::new("xclip");
                command.args(["-selection", "clipboard", "-i"]);
                command
            }
            Self::Wayland => Command::new("wl-copy"),
        };
        // The peer forks a server for the selection; only the parent is awaited.
        let mut child = command
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .unwrap_or_else(|e| panic!("start clipboard peer writer for {self:?}: {e}"));
        child
            .stdin
            .take()
            .unwrap()
            .write_all(text.as_bytes())
            .unwrap();
        assert!(child.wait().unwrap().success(), "peer write failed");
    }

    /// Only Wayland peers can end a selection without owning it.
    fn clear(self) -> bool {
        if self != Self::Wayland {
            return false;
        }
        let status = Command::new("wl-copy")
            .arg("--clear")
            .stdin(Stdio::null())
            .status()
            .expect("start wl-copy --clear");
        assert!(status.success(), "peer clear failed");
        true
    }

    /// Wayland accepts a selection only from a client that received input,
    /// so the owner's window gets one key through the compositor's virtual
    /// keyboard, as a person's keyboard would provide.
    fn send_key_to_owner_window(self) {
        let status = Command::new("wtype")
            .args(["-k", "Shift_L"])
            .stdin(Stdio::null())
            .status()
            .expect("start wtype to focus the owner window");
        assert!(status.success(), "wtype could not reach the compositor");
    }
}

fn owner_child(peer: &str) -> Command {
    let mut command = fixture_command("clipboard::tests_linux::clipboard_owner_child");
    command
        .env("PW_CLIPBOARD_OWNER_FIXTURE", "1")
        .env("PW_CLIPBOARD_PEER", peer);
    command
}

#[test]
fn private_x11_preserves_text_rich_text_and_image_paste() {
    let (_server, display) = start_xvfb();
    run_fixture(
        owner_child("x11")
            .env("DISPLAY", &display)
            .env("GDK_BACKEND", "x11"),
    );
    // Ownership ended with the owner process.
    let after = Peer::X11
        .read_command()
        .env("DISPLAY", &display)
        .env_remove("WAYLAND_DISPLAY")
        .output()
        .unwrap();
    assert!(
        !after.status.success() || after.stdout.is_empty(),
        "released clipboard still served {:?}",
        String::from_utf8_lossy(&after.stdout)
    );
}

#[test]
fn private_wayland_preserves_text_rich_text_and_image_paste() {
    let runtime = TempDir::for_sockets("wayland-clipboard");
    let (_server, socket) = start_sway(&runtime);
    run_fixture(
        owner_child("wayland")
            .env("WAYLAND_DISPLAY", &socket)
            .env("XDG_RUNTIME_DIR", runtime.path())
            .env("GDK_BACKEND", "wayland"),
    );
    let after = Peer::Wayland
        .read_command()
        .env("WAYLAND_DISPLAY", &socket)
        .env("XDG_RUNTIME_DIR", runtime.path())
        .env_remove("DISPLAY")
        .output()
        .unwrap();
    assert!(
        !after.status.success(),
        "released clipboard still served {:?}",
        String::from_utf8_lossy(&after.stdout)
    );
}

#[test]
fn clipboard_owner_child() {
    if std::env::var("PW_CLIPBOARD_OWNER_FIXTURE").as_deref() != Ok("1") {
        return;
    }
    let peer = Peer::from_env();
    gtk::init().expect("initialize GTK on the private display");
    // A mapped window gives the owner focus, as the application's windows do.
    let window = gtk::Window::new(gtk::WindowType::Toplevel);
    window.set_title("Painted Wolf Code clipboard fixture");
    window.set_default_size(320, 200);
    window.show_all();
    let worker = std::thread::spawn(move || {
        let outcome = std::panic::catch_unwind(|| {
            exercise_adapter(peer);
            // The compositor activates a surface only while the seat has a
            // keyboard; one virtual keyboard stays present for the pastes.
            let keyboard = (peer == Peer::Wayland).then(|| {
                OwnedChild(
                    Command::new("wtype")
                        .args(["-k", "Shift_L", "-s", "60000", "-k", "Shift_L"])
                        .stdin(Stdio::null())
                        .spawn()
                        .expect("hold a virtual keyboard for the native pastes"),
                )
            });
            super::tests_native_paste::exercise(move || {
                if peer == Peer::Wayland {
                    peer.send_key_to_owner_window();
                }
            });
            drop(keyboard);
        });
        gtk::glib::MainContext::default().invoke(gtk::main_quit);
        outcome
    });
    gtk::main();
    if let Err(panic) = worker.join().unwrap() {
        std::panic::resume_unwind(panic);
    }
    // WebKitGTK aborts in its exit-time teardown once a web context has run in
    // the process; the child's verdict is complete, so it leaves without it.
    use std::io::Write as _;
    let _ = std::io::stdout().flush();
    // SAFETY: _exit ends this fixture process immediately; nothing runs after it.
    unsafe { libc::_exit(0) }
}

fn exercise_adapter(peer: Peer) {
    let main = GlibMainThread;
    let service = ClipboardService::new(NativeClipboard, crate::test_support::NO_DEADLINE);
    tauri::async_runtime::block_on(async {
        let (reply, facts) = tokio::sync::oneshot::channel();
        main.dispatch(Box::new(move || {
            let _ = reply.send(startup_facts());
        }))
        .unwrap();
        let facts = facts.await.unwrap().unwrap();
        assert_eq!(facts.protocol, peer.protocol());
        assert!(
            !facts.persistence,
            "private displays have no clipboard manager"
        );
        // A fresh private display has no selection to read.
        assert_eq!(service.read(&main).await.unwrap(), "");
        if peer == Peer::Wayland {
            establish_focus(&service, &main).await;
        }

        for text in ["copied λ text\nsecond line", "replacement contents"] {
            service.write(&main, text.into()).await.unwrap();
            peer.wait_for(Some(text));
            assert_eq!(service.read(&main).await.unwrap(), text);
        }

        // The owner keeps serving every peer request, not only the first.
        service.write(&main, "served later ✓".into()).await.unwrap();
        peer.wait_for(Some("served later ✓"));
        assert_eq!(peer.read().as_deref(), Some("served later ✓"));
        assert_eq!(peer.read().as_deref(), Some("served later ✓"));

        // Another application replaces the owner; the adapter reads its text.
        peer.write("peer owned text");
        peer.wait_for(Some("peer owned text"));
        while service.read(&main).await.unwrap() != "peer owned text" {
            std::thread::sleep(Duration::from_millis(50));
        }
        if peer.clear() {
            peer.wait_for(None);
            while !service.read(&main).await.unwrap().is_empty() {
                std::thread::sleep(Duration::from_millis(50));
            }
        }

        // Ownership returns to the adapter.
        service.write(&main, "owner again".into()).await.unwrap();
        peer.wait_for(Some("owner again"));

        // A plain write whose caller already timed out (reply receiver dropped)
        // must be skipped on the main thread and never overwrite a newer copy.
        struct QueueMainThread(std::sync::Mutex<Vec<Box<dyn FnOnce() + Send + 'static>>>);
        impl MainThread for QueueMainThread {
            fn dispatch(
                &self,
                task: Box<dyn FnOnce() + Send + 'static>,
            ) -> Result<(), ClipboardError> {
                self.0.lock().unwrap().push(task);
                Ok(())
            }
        }
        let queued = QueueMainThread(std::sync::Mutex::new(Vec::new()));
        let mut stale_adapter = NativeClipboard;
        let stale_reply = stale_adapter.write_text(&queued, "stale timed-out copy".into());
        drop(stale_reply);
        for task in queued.0.lock().unwrap().drain(..) {
            main.dispatch(task).unwrap();
        }
        let (done_tx, done_rx) = tokio::sync::oneshot::channel();
        main.dispatch(Box::new(move || {
            let _ = done_tx.send(());
        }))
        .unwrap();
        done_rx.await.unwrap();
        assert_eq!(peer.read().as_deref(), Some("owner again"));
        assert_eq!(service.read(&main).await.unwrap(), "owner again");

        service.shutdown(&main);
        service.shutdown(&main);
        assert_eq!(
            service.write(&main, "after exit".into()).await,
            Err(ClipboardError::Stopped)
        );
        assert_eq!(service.read(&main).await, Err(ClipboardError::Stopped));
        // Shutdown only hands text to a manager; this process still serves it.
        assert_eq!(peer.read().as_deref(), Some("owner again"));
    });
}

/// Repeats the key until the compositor accepts a selection from the window,
/// which can only happen once the window is mapped and focused.
async fn establish_focus(service: &ClipboardService<NativeClipboard>, main: &GlibMainThread) {
    loop {
        Peer::Wayland.send_key_to_owner_window();
        service.write(main, "focus probe".into()).await.unwrap();
        std::thread::sleep(Duration::from_millis(200));
        if Peer::Wayland.read().as_deref() == Some("focus probe") {
            return;
        }
    }
}
