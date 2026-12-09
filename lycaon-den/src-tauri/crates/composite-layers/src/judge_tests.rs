use super::*;

const SPINNER: PageRect = PageRect { x: 40.0, y: 600.0, width: 12.0, height: 12.0 };

fn layer(frame: PageRect, rotation_degrees: Option<f64>) -> AnimatedLayer {
    AnimatedLayer { frame, rotation_degrees }
}

/// Square sides and angles spread over the generated range, including both ends of the wrap.
fn generated_spinners() -> impl Iterator<Item = (f64, f64)> {
    (0..48u32).flat_map(|i| {
        let side = 4.0 + f64::from(i * 37 % 61) * 0.5;
        (0..=72u32).map(move |j| (side, -180.0 + f64::from(j) * 5.0 + f64::from(i % 5) * 0.37))
    })
}

/// The axis-aligned box a page measures around a square of side `side`
/// centred at (`cx`, `cy`), turned `degrees` about its centre.
fn turned_box(cx: f64, cy: f64, side: f64, degrees: f64) -> PageRect {
    let (sin, cos) = degrees.to_radians().sin_cos();
    let extent = side * (sin.abs() + cos.abs());
    PageRect { x: cx - extent / 2.0, y: cy - extent / 2.0, width: extent, height: extent }
}

fn square(cx: f64, cy: f64, side: f64) -> PageRect {
    PageRect { x: cx - side / 2.0, y: cy - side / 2.0, width: side, height: side }
}

#[test]
fn a_turning_square_sits_at_the_box_measured_around_it_at_any_angle() {
    for (side, degrees) in generated_spinners() {
        let (cx, cy) = (40.0 + side * 3.0, 600.0 - side);
        let layers = Layers::InProcess(vec![layer(square(cx, cy, side), Some(degrees))]);
        let rect = turned_box(cx, cy, side, degrees);
        assert_eq!(judge(&layers, &rect, None), SpinnerRotation::First { degrees }, "side {side} at {degrees}");
    }
}

#[test]
fn the_box_matches_exactly_while_its_centre_is_within_tolerance_on_each_axis() {
    let margin = 0.01;
    for (index, (side, degrees)) in generated_spinners().enumerate().step_by(7) {
        let (cx, cy) = (120.0, 300.0 + side);
        let frame = square(cx, cy, side);
        let layers = Layers::InProcess(vec![layer(frame, Some(degrees))]);
        let toward = if index % 2 == 0 { 1.0 } else { -1.0 };
        for (axis, inside) in [(0, true), (1, true), (0, false), (1, false)] {
            let offset = toward * if inside { RECT_TOLERANCE_PX - margin } else { RECT_TOLERANCE_PX + margin };
            let (dx, dy) = if axis == 0 { (offset, 0.0) } else { (0.0, offset) };
            let rect = turned_box(cx + dx, cy + dy, side, degrees);
            let expected = if inside {
                SpinnerRotation::First { degrees }
            } else {
                SpinnerRotation::Missing { nearest: Some(frame) }
            };
            assert_eq!(judge(&layers, &rect, None), expected, "side {side} at {degrees}, axis {axis} offset {offset}");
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
            (vec![], SpinnerRotation::Missing { nearest: None }),
            (vec![layer(elsewhere, Some(90.0))], SpinnerRotation::Missing { nearest: Some(elsewhere) }),
            (
                vec![layer(elsewhere, Some(90.0)), layer(SPINNER, None)],
                SpinnerRotation::Missing { nearest: Some(SPINNER) },
            ),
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
        (SpinnerRotation::Missing { nearest: None }, serde_json::json!({ "kind": "missing", "nearest": null })),
        (
            SpinnerRotation::Missing { nearest: Some(SPINNER) },
            serde_json::json!({ "kind": "missing", "nearest": { "x": 40.0, "y": 600.0, "width": 12.0, "height": 12.0 } }),
        ),
        (SpinnerRotation::OutOfProcess, serde_json::json!({ "kind": "outOfProcess" })),
        (SpinnerRotation::Unsupported, serde_json::json!({ "kind": "unsupported" })),
    ];
    for (verdict, json) in cases {
        assert_eq!(serde_json::to_value(verdict).unwrap(), json);
    }
}
