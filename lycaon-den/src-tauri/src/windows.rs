//! Native window identity, presentation, and system appearance.

pub(crate) mod item_windows;
pub(crate) mod linux_decorations;
pub(crate) mod linux_frame;
pub(crate) mod linux_titlebar;
pub(crate) mod window_appearance;
pub(crate) mod window_geometry;
pub(crate) mod workspace_lifecycle;
pub(crate) mod window_backdrop;
pub(crate) mod system_appearance;
pub(crate) mod accessibility_text_size;
pub(crate) mod web_engine;
pub(crate) mod host_conditions;
pub(crate) mod spinner_rotation;
pub(crate) mod accessibility_announce;
#[cfg(any(target_os = "linux", test))]
pub(crate) mod linux_desktop_settings;
