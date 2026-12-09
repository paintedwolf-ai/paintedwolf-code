//! Store the logical bounds GTK accepts when building a replacement main window.

use std::cell::Cell;
use std::rc::Rc;

use gtk::gdk::WindowState;
use gtk::glib;
use gtk::prelude::*;

use super::{
    geometry_path, sanitize_for_save, save_to_path, WindowGeometry, DEFAULT_MIN_HEIGHT,
    DEFAULT_MIN_WIDTH, SAVE_DEBOUNCE,
};

fn persist(window: &gtk::ApplicationWindow, last: &Cell<Option<WindowGeometry>>) {
    let Some(native) = window.window() else {
        return;
    };
    let state = native.state();
    // The replacement window is placed by its outer frame, including any CSD shadow.
    let frame = native.frame_extents();
    // GTK's logical size excludes the transparent client-side resize border.
    let (width, height) = window.size();
    let bounds = WindowGeometry {
        x: frame.x().into(),
        y: frame.y().into(),
        width: width.into(),
        height: height.into(),
    };
    let Some(bounds) = sanitize_for_save(
        bounds,
        DEFAULT_MIN_WIDTH,
        DEFAULT_MIN_HEIGHT,
        state.contains(WindowState::ICONIFIED),
        state.contains(WindowState::FULLSCREEN),
    ) else {
        return;
    };
    if last.get() == Some(bounds) {
        return;
    }
    match geometry_path().and_then(|path| save_to_path(&path, bounds)) {
        Ok(()) => last.set(Some(bounds)),
        Err(err) => eprintln!("window geometry save failed: {err}"),
    }
}

/// Observe completed native configurations and flush the final bounds when closing.
pub fn install(window: &tauri::WebviewWindow) {
    let target = window.clone();
    if let Err(err) = window.run_on_main_thread(move || {
        let Ok(window) = target.gtk_window() else {
            return;
        };
        let pending = Rc::new(Cell::new(None::<glib::SourceId>));
        let last = Rc::new(Cell::new(None));
        let last_on_close = last.clone();
        let close_timer = pending.clone();
        window.connect_delete_event(move |window, _| {
            if let Some(timer) = close_timer.take() {
                timer.remove();
            }
            persist(window, &last_on_close);
            glib::Propagation::Proceed
        });
        window.connect_configure_event(move |window, _| {
            if let Some(timer) = pending.take() {
                timer.remove();
            }
            let weak = window.downgrade();
            let timer = pending.clone();
            let last = last.clone();
            pending.set(Some(glib::timeout_add_local_once(
                SAVE_DEBOUNCE,
                move || {
                    timer.take();
                    if let Some(window) = weak.upgrade() {
                        persist(&window, &last);
                    }
                },
            )));
            false
        });
    }) {
        eprintln!("window geometry observation failed: {err}");
    }
}
