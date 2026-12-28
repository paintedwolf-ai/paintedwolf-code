//! Reveal a path in the platform file manager.

use std::path::{Component, Path, PathBuf};
#[cfg(not(target_os = "linux"))]
use std::process::Command;

use crate::files::project_roots::{active_sidecar, ProjectRootsCache};
use crate::sidecar::{SidecarInfo, SidecarState};

/// The name of the desktop's file manager, the application it opens folders
/// with; `None` where the platform's file manager has a fixed name or the
/// desktop names none.
#[tauri::command]
pub fn file_manager_name() -> Option<String> {
    #[cfg(target_os = "linux")]
    {
        use gtk::gio::prelude::AppInfoExt;
        let application = gtk::gio::AppInfo::default_for_type("inode/directory", false)?;
        usable_name(&application.display_name())
    }
    #[cfg(not(target_os = "linux"))]
    {
        None
    }
}

/// A desktop entry name fit for a menu label.
#[cfg_attr(not(any(target_os = "linux", test)), allow(dead_code))]
fn usable_name(raw: &str) -> Option<String> {
    let name = raw.trim();
    (!name.is_empty() && name.chars().count() <= 48 && !name.chars().any(char::is_control)).then(|| name.to_owned())
}

/// Reveal `absolute_path` in the platform file manager after engine-verified root validation.
/// The desktop call waits on the session bus, so it runs off the main thread.
#[tauri::command]
pub async fn reveal_in_file_manager(
    window: tauri::WebviewWindow,
    state: tauri::State<'_, SidecarState>,
    roots_cache: tauri::State<'_, ProjectRootsCache>,
    absolute_path: String,
    project_id: String,
    worktree_id: Option<String>,
) -> Result<(), String> {
    let sidecar = active_sidecar(&state)?;
    let cache = roots_cache.inner().clone();
    tauri::async_runtime::spawn_blocking(move || {
        let path = validate_reveal_for_project(&cache, &sidecar, &absolute_path, &project_id, worktree_id.as_deref())?;
        spawn_reveal(&path, &window)
    })
    .await
    .map_err(|error| error.to_string())?
}

pub(crate) fn validate_reveal_for_project(
    cache: &ProjectRootsCache,
    sidecar: &SidecarInfo,
    absolute_path: &str,
    project_id: &str,
    worktree_id: Option<&str>,
) -> Result<PathBuf, String> {
    if absolute_path.trim().is_empty() {
        return Err("path is required".to_string());
    }
    let path = PathBuf::from(absolute_path);
    if !path.is_absolute() {
        return Err("path must be absolute".to_string());
    }
    let project_roots = cache.roots_for_project(sidecar, project_id, worktree_id)?;
    validate_reveal_path(absolute_path, &project_roots)
}

fn validate_reveal_path(absolute_path: &str, project_roots: &[String]) -> Result<PathBuf, String> {
    if absolute_path.trim().is_empty() {
        return Err("path is required".to_string());
    }
    let path = PathBuf::from(absolute_path);
    if !path.is_absolute() {
        return Err("path must be absolute".to_string());
    }
    if !path_under_roots(&path, project_roots) {
        return Err("path is outside attached project roots".to_string());
    }
    Ok(path)
}

/// Reveal an existing absolute path the person typed or pasted into search, wherever it lives.
/// Revealing only selects the item in the file manager, so it needs no root jail; opening a
/// path with an application stays jailed to project roots.
#[tauri::command]
pub async fn reveal_typed_path_in_file_manager(
    window: tauri::WebviewWindow,
    absolute_path: String,
) -> Result<(), String> {
    let path = typed_reveal_target(&absolute_path)?;
    tauri::async_runtime::spawn_blocking(move || spawn_reveal(&path, &window))
        .await
        .map_err(|error| error.to_string())?
}

fn typed_reveal_target(absolute_path: &str) -> Result<PathBuf, String> {
    if absolute_path.trim().is_empty() {
        return Err("path is required".to_string());
    }
    let path = PathBuf::from(absolute_path);
    if !path.is_absolute() {
        return Err("path must be absolute".to_string());
    }
    if std::fs::symlink_metadata(&path).is_err() {
        return Err("path does not exist".to_string());
    }
    Ok(path)
}

/// Check whether a path is within an attached root.
pub(crate) fn path_under_roots(path: &Path, roots: &[String]) -> bool {
    let candidate = normalize_for_jail(path);
    for root_raw in roots {
        if root_raw.trim().is_empty() {
            continue;
        }
        let root_path = PathBuf::from(root_raw);
        if !root_path.is_absolute() {
            continue;
        }
        let root = normalize_for_jail(&root_path);
        if paths_equal(&candidate, &root) || candidate.starts_with(&root) {
            return true;
        }
    }
    false
}

/// Canonicalize the longest existing prefix for missing children.
fn normalize_for_jail(path: &Path) -> PathBuf {
    if let Ok(canon) = path.canonicalize() {
        return canon;
    }
    let mut suffix: Vec<std::ffi::OsString> = Vec::new();
    let mut cur = path.to_path_buf();
    loop {
        if let Ok(canon) = cur.canonicalize() {
            let mut out = canon;
            for part in suffix.iter().rev() {
                out.push(part);
            }
            return out;
        }
        match cur.file_name() {
            Some(name) => {
                suffix.push(name.to_owned());
                if !cur.pop() {
                    break;
                }
            }
            None => break,
        }
    }
    lexical_normalize(path)
}

fn lexical_normalize(path: &Path) -> PathBuf {
    let mut out = PathBuf::new();
    for comp in path.components() {
        match comp {
            Component::CurDir => {}
            Component::ParentDir => {
                out.pop();
            }
            Component::RootDir | Component::Prefix(_) => out.push(comp.as_os_str()),
            Component::Normal(s) => out.push(s),
        }
    }
    out
}

fn paths_equal(a: &Path, b: &Path) -> bool {
    #[cfg(windows)]
    {
        a.as_os_str().eq_ignore_ascii_case(b.as_os_str())
    }
    #[cfg(not(windows))]
    {
        a == b
    }
}

fn spawn_reveal(path: &Path, window: &tauri::WebviewWindow) -> Result<(), String> {
    #[cfg(target_os = "macos")]
    {
        let _ = window;
        let status = Command::new("open")
            .arg("-R")
            .arg(path)
            .status()
            .map_err(|e| e.to_string())?;
        if status.success() {
            Ok(())
        } else {
            Err(format!("open -R exited with {status}"))
        }
    }

    #[cfg(target_os = "windows")]
    {
        let _ = window;
        // The selector argument has no space after the comma.
        let arg = format!("/select,{}", path.display());
        let status = Command::new("explorer")
            .arg(arg)
            .status()
            .map_err(|e| e.to_string())?;
        // A completed command is sufficient on Windows.
        let _ = status;
        Ok(())
    }

    #[cfg(target_os = "linux")]
    {
        let _ = window;
        use crate::files::linux_desktop_open::show_item;
        show_item(path).map(|_| ())
    }

    #[cfg(not(any(target_os = "macos", target_os = "windows", target_os = "linux")))]
    {
        let _ = (path, window);
        Err("reveal is not supported on this platform".to_string())
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn file_manager_names_must_fit_a_menu_label() {
        assert_eq!(super::usable_name(" Dolphin "), Some("Dolphin".into()));
        assert_eq!(super::usable_name("Files"), Some("Files".into()));
        for raw in ["", "   ", "Thunar\nFile Manager", &"x".repeat(49)] {
            assert_eq!(super::usable_name(raw), None, "{raw:?}");
        }
    }

    use super::*;

    #[test]
    fn typed_reveal_requires_an_existing_absolute_path() {
        let dir = std::env::temp_dir();
        assert_eq!(typed_reveal_target(dir.to_str().unwrap()), Ok(dir.clone()));
        assert!(typed_reveal_target("").is_err());
        assert!(typed_reveal_target("relative/path").is_err());
        assert!(typed_reveal_target(dir.join("painted-wolf-missing-9f3c").to_str().unwrap()).is_err());
    }

    #[test]
    fn jail_accepts_under_root_and_root_itself() {
        let roots = vec!["/proj".to_string()];
        assert!(path_under_roots(Path::new("/proj"), &roots));
        assert!(path_under_roots(Path::new("/proj/src/a.go"), &roots));
    }

    #[test]
    fn jail_rejects_sibling_prefix() {
        let roots = vec!["/proj".to_string()];
        assert!(!path_under_roots(Path::new("/proj-evil/x"), &roots));
        assert!(!path_under_roots(Path::new("/other"), &roots));
    }

    #[test]
    fn jail_rejects_relative_and_empty_roots() {
        let roots = vec!["/proj".to_string()];
        assert!(!path_under_roots(Path::new("rel"), &roots));
        assert!(!path_under_roots(Path::new("/proj/a"), &[]));
        assert!(!path_under_roots(
            Path::new("/proj/a"),
            &["rel".to_string()]
        ));
    }

    #[test]
    fn lexical_normalize_drops_dot_dot() {
        let n = lexical_normalize(Path::new("/proj/./src/../src/a.go"));
        assert_eq!(n, PathBuf::from("/proj/src/a.go"));
    }

    #[test]
    fn reveal_validation_preserves_trailing_whitespace_without_substituting_trimmed_siblings() {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .expect("clock")
            .as_nanos();
        let base = std::env::temp_dir().join(format!(
            "pw-reveal-identity-{}-{}",
            std::process::id(),
            stamp
        ));
        let plain_root = base.join("proj");
        let space_root = base.join("proj ");
        std::fs::create_dir_all(&plain_root).expect("create plain root");
        std::fs::create_dir_all(&space_root).expect("create space root");
        let plain_file = plain_root.join("notes");
        let space_file = plain_root.join("notes ");
        let space_root_file = space_root.join("secret.txt");
        let only_trimmed = plain_root.join("only");
        let missing_trailing = plain_root.join("only ");
        std::fs::write(&plain_file, b"plain").expect("write plain");
        std::fs::write(&space_file, b"space").expect("write space");
        std::fs::write(&space_root_file, b"root-space").expect("write space root file");
        std::fs::write(&only_trimmed, b"only").expect("write only");

        let roots = vec![plain_root.to_string_lossy().to_string()];
        assert_eq!(
            validate_reveal_path(&space_file.to_string_lossy(), &roots),
            Ok(space_file.clone())
        );
        assert!(validate_reveal_path("   ", &roots).is_err());
        assert!(validate_reveal_path(&space_root_file.to_string_lossy(), &roots).is_err());

        let space_roots = vec![space_root.to_string_lossy().to_string()];
        assert_eq!(
            validate_reveal_path(&space_root_file.to_string_lossy(), &space_roots),
            Ok(space_root_file.clone())
        );
        assert!(validate_reveal_path(&plain_file.to_string_lossy(), &space_roots).is_err());

        assert_eq!(
            typed_reveal_target(&space_file.to_string_lossy()),
            Ok(space_file.clone())
        );
        assert!(typed_reveal_target("   ").is_err());
        assert!(typed_reveal_target(&missing_trailing.to_string_lossy()).is_err());

        let _ = std::fs::remove_dir_all(&base);
    }
}
