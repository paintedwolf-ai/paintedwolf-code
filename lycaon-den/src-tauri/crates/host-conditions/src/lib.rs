//! The window and machine conditions read once when a composited animation is
//! recorded as lost or recovered, so the record can tell the platform throttling
//! the window from a cause inside the app.

use serde::Serialize;

#[cfg(target_os = "macos")]
mod macos;

#[cfg(target_os = "macos")]
pub use macos::read;

#[derive(Debug, Clone, Copy, PartialEq, Serialize)]
#[serde(tag = "kind", rename_all = "camelCase")]
pub enum HostConditions {
    Macos {
        /// Part of the window is on screen.
        window_visible: bool,
        miniaturized: bool,
        key_window: bool,
        app_active: bool,
        /// Absent when there is no console session to ask.
        screen_locked: Option<bool>,
        thermal_state: ThermalState,
        low_power_mode: bool,
        memory_pressure: MemoryPressure,
    },
    /// This platform reports none of these conditions.
    Unsupported,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum ThermalState {
    Nominal,
    Fair,
    Serious,
    Critical,
    Unknown,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum MemoryPressure {
    Normal,
    Warning,
    Critical,
    Unknown,
}

/// `NSProcessInfo.thermalState`'s raw value.
pub fn thermal_state(raw: isize) -> ThermalState {
    match raw {
        0 => ThermalState::Nominal,
        1 => ThermalState::Fair,
        2 => ThermalState::Serious,
        3 => ThermalState::Critical,
        _ => ThermalState::Unknown,
    }
}

/// `kern.memorystatus_vm_pressure_level`'s raw value, a dispatch memory pressure level.
pub fn memory_pressure(raw: i32) -> MemoryPressure {
    match raw {
        1 => MemoryPressure::Normal,
        2 => MemoryPressure::Warning,
        4 => MemoryPressure::Critical,
        _ => MemoryPressure::Unknown,
    }
}

#[cfg(test)]
mod tests;
