//! Atomic main-window geometry persistence and monitor-clamped recovery.

use std::fs;
use std::path::{Path, PathBuf};
#[cfg(not(target_os = "linux"))]
use std::sync::{Arc, Mutex};
use std::time::Duration;
#[cfg(any(not(target_os = "linux"), test))]
use std::time::Instant;

use serde::{Deserialize, Serialize};
use tauri::utils::config::WindowConfig;
use tauri::{AppHandle, Monitor, Runtime};
#[cfg(not(target_os = "linux"))]
use tauri::{WebviewWindow, WindowEvent};

#[cfg(target_os = "linux")]
mod gtk_geometry;
#[cfg(target_os = "linux")]
pub use gtk_geometry::install;

const FILE_NAME: &str = "window-geometry.json";
const FORMAT_VERSION: u32 = 1;
const DEFAULT_MIN_WIDTH: f64 = 720.0;
const DEFAULT_MIN_HEIGHT: f64 = 480.0;
const MAX_DIMENSION: f64 = 16_384.0;
const MAX_FILE_BYTES: u64 = 16 * 1024;
const SAVE_DEBOUNCE: Duration = Duration::from_millis(150);

/// Logical window position and inner size.
#[derive(Debug, Clone, Copy, PartialEq, Serialize, Deserialize)]
pub struct WindowGeometry {
    pub x: f64,
    pub y: f64,
    pub width: f64,
    pub height: f64,
}

/// Logical monitor work area used to clamp restored window bounds.
#[derive(Debug, Clone, Copy, PartialEq)]
pub struct WorkArea {
    pub x: f64,
    pub y: f64,
    pub width: f64,
    pub height: f64,
}

#[derive(Debug, Clone, Copy, PartialEq, Serialize, Deserialize)]
struct StoredWindowGeometry {
    version: u32,
    x: f64,
    y: f64,
    width: f64,
    height: f64,
}

impl From<WindowGeometry> for StoredWindowGeometry {
    fn from(geom: WindowGeometry) -> Self {
        Self {
            version: FORMAT_VERSION,
            x: geom.x,
            y: geom.y,
            width: geom.width,
            height: geom.height,
        }
    }
}

/// Resolves the geometry file inside the host profile config directory.
pub fn geometry_path() -> Result<PathBuf, String> {
    Ok(crate::config_dir::host_config_dir()?.join(FILE_NAME))
}

/// Loads saved geometry from `path`, returning `None` if missing, oversized, or invalid.
pub fn load_from_path(path: &Path) -> Option<WindowGeometry> {
    let metadata = fs::metadata(path).ok()?;
    if !metadata.is_file() || metadata.len() == 0 || metadata.len() > MAX_FILE_BYTES {
        return None;
    }
    let raw = fs::read_to_string(path).ok()?;
    let parsed: StoredWindowGeometry = serde_json::from_str(&raw).ok()?;
    if parsed.version != FORMAT_VERSION {
        return None;
    }
    let geom = WindowGeometry {
        x: parsed.x,
        y: parsed.y,
        width: parsed.width,
        height: parsed.height,
    };
    is_finite_positive(geom).then_some(geom)
}

/// Atomically writes `geom` to `path` (creating the parent directory privately if needed).
pub fn save_to_path(path: &Path, geom: WindowGeometry) -> Result<(), String> {
    if !is_finite_positive(geom) {
        return Err("refusing to persist non-finite or non-positive window geometry".to_string());
    }
    let parent = path
        .parent()
        .ok_or_else(|| "window geometry path has no parent".to_string())?;
    crate::config_dir::ensure_private_dir(parent).map_err(|err| err.to_string())?;
    let payload = serde_json::to_string_pretty(&StoredWindowGeometry::from(geom))
        .map_err(|err| err.to_string())?;
    let tmp = parent.join(format!(".{FILE_NAME}.{}.tmp", std::process::id()));
    if let Err(err) = write_private_file(&tmp, payload.as_bytes()) {
        let _ = fs::remove_file(&tmp);
        return Err(err.to_string());
    }
    if let Err(err) = crate::atomic_file::replace(&tmp, path, false) {
        let _ = fs::remove_file(&tmp);
        return Err(err.to_string());
    }
    Ok(())
}

fn write_private_file(path: &Path, bytes: &[u8]) -> std::io::Result<()> {
    fs::write(path, bytes)?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        fs::set_permissions(path, fs::Permissions::from_mode(0o600))?;
    }
    Ok(())
}

fn is_finite_positive(geom: WindowGeometry) -> bool {
    [geom.x, geom.y, geom.width, geom.height]
        .iter()
        .all(|v| v.is_finite())
        && geom.width > 0.0
        && geom.height > 0.0
        && geom.width <= MAX_DIMENSION
        && geom.height <= MAX_DIMENSION
}

/// Validates a live window snapshot before saving (rejects minimized, fullscreen, or undersized states).
pub fn sanitize_for_save(
    geom: WindowGeometry,
    min_width: f64,
    min_height: f64,
    minimized: bool,
    fullscreen: bool,
) -> Option<WindowGeometry> {
    if minimized || fullscreen || !is_finite_positive(geom) {
        return None;
    }
    if geom.width < min_width || geom.height < min_height {
        return None;
    }
    Some(geom)
}

/// Validates and clamps `geom` to the best-matching available monitor work area.
///
/// Returns `None` when `geom` is non-finite, zero/negative, or smaller than the minimum window size.
pub fn clamp_to_monitors(
    geom: WindowGeometry,
    min_width: f64,
    min_height: f64,
    monitors: &[WorkArea],
) -> Option<WindowGeometry> {
    if !is_finite_positive(geom) || geom.width < min_width || geom.height < min_height {
        return None;
    }
    let valid_monitors: Vec<WorkArea> = monitors
        .iter()
        .copied()
        .filter(|m| {
            [m.x, m.y, m.width, m.height].iter().all(|v| v.is_finite())
                && m.width > 0.0
                && m.height > 0.0
        })
        .collect();
    let Some(target) = select_monitor(geom, &valid_monitors) else {
        return Some(geom);
    };

    let width = if target.width >= min_width {
        geom.width.clamp(min_width, target.width)
    } else {
        target.width
    };
    let height = if target.height >= min_height {
        geom.height.clamp(min_height, target.height)
    } else {
        target.height
    };
    let max_x = target.x + (target.width - width).max(0.0);
    let max_y = target.y + (target.height - height).max(0.0);
    let x = geom.x.clamp(target.x, max_x);
    let y = geom.y.clamp(target.y, max_y);
    Some(WindowGeometry {
        x,
        y,
        width,
        height,
    })
}

fn select_monitor(geom: WindowGeometry, monitors: &[WorkArea]) -> Option<WorkArea> {
    if monitors.is_empty() {
        return None;
    }
    let mut best = monitors[0];
    let mut best_area = 0.0_f64;
    for &monitor in monitors {
        let overlap_w =
            ((geom.x + geom.width).min(monitor.x + monitor.width) - geom.x.max(monitor.x)).max(0.0);
        let overlap_h = ((geom.y + geom.height).min(monitor.y + monitor.height)
            - geom.y.max(monitor.y))
        .max(0.0);
        let area = overlap_w * overlap_h;
        if area > best_area {
            best_area = area;
            best = monitor;
        }
    }
    Some(best)
}

fn monitor_work_area(monitor: &Monitor) -> WorkArea {
    let scale = monitor.scale_factor().max(0.1);
    let area = monitor.work_area();
    WorkArea {
        x: f64::from(area.position.x) / scale,
        y: f64::from(area.position.y) / scale,
        width: f64::from(area.size.width) / scale,
        height: f64::from(area.size.height) / scale,
    }
}

fn available_work_areas<R: Runtime>(app: &AppHandle<R>) -> Vec<WorkArea> {
    let mut areas = Vec::new();
    if let Ok(Some(primary)) = app.primary_monitor() {
        areas.push(monitor_work_area(&primary));
    }
    if let Ok(monitors) = app.available_monitors() {
        for monitor in monitors {
            let area = monitor_work_area(&monitor);
            if !areas.contains(&area) {
                areas.push(area);
            }
        }
    }
    areas
}

/// Applies persisted, monitor-clamped geometry to `config` before building the main window.
pub fn apply_to_main_config<R: Runtime>(app: &AppHandle<R>, config: &mut WindowConfig) {
    let Ok(path) = geometry_path() else {
        return;
    };
    let Some(saved) = load_from_path(&path) else {
        return;
    };
    let min_width = config.min_width.unwrap_or(DEFAULT_MIN_WIDTH);
    let min_height = config.min_height.unwrap_or(DEFAULT_MIN_HEIGHT);
    let monitors = available_work_areas(app);
    let Some(clamped) = clamp_to_monitors(saved, min_width, min_height, &monitors) else {
        return;
    };
    config.x = Some(clamped.x);
    config.y = Some(clamped.y);
    config.width = clamped.width;
    config.height = clamped.height;
}

#[cfg(not(target_os = "linux"))]
fn snapshot_window(window: &WebviewWindow) -> Option<WindowGeometry> {
    let minimized = window.is_minimized().unwrap_or(false);
    let fullscreen = window.is_fullscreen().unwrap_or(false);
    let scale = window.scale_factor().unwrap_or(1.0).max(0.1);
    let pos = window.outer_position().ok()?;
    let size = window.inner_size().ok()?;
    let geom = WindowGeometry {
        x: f64::from(pos.x) / scale,
        y: f64::from(pos.y) / scale,
        width: f64::from(size.width) / scale,
        height: f64::from(size.height) / scale,
    };
    sanitize_for_save(
        geom,
        DEFAULT_MIN_WIDTH,
        DEFAULT_MIN_HEIGHT,
        minimized,
        fullscreen,
    )
}

#[cfg(any(not(target_os = "linux"), test))]
#[derive(Default)]
struct SaveThrottle {
    last_saved: Option<WindowGeometry>,
    last_attempt: Option<Instant>,
}

#[cfg(any(not(target_os = "linux"), test))]
impl SaveThrottle {
    fn begin_attempt(&mut self, geom: WindowGeometry, force_flush: bool, now: Instant) -> bool {
        if self.last_saved == Some(geom) {
            return false;
        }
        if !force_flush
            && self
                .last_attempt
                .is_some_and(|last| now.saturating_duration_since(last) < SAVE_DEBOUNCE)
        {
            return false;
        }
        self.last_attempt = Some(now);
        true
    }

    fn record_saved(&mut self, geom: WindowGeometry) {
        self.last_saved = Some(geom);
    }
}

/// Subscribes to main-window resize, move, and close events to persist geometry atomically.
#[cfg(not(target_os = "linux"))]
pub fn install(window: &WebviewWindow) {
    let tracked = window.clone();
    let throttle = Arc::new(Mutex::new(SaveThrottle::default()));
    window.on_window_event(move |event| {
        let force_flush = match event {
            WindowEvent::CloseRequested { .. } => true,
            WindowEvent::Resized(_) | WindowEvent::Moved(_) => false,
            _ => return,
        };
        let Some(geom) = snapshot_window(&tracked) else {
            return;
        };
        let should_write = {
            let Ok(mut state) = throttle.lock() else {
                return;
            };
            state.begin_attempt(geom, force_flush, Instant::now())
        };
        if !should_write {
            return;
        }
        match geometry_path().and_then(|path| save_to_path(&path, geom)) {
            Ok(()) => {
                if let Ok(mut state) = throttle.lock() {
                    state.record_saved(geom);
                }
            }
            Err(err) => eprintln!("window geometry save failed: {err}"),
        }
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::test_support::TempDir;

    fn primary_monitor() -> WorkArea {
        WorkArea {
            x: 0.0,
            y: 0.0,
            width: 1920.0,
            height: 1080.0,
        }
    }

    #[test]
    fn round_trip_save_and_load_preserves_geometry() {
        let dir = TempDir::new("window-geometry-roundtrip");
        let path = dir.join(FILE_NAME);
        let geom = WindowGeometry {
            x: 120.0,
            y: 80.0,
            width: 960.0,
            height: 680.0,
        };
        save_to_path(&path, geom).expect("save geometry");
        assert_eq!(load_from_path(&path), Some(geom));
    }

    #[test]
    fn corrupt_and_missing_json_fall_back_to_none() {
        let dir = TempDir::new("window-geometry-corrupt");
        let missing = dir.join("missing.json");
        assert_eq!(load_from_path(&missing), None);

        let corrupt = dir.join("corrupt.json");
        fs::write(&corrupt, "{not valid json").expect("write corrupt");
        assert_eq!(load_from_path(&corrupt), None);

        let wrong_version = dir.join("wrong-version.json");
        fs::write(
            &wrong_version,
            r#"{"version":99,"x":10,"y":10,"width":960,"height":680}"#,
        )
        .expect("write wrong version");
        assert_eq!(load_from_path(&wrong_version), None);
    }

    #[test]
    fn rejects_zero_negative_nan_and_below_minimum_dimensions() {
        let monitors = [primary_monitor()];
        for bad in [
            WindowGeometry {
                x: 0.0,
                y: 0.0,
                width: 0.0,
                height: 680.0,
            },
            WindowGeometry {
                x: 0.0,
                y: 0.0,
                width: -100.0,
                height: 680.0,
            },
            WindowGeometry {
                x: f64::NAN,
                y: 0.0,
                width: 960.0,
                height: 680.0,
            },
            WindowGeometry {
                x: 0.0,
                y: 0.0,
                width: 500.0,
                height: 680.0,
            },
            WindowGeometry {
                x: 0.0,
                y: 0.0,
                width: 960.0,
                height: 300.0,
            },
        ] {
            assert_eq!(
                clamp_to_monitors(bad, DEFAULT_MIN_WIDTH, DEFAULT_MIN_HEIGHT, &monitors),
                None,
                "expected {bad:?} to be rejected"
            );
        }
    }

    #[test]
    fn clamps_offscreen_and_disconnected_monitor_geometry_into_primary_work_area() {
        let monitors = [primary_monitor()];
        // Saved on a disconnected monitor far to the right.
        let disconnected = WindowGeometry {
            x: 3200.0,
            y: 1800.0,
            width: 960.0,
            height: 680.0,
        };
        let clamped = clamp_to_monitors(
            disconnected,
            DEFAULT_MIN_WIDTH,
            DEFAULT_MIN_HEIGHT,
            &monitors,
        )
        .expect("should clamp onto primary");
        assert_eq!(
            clamped,
            WindowGeometry {
                x: 960.0,
                y: 400.0,
                width: 960.0,
                height: 680.0,
            }
        );

        // Saved off-screen negative coordinates.
        let negative_offscreen = WindowGeometry {
            x: -2500.0,
            y: -900.0,
            width: 960.0,
            height: 680.0,
        };
        let clamped_neg = clamp_to_monitors(
            negative_offscreen,
            DEFAULT_MIN_WIDTH,
            DEFAULT_MIN_HEIGHT,
            &monitors,
        )
        .expect("should clamp onto primary origin");
        assert_eq!(
            clamped_neg,
            WindowGeometry {
                x: 0.0,
                y: 0.0,
                width: 960.0,
                height: 680.0,
            }
        );
    }

    #[test]
    fn clamps_oversized_geometry_to_monitor_work_area() {
        let monitors = [WorkArea {
            x: 0.0,
            y: 28.0,
            width: 1280.0,
            height: 772.0,
        }];
        let huge = WindowGeometry {
            x: 50.0,
            y: 40.0,
            width: 2400.0,
            height: 1600.0,
        };
        let clamped = clamp_to_monitors(huge, DEFAULT_MIN_WIDTH, DEFAULT_MIN_HEIGHT, &monitors)
            .expect("should clamp size to monitor");
        assert_eq!(
            clamped,
            WindowGeometry {
                x: 0.0,
                y: 28.0,
                width: 1280.0,
                height: 772.0,
            }
        );
    }

    #[test]
    fn preserves_valid_geometry_on_secondary_monitor() {
        let monitors = [
            primary_monitor(),
            WorkArea {
                x: 1920.0,
                y: 0.0,
                width: 2560.0,
                height: 1440.0,
            },
        ];
        let on_secondary = WindowGeometry {
            x: 2100.0,
            y: 120.0,
            width: 1100.0,
            height: 760.0,
        };
        assert_eq!(
            clamp_to_monitors(
                on_secondary,
                DEFAULT_MIN_WIDTH,
                DEFAULT_MIN_HEIGHT,
                &monitors
            ),
            Some(on_secondary)
        );
    }

    #[test]
    fn sanitize_for_save_refuses_minimized_fullscreen_and_undersized_dimensions() {
        let valid = WindowGeometry {
            x: 100.0,
            y: 100.0,
            width: 960.0,
            height: 680.0,
        };
        assert_eq!(
            sanitize_for_save(valid, DEFAULT_MIN_WIDTH, DEFAULT_MIN_HEIGHT, false, false),
            Some(valid)
        );
        assert_eq!(
            sanitize_for_save(valid, DEFAULT_MIN_WIDTH, DEFAULT_MIN_HEIGHT, true, false),
            None
        );
        assert_eq!(
            sanitize_for_save(valid, DEFAULT_MIN_WIDTH, DEFAULT_MIN_HEIGHT, false, true),
            None
        );
        assert_eq!(
            sanitize_for_save(
                WindowGeometry {
                    width: 0.0,
                    ..valid
                },
                DEFAULT_MIN_WIDTH,
                DEFAULT_MIN_HEIGHT,
                false,
                false,
            ),
            None
        );
    }

    #[test]
    fn failed_write_does_not_skip_saving_same_bounds_at_close() {
        let geom = WindowGeometry {
            x: 120.0,
            y: 80.0,
            width: 960.0,
            height: 680.0,
        };
        let mut throttle = SaveThrottle::default();
        let t0 = Instant::now();

        assert!(throttle.begin_attempt(geom, false, t0));
        // Simulate a failed write: record_saved is not called.
        assert!(
            !throttle.begin_attempt(geom, false, t0 + Duration::from_millis(10)),
            "debounced resize within SAVE_DEBOUNCE still throttles"
        );
        assert!(
            throttle.begin_attempt(geom, true, t0 + Duration::from_millis(10)),
            "close flush must retry the same bounds after a failed write"
        );
        throttle.record_saved(geom);
        assert!(
            !throttle.begin_attempt(geom, true, t0 + Duration::from_millis(20)),
            "succeeded write deduplicates identical bounds"
        );
    }
}
