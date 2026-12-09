use super::*;

#[test]
fn serializes_each_fact_with_its_kind() {
    let layers = Composite::Layers {
        layers: vec![AnimatedLayer {
            frame: PageRect { x: 1.0, y: 2.0, width: 12.0, height: 12.0 },
            animation_keys: vec!["transform".into()],
            rotation_degrees: Some(120.0),
        }],
    };
    assert_eq!(
        serde_json::to_value(&layers).unwrap(),
        serde_json::json!({
            "kind": "layers",
            "layers": [{
                "frame": { "x": 1.0, "y": 2.0, "width": 12.0, "height": 12.0 },
                "animationKeys": ["transform"],
                "rotationDegrees": 120.0
            }]
        })
    );
    assert_eq!(serde_json::to_value(Composite::OutOfProcess).unwrap(), serde_json::json!({ "kind": "outOfProcess" }));
    assert_eq!(serde_json::to_value(Composite::Unsupported).unwrap(), serde_json::json!({ "kind": "unsupported" }));
}

#[test]
fn a_box_matches_exactly_when_every_edge_is_within_tolerance() {
    let base = PageRect { x: 10.0, y: 20.0, width: 12.0, height: 12.0 };
    let tolerance = 1.0;
    for edge in 0..4 {
        for step in -12..=12 {
            let delta = f64::from(step) * 0.25;
            let mut other = base;
            *[&mut other.x, &mut other.y, &mut other.width, &mut other.height][edge] += delta;
            assert_eq!(base.matches(&other, tolerance), delta.abs() <= tolerance, "edge {edge} delta {delta}");
        }
    }
}
