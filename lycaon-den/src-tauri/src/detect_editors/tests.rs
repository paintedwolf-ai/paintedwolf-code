use super::catalog::INTELLIJ_IDEA_ENTRY;
use super::*;
use std::collections::HashSet;

/// Probe that reports true for an exact set of paths and a set of CLIs.
struct FakeProbe {
    paths: HashSet<String>,
    clis: HashSet<String>,
}

impl FakeProbe {
    fn new(paths: &[&str], clis: &[&str]) -> Self {
        Self {
            paths: paths.iter().map(|s| s.to_string()).collect(),
            clis: clis.iter().map(|s| s.to_string()).collect(),
        }
    }
}

impl EditorProbe for FakeProbe {
    fn path_exists(&self, path: &str) -> bool {
        self.paths.contains(path)
    }
    fn cli_on_path(&self, cli: &str) -> bool {
        self.clis.contains(cli)
    }
}

#[test]
fn find_among_prefers_cli_on_path() {
    let probe = FakeProbe::new(&["/Applications/Cursor.app"], &["cursor"]);
    let got = find_among(&probe, "cursor", &["/Applications/Cursor.app".to_string()]);
    assert_eq!(got.as_deref(), Some("cli:cursor"));
}

#[test]
fn find_among_falls_back_to_first_existing_candidate() {
    let probe = FakeProbe::new(&["/snap/bin/code"], &[]);
    let got = find_among(
        &probe,
        "code",
        &["/usr/bin/code".to_string(), "/snap/bin/code".to_string()],
    );
    assert_eq!(got.as_deref(), Some("/snap/bin/code"));
}

#[test]
fn find_among_skips_cli_probe_when_cli_empty() {
    // An empty CLI skips the PATH probe.
    let probe = FakeProbe::new(&["/Applications/Nova.app"], &["nova"]);
    let got = find_among(&probe, "", &["/Applications/Nova.app".to_string()]);
    assert_eq!(got.as_deref(), Some("/Applications/Nova.app"));
}

#[test]
fn find_among_returns_none_when_absent() {
    let probe = FakeProbe::new(&[], &[]);
    let got = find_among(&probe, "code", &["/usr/bin/code".to_string()]);
    assert!(got.is_none());
}

#[cfg(target_os = "macos")]
#[test]
fn detect_reports_cursor_when_app_bundle_present() {
    // A bundle alone is sufficient.
    let probe = FakeProbe::new(&["/Applications/Cursor.app"], &[]);
    let got = detect_installed_editors_with(&probe);
    assert_eq!(got.len(), 1);
    assert_eq!(got[0].id, "cursor");
    assert_eq!(got[0].install_path, "/Applications/Cursor.app");
}

#[cfg(target_os = "macos")]
#[test]
fn detect_preserves_catalog_order() {
    // Catalog order determines the first result.
    let probe = FakeProbe::new(
        &[
            "/Applications/Cursor.app",
            "/Applications/Visual Studio Code.app",
        ],
        &[],
    );
    let got = detect_installed_editors_with(&probe);
    assert_eq!(
        got.iter().map(|e| e.id.clone()).collect::<Vec<_>>(),
        ["cursor", "vscode"]
    );
}

#[cfg(target_os = "macos")]
#[test]
fn detect_omits_absent_editors() {
    let probe = FakeProbe::new(&["/Applications/Visual Studio Code.app"], &[]);
    let got = detect_installed_editors_with(&probe);
    assert_eq!(
        got.iter().map(|e| e.id.clone()).collect::<Vec<_>>(),
        ["vscode"]
    );
}

#[cfg(target_os = "macos")]
#[test]
fn detect_reports_bundle_only_editor_when_cli_absent() {
    // Bundle-only entries remain detectable.
    let probe = FakeProbe::new(&["/Applications/Nova.app"], &[]);
    let got = detect_installed_editors_with(&probe);
    let nova = got.iter().find(|e| e.id == "nova").expect("nova detected");
    assert_eq!(nova.install_path, "/Applications/Nova.app");
}

#[cfg(target_os = "macos")]
#[test]
fn detect_prefers_intellij_ultimate_over_community() {
    // Catalog priority selects the first installed edition.
    let probe = FakeProbe::new(
        &[
            "/Applications/IntelliJ IDEA.app",
            "/Applications/IntelliJ IDEA CE.app",
        ],
        &[],
    );
    let got = detect_installed_editors_with(&probe);
    let idea = got
        .iter()
        .find(|e| e.id == "intellij-idea")
        .expect("idea detected");
    assert_eq!(idea.install_path, "/Applications/IntelliJ IDEA.app");
}

#[cfg(target_os = "macos")]
#[test]
fn detect_reports_intellij_community_when_ultimate_absent() {
    let probe = FakeProbe::new(&["/Applications/IntelliJ IDEA CE.app"], &[]);
    let got = detect_installed_editors_with(&probe);
    let idea = got
        .iter()
        .find(|e| e.id == "intellij-idea")
        .expect("idea detected");
    assert_eq!(idea.install_path, "/Applications/IntelliJ IDEA CE.app");
}

#[test]
#[cfg(target_os = "macos")]
fn macos_bundle_candidates_lists_editions_then_locations() {
    // Each edition's system path precedes the next edition.
    let got = macos_bundle_candidates_with_home(&INTELLIJ_IDEA_ENTRY, Some("/Users/test"));
    assert_eq!(got.first().unwrap(), "/Applications/IntelliJ IDEA.app");
    assert_eq!(
        got.get(1).unwrap(),
        "/Users/test/Applications/IntelliJ IDEA.app"
    );
    assert_eq!(
        got.get(2).unwrap(),
        "/Applications/IntelliJ IDEA Ultimate.app"
    );
    assert_eq!(got.get(4).unwrap(), "/Applications/IntelliJ IDEA CE.app");
}

#[test]
fn catalog_ids_are_unique() {
    let mut seen = HashSet::new();
    for entry in catalog() {
        assert!(seen.insert(entry.id), "duplicate editor id: {}", entry.id);
    }
}

#[test]
fn windows_lookup_falls_back_to_local_app_data_programs() {
    let vscode = catalog()
        .iter()
        .find(|entry| entry.id == "vscode")
        .expect("vscode catalog entry");
    let installed = format!("C:\\Users\\chris\\AppData\\Local\\Programs\\{}", vscode.windows_install_rel);
    let probe = FakeProbe::new(&[installed.as_str()], &[]);
    let got = find_windows_editor_with(vscode, Some("C:\\Users\\chris\\AppData\\Local"), &probe);
    assert_eq!(got, Some(WindowsEditorTarget::Executable(installed)));
}

#[test]
fn windows_lookup_prefers_any_cli_on_path_over_local_app_data() {
    let vscode = catalog()
        .iter()
        .find(|entry| entry.id == "vscode")
        .expect("vscode catalog entry");
    let installed = format!("C:\\Users\\chris\\AppData\\Local\\Programs\\{}", vscode.windows_install_rel);
    let second_cli = vscode.windows_clis.last().expect("vscode windows cli");
    let probe = FakeProbe::new(&[installed.as_str()], &[second_cli]);
    let got = find_windows_editor_with(vscode, Some("C:\\Users\\chris\\AppData\\Local"), &probe);
    assert_eq!(got, Some(WindowsEditorTarget::Cli(second_cli)));
    let all = windows_editor_targets_with(vscode, Some("C:\\Users\\chris\\AppData\\Local"), &probe);
    assert_eq!(
        all,
        vec![
            WindowsEditorTarget::Cli(second_cli),
            WindowsEditorTarget::Executable(installed),
        ]
    );
}

#[test]
fn windows_lookup_returns_none_when_absent_from_path_and_local_app_data() {
    let vscode = catalog()
        .iter()
        .find(|entry| entry.id == "vscode")
        .expect("vscode catalog entry");
    let probe = FakeProbe::new(&[], &[]);
    assert_eq!(
        find_windows_editor_with(vscode, Some("C:\\Users\\chris\\AppData\\Local"), &probe),
        None
    );
}

#[cfg(target_os = "linux")]
#[test]
fn linux_system_probe_rejects_non_executable_editor_files() {
    use std::os::unix::fs::PermissionsExt;

    let root = crate::test_support::TempDir::new("detect-editors-runnable");
    let bin = root.join("editor-bin");
    std::fs::write(&bin, b"#!/bin/sh\n").unwrap();
    std::fs::set_permissions(&bin, std::fs::Permissions::from_mode(0o644)).unwrap();
    assert!(SystemProbe.path_exists(bin.to_str().unwrap()));
    assert!(!SystemProbe.path_runnable(bin.to_str().unwrap()));

    std::fs::set_permissions(&bin, std::fs::Permissions::from_mode(0o755)).unwrap();
    assert!(SystemProbe.path_runnable(bin.to_str().unwrap()));
}

