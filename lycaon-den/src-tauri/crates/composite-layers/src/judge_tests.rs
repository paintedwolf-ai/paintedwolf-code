use super::*;

const SPINNER: PageRect = PageRect { x: 40.0, y: 600.0, width: 12.0, height: 12.0 };

fn layer(frame: PageRect, rotation_degrees: Option<f64>) -> AnimatedLayer {
    AnimatedLayer { frame, rotation_degrees }
}

fn shifted(edge: usize, delta: f64) -> PageRect {
    let mut rect = SPINNER;
    *[&mut rect.x, &mut rect.y, &mut rect.width, &mut rect.height][edge] += delta;
    rect
}

#[test]
fn a_layer_sits_at_the_box_exactly_when_every_edge_is_within_tolerance() {
    for edge in 0..4 {
        for step in -12..=12 {
            let delta = f64::from(step) * 0.25;
            let layers = Layers::InProcess(vec![layer(shifted(edge, delta), Some(30.0))]);
            let expected = if delta.abs() <= RECT_TOLERANCE_PX {
                SpinnerRotation::First { degrees: 30.0 }
            } else {
                SpinnerRotation::Missing
            };
            assert_eq!(judge(&layers, &SPINNER, None), expected, "edge {edge} delta {delta}");
        }
    }
}

#[test]
fn the_rotation_advances_exactly_when_the_angle_moves_past_tolerance_across_the_wrap() {
    for before in [-179.75, -120.0, -0.5, 0.0, 64.0, 179.75] {
        for step in -20..=20 {
            let delta = f64::from(step) * 0.125;
            // Presented angles stay within (-180, 180], so the change may wrap.
            let after = (before + delta + 180.0).rem_euclid(360.0) - 180.0;
            let layers = Layers::InProcess(vec![layer(SPINNER, Some(after))]);
            let expected = if delta.abs() > ANGLE_TOLERANCE_DEG {
                SpinnerRotation::Advanced { degrees: after }
            } else {
                SpinnerRotation::Frozen { degrees: after }
            };
            assert_eq!(judge(&layers, &SPINNER, Some(before)), expected, "{before} -> {after}");
        }
    }
}

#[test]
fn only_a_presented_layer_at_the_box_counts() {
    let elsewhere = PageRect { x: 300.0, ..SPINNER };
    for previous in [None, Some(10.0)] {
        let cases = [
            (vec![], SpinnerRotation::Missing),
            (vec![layer(elsewhere, Some(90.0))], SpinnerRotation::Missing),
            (vec![layer(SPINNER, None)], SpinnerRotation::Missing),
            (
                vec![layer(elsewhere, Some(90.0)), layer(SPINNER, None), layer(SPINNER, Some(120.0))],
                if previous.is_some() {
                    SpinnerRotation::Advanced { degrees: 120.0 }
                } else {
                    SpinnerRotation::First { degrees: 120.0 }
                },
            ),
        ];
        for (layers, expected) in cases {
            assert_eq!(judge(&Layers::InProcess(layers), &SPINNER, previous), expected);
        }
        assert_eq!(judge(&Layers::OutOfProcess, &SPINNER, previous), SpinnerRotation::OutOfProcess);
    }
}

#[test]
fn serializes_each_verdict_with_its_kind() {
    let cases = [
        (SpinnerRotation::Advanced { degrees: 120.0 }, serde_json::json!({ "kind": "advanced", "degrees": 120.0 })),
        (SpinnerRotation::First { degrees: -60.0 }, serde_json::json!({ "kind": "first", "degrees": -60.0 })),
        (SpinnerRotation::Frozen { degrees: 5.0 }, serde_json::json!({ "kind": "frozen", "degrees": 5.0 })),
        (SpinnerRotation::Missing, serde_json::json!({ "kind": "missing" })),
        (SpinnerRotation::OutOfProcess, serde_json::json!({ "kind": "outOfProcess" })),
        (SpinnerRotation::Unsupported, serde_json::json!({ "kind": "unsupported" })),
    ];
    for (verdict, json) in cases {
        assert_eq!(serde_json::to_value(verdict).unwrap(), json);
    }
}
