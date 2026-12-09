//! The single reader and judge of the rotations WebKit composites in a web
//! view's Core Animation layers. Callers name a box in page coordinates and the
//! angle they saw before; the reader says whether a layer there still turns.

use serde::{Deserialize, Serialize};

#[cfg(any(target_os = "macos", test))]
mod judge;
#[cfg(target_os = "macos")]
mod macos;

#[cfg(target_os = "macos")]
pub use macos::{rotation_at, virtual_machine};

/// Edge tolerance, in CSS pixels, for a layer to sit at a page box.
pub const RECT_TOLERANCE_PX: f64 = 1.0;
/// Smallest change, in degrees, that counts as the rotation having moved.
pub const ANGLE_TOLERANCE_DEG: f64 = 1.0;

#[derive(Debug, Clone, Copy, PartialEq, Serialize, Deserialize)]
pub struct PageRect {
    pub x: f64,
    pub y: f64,
    pub width: f64,
    pub height: f64,
}

/// The composited rotation at a page box, against the angle seen before.
/// Angles are degrees within (-180, 180].
#[derive(Debug, Clone, Copy, PartialEq, Serialize)]
#[serde(tag = "kind", rename_all = "camelCase")]
pub enum SpinnerRotation {
    /// A layer at the box presents an angle that moved since the previous one.
    Advanced { degrees: f64 },
    /// A layer at the box presents an angle, and there was no previous one to compare.
    First { degrees: f64 },
    /// A layer at the box presents the previous angle.
    Frozen { degrees: f64 },
    /// No layer at the box carries a presented animation.
    Missing,
    /// WebKit composites in its web content process and shows the result through
    /// a layer host, so the animated layers are not in this process.
    OutOfProcess,
    /// This platform's web engine exposes no composited layers.
    Unsupported,
}
