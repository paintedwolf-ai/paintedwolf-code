use std::collections::HashMap;
use std::sync::{LazyLock, Mutex};
use std::time::Duration;
use tokio::sync::oneshot;

use super::presentation::{
    emit_workspace_view_presentations_changed, seed_item_window_presentation,
};
use super::{
    emit_item_window_views_changed, open_item_window, valid_id, FileTabDragEvent,
    FileTabDropTarget, ItemWindowView, DROP_POINTER_X_INSET, DROP_POINTER_Y_INSET,
    FILE_TAB_DRAG_EVENT, FILE_TAB_DROP_TARGETS, ITEM_WINDOW_VIEWS, PENDING_ITEM_WINDOW_DRAGS,
};
use tauri::{AppHandle, Emitter, LogicalPosition, Manager, WebviewWindow};

const DROP_ACK_TIMEOUT: Duration = Duration::from_secs(5);

struct PendingDropAck {
    recipient: String,
    tx: oneshot::Sender<bool>,
}

#[derive(Default)]
struct DropAcks {
    by_label: HashMap<String, PendingDropAck>,
}

impl DropAcks {
    fn register(&mut self, drag_label: String, recipient: String) -> oneshot::Receiver<bool> {
        let (tx, rx) = oneshot::channel();
        if let Some(previous) = self.by_label.insert(drag_label, PendingDropAck { recipient, tx }) {
            let _ = previous.tx.send(false);
        }
        rx
    }

    fn settle(&mut self, drag_label: &str, caller: &str, accepted: bool) -> bool {
        let matches = self
            .by_label
            .get(drag_label)
            .is_some_and(|ack| ack.recipient == caller);
        if !matches {
            return false;
        }
        if let Some(ack) = self.by_label.remove(drag_label) {
            let _ = ack.tx.send(accepted);
            return true;
        }
        false
    }

    fn cancel_for_window(&mut self, label: &str) {
        let labels: Vec<String> = self
            .by_label
            .iter()
            .filter(|(_, ack)| ack.recipient == label)
            .map(|(drag_label, _)| drag_label.clone())
            .collect();
        for drag_label in labels {
            if let Some(ack) = self.by_label.remove(&drag_label) {
                let _ = ack.tx.send(false);
            }
        }
    }

    fn remove(&mut self, drag_label: &str) {
        self.by_label.remove(drag_label);
    }
}

static PENDING_DROP_ACKS: LazyLock<Mutex<DropAcks>> = LazyLock::new(|| Mutex::new(DropAcks::default()));

#[derive(Debug, PartialEq, Eq)]
enum DropOutcome {
    Accepted,
    Refused,
    EmitFailed,
}

async fn finish_target_drop_with<FEmit, FLeave, FTake, FClose, FFocus>(
    acks: &Mutex<DropAcks>,
    label: &str,
    target: &str,
    timeout: Duration,
    emit_drop: FEmit,
    emit_leave: FLeave,
    take_pending: FTake,
    close_drag: FClose,
    focus_target: FFocus,
) -> Result<DropOutcome, String>
where
    FEmit: FnOnce() -> Result<(), String>,
    FLeave: FnOnce(),
    FTake: FnOnce() -> Result<(), String>,
    FClose: FnOnce() -> Result<(), String>,
    FFocus: FnOnce(),
{
    let rx = acks
        .lock()
        .map_err(|_| "file tab drop ack registry lock poisoned".to_string())?
        .register(label.to_string(), target.to_string());
    if emit_drop().is_err() {
        if let Ok(mut guard) = acks.lock() {
            guard.remove(label);
        }
        emit_leave();
        return Ok(DropOutcome::EmitFailed);
    }
    let accepted = matches!(tokio::time::timeout(timeout, rx).await, Ok(Ok(true)));
    if let Ok(mut guard) = acks.lock() {
        guard.remove(label);
    }
    take_pending()?;
    close_drag()?;
    if accepted {
        focus_target();
        Ok(DropOutcome::Accepted)
    } else {
        emit_leave();
        Ok(DropOutcome::Refused)
    }
}

pub(super) fn window_destroyed(label: &str) {
    if let Ok(mut acks) = PENDING_DROP_ACKS.lock() {
        acks.cancel_for_window(label);
    }
}

fn settle_pending_drop(token: &str, caller: &str, accepted: bool) -> Result<bool, String> {
    Ok(PENDING_DROP_ACKS
        .lock()
        .map_err(|_| "file tab drop ack registry lock poisoned".to_string())?
        .settle(token, caller, accepted))
}

#[tauri::command(rename = "commit_file_tab_transfer")]
pub fn ipc_commit_file_tab_transfer(
    app: AppHandle,
    window: WebviewWindow,
    token: String,
) -> Result<(), String> {
    if settle_pending_drop(&token, window.label(), true)? {
        return Ok(());
    }
    #[cfg(target_os = "linux")]
    {
        return super::native_drag::settle_file_tab_transfer(&app, window.label(), &token, true);
    }
    #[cfg(not(target_os = "linux"))]
    {
        let _ = app;
        Err("unknown file tab transfer".into())
    }
}

#[tauri::command(rename = "return_file_tab_transfer")]
pub fn ipc_return_file_tab_transfer(
    app: AppHandle,
    window: WebviewWindow,
    token: String,
) -> Result<(), String> {
    if settle_pending_drop(&token, window.label(), false)? {
        return Ok(());
    }
    #[cfg(target_os = "linux")]
    {
        return super::native_drag::settle_file_tab_transfer(&app, window.label(), &token, false);
    }
    #[cfg(not(target_os = "linux"))]
    {
        let _ = app;
        Err("unknown file tab transfer".into())
    }
}

#[tauri::command(rename = "begin_file_item_window_drag")]
pub fn ipc_begin_file_item_window_drag(
    app: AppHandle,
    window: WebviewWindow,
    project_id: String,
    root_id: String,
    path: String,
    file_id: Option<String>,
    worktree_id: Option<String>,
    branch_id: Option<String>,
    title: String,
    position_x: f64,
    position_y: f64,
) -> Result<String, String> {
    open_item_window(
        app,
        "file".into(),
        project_id,
        None,
        Some(root_id),
        Some(path),
        file_id,
        worktree_id,
        branch_id,
        None,
        title,
        Some(position_x),
        Some(position_y),
        Some(window.label().to_string()),
    )
}

/// Takes every drag this initiator left pending out of the registry.
pub(super) fn take_pending_drags_for(
    initiator_label: &str,
) -> Result<Vec<(String, ItemWindowView, Option<String>)>, String> {
    let mut drags = PENDING_ITEM_WINDOW_DRAGS
        .lock()
        .map_err(|_| "item window drag registry lock poisoned".to_string())?;
    let labels: Vec<String> = drags
        .iter()
        .filter(|(_, drag)| drag.initiator_label == initiator_label)
        .map(|(label, _)| label.clone())
        .collect();
    Ok(labels
        .into_iter()
        .filter_map(|label| {
            drags
                .remove(&label)
                .map(|drag| (label, drag.view, drag.hovered_target))
        })
        .collect())
}

/// Hidden pending windows require explicit cleanup.
pub(super) fn discard_pending_drags_for(
    app: &AppHandle,
    initiator_label: &str,
) -> Result<Vec<String>, String> {
    let pending = take_pending_drags_for(initiator_label)?;
    let mut discarded = Vec::with_capacity(pending.len());
    for (label, view, hovered_target) in pending {
        if let Some(target) = hovered_target {
            let _ = emit_file_tab_drag_event(app, &target, "leave", &label, &view, 0.0, 0.0, false);
        }
        if let Some(drag_window) = app.get_webview_window(&label) {
            let _ = drag_window.close();
        }
        discarded.push(label);
    }
    Ok(discarded)
}

#[tauri::command(rename = "discard_pending_item_window_drags")]
pub fn ipc_discard_pending_item_window_drags(
    app: AppHandle,
    window: WebviewWindow,
) -> Result<Vec<String>, String> {
    discard_pending_drags_for(&app, window.label())
}

fn pending_drag_view(
    initiator: &WebviewWindow,
    label: &str,
) -> Result<Option<ItemWindowView>, String> {
    let drags = PENDING_ITEM_WINDOW_DRAGS
        .lock()
        .map_err(|_| "item window drag registry lock poisoned".to_string())?;
    Ok(drags
        .get(label)
        .and_then(|drag| (drag.initiator_label == initiator.label()).then(|| drag.view.clone())))
}

#[tauri::command(rename = "update_file_tab_drop_target")]
pub fn ipc_update_file_tab_drop_target(
    window: WebviewWindow,
    project_id: String,
    x: f64,
    y: f64,
    width: f64,
    height: f64,
) -> Result<(), String> {
    if !valid_id(&project_id)
        || ![x, y, width, height].into_iter().all(f64::is_finite)
        || width <= 0.0
        || height <= 0.0
    {
        return Err("invalid file tab drop target".into());
    }
    FILE_TAB_DROP_TARGETS
        .lock()
        .map_err(|_| "file tab drop target registry lock poisoned".to_string())?
        .insert(
            window.label().to_string(),
            FileTabDropTarget {
                project_id,
                x,
                y,
                width,
                height,
            },
        );
    Ok(())
}

#[tauri::command(rename = "clear_file_tab_drop_target")]
pub fn ipc_clear_file_tab_drop_target(window: WebviewWindow) -> Result<(), String> {
    FILE_TAB_DROP_TARGETS
        .lock()
        .map_err(|_| "file tab drop target registry lock poisoned".to_string())?
        .remove(window.label());
    Ok(())
}

/// The window whose tab strip is under the screen point, and the point in that
/// window's client coordinates.
fn file_tab_drop_target_at(
    app: &AppHandle,
    initiator_label: &str,
    drag_label: &str,
    project_id: &str,
    x: f64,
    y: f64,
) -> Option<(String, f64, f64)> {
    let targets = FILE_TAB_DROP_TARGETS.lock().ok()?.clone();
    targets.into_iter().find_map(|(label, target)| {
        if label == initiator_label || label == drag_label || target.project_id != project_id {
            return None;
        }
        let target_window = app.get_webview_window(&label)?;
        let scale = target_window.scale_factor().ok()?;
        let origin = target_window
            .inner_position()
            .ok()?
            .to_logical::<f64>(scale);
        let (local_x, local_y) = (x - origin.x, y - origin.y);
        (local_x >= target.x
            && local_x <= target.x + target.width
            && local_y >= target.y
            && local_y <= target.y + target.height)
            .then_some((label, local_x, local_y))
    })
}

fn emit_file_tab_drag_event(
    app: &AppHandle,
    target_label: &str,
    phase: &str,
    drag_label: &str,
    view: &ItemWindowView,
    position_x: f64,
    position_y: f64,
    transfer: bool,
) -> Result<(), String> {
    app.emit_to(
        target_label,
        FILE_TAB_DRAG_EVENT,
        FileTabDragEvent {
            phase: phase.into(),
            drag_label: drag_label.into(),
            project_id: view.project_id.clone(),
            root_id: view.root_id.clone().unwrap_or_default(),
            path: view.path.clone().unwrap_or_default(),
            file_id: view.file_id.clone(),
            worktree_id: view.worktree_id.clone(),
            branch_id: view.branch_id.clone(),
            title: view.title.clone(),
            position_x,
            position_y,
            transfer,
        },
    )
    .map_err(|err| err.to_string())
}

fn set_pending_drag_hover(
    initiator: &WebviewWindow,
    label: &str,
    target: Option<String>,
) -> Result<Option<String>, String> {
    let mut drags = PENDING_ITEM_WINDOW_DRAGS
        .lock()
        .map_err(|_| "item window drag registry lock poisoned".to_string())?;
    let Some(drag) = drags.get_mut(label) else {
        return Ok(None);
    };
    if drag.initiator_label != initiator.label() {
        return Ok(None);
    }
    Ok(std::mem::replace(&mut drag.hovered_target, target))
}

fn set_drag_window_position(window: &WebviewWindow, x: f64, y: f64) -> Result<(), String> {
    if !x.is_finite() || !y.is_finite() {
        return Err("invalid item window drag position".into());
    }
    window
        .set_position(LogicalPosition::new(
            x - DROP_POINTER_X_INSET,
            y - DROP_POINTER_Y_INSET,
        ))
        .map_err(|err| err.to_string())
}

#[tauri::command(rename = "move_item_window_drag")]
pub fn ipc_move_item_window_drag(
    app: AppHandle,
    window: WebviewWindow,
    label: String,
    position_x: f64,
    position_y: f64,
) -> Result<bool, String> {
    let Some(view) = pending_drag_view(&window, &label)? else {
        return Ok(false);
    };
    let Some(drag_window) = app.get_webview_window(&label) else {
        return Ok(false);
    };
    set_drag_window_position(&drag_window, position_x, position_y)?;
    let hit = file_tab_drop_target_at(
        &app,
        window.label(),
        &label,
        &view.project_id,
        position_x,
        position_y,
    );
    let target = hit.as_ref().map(|(target, _, _)| target.clone());
    let (local_x, local_y) = hit.as_ref().map_or((0.0, 0.0), |(_, x, y)| (*x, *y));
    let previous = set_pending_drag_hover(&window, &label, target.clone())?;
    if previous != target {
        if let Some(previous) = previous {
            let _ = emit_file_tab_drag_event(
                &app, &previous, "leave", &label, &view, position_x, position_y, false,
            );
        }
    }
    if let Some(target) = target {
        let _ = drag_window.hide();
        let _ = emit_file_tab_drag_event(
            &app, &target, "hover", &label, &view, local_x, local_y, false,
        );
    } else {
        let _ = drag_window.show();
    }
    Ok(true)
}

#[tauri::command(rename = "finish_item_window_drag")]
pub async fn ipc_finish_item_window_drag(
    app: AppHandle,
    window: WebviewWindow,
    label: String,
    position_x: f64,
    position_y: f64,
) -> Result<bool, String> {
    let Some(view) = pending_drag_view(&window, &label)? else {
        return Ok(false);
    };
    let Some(drag_window) = app.get_webview_window(&label) else {
        return Ok(false);
    };
    set_drag_window_position(&drag_window, position_x, position_y)?;
    let hit = file_tab_drop_target_at(
        &app,
        window.label(),
        &label,
        &view.project_id,
        position_x,
        position_y,
    );
    let target = hit.as_ref().map(|(target, _, _)| target.clone());
    let (local_x, local_y) = hit.as_ref().map_or((0.0, 0.0), |(_, x, y)| (*x, *y));
    let previous = set_pending_drag_hover(&window, &label, target.clone())?;
    if previous != target {
        if let Some(previous) = previous {
            let _ = emit_file_tab_drag_event(
                &app, &previous, "leave", &label, &view, position_x, position_y, false,
            );
        }
    }
    if let Some(target) = target {
        let outcome = finish_target_drop_with(
            &PENDING_DROP_ACKS,
            &label,
            &target,
            DROP_ACK_TIMEOUT,
            || {
                emit_file_tab_drag_event(
                    &app, &target, "drop", &label, &view, local_x, local_y, true,
                )
            },
            || {
                let _ = emit_file_tab_drag_event(
                    &app, &target, "leave", &label, &view, position_x, position_y, false,
                );
            },
            || {
                PENDING_ITEM_WINDOW_DRAGS
                    .lock()
                    .map_err(|_| "item window drag registry lock poisoned".to_string())?
                    .remove(&label);
                Ok(())
            },
            || drag_window.close().map_err(|err| err.to_string()),
            || {
                if let Some(target_window) = app.get_webview_window(&target) {
                    let _ = target_window.set_focus();
                }
            },
        )
        .await?;
        match outcome {
            DropOutcome::Accepted => return Ok(true),
            DropOutcome::Refused => return Ok(false),
            DropOutcome::EmitFailed => {}
        }
    }
    promote_pending_drag(&app, &drag_window, &view)?;
    Ok(true)
}

/// A pending drag window becomes an ordinary item window holding its view.
pub(super) fn promote_pending_drag(
    app: &AppHandle,
    drag_window: &WebviewWindow,
    view: &ItemWindowView,
) -> Result<(), String> {
    let label = drag_window.label().to_string();
    drag_window
        .set_ignore_cursor_events(false)
        .map_err(|err| err.to_string())?;
    drag_window
        .set_focusable(true)
        .map_err(|err| err.to_string())?;
    drag_window
        .set_always_on_top(false)
        .map_err(|err| err.to_string())?;
    drag_window
        .set_skip_taskbar(false)
        .map_err(|err| err.to_string())?;
    PENDING_ITEM_WINDOW_DRAGS
        .lock()
        .map_err(|_| "item window drag registry lock poisoned".to_string())?
        .remove(&label);
    ITEM_WINDOW_VIEWS
        .lock()
        .map_err(|_| "item window registry lock poisoned".to_string())?
        .insert(label.clone(), view.clone());
    seed_item_window_presentation(&label, view)?;
    emit_item_window_views_changed(app);
    emit_workspace_view_presentations_changed(app);
    let _ = drag_window.show();
    let _ = drag_window.set_focus();
    Ok(())
}

/// The view a pending drag window was built for, without checking its initiator.
#[cfg(target_os = "linux")]
pub(super) fn pending_view(label: &str) -> Option<ItemWindowView> {
    PENDING_ITEM_WINDOW_DRAGS
        .lock()
        .ok()
        .and_then(|drags| drags.get(label).map(|drag| drag.view.clone()))
}

/// Closes a pending drag window that will not hold its view.
#[cfg(target_os = "linux")]
pub(super) fn close_pending_drag(app: &AppHandle, label: &str) {
    if let Ok(mut drags) = PENDING_ITEM_WINDOW_DRAGS.lock() {
        drags.remove(label);
    }
    if let Some(window) = app.get_webview_window(label) {
        let _ = window.close();
    }
}

#[tauri::command(rename = "cancel_item_window_drag")]
pub fn ipc_cancel_item_window_drag(
    app: AppHandle,
    window: WebviewWindow,
    label: String,
) -> Result<bool, String> {
    let Some(view) = pending_drag_view(&window, &label)? else {
        return Ok(false);
    };
    let pending = PENDING_ITEM_WINDOW_DRAGS
        .lock()
        .map_err(|_| "item window drag registry lock poisoned".to_string())?
        .remove(&label);
    if let Some(target) = pending.and_then(|drag| drag.hovered_target) {
        let _ = emit_file_tab_drag_event(&app, &target, "leave", &label, &view, 0.0, 0.0, false);
    }
    let Some(drag_window) = app.get_webview_window(&label) else {
        return Ok(false);
    };
    drag_window.close().map_err(|err| err.to_string())?;
    Ok(true)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::Arc;

    #[tokio::test]
    async fn refused_drop_returns_refused_and_does_not_focus_target() {
        let acks = Arc::new(Mutex::new(DropAcks::default()));
        let acks_for_target = Arc::clone(&acks);
        let closed = AtomicBool::new(false);
        let focused = AtomicBool::new(false);
        let left = AtomicBool::new(false);
        let removed = AtomicBool::new(false);

        let outcome = finish_target_drop_with(
            &acks,
            "drag-1",
            "target-win",
            Duration::from_secs(5),
            || {
                assert!(acks_for_target.lock().unwrap().settle("drag-1", "target-win", false));
                Ok(())
            },
            || left.store(true, Ordering::SeqCst),
            || {
                removed.store(true, Ordering::SeqCst);
                Ok(())
            },
            || {
                closed.store(true, Ordering::SeqCst);
                Ok(())
            },
            || focused.store(true, Ordering::SeqCst),
        )
        .await
        .unwrap();

        assert_eq!(outcome, DropOutcome::Refused);
        assert!(removed.load(Ordering::SeqCst));
        assert!(closed.load(Ordering::SeqCst));
        assert!(left.load(Ordering::SeqCst));
        assert!(!focused.load(Ordering::SeqCst));
    }

    #[tokio::test]
    async fn accepted_drop_returns_accepted_and_focuses_target() {
        let acks = Arc::new(Mutex::new(DropAcks::default()));
        let acks_for_target = Arc::clone(&acks);
        let focused = AtomicBool::new(false);
        let left = AtomicBool::new(false);

        let outcome = finish_target_drop_with(
            &acks,
            "drag-2",
            "target-win",
            Duration::from_secs(5),
            || {
                // Wrong window cannot settle the pending drop.
                assert!(!acks_for_target.lock().unwrap().settle("drag-2", "other-win", false));
                assert!(acks_for_target.lock().unwrap().settle("drag-2", "target-win", true));
                Ok(())
            },
            || left.store(true, Ordering::SeqCst),
            || Ok(()),
            || Ok(()),
            || focused.store(true, Ordering::SeqCst),
        )
        .await
        .unwrap();

        assert_eq!(outcome, DropOutcome::Accepted);
        assert!(focused.load(Ordering::SeqCst));
        assert!(!left.load(Ordering::SeqCst));
    }

    #[tokio::test(start_paused = true)]
    async fn destroyed_target_window_refuses_pending_drop() {
        let acks = Arc::new(Mutex::new(DropAcks::default()));
        let acks_for_destroy = Arc::clone(&acks);
        let start = tokio::time::Instant::now();
        let outcome = finish_target_drop_with(
            &acks,
            "drag-3",
            "target-win",
            Duration::from_secs(5),
            || {
                acks_for_destroy.lock().unwrap().cancel_for_window("target-win");
                Ok(())
            },
            || {},
            || Ok(()),
            || Ok(()),
            || {},
        )
        .await
        .unwrap();

        assert_eq!(outcome, DropOutcome::Refused);
        assert_eq!(
            start.elapsed(),
            Duration::ZERO,
            "destroyed window must refuse the pending drop immediately without waiting for timeout"
        );
    }

    #[tokio::test(start_paused = true)]
    async fn unanswered_drop_times_out_as_refused() {
        let acks = Mutex::new(DropAcks::default());
        let outcome = finish_target_drop_with(
            &acks,
            "drag-4",
            "target-win",
            Duration::from_secs(5),
            || Ok(()),
            || {},
            || Ok(()),
            || Ok(()),
            || {},
        )
        .await
        .unwrap();

        assert_eq!(outcome, DropOutcome::Refused);
    }
}
