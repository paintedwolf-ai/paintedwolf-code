use std::path::Path;

#[cfg(not(target_os = "windows"))]
pub fn replace(tmp: &Path, target: &Path, durable: bool) -> std::io::Result<()> {
    std::fs::rename(tmp, target)?;
    if durable {
        sync_parent(target).map_err(|error| written_but(target, &error))?;
    }
    Ok(())
}

/// An error after the file got its name must not read like a file not written.
#[cfg(not(target_os = "windows"))]
fn written_but(target: &Path, error: &std::io::Error) -> std::io::Error {
    std::io::Error::other(format!(
        "The file was written to {}, but finishing the save failed: {error}",
        target.display()
    ))
}

#[cfg(not(target_os = "windows"))]
fn sync_parent(target: &Path) -> std::io::Result<()> {
    let parent = target.parent().ok_or_else(|| {
        std::io::Error::new(
            std::io::ErrorKind::InvalidInput,
            "atomic file target has no parent",
        )
    })?;
    std::fs::File::open(parent).and_then(|directory| directory.sync_all())
}

/// Gives tmp the name target only if nothing has it, and syncs the folder.
#[cfg(not(target_os = "windows"))]
pub fn publish_new(tmp: &Path, target: &Path) -> std::io::Result<()> {
    let cleaned = match rename_exclusive(tmp, target) {
        Err(error) if exclusive_rename_unsupported(&error) => link_or_rename(tmp, target)?,
        renamed => Ok(renamed?),
    };
    sync_parent(target)
        .and(cleaned)
        .map_err(|error| written_but(target, &error))
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
fn rename_exclusive(tmp: &Path, target: &Path) -> std::io::Result<()> {
    use std::os::unix::ffi::OsStrExt;
    let from = std::ffi::CString::new(tmp.as_os_str().as_bytes())?;
    let to = std::ffi::CString::new(target.as_os_str().as_bytes())?;
    #[cfg(target_os = "linux")]
    let result = unsafe {
        libc::syscall(
            libc::SYS_renameat2,
            libc::AT_FDCWD,
            from.as_ptr(),
            libc::AT_FDCWD,
            to.as_ptr(),
            libc::RENAME_NOREPLACE,
        )
    };
    #[cfg(target_os = "macos")]
    let result = unsafe { libc::renamex_np(from.as_ptr(), to.as_ptr(), libc::RENAME_EXCL) };
    if result != 0 {
        return Err(std::io::Error::last_os_error());
    }
    Ok(())
}

#[cfg(not(any(target_os = "linux", target_os = "macos", target_os = "windows")))]
fn rename_exclusive(_: &Path, _: &Path) -> std::io::Result<()> {
    Err(std::io::ErrorKind::Unsupported.into())
}

#[cfg(not(target_os = "windows"))]
fn exclusive_rename_unsupported(error: &std::io::Error) -> bool {
    error.kind() == std::io::ErrorKind::Unsupported
        || matches!(
            error.raw_os_error(),
            Some(libc::EINVAL | libc::ENOSYS | libc::ENOTSUP)
        )
}

/// For a filesystem without exclusive renames. A hard link refuses an occupied
/// name; one without hard links leaves only a look just before the rename. The
/// inner result is the removal of tmp once target is in place.
#[cfg(not(target_os = "windows"))]
fn link_or_rename(tmp: &Path, target: &Path) -> std::io::Result<std::io::Result<()>> {
    match std::fs::hard_link(tmp, target) {
        Ok(()) => return Ok(std::fs::remove_file(tmp)),
        Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => return Err(error),
        Err(_) => {}
    }
    match std::fs::symlink_metadata(target) {
        Ok(_) => Err(std::io::ErrorKind::AlreadyExists.into()),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => std::fs::rename(tmp, target).map(Ok),
        Err(error) => Err(error),
    }
}

#[cfg(target_os = "windows")]
pub fn publish_new(tmp: &Path, target: &Path) -> std::io::Result<()> {
    use std::os::windows::ffi::OsStrExt;
    use windows_sys::Win32::Storage::FileSystem::{MoveFileExW, MOVEFILE_WRITE_THROUGH};

    let source: Vec<u16> = tmp.as_os_str().encode_wide().chain(Some(0)).collect();
    let destination: Vec<u16> = target.as_os_str().encode_wide().chain(Some(0)).collect();
    if unsafe { MoveFileExW(source.as_ptr(), destination.as_ptr(), MOVEFILE_WRITE_THROUGH) } == 0 {
        return Err(std::io::Error::last_os_error());
    }
    Ok(())
}

#[cfg(target_os = "windows")]
pub fn replace(tmp: &Path, target: &Path, durable: bool) -> std::io::Result<()> {
    use std::os::windows::ffi::OsStrExt;
    use windows_sys::Win32::Storage::FileSystem::{
        MoveFileExW, MOVEFILE_REPLACE_EXISTING, MOVEFILE_WRITE_THROUGH,
    };

    let source: Vec<u16> = tmp.as_os_str().encode_wide().chain(Some(0)).collect();
    let destination: Vec<u16> = target.as_os_str().encode_wide().chain(Some(0)).collect();
    let flags = MOVEFILE_REPLACE_EXISTING | if durable { MOVEFILE_WRITE_THROUGH } else { 0 };
    let moved = unsafe { MoveFileExW(source.as_ptr(), destination.as_ptr(), flags) };
    if moved == 0 {
        return Err(std::io::Error::last_os_error());
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::test_support::TempDir;
    use std::fs;

    #[test]
    fn replaces_an_existing_file() {
        let dir = TempDir::new("atomic-file-replace");
        let target = dir.join("target");
        let tmp = dir.join("target.tmp");
        fs::write(&target, "first").expect("write target");
        fs::write(&tmp, "second").expect("write temp");

        replace(&tmp, &target, true).expect("replace target");

        assert_eq!(fs::read_to_string(target).expect("read target"), "second");
        assert!(!tmp.exists());
    }

    #[cfg(not(target_os = "windows"))]
    #[test]
    fn publishes_a_new_name_without_replacing_an_occupant() {
        let ways: [fn(&Path, &Path) -> std::io::Result<()>; 2] =
            [publish_new, |tmp, target| link_or_rename(tmp, target)?];
        for publish in ways {
            let dir = TempDir::new("atomic-file-publish-new");
            let target = dir.join("target");
            let tmp = dir.join("target.tmp");
            fs::write(&tmp, "ours").expect("write temp");
            fs::write(&target, "theirs").expect("write occupant");

            let error = publish(&tmp, &target).expect_err("occupied name");
            assert_eq!(error.kind(), std::io::ErrorKind::AlreadyExists);
            assert_eq!(fs::read_to_string(&target).expect("occupant"), "theirs");

            fs::remove_file(&target).expect("free the name");
            publish(&tmp, &target).expect("free name");
            assert_eq!(fs::read_to_string(&target).expect("published"), "ours");
            assert!(!tmp.exists());
        }
    }

    #[cfg(unix)]
    #[test]
    fn a_failed_folder_sync_says_that_the_file_was_written() {
        use std::os::unix::fs::PermissionsExt;
        let ways: [fn(&Path, &Path) -> std::io::Result<()>; 2] =
            [publish_new, |tmp, target| replace(tmp, target, true)];
        for publish in ways {
            let dir = TempDir::new("atomic-file-unsynced");
            let target = dir.join("target");
            let tmp = dir.join("target.tmp");
            fs::write(&tmp, "ours").expect("write temp");
            // Names can change in this folder, but it cannot be opened to sync it.
            fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o300)).expect("lock");
            let result = publish(&tmp, &target);
            fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o700)).expect("unlock");
            let message = result.expect_err("folder sync").to_string();
            assert!(message.contains("was written to"), "{message}");
            assert_eq!(fs::read_to_string(&target).expect("published"), "ours");
        }
    }
}
