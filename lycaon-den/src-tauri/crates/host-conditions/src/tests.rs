use std::collections::HashSet;

use super::*;

const THERMAL_STATES: [isize; 4] = [0, 1, 2, 3];
const PRESSURE_LEVELS: [i32; 3] = [1, 2, 4];

#[test]
fn each_documented_thermal_state_has_its_own_name_and_any_other_value_is_unknown() {
    let names: HashSet<_> = THERMAL_STATES.iter().map(|raw| format!("{:?}", thermal_state(*raw))).collect();
    assert_eq!(names.len(), THERMAL_STATES.len());
    for raw in -64..=64 {
        let known = THERMAL_STATES.contains(&raw);
        assert_eq!(thermal_state(raw) == ThermalState::Unknown, !known, "raw {raw}");
    }
    // Rising raw values are rising heat.
    let order: Vec<_> = THERMAL_STATES.iter().map(|raw| thermal_state(*raw)).collect();
    assert_eq!(order, [ThermalState::Nominal, ThermalState::Fair, ThermalState::Serious, ThermalState::Critical]);
}

#[test]
fn each_documented_pressure_level_has_its_own_name_and_any_other_value_is_unknown() {
    let names: HashSet<_> = PRESSURE_LEVELS.iter().map(|raw| format!("{:?}", memory_pressure(*raw))).collect();
    assert_eq!(names.len(), PRESSURE_LEVELS.len());
    for raw in -64..=64 {
        let known = PRESSURE_LEVELS.contains(&raw);
        assert_eq!(memory_pressure(raw) == MemoryPressure::Unknown, !known, "raw {raw}");
    }
    let order: Vec<_> = PRESSURE_LEVELS.iter().map(|raw| memory_pressure(*raw)).collect();
    assert_eq!(order, [MemoryPressure::Normal, MemoryPressure::Warning, MemoryPressure::Critical]);
}

#[test]
fn conditions_serialize_flat_with_snake_case_names() {
    let conditions = HostConditions::Macos {
        window_visible: true,
        miniaturized: false,
        key_window: true,
        app_active: false,
        screen_locked: None,
        thermal_state: thermal_state(2),
        low_power_mode: false,
        memory_pressure: memory_pressure(4),
    };
    assert_eq!(
        serde_json::to_value(conditions).unwrap(),
        serde_json::json!({
            "kind": "macos",
            "window_visible": true,
            "miniaturized": false,
            "key_window": true,
            "app_active": false,
            "screen_locked": null,
            "thermal_state": "serious",
            "low_power_mode": false,
            "memory_pressure": "critical",
        })
    );
    assert_eq!(serde_json::to_value(HostConditions::Unsupported).unwrap(), serde_json::json!({ "kind": "unsupported" }));
}
