//! Native-drop path validation.

use std::fs::{self, File};
use std::io::Read;
use std::path::PathBuf;

#[cfg(unix)]
use std::path::Component;

#[cfg(unix)]
use std::ffi::CString;
#[cfg(unix)]
use std::os::fd::{AsRawFd, FromRawFd};
#[cfg(unix)]
use std::os::unix::ffi::OsStrExt;

use serde::Serialize;

use crate::files::project_roots::{active_sidecar, ProjectRootsCache};
use crate::files::reveal_in_file_manager::path_under_roots;
use crate::sidecar::{SidecarInfo, SidecarState};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum PathValidationError {
    Required,
    NotAbsolute,
    OutsideRoots,
    SymbolicLink,
}

impl std::fmt::Display for PathValidationError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Required => f.write_str("path is required"),
            Self::NotAbsolute => f.write_str("path must be absolute"),
            Self::OutsideRoots => f.write_str("path is outside attached project roots"),
            Self::SymbolicLink => f.write_str("attachment paths may not traverse symbolic links"),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum PathBytesReason {
    ExceedsMaxBytes,
    OutsideRoots,
    SymbolicLink,
}

#[tauri::command]
pub async fn path_kind(
    state: tauri::State<'_, SidecarState>,
    roots_cache: tauri::State<'_, ProjectRootsCache>,
    abs_path: String,
    project_id: String,
) -> Result<String, String> {
    let sidecar = active_sidecar(&state)?;
    let cache = roots_cache.inner().clone();
    tauri::async_runtime::spawn_blocking(move || {
        path_kind_for_project(&cache, &sidecar, &abs_path, &project_id)
    })
    .await
    .map_err(|e| format!("path_kind did not complete: {e}"))?
}

pub(crate) fn path_kind_for_project(
    cache: &ProjectRootsCache,
    sidecar: &SidecarInfo,
    abs_path: &str,
    project_id: &str,
) -> Result<String, String> {
    let project_roots = cache.roots_for_project(sidecar, project_id, None)?;
    path_kind_at(abs_path, &project_roots).map_err(|e| e.to_string())
}

#[tauri::command]
pub async fn import_path_kind(abs_path: String) -> Result<String, String> {
    tauri::async_runtime::spawn_blocking(move || import_path_kind_at(&abs_path))
        .await
        .map_err(|e| format!("import_path_kind did not complete: {e}"))?
}

fn path_kind_at(
    abs_path: &str,
    project_roots: &[String],
) -> Result<String, PathValidationError> {
    let path = require_jailed_absolute(abs_path, project_roots)?;
    #[cfg(unix)]
    if path_traverses_symbolic_link(&path, project_roots) {
        return Err(PathValidationError::SymbolicLink);
    }
    match fs::symlink_metadata(&path) {
        Ok(meta) => {
            if meta.is_dir() {
                Ok("folder".to_string())
            } else if meta.is_file() {
                Ok("file".to_string())
            } else {
                Ok("missing".to_string())
            }
        }
        Err(_) => Ok("missing".to_string()),
    }
}

#[cfg(unix)]
fn path_traverses_symbolic_link(path: &PathBuf, project_roots: &[String]) -> bool {
    for root_raw in project_roots {
        if root_raw.trim().is_empty() {
            continue;
        }
        let root = PathBuf::from(root_raw);
        if !root.is_absolute() {
            continue;
        }
        let Ok(relative) = path.strip_prefix(&root) else {
            continue;
        };
        if relative
            .components()
            .any(|part| !matches!(part, Component::Normal(_)))
        {
            continue;
        }
        let mut current = root;
        for component in relative.components() {
            let Component::Normal(name) = component else {
                return true;
            };
            current.push(name);
            if matches!(fs::symlink_metadata(&current), Ok(meta) if meta.is_symlink()) {
                return true;
            }
        }
    }
    false
}

fn import_path_kind_at(abs_path: &str) -> Result<String, String> {
    if abs_path.trim().is_empty() {
        return Err("path is required".to_string());
    }
    let path = PathBuf::from(abs_path);
    if !path.is_absolute() {
        return Err("path must be absolute".to_string());
    }
    let meta = match fs::symlink_metadata(&path) {
        Ok(meta) => meta,
        Err(_) => return Ok("missing".to_string()),
    };
    let target = if meta.is_symlink() {
        match fs::canonicalize(&path) {
            Ok(target) => target,
            Err(_) => return Ok("missing".to_string()),
        }
    } else {
        path
    };
    match fs::metadata(target) {
        Ok(meta) if meta.is_file() => Ok("file".to_string()),
        Ok(meta) if meta.is_dir() => Ok("folder".to_string()),
        Ok(_) | Err(_) => Ok("missing".to_string()),
    }
}

#[tauri::command]
pub async fn read_path_bytes(
    state: tauri::State<'_, SidecarState>,
    roots_cache: tauri::State<'_, ProjectRootsCache>,
    abs_path: String,
    project_id: String,
    max_bytes: u64,
) -> Result<Vec<u8>, PathBytesError> {
    let sidecar = active_sidecar(&state)
        .map_err(|e| PathBytesError::new("attachment_unavailable", e))?;
    let cache = roots_cache.inner().clone();
    tauri::async_runtime::spawn_blocking(move || {
        read_path_bytes_for_project(&cache, &sidecar, &abs_path, &project_id, max_bytes)
    })
    .await
    .map_err(|e| {
        PathBytesError::new(
            "attachment_unavailable",
            format!("read_path_bytes did not complete: {e}"),
        )
    })?
}

pub(crate) fn read_path_bytes_for_project(
    cache: &ProjectRootsCache,
    sidecar: &SidecarInfo,
    abs_path: &str,
    project_id: &str,
    max_bytes: u64,
) -> Result<Vec<u8>, PathBytesError> {
    let project_roots = cache
        .roots_for_project(sidecar, project_id, None)
        .map_err(|e| PathBytesError::new("unsupported_attachment", e))?;
    read_path_bytes_at(abs_path, &project_roots, max_bytes)
}

#[derive(Debug, Clone, Serialize)]
pub struct PathBytesError {
    pub code: String,
    pub message: String,
    #[serde(skip)]
    pub(crate) reason: Option<PathBytesReason>,
}

impl PathBytesError {
    fn new(code: &str, message: impl Into<String>) -> Self {
        Self {
            code: code.to_string(),
            message: message.into(),
            reason: None,
        }
    }

    fn with_reason(mut self, reason: PathBytesReason) -> Self {
        self.reason = Some(reason);
        self
    }
}

fn read_path_bytes_at(
    abs_path: &str,
    project_roots: &[String],
    max_bytes: u64,
) -> Result<Vec<u8>, PathBytesError> {
    let file = open_jailed_file(abs_path, project_roots)?;
    let file_meta = file
        .metadata()
        .map_err(|e| PathBytesError::new("attachment_not_found", e.to_string()))?;
    if !file_meta.is_file() {
        return Err(PathBytesError::new(
            "unsupported_attachment",
            "path is not a file",
        ));
    }
    if file_meta.len() > max_bytes {
        return Err(PathBytesError::new(
            "attachment_too_large",
            format!("file exceeds max_bytes ({max_bytes})"),
        )
        .with_reason(PathBytesReason::ExceedsMaxBytes));
    }
    let mut bytes = Vec::with_capacity(file_meta.len().min(max_bytes).min(1 << 20) as usize);
    file.take(max_bytes.saturating_add(1))
        .read_to_end(&mut bytes)
        .map_err(|e| PathBytesError::new("attachment_unavailable", e.to_string()))?;
    if (bytes.len() as u64) > max_bytes {
        return Err(PathBytesError::new(
            "attachment_too_large",
            format!("file exceeds max_bytes ({max_bytes})"),
        )
        .with_reason(PathBytesReason::ExceedsMaxBytes));
    }
    Ok(bytes)
}

#[cfg(unix)]
fn open_jailed_file(abs_path: &str, project_roots: &[String]) -> Result<File, PathBytesError> {
    let path = require_absolute_path(abs_path)?;
    for root_raw in project_roots {
        if root_raw.trim().is_empty() {
            continue;
        }
        let root = PathBuf::from(root_raw);
        if !root.is_absolute() {
            continue;
        }
        let Ok(relative) = path.strip_prefix(&root) else {
            continue;
        };
        let components: Vec<_> = relative.components().collect();
        if components.is_empty()
            || components
                .iter()
                .any(|part| !matches!(part, Component::Normal(_)))
        {
            continue;
        }
        let mut current = File::open(&root)
            .map_err(|e| PathBytesError::new("attachment_not_found", e.to_string()))?;
        let root_meta = current
            .metadata()
            .map_err(|e| PathBytesError::new("attachment_not_found", e.to_string()))?;
        if !root_meta.is_dir() {
            continue;
        }
        for (index, component) in components.iter().enumerate() {
            let Component::Normal(name) = component else {
                return Err(PathBytesError::new(
                    "unsupported_attachment",
                    "path is outside attached project roots",
                )
                .with_reason(PathBytesReason::OutsideRoots));
            };
            let name = CString::new(name.as_bytes()).map_err(|_| {
                PathBytesError::new("unsupported_attachment", "path contains a null byte")
            })?;
            let mut flags = libc::O_RDONLY | libc::O_CLOEXEC | libc::O_NOFOLLOW;
            if index + 1 < components.len() {
                flags |= libc::O_DIRECTORY;
            }
            // Each step stays relative to the held directory descriptor.
            let fd = unsafe { libc::openat(current.as_raw_fd(), name.as_ptr(), flags) };
            if fd < 0 {
                let err = std::io::Error::last_os_error();
                if matches!(err.raw_os_error(), Some(code) if code == libc::ELOOP || code == libc::ENOTDIR)
                {
                    return Err(PathBytesError::new(
                        "unsupported_attachment",
                        "attachment paths may not traverse symbolic links",
                    )
                    .with_reason(PathBytesReason::SymbolicLink));
                }
                return Err(PathBytesError::new("attachment_not_found", err.to_string()));
            }
            current = unsafe { File::from_raw_fd(fd) };
        }
        return Ok(current);
    }
    Err(PathBytesError::new(
        "unsupported_attachment",
        "path is outside attached project roots",
    )
    .with_reason(PathBytesReason::OutsideRoots))
}

#[cfg(windows)]
fn open_jailed_file(abs_path: &str, project_roots: &[String]) -> Result<File, PathBytesError> {
    use std::os::windows::io::AsRawHandle;
    use windows_sys::Win32::Foundation::HANDLE;
    use windows_sys::Win32::Storage::FileSystem::{
        GetFinalPathNameByHandleW, FILE_NAME_NORMALIZED, VOLUME_NAME_DOS,
    };

    let path = require_absolute_path(abs_path)?;
    use std::fs::OpenOptions;
    use std::os::windows::fs::OpenOptionsExt;
    let file = OpenOptions::new()
        .read(true)
        .share_mode(windows_sys::Win32::Storage::FileSystem::FILE_SHARE_READ)
        .open(&path)
        .map_err(|e| PathBytesError::new("attachment_not_found", e.to_string()))?;
    let handle = file.as_raw_handle();
    let mut buf = vec![0u16; 32_768];
    let len = unsafe {
        GetFinalPathNameByHandleW(
            handle as HANDLE,
            buf.as_mut_ptr(),
            buf.len() as u32,
            FILE_NAME_NORMALIZED | VOLUME_NAME_DOS,
        )
    };
    if len == 0 || len as usize >= buf.len() {
        return Err(PathBytesError::new(
            "attachment_unavailable",
            "could not resolve the opened attachment handle",
        ));
    }
    let mut opened = String::from_utf16_lossy(&buf[..len as usize]);
    if let Some(stripped) = opened.strip_prefix(r"\\?\UNC\") {
        opened = format!(r"\\{stripped}");
    } else if let Some(stripped) = opened.strip_prefix(r"\\?\") {
        opened = stripped.to_string();
    }
    let opened = PathBuf::from(opened);
    if !path_under_roots(&opened, project_roots) {
        return Err(PathBytesError::new(
            "unsupported_attachment",
            "opened file is outside attached project roots",
        )
        .with_reason(PathBytesReason::OutsideRoots));
    }
    Ok(file)
}

#[cfg(not(any(unix, windows)))]
fn open_jailed_file(_abs_path: &str, _project_roots: &[String]) -> Result<File, PathBytesError> {
    Err(PathBytesError::new(
        "attachment_unavailable",
        "secure attachment snapshots are unsupported on this platform",
    ))
}

fn require_absolute_path(abs_path: &str) -> Result<PathBuf, PathBytesError> {
    if abs_path.trim().is_empty() {
        return Err(PathBytesError::new(
            "unsupported_attachment",
            "path is required",
        ));
    }
    let path = PathBuf::from(abs_path);
    if !path.is_absolute() {
        return Err(PathBytesError::new(
            "unsupported_attachment",
            "path must be absolute",
        ));
    }
    Ok(path)
}

fn require_jailed_absolute(
    abs_path: &str,
    project_roots: &[String],
) -> Result<PathBuf, PathValidationError> {
    if abs_path.trim().is_empty() {
        return Err(PathValidationError::Required);
    }
    let path = PathBuf::from(abs_path);
    if !path.is_absolute() {
        return Err(PathValidationError::NotAbsolute);
    }
    if !path_under_roots(&path, project_roots) {
        return Err(PathValidationError::OutsideRoots);
    }
    Ok(path)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::test_support::TempDir;

    #[test]
    fn path_kind_file_folder_missing() {
        let dir = TempDir::new("read-path");
        let root = dir.path().to_string_lossy().to_string();
        let file = dir.path().join("a.txt");
        fs::write(&file, b"hi").unwrap();
        let folder = dir.path().join("sub");
        fs::create_dir(&folder).unwrap();

        assert_eq!(
            path_kind_at(&file.to_string_lossy(), &[root.clone()]).unwrap(),
            "file"
        );
        assert_eq!(
            path_kind_at(&folder.to_string_lossy(), &[root.clone()]).unwrap(),
            "folder"
        );
        assert_eq!(
            path_kind_at(&dir.path().join("gone.txt").to_string_lossy(), &[root]).unwrap(),
            "missing"
        );
    }

    #[test]
    fn path_kind_rejects_outside_jail() {
        let dir = TempDir::new("read-path");
        let root = dir.path().to_string_lossy().to_string();
        let elsewhere = TempDir::new("outside-jail");
        let outside = elsewhere.path().join("outside.txt");
        let _ = fs::write(&outside, b"x");
        let err = path_kind_at(&outside.to_string_lossy(), &[root]).unwrap_err();
        assert_eq!(err, PathValidationError::OutsideRoots);
    }

    #[test]
    fn read_path_bytes_honors_jail_and_cap() {
        let dir = TempDir::new("read-path");
        let root = dir.path().to_string_lossy().to_string();
        let file = dir.path().join("img.bin");
        fs::write(&file, b"abcdef").unwrap();

        let got = read_path_bytes_at(&file.to_string_lossy(), &[root.clone()], 16).unwrap();
        assert_eq!(got, b"abcdef");

        let too_big = read_path_bytes_at(&file.to_string_lossy(), &[root.clone()], 3).unwrap_err();
        assert_eq!(too_big.code, "attachment_too_large");
        assert_eq!(too_big.reason, Some(PathBytesReason::ExceedsMaxBytes));

        let elsewhere = TempDir::new("outside-read");
        let outside = elsewhere.path().join("outside.bin");
        fs::write(&outside, b"nope").unwrap();
        let jail_err = read_path_bytes_at(&outside.to_string_lossy(), &[root], 16).unwrap_err();
        assert_eq!(jail_err.reason, Some(PathBytesReason::OutsideRoots));
    }

    #[test]
    #[cfg(unix)]
    fn read_path_bytes_refuses_symlink_escape() {
        let dir = TempDir::new("read-path");
        let root = dir.path().to_string_lossy().to_string();
        let elsewhere = TempDir::new("symlink-escape");
        let outside = elsewhere.path().join("target.bin");
        fs::write(&outside, b"secret").unwrap();
        let link = dir.path().join("escape.link");
        std::os::unix::fs::symlink(&outside, &link).unwrap();

        let err = read_path_bytes_at(&link.to_string_lossy(), &[root], 1024).unwrap_err();
        assert_eq!(err.code, "unsupported_attachment");
        assert_eq!(err.reason, Some(PathBytesReason::SymbolicLink));
    }

    #[test]
    #[cfg(unix)]
    fn read_path_bytes_refuses_even_in_root_symlink_components() {
        let dir = TempDir::new("read-path");
        let root = dir.path().to_string_lossy().to_string();
        let real = dir.path().join("real");
        fs::create_dir(&real).unwrap();
        fs::write(real.join("image.bin"), b"image").unwrap();
        let link = dir.path().join("linked");
        std::os::unix::fs::symlink(&real, &link).unwrap();

        let err = read_path_bytes_at(&link.join("image.bin").to_string_lossy(), &[root], 1024)
            .unwrap_err();
        assert_eq!(err.code, "unsupported_attachment");
        assert_eq!(err.reason, Some(PathBytesReason::SymbolicLink));
    }

    #[test]
    #[cfg(unix)]
    fn path_kind_refuses_symbolic_link_components_before_attachment_staging() {
        let dir = TempDir::new("read-path");
        let root = dir.path().to_string_lossy().to_string();
        let real = dir.path().join("real");
        fs::create_dir(&real).unwrap();
        fs::write(real.join("image.bin"), b"image").unwrap();
        let link = dir.path().join("linked");
        std::os::unix::fs::symlink(&real, &link).unwrap();

        let err = path_kind_at(&link.join("image.bin").to_string_lossy(), &[root]).unwrap_err();
        assert_eq!(err, PathValidationError::SymbolicLink);
    }

    #[test]
    fn require_absolute() {
        let err = path_kind_at("rel/path", &["/proj".into()]).unwrap_err();
        assert_eq!(err, PathValidationError::NotAbsolute);
    }

    #[test]
    fn import_path_kind_classifies_external_regular_files_without_a_jail() {
        let dir = TempDir::new("import-path");
        let file = dir.path().join("outside.txt");
        fs::write(&file, b"snapshot").expect("write import file");
        let folder = dir.path().join("folder");
        fs::create_dir(&folder).expect("create import folder");

        assert_eq!(
            import_path_kind_at(&file.to_string_lossy()).expect("classify import file"),
            "file"
        );
        assert_eq!(
            import_path_kind_at(&folder.to_string_lossy()).expect("classify import folder"),
            "folder"
        );
        assert_eq!(
            import_path_kind_at(&dir.path().join("gone").to_string_lossy())
                .expect("classify missing import path"),
            "missing"
        );
    }

    #[test]
    fn preserves_trailing_whitespace_for_distinct_siblings_and_sibling_roots() {
        let dir = TempDir::new("exact-whitespace-identity");
        let plain_root = dir.path().join("proj");
        let space_root = dir.path().join("proj ");
        fs::create_dir(&plain_root).expect("create plain root");
        fs::create_dir(&space_root).expect("create space root");

        let plain_file = plain_root.join("report");
        let space_file = plain_root.join("report ");
        let space_root_file = space_root.join("only-in-space-root.txt");
        fs::write(&plain_file, b"plain-bytes").expect("write plain");
        fs::write(&space_file, b"space-bytes").expect("write space");
        fs::write(&space_root_file, b"space-root-bytes").expect("write space root file");

        let roots = vec![plain_root.to_string_lossy().to_string()];
        // Exact sibling file payload bytes under attached root.
        assert_eq!(
            read_path_bytes_at(&plain_file.to_string_lossy(), &roots, 1024).expect("read plain"),
            b"plain-bytes"
        );
        assert_eq!(
            read_path_bytes_at(&space_file.to_string_lossy(), &roots, 1024).expect("read space"),
            b"space-bytes"
        );
        // Active containment: sibling root `proj ` is NOT admitted by attached `proj`.
        let outside = read_path_bytes_at(&space_root_file.to_string_lossy(), &roots, 1024)
            .expect_err("sibling space root must stay outside plain root jail");
        assert_eq!(outside.code, "unsupported_attachment");

        // Attaching `proj ` admits its own file without admitting `proj`.
        let space_roots = vec![space_root.to_string_lossy().to_string()];
        assert_eq!(
            read_path_bytes_at(&space_root_file.to_string_lossy(), &space_roots, 1024)
                .expect("read under space root"),
            b"space-root-bytes"
        );
        let outside_plain = read_path_bytes_at(&plain_file.to_string_lossy(), &space_roots, 1024)
            .expect_err("plain root file must stay outside space root jail");
        assert_eq!(outside_plain.code, "unsupported_attachment");

        // File size restriction remains active on trailing-space files.
        let too_large = read_path_bytes_at(&space_file.to_string_lossy(), &roots, 4)
            .expect_err("max_bytes must still be enforced");
        assert_eq!(too_large.code, "attachment_too_large");

        // When only the trimmed sibling exists, import_path_kind_at reports missing without substitution.
        let only_trimmed_dir = TempDir::new("only-trimmed-sibling");
        fs::write(only_trimmed_dir.path().join("only"), b"trimmed").expect("write only");
        assert_eq!(
            import_path_kind_at(&only_trimmed_dir.path().join("only ").to_string_lossy())
                .expect("missing trailing sibling"),
            "missing"
        );

        // Symlink traversal under a trailing-space root remains rejected even when target is inside the same root.
        #[cfg(unix)]
        {
            let linked = space_root.join("sym.txt");
            std::os::unix::fs::symlink(&space_root_file, &linked).expect("create symlink");
            let sym_err = path_kind_at(&linked.to_string_lossy(), &space_roots)
                .expect_err("symlink under space root must be rejected");
            assert_eq!(sym_err, PathValidationError::SymbolicLink);
        }
    }
}
