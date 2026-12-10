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
            let verdict = judge(&layers, &rect, None);
            let label = format!("side {side} at {degrees}, axis {axis} offset {offset}");
            if inside {
                assert_eq!(verdict, SpinnerRotation::First { degrees }, "{label}");
            } else {
                let SpinnerRotation::Missing { nearest: Some(nearest), animated_layers: 1 } = verdict else {
                    panic!("{label}: {verdict:?}");
                };
                assert_eq!((nearest.frame, nearest.degrees), (frame, Some(degrees)), "{label}");
                assert!((nearest.distance - offset.abs()).abs() < 1e-9, "{label}: {}", nearest.distance);
            }
        }
    }
}

const CADENCE_MS: f64 = 250.0;

fn on_cadence(degrees: f64) -> Option<Previous> {
    Some(Previous { degrees, interval_ms: CADENCE_MS, cadence_ms: CADENCE_MS })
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
            assert_eq!(judge(&layers, &SPINNER, on_cadence(before)), expected, "{before} -> {after}");
        }
    }
}

#[test]
fn an_angle_is_compared_only_when_the_reads_kept_the_cadence() {
    for cadence in [250.0, 1100.0, 40.0 + 17.0 * 23.0] {
        for step in -40i32..=40 {
            let drift = f64::from(step) * 5.0 + 0.5 * f64::from(step.signum());
            let interval = cadence + drift;
            for (before, after) in [(30.0, 30.0), (30.0, 150.0)] {
                let layers = Layers::InProcess(vec![layer(SPINNER, Some(after))]);
                let previous = Some(Previous { degrees: before, interval_ms: interval, cadence_ms: cadence });
                let expected = if drift.abs() > INTERVAL_TOLERANCE_MS {
                    SpinnerRotation::Unjudged { degrees: after }
                } else if before == after {
                    SpinnerRotation::Frozen { degrees: after }
                } else {
                    SpinnerRotation::Advanced { degrees: after }
                };
                assert_eq!(judge(&layers, &SPINNER, previous), expected, "cadence {cadence} interval {interval}");
                // A missing layer is missing whatever the interval.
                let empty = Layers::InProcess(Vec::new());
                assert_eq!(
                    judge(&empty, &SPINNER, previous),
                    SpinnerRotation::Missing { nearest: None, animated_layers: 0 }
                );
            }
        }
    }
}

#[test]
fn a_missing_verdict_names_the_animated_layer_closest_to_the_box() {
    for seed in 1..200u32 {
        let count = 1 + seed % 7;
        let layers: Vec<AnimatedLayer> = (0..count)
            .map(|i| {
                let k = f64::from((seed * 7919 + i * 104_729) % 1000);
                let frame = PageRect { x: 100.0 + k * 0.7, y: 50.0 + k * 1.3 % 400.0, width: 13.0, height: 13.0 };
                let presented = (i % 3 != 0).then_some(k % 360.0 - 180.0);
                layer(frame, presented)
            })
            .filter(|layer| centre_distance(&layer.frame, &SPINNER) > 2.0 * RECT_TOLERANCE_PX)
            .collect();
        let closest = layers
            .iter()
            .map(|layer| centre_distance(&layer.frame, &SPINNER))
            .fold(f64::INFINITY, f64::min);
        let total = layers.len();
        let SpinnerRotation::Missing { nearest, animated_layers } =
            judge(&Layers::InProcess(layers), &SPINNER, on_cadence(0.0))
        else {
            panic!("seed {seed}: a layer sat at the box");
        };
        assert_eq!(animated_layers, total, "seed {seed}");
        match nearest {
            Some(nearest) => assert_eq!(nearest.distance, closest, "seed {seed}"),
            None => assert_eq!(total, 0, "seed {seed}"),
        }
    }
}

#[test]
fn only_a_presented_layer_at_the_box_counts() {
    let elsewhere = PageRect { x: 300.0, ..SPINNER };
    for previous in [None, on_cadence(10.0)] {
        let cases = [
            (vec![], SpinnerRotation::Missing { nearest: None, animated_layers: 0 }),
            (
                vec![layer(elsewhere, Some(90.0))],
                SpinnerRotation::Missing {
                    nearest: Some(NearestLayer { frame: elsewhere, distance: 260.0, degrees: Some(90.0) }),
                    animated_layers: 1,
                },
            ),
            (
                vec![layer(elsewhere, Some(90.0)), layer(SPINNER, None)],
                SpinnerRotation::Missing {
                    nearest: Some(NearestLayer { frame: SPINNER, distance: 0.0, degrees: None }),
                    animated_layers: 2,
                },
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
    let nearest = NearestLayer { frame: SPINNER, distance: 2.5, degrees: Some(-90.0) };
    let cases = [
        (SpinnerRotation::Advanced { degrees: 120.0 }, serde_json::json!({ "kind": "advanced", "degrees": 120.0 })),
        (SpinnerRotation::First { degrees: -60.0 }, serde_json::json!({ "kind": "first", "degrees": -60.0 })),
        (SpinnerRotation::Unjudged { degrees: 15.0 }, serde_json::json!({ "kind": "unjudged", "degrees": 15.0 })),
        (SpinnerRotation::Frozen { degrees: 5.0 }, serde_json::json!({ "kind": "frozen", "degrees": 5.0 })),
        (
            SpinnerRotation::Missing { nearest: None, animated_layers: 0 },
            serde_json::json!({ "kind": "missing", "nearest": null, "animated_layers": 0 }),
        ),
        (
            SpinnerRotation::Missing { nearest: Some(nearest), animated_layers: 3 },
            serde_json::json!({
                "kind": "missing",
                "nearest": {
                    "frame": { "x": 40.0, "y": 600.0, "width": 12.0, "height": 12.0 },
                    "distance": 2.5,
                    "degrees": -90.0,
                },
                "animated_layers": 3,
            }),
        ),
        (SpinnerRotation::OutOfProcess, serde_json::json!({ "kind": "outOfProcess" })),
        (SpinnerRotation::Unsupported, serde_json::json!({ "kind": "unsupported" })),
    ];
    for (verdict, json) in cases {
        assert_eq!(serde_json::to_value(verdict).unwrap(), json);
    }
}
