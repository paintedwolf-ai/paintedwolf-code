//! The single reader of the animations WebKit runs in Core Animation. Given a
//! web view, it reports every layer carrying an animation as typed facts: its
//! frame in page coordinates, its animation keys and its presented rotation.

use serde::{Deserialize, Serialize};

#[cfg(target_os = "macos")]
mod macos;

#[cfg(target_os = "macos")]
pub use macos::read;

/// What this process can see of a web view's composited animations.
#[derive(Debug, Clone, PartialEq, Serialize)]
#[serde(tag = "kind", rename_all = "camelCase")]
pub enum Composite {
    /// Every layer in the web view's tree that carries an animation.
    Layers { layers: Vec<AnimatedLayer> },
    /// WebKit composites in its web content process and shows the result
    /// through a layer host, so the animated layers are not in this process.
    OutOfProcess,
    /// This platform's web engine exposes no composited layers.
    Unsupported,
}

#[derive(Debug, Clone, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct AnimatedLayer {
    /// The layer's untransformed box, in the page's CSS pixels from its top left.
    pub frame: PageRect,
    pub animation_keys: Vec<String>,
    /// The rotation about the layer's z axis as presented now, in degrees
    /// within (-180, 180]; absent until Core Animation presents the layer.
    pub rotation_degrees: Option<f64>,
}

#[derive(Debug, Clone, Copy, PartialEq, Serialize, Deserialize)]
pub struct PageRect {
    pub x: f64,
    pub y: f64,
    pub width: f64,
    pub height: f64,
}

impl PageRect {
    /// Whether `other` is the same box within `tolerance` CSS pixels on every edge.
    pub fn matches(&self, other: &PageRect, tolerance: f64) -> bool {
        (self.x - other.x).abs() <= tolerance
            && (self.y - other.y).abs() <= tolerance
            && (self.width - other.width).abs() <= tolerance
            && (self.height - other.height).abs() <= tolerance
    }
}

#[cfg(test)]
mod tests;
