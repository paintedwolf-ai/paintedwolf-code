use crate::{
    NearestLayer, PageRect, Previous, SpinnerRotation, ANGLE_TOLERANCE_DEG, INTERVAL_TOLERANCE_MS,
    RECT_TOLERANCE_PX,
};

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

pub(crate) fn judge(layers: &Layers, rect: &PageRect, previous: Option<Previous>) -> SpinnerRotation {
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
            .map(|layer| NearestLayer {
                frame: layer.frame,
                distance: centre_distance(&layer.frame, rect),
                degrees: layer.rotation_degrees,
            })
            .min_by(|a, b| a.distance.total_cmp(&b.distance));
        return SpinnerRotation::Missing { nearest, animated_layers: layers.len() };
    };
    match previous {
        None => SpinnerRotation::First { degrees },
        Some(previous) if (previous.interval_ms - previous.cadence_ms).abs() > INTERVAL_TOLERANCE_MS => {
            SpinnerRotation::Unjudged { degrees }
        }
        Some(previous) if moved(previous.degrees, degrees) => SpinnerRotation::Advanced { degrees },
        Some(_) => SpinnerRotation::Frozen { degrees },
    }
}

#[cfg(test)]
#[path = "judge_tests.rs"]
mod tests;
