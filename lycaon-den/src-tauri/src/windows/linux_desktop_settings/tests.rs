use super::*;

/// Replays a portal snapshot and `SettingChanged` signals into the state.
struct FixtureBus {
    snapshot: SettingsSnapshot,
    state: DesktopSettingsState,
}

impl FixtureBus {
    fn new() -> Self {
        Self {
            snapshot: SettingsSnapshot::new(),
            state: DesktopSettingsState::new(),
        }
    }

    fn with(mut self, namespace: &str, key: &str, value: SettingValue) -> Self {
        self.snapshot
            .entry(namespace.to_string())
            .or_default()
            .insert(key.to_string(), value);
        self
    }

    fn connect(&mut self) -> Vec<Emission> {
        self.state.replace_snapshot(self.snapshot.clone())
    }

    fn setting_changed(&mut self, namespace: &str, key: &str, value: SettingValue) -> Vec<Emission> {
        self.snapshot
            .entry(namespace.to_string())
            .or_default()
            .insert(key.to_string(), value);
        self.state.replace_snapshot(self.snapshot.clone())
    }
}

fn gnome_defaults() -> FixtureBus {
    FixtureBus::new()
        .with(APPEARANCE_NS, "contrast", SettingValue::U32(0))
        .with(APPEARANCE_NS, "color-scheme", SettingValue::U32(0))
        .with(APPEARANCE_NS, "reduced-motion", SettingValue::U32(0))
        .with(
            APPEARANCE_NS,
            "accent-color",
            SettingValue::Rgb(0.207_843, 0.517_647, 0.894_118),
        )
        .with(GNOME_INTERFACE_NS, "text-scaling-factor", SettingValue::F64(1.0))
        .with(GNOME_INTERFACE_NS, "enable-animations", SettingValue::Bool(true))
        .with(GNOME_INTERFACE_NS, "gtk-theme", SettingValue::Str("Adwaita".into()))
        .with(GNOME_A11Y_NS, "high-contrast", SettingValue::Bool(false))
}

#[test]
fn gnome_snapshot_reads_every_fact_the_desktop_exposes() {
    let facts = DesktopSettingsFacts::from_snapshot(&gnome_defaults().snapshot);
    assert_eq!(
        facts,
        DesktopSettingsFacts {
            text_scaling_factor: Some(1.0),
            increase_contrast: Some(false),
            accent: Some("#3584e4".into()),
        }
    );
}

#[test]
fn empty_snapshot_exposes_no_preference() {
    let facts = DesktopSettingsFacts::from_snapshot(&SettingsSnapshot::new());
    assert_eq!(facts, DesktopSettingsFacts::default());
    let state = DesktopSettingsState::new();
    assert_eq!(state.text_size_payload().category, "default");
    assert_eq!(state.text_size_payload().text_scale, 1.0);
    assert!(!state.appearance_payload().increase_contrast);
    assert_eq!(state.appearance_payload().accent, None);
}

#[test]
fn contrast_follows_either_portal_or_gnome_high_contrast() {
    let portal = FixtureBus::new().with(APPEARANCE_NS, "contrast", SettingValue::U32(1));
    assert_eq!(
        DesktopSettingsFacts::from_snapshot(&portal.snapshot).increase_contrast,
        Some(true)
    );
    let gnome = FixtureBus::new()
        .with(APPEARANCE_NS, "contrast", SettingValue::U32(0))
        .with(GNOME_A11Y_NS, "high-contrast", SettingValue::Bool(true));
    assert_eq!(
        DesktopSettingsFacts::from_snapshot(&gnome.snapshot).increase_contrast,
        Some(true)
    );
}

#[test]
fn out_of_range_portal_accent_means_no_preference() {
    let bus = FixtureBus::new().with(APPEARANCE_NS, "accent-color", SettingValue::Rgb(-1.0, 0.0, 0.0));
    assert_eq!(DesktopSettingsFacts::from_snapshot(&bus.snapshot).accent, None);
}

#[test]
fn kde_accent_bytes_fill_in_when_the_portal_has_none() {
    let bus = FixtureBus::new().with(KDE_GENERAL_NS, "AccentColor", SettingValue::Str("61,174,233".into()));
    assert_eq!(
        DesktopSettingsFacts::from_snapshot(&bus.snapshot).accent,
        Some("#3daee9".into())
    );
    let scheme_default = FixtureBus::new().with(KDE_GENERAL_NS, "AccentColor", SettingValue::Str(String::new()));
    assert_eq!(DesktopSettingsFacts::from_snapshot(&scheme_default.snapshot).accent, None);
}

#[test]
fn text_scaling_factor_is_emitted_as_clamped_text_scale() {
    let mut bus = gnome_defaults();
    bus.connect();
    assert_eq!(bus.state.text_size_payload().text_scale, 1.0);
    assert_eq!(bus.state.text_size_payload().revision, 1);

    let emissions = bus.setting_changed(GNOME_INTERFACE_NS, "text-scaling-factor", SettingValue::F64(1.5));
    assert!(matches!(
        &emissions[..],
        [Emission::TextSize(payload)]
            if payload.category == TEXT_SCALING_CATEGORY
                && payload.text_scale == 1.5
                && payload.revision == 2
    ));
    assert_eq!(bus.state.facts().text_scaling_factor, Some(1.5));

    // Repeated identical factor emits nothing.
    assert!(bus
        .setting_changed(GNOME_INTERFACE_NS, "text-scaling-factor", SettingValue::F64(1.5))
        .is_empty());

    // Out-of-bounds desktop factors are clamped to MIN_LINUX_TEXT_SCALE..=MAX_LINUX_TEXT_SCALE.
    let too_small = bus.setting_changed(GNOME_INTERFACE_NS, "text-scaling-factor", SettingValue::F64(0.1));
    assert!(matches!(
        &too_small[..],
        [Emission::TextSize(payload)] if payload.text_scale == MIN_LINUX_TEXT_SCALE && payload.revision == 3
    ));
    let too_large = bus.setting_changed(GNOME_INTERFACE_NS, "text-scaling-factor", SettingValue::F64(10.0));
    assert!(matches!(
        &too_large[..],
        [Emission::TextSize(payload)] if payload.text_scale == MAX_LINUX_TEXT_SCALE && payload.revision == 4
    ));
}

#[test]
fn non_positive_text_scaling_factor_is_not_a_fact() {
    let bus = FixtureBus::new().with(GNOME_INTERFACE_NS, "text-scaling-factor", SettingValue::F64(0.0));
    assert_eq!(DesktopSettingsFacts::from_snapshot(&bus.snapshot).text_scaling_factor, None);
}

#[test]
fn first_read_emits_both_payloads_at_revision_one() {
    let mut bus = gnome_defaults();
    let emissions = bus.connect();
    assert_eq!(emissions.len(), 2);
    assert!(matches!(
        &emissions[0],
        Emission::TextSize(payload) if payload.revision == 1 && payload.category == TEXT_SCALING_CATEGORY
    ));
    assert!(matches!(
        &emissions[1],
        Emission::Appearance(payload) if payload.revision == 1 && payload.accent.as_deref() == Some("#3584e4")
    ));
}

#[test]
fn setting_changed_emits_only_the_payload_whose_content_moved() {
    let mut bus = gnome_defaults();
    bus.connect();
    let emissions = bus.setting_changed(GNOME_A11Y_NS, "high-contrast", SettingValue::Bool(true));
    assert_eq!(emissions.len(), 1);
    assert!(matches!(
        &emissions[0],
        Emission::Appearance(payload) if payload.increase_contrast && payload.revision == 2
    ));
    assert_eq!(bus.state.text_size_payload().revision, 1);
}

#[test]
fn unrelated_and_repeated_changes_emit_nothing() {
    let mut bus = gnome_defaults();
    bus.connect();
    assert!(bus
        .setting_changed(GNOME_INTERFACE_NS, "gtk-theme", SettingValue::Str("Adwaita-dark".into()))
        .is_empty());
    assert!(bus
        .setting_changed(APPEARANCE_NS, "contrast", SettingValue::U32(0))
        .is_empty());
    assert!(bus
        .setting_changed(APPEARANCE_NS, "color-scheme", SettingValue::U32(1))
        .is_empty());
    assert_eq!(bus.state.appearance_payload().revision, 1);
}

#[test]
fn losing_the_accent_preference_clears_it() {
    let mut bus = gnome_defaults();
    bus.connect();
    let emissions = bus.setting_changed(APPEARANCE_NS, "accent-color", SettingValue::Rgb(2.0, 2.0, 2.0));
    assert!(matches!(
        &emissions[..],
        [Emission::Appearance(payload)] if payload.accent.is_none() && payload.revision == 2
    ));
}

#[test]
fn transparency_has_no_linux_source_and_stays_off() {
    let mut bus = gnome_defaults();
    bus.connect();
    assert!(!bus.state.appearance_payload().reduce_transparency);
}

#[test]
fn the_desktop_button_layout_is_reported_once_and_followed() {
    use crate::windows::linux_decorations::{DecorationControl::*, DecorationLayout};
    let mut bus = gnome_defaults().with(WM_PREFERENCES_NS, "button-layout", SettingValue::Str("appmenu:close".into()));
    let first = bus.connect();
    let expected = crate::windows::linux_decorations::parse_button_layout("appmenu:close").unwrap();
    assert!(first.contains(&Emission::DecorationLayout(expected.clone())));
    assert_eq!(bus.state.decoration_layout(), expected);

    let moved = bus.setting_changed(
        WM_PREFERENCES_NS,
        "button-layout",
        SettingValue::Str("close,minimize,maximize:".into()),
    );
    assert!(matches!(
        &moved[..],
        [Emission::DecorationLayout(layout)] if layout.left == vec![Close, Minimize, Maximize] && layout.right.is_empty()
    ));
    assert!(bus
        .setting_changed(WM_PREFERENCES_NS, "button-layout", SettingValue::Str("close,minimize,maximize:".into()))
        .is_empty());

    let cleared = bus.setting_changed(WM_PREFERENCES_NS, "button-layout", SettingValue::Str("icon:".into()));
    assert_eq!(cleared, vec![Emission::DecorationLayout(DecorationLayout::default_layout())]);
}

#[test]
fn a_desktop_without_a_button_layout_keeps_the_default_silently() {
    let mut bus = gnome_defaults();
    assert!(!bus
        .connect()
        .iter()
        .any(|emission| matches!(emission, Emission::DecorationLayout(_))));
    assert_eq!(
        bus.state.decoration_layout(),
        crate::windows::linux_decorations::DecorationLayout::default_layout()
    );
    assert!(bus
        .setting_changed(WM_PREFERENCES_NS, "theme", SettingValue::Str("Adwaita".into()))
        .is_empty());
}

#[test]
fn titlebar_click_actions_are_reported_and_followed() {
    use crate::windows::linux_decorations::{DecorationLayout, TitlebarAction};
    let mut bus = gnome_defaults().with(WM_PREFERENCES_NS, "action-double-click-titlebar", SettingValue::Str("minimize".into()));
    let first = bus.connect();
    let layout = bus.state.decoration_layout();
    assert_eq!(layout.actions.double_click, TitlebarAction::Minimize);
    assert_eq!(layout.actions.right_click, TitlebarAction::Menu);
    assert!(first.contains(&Emission::DecorationLayout(layout)));

    let lowered = bus.setting_changed(WM_PREFERENCES_NS, "action-middle-click-titlebar", SettingValue::Str("lower".into()));
    assert!(matches!(&lowered[..], [Emission::DecorationLayout(layout)] if layout.actions.middle_click == TitlebarAction::Lower));
    let restored = bus.setting_changed(WM_PREFERENCES_NS, "action-double-click-titlebar", SettingValue::Str("toggle-maximize".into()));
    assert!(matches!(&restored[..], [Emission::DecorationLayout(layout)] if layout.actions.double_click == TitlebarAction::ToggleMaximize));
    let cleared = bus.setting_changed(WM_PREFERENCES_NS, "action-middle-click-titlebar", SettingValue::Str("none".into()));
    assert_eq!(cleared, vec![Emission::DecorationLayout(DecorationLayout::default_layout())]);
}

#[test]
fn replace_snapshot_clears_omitted_fields_to_defaults() {
    use crate::windows::linux_decorations::DecorationLayout;

    let mut bus = gnome_defaults()
        .with(GNOME_INTERFACE_NS, "text-scaling-factor", SettingValue::F64(1.5))
        .with(GNOME_A11Y_NS, "high-contrast", SettingValue::Bool(true))
        .with(WM_PREFERENCES_NS, "button-layout", SettingValue::Str("appmenu:close".into()))
        .with(
            WM_PREFERENCES_NS,
            "action-double-click-titlebar",
            SettingValue::Str("minimize".into()),
        );
    bus.connect();
    assert_eq!(bus.state.text_size_payload().text_scale, 1.5);
    assert!(bus.state.appearance_payload().increase_contrast);
    assert_eq!(bus.state.appearance_payload().accent.as_deref(), Some("#3584e4"));
    assert_ne!(bus.state.decoration_layout(), DecorationLayout::default_layout());

    // A later Ready snapshot that omits previously reported keys clears every
    // omitted concern back to its default and emits updates for each.
    let emissions = bus.state.replace_snapshot(SettingsSnapshot::new());
    assert_eq!(emissions.len(), 3);
    assert!(matches!(
        &emissions[0],
        Emission::TextSize(payload)
            if payload.category == "default" && payload.text_scale == 1.0 && payload.revision == 2
    ));
    assert!(matches!(
        &emissions[1],
        Emission::Appearance(payload)
            if !payload.increase_contrast && payload.accent.is_none() && payload.revision == 2
    ));
    assert_eq!(
        emissions[2],
        Emission::DecorationLayout(DecorationLayout::default_layout())
    );
    assert_eq!(bus.state.facts(), &DesktopSettingsFacts::default());
    assert_eq!(bus.state.decoration_layout(), DecorationLayout::default_layout());
}
