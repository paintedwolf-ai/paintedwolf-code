//! Detect installed external editors from filesystem and PATH state.
//! Returned IDs match supported launch presets.

use self::catalog::{catalog, EditorCatalogEntry};
#[cfg(target_os = "macos")]
use std::path::PathBuf;
use which::which;

pub(crate) mod catalog;
#[cfg(any(target_os = "linux", test))]
pub(crate) mod linux_desktop;
#[cfg(test)]
mod tests;

#[derive(serde::Serialize, Clone, Debug, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct FoundEditor {
    pub id: String,
    pub display_name: String,
    pub install_path: String,
}

/// Filesystem and PATH probe.
pub trait EditorProbe {
    fn path_exists(&self, path: &str) -> bool;
    fn cli_on_path(&self, cli: &str) -> bool;
    fn path_runnable(&self, path: &str) -> bool {
        self.path_exists(path)
    }
}

pub(crate) struct SystemProbe;

impl EditorProbe for SystemProbe {
    fn path_exists(&self, path: &str) -> bool {
        std::path::Path::new(path).exists()
    }
    fn cli_on_path(&self, cli: &str) -> bool {
        which(cli).is_ok()
    }
    #[cfg(target_os = "linux")]
    fn path_runnable(&self, path: &str) -> bool {
        linux_desktop::program_runnable(path)
    }
}

/// Find an install path, preferring the CLI on PATH.
#[cfg(any(target_os = "macos", target_os = "linux", test))]
fn find_among(probe: &impl EditorProbe, cli: &str, candidates: &[String]) -> Option<String> {
    if !cli.is_empty() && probe.cli_on_path(cli) {
        return Some(format!("cli:{cli}"));
    }
    for c in candidates {
        if probe.path_exists(c) {
            return Some(c.clone());
        }
    }
    None
}

/// Return bundle paths in probe priority order.
#[cfg(target_os = "macos")]
fn macos_bundle_candidates_with_home(
    entry: &EditorCatalogEntry,
    home: Option<&str>,
) -> Vec<String> {
    let mut out = Vec::new();
    for bundle in entry.macos_app_bundles {
        out.push(format!("/Applications/{bundle}"));
        if let Some(home) = home {
            out.push(format!("{home}/Applications/{bundle}"));
        }
    }
    out
}

/// Bundle lookup is compiled only on its supported platform.
#[cfg(target_os = "macos")]
fn macos_bundle_candidates(entry: &EditorCatalogEntry) -> Vec<String> {
    macos_bundle_candidates_with_home(entry, std::env::var("HOME").ok().as_deref())
}

#[cfg(any(target_os = "windows", test))]
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum WindowsEditorTarget {
    Cli(&'static str),
    Executable(String),
}

#[cfg(any(target_os = "windows", test))]
fn windows_editor_candidates(
    entry: &EditorCatalogEntry,
    local_app_data: Option<&str>,
) -> Vec<String> {
    let mut out = Vec::new();
    if let Some(local) = local_app_data {
        if !local.is_empty() && !entry.windows_install_rel.is_empty() {
            out.push(format!("{local}\\Programs\\{}", entry.windows_install_rel));
        }
    }
    out
}

/// Shared Windows lookup used by both editor detection and launch.
/// Returns all found targets in priority order (PATH CLIs first, then %LOCALAPPDATA%\Programs).
#[cfg(any(target_os = "windows", test))]
pub(crate) fn windows_editor_targets_with(
    entry: &EditorCatalogEntry,
    local_app_data: Option<&str>,
    probe: &impl EditorProbe,
) -> Vec<WindowsEditorTarget> {
    let mut targets = Vec::new();
    for cli in entry.windows_clis {
        if !cli.is_empty() && probe.cli_on_path(cli) {
            targets.push(WindowsEditorTarget::Cli(cli));
        }
    }
    for candidate in windows_editor_candidates(entry, local_app_data) {
        if probe.path_exists(&candidate) {
            targets.push(WindowsEditorTarget::Executable(candidate));
        }
    }
    targets
}

#[cfg(any(target_os = "windows", test))]
pub(crate) fn find_windows_editor_with(
    entry: &EditorCatalogEntry,
    local_app_data: Option<&str>,
    probe: &impl EditorProbe,
) -> Option<WindowsEditorTarget> {
    windows_editor_targets_with(entry, local_app_data, probe)
        .into_iter()
        .next()
}

impl EditorCatalogEntry {
    fn find(&self, probe: &impl EditorProbe) -> Option<String> {
        #[cfg(target_os = "macos")]
        {
            find_among(probe, self.macos_cli, &macos_bundle_candidates(self))
        }
        #[cfg(target_os = "windows")]
        {
            let local = std::env::var("LOCALAPPDATA").ok();
            find_windows_editor_with(self, local.as_deref(), probe).map(|target| match target {
                WindowsEditorTarget::Cli(cli) => format!("cli:{cli}"),
                WindowsEditorTarget::Executable(path) => path,
            })
        }
        #[cfg(target_os = "linux")]
        {
            if let Some(cli) = find_among(probe, self.linux_cli, &[]) {
                return Some(cli);
            }
            let runnable = |program: &str| {
                if program.contains('/') {
                    probe.path_runnable(program)
                } else {
                    probe.cli_on_path(program)
                }
            };
            linux_desktop::find_entry(
                self.linux_desktop_ids,
                &linux_desktop::system_application_directories(),
                &runnable,
            )
            .map(|entry| format!("desktop:{}", entry.path.display()))
        }
        #[cfg(not(any(target_os = "macos", target_os = "windows", target_os = "linux")))]
        {
            let _ = probe;
            None
        }
    }
}

/// Detect installed editors in catalog order.
pub fn detect_installed_editors() -> Vec<FoundEditor> {
    detect_installed_editors_with(&SystemProbe)
}

fn detect_installed_editors_with(probe: &impl EditorProbe) -> Vec<FoundEditor> {
    let mut out = Vec::new();
    for entry in catalog() {
        if let Some(install_path) = entry.find(probe) {
            out.push(FoundEditor {
                id: entry.id.to_string(),
                display_name: entry.display_name.to_string(),
                install_path,
            });
        }
    }
    out
}

/// Return the first installed bundle path.
#[cfg(target_os = "macos")]
pub(crate) fn macos_bundle_path_for_preset(preset: &str) -> Option<PathBuf> {
    let entry = catalog().iter().find(|e| e.id == preset)?;
    for c in macos_bundle_candidates(entry) {
        let p = PathBuf::from(&c);
        if p.exists() {
            return Some(p);
        }
    }
    None
}

/// Lists installed editors for the Settings dropdown.
#[tauri::command]
pub fn detect_editors() -> Vec<FoundEditor> {
    detect_installed_editors()
}
