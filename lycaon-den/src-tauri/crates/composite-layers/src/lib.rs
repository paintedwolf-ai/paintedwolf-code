//! The single reader and judge of the rotations WebKit composites in a web
//! view's Core Animation layers. Callers name a box in page coordinates and the
//! angle they saw before; the reader says whether a layer centred on that box
//! still turns.

use serde::{Deserialize, Serialize};

#[cfg(any(target_os = "macos", test))]
mod judge;
#[cfg(target_os = "macos")]
mod macos;

#[cfg(target_os = "macos")]
pub use macos::rotation_at;

/// Tolerance, in CSS pixels, on each axis for a layer to be centred on a page box.
pub const RECT_TOLERANCE_PX: f64 = 1.0;
/// Smallest change, in degrees, that counts as the rotation having moved.
pub const ANGLE_TOLERANCE_DEG: f64 = 1.0;
/// How far, in milliseconds, the interval between two reads may drift from the
/// caller's cadence before an unchanged angle no longer means a frozen layer: a
/// turn that lasts a multiple of the interval presents the same angle.
pub const INTERVAL_TOLERANCE_MS: f64 = 100.0;

#[derive(Debug, Clone, Copy, PartialEq, Serialize, Deserialize)]
pub struct PageRect {
    pub x: f64,
    pub y: f64,
    pub width: f64,
    pub height: f64,
}

/// The angle a caller saw at its previous read, and the time since then
/// against the cadence it meant to read at.
#[derive(Debug, Clone, Copy, PartialEq, Serialize, Deserialize)]
pub struct Previous {
    pub degrees: f64,
    pub interval_ms: f64,
    pub cadence_ms: f64,
}

/// The animated layer whose centre is closest to a box that has none.
#[derive(Debug, Clone, Copy, PartialEq, Serialize)]
pub struct NearestLayer {
    pub frame: PageRect,
    /// Distance between the layer's centre and the box's, in CSS pixels.
    pub distance: f64,
    pub degrees: Option<f64>,
}

/// The composited rotation centred on a page box, against the angle seen before.
/// A layer is at the box when its centre is within `RECT_TOLERANCE_PX` of the
/// box's centre on each axis; sizes are not compared, so a box measured around
/// the rotating element matches at any angle. Angles are degrees within (-180, 180].
#[derive(Debug, Clone, Copy, PartialEq, Serialize)]
#[serde(tag = "kind", rename_all = "camelCase")]
pub enum SpinnerRotation {
    /// A layer at the box presents an angle that moved since the previous one.
    Advanced { degrees: f64 },
    /// A layer at the box presents an angle, and there was no previous one to compare.
    First { degrees: f64 },
    /// A layer at the box presents an angle, but the reads were too far off the
    /// cadence for the comparison to mean anything; a fresh reference.
    Unjudged { degrees: f64 },
    /// A layer at the box presents the previous angle.
    Frozen { degrees: f64 },
    /// No layer at the box carries a presented animation.
    Missing { nearest: Option<NearestLayer>, animated_layers: usize },
    /// WebKit composites in its web content process and shows the result through
    /// a layer host, so the animated layers are not in this process.
    OutOfProcess,
    /// This platform's web engine exposes no composited layers.
    Unsupported,
}
