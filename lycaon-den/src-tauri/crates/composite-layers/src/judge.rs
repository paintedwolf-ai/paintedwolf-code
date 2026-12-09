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

fn at(frame: &PageRect, rect: &PageRect) -> bool {
    (frame.x - rect.x).abs() <= RECT_TOLERANCE_PX
        && (frame.y - rect.y).abs() <= RECT_TOLERANCE_PX
        && (frame.width - rect.width).abs() <= RECT_TOLERANCE_PX
        && (frame.height - rect.height).abs() <= RECT_TOLERANCE_PX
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
        return SpinnerRotation::Missing;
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
