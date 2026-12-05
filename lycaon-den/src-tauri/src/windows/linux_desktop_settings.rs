//! Desktop appearance, text-scale, and title bar layout facts from the Settings portal.
//!
//! A portal snapshot reduces to typed facts. A fact is absent when none of the
//! namespaces the desktop exposes carries it, so the app can report that
//! instead of inventing a preference.

use std::collections::BTreeMap;

use super::accessibility_text_size::{payload_for_category, TextSizePayload};
use super::linux_decorations::{layout_from_raw, DecorationLayout, TitlebarAction, TitlebarActions};
use super::system_appearance::{hex_color, SystemAppearancePayload};

#[cfg(target_os = "linux")]
mod launch;
#[cfg(target_os = "linux")]
pub(crate) mod portal;
#[cfg(test)]
mod tests;

pub const APPEARANCE_NS: &str = "org.freedesktop.appearance";
pub const GNOME_INTERFACE_NS: &str = "org.gnome.desktop.interface";
pub const GNOME_A11Y_NS: &str = "org.gnome.desktop.a11y.interface";
pub const KDE_GENERAL_NS: &str = "org.kde.kdeglobals.General";
pub const WM_PREFERENCES_NS: &str = "org.gnome.desktop.wm.preferences";

/// Namespaces read at startup and followed through `SettingChanged`.
pub const NAMESPACES: [&str; 5] = [
    APPEARANCE_NS,
    GNOME_INTERFACE_NS,
    GNOME_A11Y_NS,
    KDE_GENERAL_NS,
    WM_PREFERENCES_NS,
];

/// Text-size category while the desktop exposes a text scaling factor.
pub const TEXT_SCALING_CATEGORY: &str = "linux-text-scaling-factor";

/// Bounds applied to `org.gnome.desktop.interface text-scaling-factor` before emitting `textScale`.
/// Matches `accessibility-text-size.ts` (`MAX_TEXT_SCALE = 53 / 17`).
pub const MIN_LINUX_TEXT_SCALE: f64 = 0.5;
pub const MAX_LINUX_TEXT_SCALE: f64 = 53.0 / 17.0;

/// Portal values reduced to the shapes the facts read.
#[derive(Debug, Clone, PartialEq)]
pub enum SettingValue {
    Bool(bool),
    U32(u32),
    F64(f64),
    Str(String),
    Rgb(f64, f64, f64),
    Unsupported,
}

/// Namespace → key → value, as `ReadAll` returns it.
pub type SettingsSnapshot = BTreeMap<String, BTreeMap<String, SettingValue>>;

/// Preferences the desktop exposes; `None` means it exposes none for that concern.
#[derive(Debug, Clone, PartialEq, Default)]
pub struct DesktopSettingsFacts {
    pub text_scaling_factor: Option<f64>,
    pub increase_contrast: Option<bool>,
    pub accent: Option<String>,
}

impl DesktopSettingsFacts {
    pub fn from_snapshot(snapshot: &SettingsSnapshot) -> Self {
        Self {
            text_scaling_factor: text_scaling_factor(snapshot),
            increase_contrast: any_true([
                match lookup(snapshot, APPEARANCE_NS, "contrast") {
                    Some(SettingValue::U32(level)) => Some(*level == 1),
                    _ => None,
                },
                match lookup(snapshot, GNOME_A11Y_NS, "high-contrast") {
                    Some(SettingValue::Bool(on)) => Some(*on),
                    _ => None,
                },
            ]),
            accent: portal_accent(snapshot).or_else(|| kde_accent(snapshot)),
        }
    }
}

fn lookup<'a>(snapshot: &'a SettingsSnapshot, namespace: &str, key: &str) -> Option<&'a SettingValue> {
    snapshot.get(namespace)?.get(key)
}

/// `Some(true)` when any exposed signal asks for it; `None` when none is exposed.
fn any_true<const N: usize>(signals: [Option<bool>; N]) -> Option<bool> {
    signals
        .iter()
        .fold(None, |acc, signal| match (acc, signal) {
            (None, None) => None,
            (acc, signal) => Some(acc.unwrap_or(false) || signal.unwrap_or(false)),
        })
}

fn text_scaling_factor(snapshot: &SettingsSnapshot) -> Option<f64> {
    match lookup(snapshot, GNOME_INTERFACE_NS, "text-scaling-factor") {
        Some(SettingValue::F64(factor)) if factor.is_finite() && *factor > 0.0 => Some(*factor),
        _ => None,
    }
}

/// Components outside 0..=1 mean the desktop states no accent preference.
fn portal_accent(snapshot: &SettingsSnapshot) -> Option<String> {
    match lookup(snapshot, APPEARANCE_NS, "accent-color") {
        Some(SettingValue::Rgb(red, green, blue))
            if [red, green, blue].iter().all(|c| (0.0..=1.0).contains(*c)) =>
        {
            Some(hex_color(*red, *green, *blue))
        }
        _ => None,
    }
}

/// KDE stores the accent as `r,g,b` bytes; an empty string follows the color scheme.
fn kde_accent(snapshot: &SettingsSnapshot) -> Option<String> {
    let Some(SettingValue::Str(raw)) = lookup(snapshot, KDE_GENERAL_NS, "AccentColor") else {
        return None;
    };
    let channels: Vec<f64> = raw
        .split(',')
        .map(|part| part.trim().parse::<u8>().ok().map(|byte| f64::from(byte) / 255.0))
        .collect::<Option<Vec<f64>>>()?;
    match channels.as_slice() {
        [red, green, blue] => Some(hex_color(*red, *green, *blue)),
        _ => None,
    }
}

/// The title bar layout and click actions the desktop asks for; defaults for those it names none.
fn decoration_layout(snapshot: &SettingsSnapshot) -> DecorationLayout {
    let mut layout = match lookup(snapshot, WM_PREFERENCES_NS, "button-layout") {
        Some(SettingValue::Str(raw)) => layout_from_raw(raw),
        _ => DecorationLayout::default_layout(),
    };
    let defaults = TitlebarActions::default();
    let action = |key: &str, default: TitlebarAction| match lookup(snapshot, WM_PREFERENCES_NS, key) {
        Some(SettingValue::Str(raw)) => TitlebarAction::parse(raw),
        _ => default,
    };
    layout.actions = TitlebarActions {
        double_click: action("action-double-click-titlebar", defaults.double_click),
        middle_click: action("action-middle-click-titlebar", defaults.middle_click),
        right_click: action("action-right-click-titlebar", defaults.right_click),
    };
    layout
}

/// A payload whose content changed since the last emission.
#[derive(Debug, Clone, PartialEq)]
pub enum Emission {
    TextSize(TextSizePayload),
    Appearance(SystemAppearancePayload),
    DecorationLayout(DecorationLayout),
}

/// Current facts and the revisions both payloads carry.
#[derive(Debug)]
pub struct DesktopSettingsState {
    snapshot: SettingsSnapshot,
    facts: DesktopSettingsFacts,
    text_revision: u64,
    appearance_revision: u64,
    /// `None` until the desktop names a layout other than the default.
    decoration_layout: Option<DecorationLayout>,
}

impl DesktopSettingsState {
    pub const fn new() -> Self {
        Self {
            snapshot: BTreeMap::new(),
            facts: DesktopSettingsFacts {
                text_scaling_factor: None,
                increase_contrast: None,
                accent: None,
            },
            text_revision: 0,
            appearance_revision: 0,
            decoration_layout: None,
        }
    }

    pub fn decoration_layout(&self) -> DecorationLayout {
        self.decoration_layout
            .clone()
            .unwrap_or_else(DecorationLayout::default_layout)
    }

    #[cfg(test)]
    pub fn facts(&self) -> &DesktopSettingsFacts {
        &self.facts
    }

    /// Applies the desktop `text-scaling-factor` (clamped to readable bounds) to `--den-text-scale`.
    ///
    /// On Linux WebKitGTK (X11 and Wayland), `org.gnome.desktop.interface text-scaling-factor`
    /// is orthogonal to display buffer scaling (`GDK_SCALE` / compositor fractional scale) and
    /// does not rescale CSS `rem`/`px` on its own, so Den must forward the factor as `text_scale`.
    pub fn text_size_payload(&self) -> TextSizePayload {
        let mut payload = match self.facts.text_scaling_factor {
            Some(factor) => TextSizePayload {
                category: TEXT_SCALING_CATEGORY.to_string(),
                text_scale: factor.clamp(MIN_LINUX_TEXT_SCALE, MAX_LINUX_TEXT_SCALE),
                revision: 0,
            },
            None => payload_for_category("default"),
        };
        payload.revision = self.text_revision;
        payload
    }

    /// No Linux desktop exposes a transparency preference, so it stays off.
    pub fn appearance_payload(&self) -> SystemAppearancePayload {
        SystemAppearancePayload {
            increase_contrast: self.facts.increase_contrast.unwrap_or(false),
            reduce_transparency: false,
            accent: self.facts.accent.clone(),
            revision: self.appearance_revision,
        }
    }

    /// Replaces every namespace from a full read.
    pub fn replace_snapshot(&mut self, snapshot: SettingsSnapshot) -> Vec<Emission> {
        self.snapshot = snapshot;
        self.refresh()
    }

    /// Applies one `SettingChanged` signal.
    pub fn apply_change(&mut self, namespace: &str, key: &str, value: SettingValue) -> Vec<Emission> {
        self.snapshot
            .entry(namespace.to_string())
            .or_default()
            .insert(key.to_string(), value);
        self.refresh()
    }

    fn refresh(&mut self) -> Vec<Emission> {
        let previous_text = self.text_size_payload();
        let previous_appearance = self.appearance_payload();
        self.facts = DesktopSettingsFacts::from_snapshot(&self.snapshot);
        let mut emissions = Vec::new();
        let text = self.text_size_payload();
        let text_changed = text.category != previous_text.category
            || text.text_scale != previous_text.text_scale;
        if self.text_revision == 0 || text_changed {
            self.text_revision += 1;
            emissions.push(Emission::TextSize(self.text_size_payload()));
        }
        let appearance = self.appearance_payload();
        let appearance_changed = appearance.increase_contrast != previous_appearance.increase_contrast
            || appearance.accent != previous_appearance.accent;
        if self.appearance_revision == 0 || appearance_changed {
            self.appearance_revision += 1;
            emissions.push(Emission::Appearance(self.appearance_payload()));
        }
        let layout = decoration_layout(&self.snapshot);
        if layout != self.decoration_layout() {
            self.decoration_layout = Some(layout.clone());
            emissions.push(Emission::DecorationLayout(layout));
        }
        emissions
    }
}
