use crate::{PageRect, SpinnerRotation, ANGLE_TOLERANCE_DEG, RECT_TOLERANCE_PX};

/// One layer carrying an animation, as the walk found it.
pub(crate) struct AnimatedLayer {
    pub frame: PageRect,
    /// Absent until Core Animation presents the layer.
    pub rotation_degrees: Option<f64>,
}

pub(crate) enum Layers {
    InProcess(Vec<AnimatedLayer>),
    OutOfProcess,
}

fn centre(rect: &PageRect) -> (f64, f64) {
    (rect.x + rect.width / 2.0, rect.y + rect.height / 2.0)
}

/// Centres only: a page box measured around a rotating element grows and
/// shrinks with the turn, but a rotation about the centre leaves it in place.
fn at(frame: &PageRect, rect: &PageRect) -> bool {
    let (fx, fy) = centre(frame);
    let (rx, ry) = centre(rect);
    (fx - rx).abs() <= RECT_TOLERANCE_PX && (fy - ry).abs() <= RECT_TOLERANCE_PX
}

fn centre_distance(frame: &PageRect, rect: &PageRect) -> f64 {
    let (fx, fy) = centre(frame);
    let (rx, ry) = centre(rect);
    (fx - rx).hypot(fy - ry)
}

fn moved(before: f64, after: f64) -> bool {
    let delta = (after - before).rem_euclid(360.0);
    delta.min(360.0 - delta) > ANGLE_TOLERANCE_DEG
}

pub(crate) fn judge(layers: &Layers, rect: &PageRect, previous: Option<f64>) -> SpinnerRotation {
    let Layers::InProcess(layers) = layers else {
        return SpinnerRotation::OutOfProcess;
    };
    let Some(degrees) = layers
        .iter()
        .filter(|layer| at(&layer.frame, rect))
        .find_map(|layer| layer.rotation_degrees)
    else {
        let nearest = layers
            .iter()
            .map(|layer| layer.frame)
            .min_by(|a, b| centre_distance(a, rect).total_cmp(&centre_distance(b, rect)));
        return SpinnerRotation::Missing { nearest };
    };
    match previous {
        None => SpinnerRotation::First { degrees },
        Some(before) if moved(before, degrees) => SpinnerRotation::Advanced { degrees },
        Some(_) => SpinnerRotation::Frozen { degrees },
    }
}

#[cfg(test)]
#[path = "judge_tests.rs"]
mod tests;
