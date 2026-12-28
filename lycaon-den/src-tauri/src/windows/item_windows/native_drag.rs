//! Native GTK drag for file tabs on Linux.
//!
//! Wayland gives clients no global pointer or window coordinates, so a tab that
//! leaves its strip is carried by a GTK drag instead of a window that follows
//! the pointer. The compositor names the window under the pointer, and each Den
//! window hit-tests its own tab strip in its own coordinates. The drag carries
//! a shell-minted token (see `transfer`) and only drags from this process are
//! accepted. Where the compositor offers `xdg_toplevel_drag_v1`, the tab's
//! new window follows the pointer during the drag (see `toplevel_drag`): a drop
//! on no Den strip keeps it there and Escape takes it away. Elsewhere a drop on
//! no accepting window tears the tab off into a new window that the compositor
//! places. On X11, Escape keeps the tab. Without the protocol, Wayland
//! compositors report Escape, a drop over no window and a drop on another
//! application as the same cancellation, so each of them tears off.

use std::collections::HashMap;
use std::sync::{LazyLock, Mutex};

use gtk::gdk;
use gtk::glib::Propagation;
use gtk::prelude::*;
use serde::Serialize;
use tauri::{AppHandle, Emitter, Manager, WebviewWindow};

use super::drag::{close_pending_drag, pending_view, promote_pending_drag};
use super::toplevel_drag::{self, live_outcome, LiveOutcome};
use super::transfer::{Delivery, Notice, Refusal, Settled, Transfers};
use super::{
    open_item_window, valid_id, FileTabDragEvent, ItemWindowView, FILE_TAB_DRAG_EVENT,
    FILE_TAB_DROP_TARGETS,
};

const TAB_TARGET: &str = "application/x-paintedwolf-file-tab";
const FILE_TAB_TRANSFER_EVENT: &str = "file-tab-transfer";

static TRANSFERS: LazyLock<Mutex<Transfers>> = LazyLock::new(|| Mutex::new(Transfers::default()));

/// The one GTK drag this process runs at a time.
struct ActiveDrag {
    token: String,
    initiator: String,
    hovered: Option<String>,
    /// The compositor moves a window with this drag; set once it is attached.
    live: Option<String>,
    /// A drag carrying a window ended with a release, wherever it landed.
    dropped: bool,
    /// A Den strip took the tab.
    received: bool,
}

/// Torn-off windows waiting for the initiator's latest draft, by token.
static TORN_OFF: LazyLock<Mutex<HashMap<String, String>>> = LazyLock::new(|| Mutex::new(HashMap::new()));

static ACTIVE: LazyLock<Mutex<Option<ActiveDrag>>> = LazyLock::new(|| Mutex::new(None));

#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
struct TransferSettled {
    token: String,
    outcome: &'static str,
}

fn lock_transfers(transfers: &Mutex<Transfers>) -> std::sync::MutexGuard<'_, Transfers> {
    transfers.lock().unwrap_or_else(|poisoned| poisoned.into_inner())
}

fn transfers() -> std::sync::MutexGuard<'static, Transfers> {
    lock_transfers(&TRANSFERS)
}

fn lock_torn_off(torn_off: &Mutex<HashMap<String, String>>) -> std::sync::MutexGuard<'_, HashMap<String, String>> {
    torn_off.lock().unwrap_or_else(|poisoned| poisoned.into_inner())
}

fn active() -> std::sync::MutexGuard<'static, Option<ActiveDrag>> {
    ACTIVE.lock().unwrap_or_else(|poisoned| poisoned.into_inner())
}

fn refused(refusal: Refusal) -> String {
    format!("file tab transfer refused: {refusal:?}")
}

fn notify(app: &AppHandle, notice: Notice) {
    let outcome = match notice.settled {
        Settled::Committed => "committed",
        Settled::Cancelled => "cancelled",
    };
    let _ = app.emit_to(
        notice.initiator.as_str(),
        FILE_TAB_TRANSFER_EVENT,
        TransferSettled { token: notice.token, outcome },
    );
}

fn tab_event(phase: &str, token: &str, view: &ItemWindowView, x: f64, y: f64, transfer: bool) -> FileTabDragEvent {
    FileTabDragEvent {
        phase: phase.into(),
        drag_label: token.into(),
        project_id: view.project_id.clone(),
        root_id: view.root_id.clone().unwrap_or_default(),
        path: view.path.clone().unwrap_or_default(),
        title: view.title.clone(),
        position_x: x,
        position_y: y,
        transfer,
    }
}

fn deliver_carried_tear_off_with<FPromote, FClose, FNotify>(
    transfers: &Mutex<Transfers>,
    torn_off: &Mutex<HashMap<String, String>>,
    token: &str,
    view: &ItemWindowView,
    promote: FPromote,
    close: FClose,
    mut notify: FNotify,
) -> bool
where
    FPromote: FnOnce(&str, &ItemWindowView) -> Result<(), String>,
    FClose: FnOnce(&str),
    FNotify: FnMut(Notice),
{
    let carried = lock_torn_off(torn_off).remove(token);
    let Some(label) = carried else {
        return false;
    };
    let promoted = promote(&label, view);
    if let Err(err) = &promoted {
        eprintln!("Could not keep the torn-off file window: {err}");
        close(&label);
    }
    let notice = lock_transfers(transfers).torn_off(token, promoted.is_ok());
    if let Some(notice) = notice {
        notify(notice);
    }
    true
}

fn deliver(app: &AppHandle, token: &str, delivery: Delivery) {
    match delivery {
        Delivery::Drop { recipient, x, y, view } => {
            let event = tab_event("drop", token, &view, x, y, true);
            if app.emit_to(recipient.as_str(), FILE_TAB_DRAG_EVENT, event).is_err() {
                let notice = transfers().give_back(token, &recipient);
                if let Ok(notice) = notice {
                    notify(app, notice);
                }
            }
        }
        Delivery::TearOff { view } => {
            let app = app.clone();
            let token = token.to_string();
            let handled = deliver_carried_tear_off_with(
                &TRANSFERS,
                &TORN_OFF,
                &token,
                &view,
                |label, view| {
                    app.get_webview_window(label)
                        .ok_or_else(|| "the torn-off window closed".to_string())
                        .and_then(|window| promote_pending_drag(&app, &window, view))
                },
                |label| close_pending_drag(&app, label),
                |notice| notify(&app, notice),
            );
            if handled {
                return;
            }
            // Window creation re-enters the event loop; leave the GTK callback first.
            tauri::async_runtime::spawn(async move {
                let opened = open_item_window(
                    app.clone(),
                    "file".into(),
                    view.project_id.clone(),
                    None,
                    view.root_id.clone(),
                    view.path.clone(),
                    None,
                    view.title.clone(),
                    None,
                    None,
                    None,
                );
                if let Err(err) = &opened {
                    eprintln!("Could not open the torn-off file window: {err}");
                }
                let notice = transfers().torn_off(&token, opened.is_ok());
                if let Some(notice) = notice {
                    notify(&app, notice);
                }
            });
        }
    }
}

/// Starts carrying a file tab from `window` with a native drag while the
/// pointer button is still held, returning the transfer token.
#[tauri::command(rename = "begin_native_file_tab_drag")]
pub fn ipc_begin_native_file_tab_drag(
    app: AppHandle,
    window: WebviewWindow,
    project_id: String,
    root_id: String,
    path: String,
    title: String,
) -> Result<String, String> {
    if !valid_id(&project_id) || !valid_id(&root_id) || path.trim().is_empty() {
        return Err("invalid file tab".into());
    }
    let initiator = window.label().to_string();
    let token = uuid::Uuid::new_v4().simple().to_string();
    {
        let mut running = active();
        if running.is_some() {
            return Err("a file tab drag is already in progress".into());
        }
        let view = ItemWindowView {
            label: String::new(),
            title,
            view_number: 0,
            kind: "file".into(),
            project_id,
            session_id: None,
            root_id: Some(root_id),
            path: Some(path),
            stage_id: None,
        };
        transfers().begin(token.clone(), &initiator, view).map_err(refused)?;
        *running = Some(ActiveDrag {
            token: token.clone(),
            initiator,
            hovered: None,
            live: None,
            dropped: false,
            received: false,
        });
    }
    let started = token.clone();
    let source = app.clone();
    window
        .with_webview(move |webview| {
            let widget: gtk::Widget = webview.inner().upcast();
            let targets = gtk::TargetList::new(&[gtk::TargetEntry::new(TAB_TARGET, gtk::TargetFlags::SAME_APP, 0)]);
            if toplevel_drag::supported(&widget.display()) {
                toplevel_drag::arm_source();
            }
            if widget
                .drag_begin_with_coordinates(&targets, gdk::DragAction::MOVE, 1, None, -1, -1)
                .is_none()
            {
                toplevel_drag::finish();
                end_active(&started);
                let notice = transfers().cancel(&started);
                if let Some(notice) = notice {
                    notify(&source, notice);
                }
            } else if toplevel_drag::active() {
                carry_window(source, started);
            }
        })
        .map_err(|err| err.to_string())?;
    Ok(token)
}

/// Builds the tab's window and attaches it to the running drag before it maps.
fn carry_window(app: AppHandle, token: String) {
    let Some(view) = transfers().view_of(&token) else {
        return;
    };
    let Some(initiator) = active_token().filter(|(active, _)| *active == token).map(|(_, initiator)| initiator) else {
        return;
    };
    // Window creation re-enters the event loop; leave the GTK callback first.
    tauri::async_runtime::spawn(async move {
        let opened = open_item_window(
            app.clone(),
            "file".into(),
            view.project_id.clone(),
            None,
            view.root_id.clone(),
            view.path.clone(),
            None,
            view.title.clone(),
            None,
            None,
            Some(initiator),
        );
        let label = match opened {
            Ok(label) => label,
            Err(err) => {
                eprintln!("Could not build the carried file window: {err}");
                return;
            }
        };
        let main = app.clone();
        let _ = app.run_on_main_thread(move || attach_window(&main, &token, &label));
    });
}

fn attach_window(app: &AppHandle, token: &str, label: &str) {
    let running = active_token().is_some_and(|(active, _)| active == token);
    let window = app.get_webview_window(label).and_then(|window| window.gtk_window().ok());
    let (Some(window), true) = (window, running && toplevel_drag::active()) else {
        close_pending_drag(app, label);
        return;
    };
    let offset = (super::DROP_POINTER_X_INSET as i32, super::DROP_POINTER_Y_INSET as i32);
    if !toplevel_drag::show_attached(&window, offset) {
        close_pending_drag(app, label);
        return;
    }
    if let Some(drag) = active().as_mut().filter(|drag| drag.token == token) {
        drag.live = Some(label.to_string());
    }
}

fn settle_live_with<FHasPending, FClose, FDeliver, FNotify>(
    transfers: &Mutex<Transfers>,
    torn_off: &Mutex<HashMap<String, String>>,
    token: &str,
    window: &str,
    outcome: LiveOutcome,
    has_pending: FHasPending,
    mut close: FClose,
    deliver: FDeliver,
    mut notify: FNotify,
) where
    FHasPending: FnOnce(&str) -> bool,
    FClose: FnMut(&str),
    FDeliver: FnOnce(&str, Delivery),
    FNotify: FnMut(Notice),
{
    match outcome {
        LiveOutcome::Delivered => close(window),
        LiveOutcome::Reverted => {
            close(window);
            let notice = lock_transfers(transfers).cancel(token);
            if let Some(notice) = notice {
                notify(notice);
            }
        }
        LiveOutcome::TornOff => {
            if !has_pending(window) {
                let notice = lock_transfers(transfers).cancel(token);
                if let Some(notice) = notice {
                    notify(notice);
                }
                return;
            }
            lock_torn_off(torn_off).insert(token.to_string(), window.to_string());
            let tear_off = lock_transfers(transfers).tear_off(token);
            match tear_off {
                Ok(Some(delivery)) => deliver(token, delivery),
                Ok(None) => {}
                Err(refusal) => {
                    eprintln!("{}", refused(refusal));
                    lock_torn_off(torn_off).remove(token);
                    close(window);
                }
            }
        }
    }
}

/// The drag ended while carrying `window`.
fn settle_live(app: &AppHandle, token: &str, window: &str, outcome: LiveOutcome) {
    settle_live_with(
        &TRANSFERS,
        &TORN_OFF,
        token,
        window,
        outcome,
        |label| pending_view(label).is_some(),
        |label| close_pending_drag(app, label),
        |token, delivery| deliver(app, token, delivery),
        |notice| notify(app, notice),
    );
}

fn ready_transfer_with<FDeliver>(
    transfers: &Mutex<Transfers>,
    token: &str,
    caller: &str,
    deliver: FDeliver,
) -> Result<(), String>
where
    FDeliver: FnOnce(&str, Delivery),
{
    let delivery = lock_transfers(transfers).ready(token, caller).map_err(refused)?;
    if let Some(delivery) = delivery {
        deliver(token, delivery);
    }
    Ok(())
}

/// The initiator published the tab's latest draft.
#[tauri::command(rename = "ready_file_tab_transfer")]
pub fn ipc_ready_file_tab_transfer(app: AppHandle, window: WebviewWindow, token: String) -> Result<(), String> {
    ready_transfer_with(&TRANSFERS, &token, window.label(), |token, delivery| deliver(&app, token, delivery))
}

fn abandon_transfer_with<FClose, FNotify>(
    transfers: &Mutex<Transfers>,
    torn_off: &Mutex<HashMap<String, String>>,
    token: &str,
    caller: &str,
    close: FClose,
    mut notify: FNotify,
) -> Result<(), String>
where
    FClose: FnOnce(&str),
    FNotify: FnMut(Notice),
{
    let notice = lock_transfers(transfers).abandon(token, caller).map_err(refused)?;
    let carried = lock_torn_off(torn_off).remove(token);
    if let Some(label) = carried {
        close(&label);
    }
    notify(notice);
    Ok(())
}

/// The initiator could not publish the draft; the tab stays.
#[tauri::command(rename = "abandon_file_tab_transfer")]
pub fn ipc_abandon_file_tab_transfer(app: AppHandle, window: WebviewWindow, token: String) -> Result<(), String> {
    abandon_transfer_with(
        &TRANSFERS,
        &TORN_OFF,
        &token,
        window.label(),
        |label| close_pending_drag(&app, label),
        |notice| notify(&app, notice),
    )
}

/// The recipient opened the delivered file.
#[tauri::command(rename = "commit_file_tab_transfer")]
pub fn ipc_commit_file_tab_transfer(app: AppHandle, window: WebviewWindow, token: String) -> Result<(), String> {
    let notice = transfers().commit(&token, window.label()).map_err(refused)?;
    notify(&app, notice);
    Ok(())
}

/// The recipient could not open the delivered file.
#[tauri::command(rename = "return_file_tab_transfer")]
pub fn ipc_return_file_tab_transfer(app: AppHandle, window: WebviewWindow, token: String) -> Result<(), String> {
    let notice = transfers().give_back(&token, window.label()).map_err(refused)?;
    notify(&app, notice);
    Ok(())
}

fn window_destroyed_with<FClose, FNotify>(
    transfers: &Mutex<Transfers>,
    torn_off: &Mutex<HashMap<String, String>>,
    label: &str,
    mut close: FClose,
    mut notify: FNotify,
) where
    FClose: FnMut(&str),
    FNotify: FnMut(Notice),
{
    let notices = lock_transfers(transfers).window_destroyed(label);
    let snapshot: Vec<(String, String)> = lock_torn_off(torn_off)
        .iter()
        .map(|(token, carried)| (token.clone(), carried.clone()))
        .collect();
    let mut stale_tokens = Vec::new();
    {
        let map = lock_transfers(transfers);
        for (token, carried) in snapshot {
            if map.view_of(&token).is_none() || carried == label {
                stale_tokens.push(token);
            }
        }
    }
    let mut stale_carried = Vec::new();
    if !stale_tokens.is_empty() {
        let mut torn = lock_torn_off(torn_off);
        for token in stale_tokens {
            if let Some(carried) = torn.remove(&token) {
                if carried != label {
                    stale_carried.push(carried);
                }
            }
        }
    }
    for carried in stale_carried {
        close(&carried);
    }
    for notice in notices {
        notify(notice);
    }
}

/// Settles the transfers a destroyed window took part in.
pub(super) fn window_destroyed(app: &AppHandle, label: &str) {
    window_destroyed_with(
        &TRANSFERS,
        &TORN_OFF,
        label,
        |carried| close_pending_drag(app, carried),
        |notice| notify(app, notice),
    );
}

fn end_active(token: &str) -> Option<ActiveDrag> {
    let mut running = active();
    if running.as_ref().is_some_and(|drag| drag.token == token) {
        return running.take();
    }
    None
}

fn carries_tab(context: &gdk::DragContext) -> bool {
    context.list_targets().iter().any(|target| target.name() == TAB_TARGET)
}

/// The drop target the window published, hit-tested in its own coordinates.
fn strip_accepts(label: &str, token: &str, x: f64, y: f64) -> bool {
    let Some(project) = transfers().view_of(token).map(|view| view.project_id) else {
        return false;
    };
    let Ok(targets) = FILE_TAB_DROP_TARGETS.lock() else {
        return false;
    };
    targets.get(label).is_some_and(|target| {
        target.project_id == project
            && x >= target.x
            && x <= target.x + target.width
            && y >= target.y
            && y <= target.y + target.height
    })
}

fn set_hover(app: &AppHandle, label: &str, hover: Option<(f64, f64)>) {
    let (token, previous) = {
        let mut running = active();
        let Some(drag) = running.as_mut() else {
            return;
        };
        let previous = if hover.is_some() {
            drag.hovered.replace(label.into())
        } else if drag.hovered.as_deref() == Some(label) {
            drag.hovered.take()
        } else {
            None
        };
        (drag.token.clone(), previous)
    };
    let Some(view) = transfers().view_of(&token) else {
        return;
    };
    if let Some(previous) = previous.filter(|previous| hover.is_none() || previous != label) {
        let _ = app.emit_to(previous.as_str(), FILE_TAB_DRAG_EVENT, tab_event("leave", &token, &view, 0.0, 0.0, true));
    }
    if let Some((x, y)) = hover {
        let _ = app.emit_to(label, FILE_TAB_DRAG_EVENT, tab_event("hover", &token, &view, x, y, true));
    }
}

fn active_token() -> Option<(String, String)> {
    active().as_ref().map(|drag| (drag.token.clone(), drag.initiator.clone()))
}

/// Accepts a drop of `token` on `label`; false refuses it.
fn accept_drop(app: &AppHandle, label: &str, token: &str, x: f64, y: f64) -> bool {
    if active_token().is_some_and(|(active, initiator)| active == token && initiator == label) {
        // Back on its own strip: an ordinary reorder, nothing changes owner.
        if let Some(drag) = active().as_mut() {
            drag.received = true;
        }
        let view = transfers().view_of(token);
        let notice = transfers().cancel(token);
        if let Some(notice) = notice {
            notify(app, notice);
        }
        if let Some(view) = view {
            let _ = app.emit_to(label, FILE_TAB_DRAG_EVENT, tab_event("drop", token, &view, x, y, false));
        }
        return true;
    }
    let Some(project) = FILE_TAB_DROP_TARGETS
        .lock()
        .ok()
        .and_then(|targets| targets.get(label).map(|target| target.project_id.clone()))
    else {
        return false;
    };
    let dropped = transfers().drop_at(token, label, &project, x, y);
    if dropped.is_ok() {
        if let Some(drag) = active().as_mut().filter(|drag| drag.token == token) {
            drag.received = true;
        }
    }
    match dropped {
        Ok(Some(delivery)) => {
            deliver(app, token, delivery);
            true
        }
        Ok(None) => true,
        Err(refusal) => {
            eprintln!("{}", refused(refusal));
            false
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Protocol {
    Wayland,
    X11,
}

fn protocol(display: &gdk::Display) -> Protocol {
    if display.type_().name() == "GdkWaylandDisplay" {
        Protocol::Wayland
    } else {
        Protocol::X11
    }
}

/// Whether a drag that no window received tears its tab off.
///
/// A Wayland compositor cancels the data source both when the button is
/// released over no accepting surface and when it aborts the drag itself
/// (Mutter on Escape), and GTK reports both as `Error`; the client gets no
/// fact that separates them.
fn tears_off(protocol: Protocol, result: gtk::DragResult) -> bool {
    match result {
        gtk::DragResult::NoTarget => true,
        gtk::DragResult::Error => protocol == Protocol::Wayland,
        _ => false,
    }
}

/// The source settled the drag without a recipient.
fn source_failed(app: &AppHandle, label: &str, protocol: Protocol, result: gtk::DragResult) {
    let Some(token) = active()
        .as_ref()
        .filter(|drag| drag.initiator == label)
        .map(|drag| drag.token.clone())
    else {
        return;
    };
    if tears_off(protocol, result) {
        let delivery = transfers().tear_off(&token);
        if let Ok(Some(delivery)) = delivery {
            deliver(app, &token, delivery);
        }
    } else {
        let notice = transfers().cancel(&token);
        if let Some(notice) = notice {
            notify(app, notice);
        }
    }
}

/// Makes `window`'s web view a source and destination for native tab drags.
/// Drags of other content continue to the web view's own handlers.
pub(crate) fn install(window: &WebviewWindow) {
    let app = window.app_handle().clone();
    let label = window.label().to_string();
    let result = window.with_webview(move |webview| {
        let widget: gtk::Widget = webview.inner().upcast();
        connect_source(&widget, &app, &label);
        connect_destination(&widget, &app, &label);
    });
    if let Err(err) = result {
        eprintln!("Native file tab drag is unavailable for this window: {err}");
    }
}

fn connect_source(widget: &gtk::Widget, app: &AppHandle, label: &str) {
    {
        let label = label.to_string();
        widget.connect_drag_begin(move |_, context| {
            if !carries_tab(context) || !active_token().is_some_and(|(_, initiator)| initiator == label) {
                return;
            }
            context.drag_set_icon_name("text-x-generic", 0, 0);
            context.connect_local("drop-performed", false, |_| {
                if let Some(drag) = active().as_mut() {
                    drag.dropped = true;
                }
                None
            });
        });
    }
    {
        let label = label.to_string();
        widget.connect_drag_data_get(move |widget, context, data, _, _| {
            if !carries_tab(context) {
                return;
            }
            let Some((token, initiator)) = active_token() else {
                return;
            };
            if initiator != label {
                return;
            }
            data.set(&gdk::Atom::intern(TAB_TARGET), 8, token.as_bytes());
            widget.stop_signal_emission_by_name("drag-data-get");
        });
    }
    {
        let app = app.clone();
        let label = label.to_string();
        widget.connect_drag_failed(move |widget, context, result| {
            if !carries_tab(context) {
                return Propagation::Proceed;
            }
            // A drag carrying a window settles when it ends, from the drop itself.
            if !active().as_ref().is_some_and(|drag| drag.live.is_some()) {
                source_failed(&app, &label, protocol(&widget.display()), result);
            }
            // No snap-back animation: the tab either stayed or moved.
            Propagation::Stop
        });
    }
    {
        let app = app.clone();
        let label = label.to_string();
        widget.connect_drag_end(move |_, context| {
            if !carries_tab(context) {
                return;
            }
            let Some((token, initiator)) = active_token() else {
                return;
            };
            if initiator != label {
                return;
            }
            toplevel_drag::finish();
            let Some(drag) = end_active(&token) else {
                return;
            };
            if let Some(hovered) = &drag.hovered {
                let view = transfers().view_of(&token);
                if let Some(view) = view {
                    let _ = app.emit_to(hovered.as_str(), FILE_TAB_DRAG_EVENT, tab_event("leave", &token, &view, 0.0, 0.0, true));
                }
            }
            if let Some(window) = &drag.live {
                settle_live(&app, &token, window, live_outcome(drag.dropped, drag.received));
                return;
            }
            // A drag that ended without a drop or failure keeps its tab.
            let notice = transfers().cancel(&token);
            if let Some(notice) = notice {
                notify(&app, notice);
            }
        });
    }
}

fn connect_destination(widget: &gtk::Widget, app: &AppHandle, label: &str) {
    let atom = gdk::Atom::intern(TAB_TARGET);
    {
        let app = app.clone();
        let label = label.to_string();
        widget.connect_drag_motion(move |_, context, x, y, time| {
            if !carries_tab(context) {
                return false;
            }
            let (x, y) = (f64::from(x), f64::from(y));
            let accepts = context.drag_get_source_widget().is_some()
                && active_token().is_some_and(|(token, _)| strip_accepts(&label, &token, x, y));
            context.drag_status(if accepts { gdk::DragAction::MOVE } else { gdk::DragAction::empty() }, time);
            set_hover(&app, &label, accepts.then_some((x, y)));
            true
        });
    }
    {
        let app = app.clone();
        let label = label.to_string();
        widget.connect_drag_leave(move |_, context, _| {
            if carries_tab(context) {
                set_hover(&app, &label, None);
            }
        });
    }
    {
        let label = label.to_string();
        let atom = atom.clone();
        widget.connect_drag_drop(move |widget, context, x, y, time| {
            if !carries_tab(context) {
                return false;
            }
            let accepts = context.drag_get_source_widget().is_some()
                && active_token().is_some_and(|(token, _)| strip_accepts(&label, &token, f64::from(x), f64::from(y)));
            if accepts {
                widget.drag_get_data(context, &atom, time);
            } else {
                context.drag_finish(false, false, time);
            }
            true
        });
    }
    {
        let app = app.clone();
        let label = label.to_string();
        widget.connect_drag_data_received(move |widget, context, x, y, data, _, time| {
            if data.target().name() != TAB_TARGET {
                return;
            }
            widget.stop_signal_emission_by_name("drag-data-received");
            let accepted = std::str::from_utf8(&data.data())
                .ok()
                .is_some_and(|token| accept_drop(&app, &label, token, f64::from(x), f64::from(y)));
            context.drag_finish(accepted, false, time);
        });
    }
}

#[cfg(test)]
mod tests {
    use super::{tears_off, Protocol};
    use gtk::DragResult;

    #[test]
    fn a_drop_on_no_window_tears_off_on_both_protocols() {
        assert!(tears_off(Protocol::X11, DragResult::NoTarget));
        assert!(tears_off(Protocol::Wayland, DragResult::NoTarget));
    }

    #[test]
    fn a_wayland_cancellation_tears_off_because_the_compositor_reports_every_unreceived_drop_that_way() {
        assert!(tears_off(Protocol::Wayland, DragResult::Error));
        assert!(!tears_off(Protocol::X11, DragResult::Error));
    }

    #[test]
    fn user_cancellation_and_other_results_keep_the_tab() {
        for protocol in [Protocol::Wayland, Protocol::X11] {
            for result in [DragResult::UserCancelled, DragResult::TimeoutExpired, DragResult::GrabBroken, DragResult::Success] {
                assert!(!tears_off(protocol, result), "{protocol:?} {result:?}");
            }
        }
    }

    fn sample_file_view(name: &str) -> super::ItemWindowView {
        super::ItemWindowView {
            label: String::new(),
            title: name.into(),
            view_number: 2,
            kind: "file".into(),
            project_id: "proj-1".into(),
            session_id: None,
            root_id: Some("root-1".into()),
            path: Some(name.into()),
            stage_id: None,
        }
    }

    fn run_bounded<T: Send + 'static>(work: impl FnOnce() -> T + Send + 'static) -> T {
        let (tx, rx) = std::sync::mpsc::channel();
        let handle = std::thread::spawn(move || {
            let value = work();
            let _ = tx.send(value);
        });
        let value = rx
            .recv_timeout(std::time::Duration::from_secs(2))
            .expect("native drag settlement must complete without deadlocking");
        handle.join().expect("settlement worker thread must exit cleanly");
        value
    }

    #[test]
    fn settle_live_ready_first_and_tear_off_first_complete_unlocked_with_single_notice() {
        use std::cell::RefCell;
        use std::collections::HashMap;
        use std::sync::Mutex;
        use super::{
            deliver_carried_tear_off_with, ready_transfer_with, settle_live_with, Delivery, LiveOutcome, Notice,
            Settled, Transfers,
        };

        for (ready_first, promote_ok) in [(true, true), (true, false), (false, true), (false, false)] {
            run_bounded(move || {
                let transfers = Mutex::new(Transfers::default());
                let torn_off = Mutex::new(HashMap::new());
                let token = format!("tok-{ready_first}-{promote_ok}");
                transfers
                    .lock()
                    .unwrap()
                    .begin(token.clone(), "main", sample_file_view("tab.rs"))
                    .unwrap();

                let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());
                let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
                let promote_calls: RefCell<usize> = RefCell::new(0);

                let deliver_cb = |tok: &str, delivery: Delivery| {
                    assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked on entry to deliver");
                    assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked on entry to deliver");
                    match delivery {
                        Delivery::TearOff { view } => {
                            let handled = deliver_carried_tear_off_with(
                                &transfers,
                                &torn_off,
                                tok,
                                &view,
                                |label, _| {
                                    assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during promote");
                                    assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during promote");
                                    assert_eq!(label, "carried-win");
                                    *promote_calls.borrow_mut() += 1;
                                    if promote_ok {
                                        Ok(())
                                    } else {
                                        Err("promotion failed".into())
                                    }
                                },
                                |label| {
                                    assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during close");
                                    assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during close");
                                    closed.borrow_mut().push(label.to_string());
                                },
                                |notice| {
                                    assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during notify");
                                    assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during notify");
                                    notices.borrow_mut().push(notice);
                                },
                            );
                            assert!(handled, "carried tear-off window must be handled synchronously");
                        }
                        Delivery::Drop { .. } => panic!("unexpected drop delivery"),
                    }
                };

                if ready_first {
                    ready_transfer_with(&transfers, &token, "main", deliver_cb).unwrap();
                    assert!(notices.borrow().is_empty(), "ready before tear-off must not settle yet");
                    settle_live_with(
                        &transfers,
                        &torn_off,
                        &token,
                        "carried-win",
                        LiveOutcome::TornOff,
                        |_| true,
                        |label| closed.borrow_mut().push(label.to_string()),
                        deliver_cb,
                        |notice| notices.borrow_mut().push(notice),
                    );
                } else {
                    settle_live_with(
                        &transfers,
                        &torn_off,
                        &token,
                        "carried-win",
                        LiveOutcome::TornOff,
                        |_| true,
                        |label| closed.borrow_mut().push(label.to_string()),
                        deliver_cb,
                        |notice| notices.borrow_mut().push(notice),
                    );
                    assert!(notices.borrow().is_empty(), "tear-off before ready must wait for draft");
                    ready_transfer_with(&transfers, &token, "main", deliver_cb).unwrap();
                }

                assert_eq!(*promote_calls.borrow(), 1);
                let expected_settled = if promote_ok { Settled::Committed } else { Settled::Cancelled };
                let got_notices = notices.borrow();
                assert_eq!(got_notices.len(), 1, "must emit exactly one settlement notice");
                assert_eq!(got_notices[0].initiator, "main");
                assert_eq!(got_notices[0].token, token);
                assert_eq!(got_notices[0].settled, expected_settled);
                if promote_ok {
                    assert!(closed.borrow().is_empty(), "successful promotion must keep carried window");
                } else {
                    assert_eq!(&*closed.borrow(), &["carried-win".to_string()]);
                }
                assert!(torn_off.lock().unwrap().is_empty(), "TORN_OFF entry must be consumed");
                assert!(transfers.lock().unwrap().cancel(&token).is_none(), "settled token cannot cancel again");
                assert!(transfers.lock().unwrap().torn_off(&token, true).is_none(), "settled token cannot re-settle");
            });
        }
    }

    #[test]
    fn interleaving_cancel_abandon_and_window_close_during_unlocked_promote_produces_no_duplicate_notice() {
        use std::cell::RefCell;
        use std::collections::HashMap;
        use std::sync::Mutex;
        use super::{
            deliver_carried_tear_off_with, ready_transfer_with, settle_live_with, Delivery, LiveOutcome, Notice,
            Settled, Transfers,
        };

        // 1. cancel() during promote is a no-op once stage is TearingOff; promote still settles once.
        run_bounded(|| {
            let transfers = Mutex::new(Transfers::default());
            let torn_off = Mutex::new(HashMap::new());
            let token = "tok-interleave-cancel";
            transfers
                .lock()
                .unwrap()
                .begin(token.into(), "main", sample_file_view("a.rs"))
                .unwrap();
            let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());
            ready_transfer_with(&transfers, token, "main", |_, _| panic!("unexpected early deliver")).unwrap();
            settle_live_with(
                &transfers,
                &torn_off,
                token,
                "carried-1",
                LiveOutcome::TornOff,
                |_| true,
                |_| panic!("unexpected close"),
                |tok, delivery| {
                    let Delivery::TearOff { view } = delivery else {
                        panic!("expected tear-off");
                    };
                    deliver_carried_tear_off_with(
                        &transfers,
                        &torn_off,
                        tok,
                        &view,
                        |_, _| {
                            assert!(transfers.lock().unwrap().cancel(tok).is_none());
                            Ok(())
                        },
                        |_| panic!("unexpected close"),
                        |notice| notices.borrow_mut().push(notice),
                    );
                },
                |notice| notices.borrow_mut().push(notice),
            );
            let got = notices.borrow();
            assert_eq!(got.len(), 1);
            assert_eq!(got[0].settled, Settled::Committed);
        });

        // 2. abandon() during unlocked promote settles once as Cancelled; post-promote torn_off is a no-op.
        run_bounded(|| {
            let transfers = Mutex::new(Transfers::default());
            let torn_off = Mutex::new(HashMap::new());
            let token = "tok-interleave-abandon";
            transfers
                .lock()
                .unwrap()
                .begin(token.into(), "main", sample_file_view("b.rs"))
                .unwrap();
            let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());
            ready_transfer_with(&transfers, token, "main", |_, _| panic!("unexpected early deliver")).unwrap();
            settle_live_with(
                &transfers,
                &torn_off,
                token,
                "carried-2",
                LiveOutcome::TornOff,
                |_| true,
                |_| panic!("unexpected close"),
                |tok, delivery| {
                    let Delivery::TearOff { view } = delivery else {
                        panic!("expected tear-off");
                    };
                    deliver_carried_tear_off_with(
                        &transfers,
                        &torn_off,
                        tok,
                        &view,
                        |_, _| {
                            let abandoned = transfers.lock().unwrap().abandon(tok, "main").unwrap();
                            notices.borrow_mut().push(abandoned);
                            Ok(())
                        },
                        |_| panic!("unexpected close"),
                        |notice| notices.borrow_mut().push(notice),
                    );
                },
                |notice| notices.borrow_mut().push(notice),
            );
            let got = notices.borrow();
            assert_eq!(got.len(), 1, "abandon during promote must not combine with torn_off for two notices");
            assert_eq!(got[0].settled, Settled::Cancelled);
        });

        // 3. window_destroyed(initiator) during unlocked promote removes token; post-promote torn_off emits nothing.
        run_bounded(|| {
            let transfers = Mutex::new(Transfers::default());
            let torn_off = Mutex::new(HashMap::new());
            let token = "tok-interleave-close";
            transfers
                .lock()
                .unwrap()
                .begin(token.into(), "main", sample_file_view("c.rs"))
                .unwrap();
            let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());
            ready_transfer_with(&transfers, token, "main", |_, _| panic!("unexpected early deliver")).unwrap();
            settle_live_with(
                &transfers,
                &torn_off,
                token,
                "carried-3",
                LiveOutcome::TornOff,
                |_| true,
                |_| panic!("unexpected close"),
                |tok, delivery| {
                    let Delivery::TearOff { view } = delivery else {
                        panic!("expected tear-off");
                    };
                    deliver_carried_tear_off_with(
                        &transfers,
                        &torn_off,
                        tok,
                        &view,
                        |_, _| {
                            let destroyed = transfers.lock().unwrap().window_destroyed("main");
                            assert!(destroyed.is_empty(), "destroyed initiator receives no notice");
                            Ok(())
                        },
                        |_| panic!("unexpected close"),
                        |notice| notices.borrow_mut().push(notice),
                    );
                },
                |notice| notices.borrow_mut().push(notice),
            );
            assert!(notices.borrow().is_empty(), "destroyed initiator must not be notified after promote");
            assert!(torn_off.lock().unwrap().is_empty());
        });

        // 4. settle_live(TornOff) after prior abandon refuses cleanly, clears TORN_OFF, and closes with lock released.
        run_bounded(|| {
            let transfers = Mutex::new(Transfers::default());
            let torn_off = Mutex::new(HashMap::new());
            let token = "tok-refused-tear-off";
            transfers
                .lock()
                .unwrap()
                .begin(token.into(), "main", sample_file_view("d.rs"))
                .unwrap();
            let _ = transfers.lock().unwrap().abandon(token, "main").unwrap();
            let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
            settle_live_with(
                &transfers,
                &torn_off,
                token,
                "carried-4",
                LiveOutcome::TornOff,
                |_| true,
                |label| {
                    assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked on refusal close");
                    assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked on refusal close");
                    closed.borrow_mut().push(label.to_string());
                },
                |_, _| panic!("refused tear-off must not deliver"),
                |_| panic!("refused tear-off must not notify"),
            );
            assert_eq!(&*closed.borrow(), &["carried-4".to_string()]);
            assert!(torn_off.lock().unwrap().is_empty());
        });

        // 5. settle_live(Reverted) releases TRANSFERS before notify.
        run_bounded(|| {
            let transfers = Mutex::new(Transfers::default());
            let torn_off = Mutex::new(HashMap::new());
            let token = "tok-reverted";
            transfers
                .lock()
                .unwrap()
                .begin(token.into(), "main", sample_file_view("e.rs"))
                .unwrap();
            let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());
            let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
            settle_live_with(
                &transfers,
                &torn_off,
                token,
                "carried-5",
                LiveOutcome::Reverted,
                |_| true,
                |label| {
                    assert!(transfers.try_lock().is_ok());
                    closed.borrow_mut().push(label.to_string());
                },
                |_, _| panic!("reverted must not deliver"),
                |notice| {
                    assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during reverted notify");
                    notices.borrow_mut().push(notice);
                },
            );
            assert_eq!(&*closed.borrow(), &["carried-5".to_string()]);
            assert_eq!(notices.borrow().len(), 1);
            assert_eq!(notices.borrow()[0].settled, Settled::Cancelled);
        });
    }

    #[test]
    fn abandon_and_initiator_destroy_before_ready_clean_up_torn_off_window_and_map() {
        use std::cell::RefCell;
        use std::collections::HashMap;
        use std::sync::Mutex;
        use super::{
            abandon_transfer_with, settle_live_with, window_destroyed_with, LiveOutcome, Notice, Settled, Transfers,
        };

        // 1. TornOff before ready leaves carried window in TORN_OFF; abandon closes it and clears TORN_OFF.
        run_bounded(|| {
            let transfers = Mutex::new(Transfers::default());
            let torn_off = Mutex::new(HashMap::new());
            let token = "tok-torn-off-then-abandon";
            transfers
                .lock()
                .unwrap()
                .begin(token.into(), "main", sample_file_view("abandon.rs"))
                .unwrap();
            let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
            let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());

            settle_live_with(
                &transfers,
                &torn_off,
                token,
                "carried-abandon",
                LiveOutcome::TornOff,
                |_| true,
                |label| closed.borrow_mut().push(label.to_string()),
                |_, _| panic!("not ready yet: must wait for draft"),
                |_| panic!("not ready yet: must not notify"),
            );
            assert_eq!(torn_off.lock().unwrap().get(token).map(String::as_str), Some("carried-abandon"));

            abandon_transfer_with(
                &transfers,
                &torn_off,
                token,
                "main",
                |label| {
                    assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during abandon close");
                    assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during abandon close");
                    closed.borrow_mut().push(label.to_string());
                },
                |notice| {
                    assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during abandon notify");
                    assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during abandon notify");
                    notices.borrow_mut().push(notice);
                },
            )
            .unwrap();

            assert!(torn_off.lock().unwrap().is_empty(), "abandon must remove TORN_OFF entry");
            assert_eq!(&*closed.borrow(), &["carried-abandon".to_string()]);
            assert_eq!(notices.borrow().len(), 1);
            assert_eq!(notices.borrow()[0].settled, Settled::Cancelled);
        });

        // 2. TornOff before ready followed by initiator destruction clears TORN_OFF and closes carried window.
        run_bounded(|| {
            let transfers = Mutex::new(Transfers::default());
            let torn_off = Mutex::new(HashMap::new());
            let token = "tok-torn-off-then-destroy";
            transfers
                .lock()
                .unwrap()
                .begin(token.into(), "main", sample_file_view("destroy.rs"))
                .unwrap();
            let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
            let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());

            settle_live_with(
                &transfers,
                &torn_off,
                token,
                "carried-destroy",
                LiveOutcome::TornOff,
                |_| true,
                |label| closed.borrow_mut().push(label.to_string()),
                |_, _| panic!("not ready yet: must wait for draft"),
                |_| panic!("not ready yet: must not notify"),
            );
            assert_eq!(torn_off.lock().unwrap().get(token).map(String::as_str), Some("carried-destroy"));

            window_destroyed_with(
                &transfers,
                &torn_off,
                "main",
                |label| {
                    assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during destroy close");
                    assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during destroy close");
                    closed.borrow_mut().push(label.to_string());
                },
                |notice| notices.borrow_mut().push(notice),
            );

            assert!(torn_off.lock().unwrap().is_empty(), "initiator destroy must remove TORN_OFF entry");
            assert_eq!(&*closed.borrow(), &["carried-destroy".to_string()]);
            assert!(notices.borrow().is_empty(), "destroyed initiator receives no notice");
        });
    }
}
