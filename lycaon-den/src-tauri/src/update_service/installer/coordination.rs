//! Installation leases bind inodes across accounts and survive atomic exchange.
use super::{Failure, UpdateError};
use std::{
    fs,
    os::unix::fs::{MetadataExt, OpenOptionsExt},
    path::Path,
};

pub struct InstallationLease(pub fs::File);
impl Drop for InstallationLease {
    fn drop(&mut self) {
        // Unlock the open file description before closing fd so a concurrently
        // forked child holding a duplicated O_CLOEXEC descriptor prior to exec
        // cannot keep the flock held past drop.
        let _ = self.0.unlock();
    }
}
fn directory(path: &Path) -> Result<fs::File, UpdateError> {
    fs::OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC)
        .open(path)
        .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))
}
fn lock(
    file: fs::File,
    exclusive: bool,
    nonblocking: bool,
) -> Result<InstallationLease, UpdateError> {
    if nonblocking {
        let result = if exclusive {
            file.try_lock()
        } else {
            file.try_lock_shared()
        };
        result.map_err(|error| match error {
            fs::TryLockError::WouldBlock => Failure::InvalidTransition.into(),
            fs::TryLockError::Error(error) => UpdateError::new(Failure::StateUnavailable, error),
        })?;
    } else {
        (if exclusive {
            file.lock()
        } else {
            file.lock_shared()
        })
        .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))?;
    }
    Ok(InstallationLease(file))
}
pub fn acquire_gate(target: &Path) -> Result<InstallationLease, UpdateError> {
    lock(
        directory(target.parent().ok_or(Failure::UnsupportedInstallation)?)?,
        true,
        false,
    )
}
pub fn acquire_lease(
    target: &Path,
    exclusive: bool,
    nonblocking: bool,
) -> Result<InstallationLease, UpdateError> {
    let layout = super::layout::Layout::native()?;
    let file = match layout {
        super::layout::Layout::AppBundle => directory(target)?,
    };
    if !layout.accepts(
        &file
            .metadata()
            .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))?,
    ) {
        return Err(Failure::UnsupportedInstallation.into());
    }
    lock(file, exclusive, nonblocking)
}
pub fn acquire_preparation() -> Result<InstallationLease, UpdateError> {
    let dir = super::super::persistence::update_dir()?;
    acquire_preparation_in(&dir)
}
pub(crate) fn acquire_preparation_in(dir: &Path) -> Result<InstallationLease, UpdateError> {
    lock(
        super::super::record_lock::open(dir, "preparation.lock")?,
        true,
        true,
    )
}
pub fn try_activation(target: &Path) -> Result<Option<InstallationLease>, UpdateError> {
    let _gate = acquire_gate(target)?;
    match acquire_lease(target, true, true) {
        Ok(lease) => Ok(Some(lease)),
        Err(error) if error.code == Failure::InvalidTransition => Ok(None),
        Err(error) => Err(error),
    }
}
pub fn downgrade(lease: &InstallationLease) -> Result<(), UpdateError> {
    lease
        .0
        .lock_shared()
        .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))
}
fn matches(file: &fs::File, path: &Path) -> bool {
    file.metadata()
        .and_then(|a| {
            fs::symlink_metadata(path).map(|b| {
                super::layout::Layout::native().is_ok_and(|layout| layout.accepts(&b))
                    && a.dev() == b.dev()
                    && a.ino() == b.ino()
            })
        })
        .unwrap_or(false)
}
pub fn exchange_coordinated(
    lease: &mut InstallationLease,
    target: &Path,
    prepared: &Path,
) -> Result<(), UpdateError> {
    let _gate = acquire_gate(target)?;
    if !matches(&lease.0, target) {
        return Err(Failure::CandidateChanged.into());
    }
    let next = acquire_lease(prepared, true, true)?;
    let result = super::platform::exchange(target, prepared);
    // The exchange can succeed even if syncing the parent directory fails.
    if matches(&next.0, target) {
        *lease = next;
    }
    result
}

#[cfg(test)]
mod tests {
    use super::*;
    fn seed_installation(path: &Path) {
        fs::create_dir(path).unwrap();
    }
    // A process another test thread forks holds a duplicate of every lease
    // descriptor until it execs, so a released lease is awaited, not polled once.
    fn await_release(path: &Path, exclusive: bool) -> InstallationLease {
        acquire_lease(path, exclusive, false).unwrap()
    }
    #[test]
    fn process_contender() {
        let Some(path) = std::env::var_os("PW_TEST_INSTALLATION") else {
            return;
        };
        let path = std::path::PathBuf::from(path);
        assert!(try_activation(&path).unwrap().is_none());
        assert!(acquire_lease(&path, false, true).is_ok());
        // A failed exclusive attempt releases the gate immediately.
        assert!(acquire_gate(&path).is_ok());
    }
    #[test]
    fn a_separate_process_observes_the_bundle_lease() {
        use std::os::unix::fs::PermissionsExt;
        let root = crate::test_support::TempDir::new("update-process-lease");
        let app = root.join("App.app");
        seed_installation(&app);
        fs::set_permissions(&app, fs::Permissions::from_mode(0o555)).unwrap();
        let lease = acquire_lease(&app, false, true).unwrap();
        let status = std::process::Command::new(std::env::current_exe().unwrap())
            .args([
                "--exact",
                "update_service::installer::coordination::tests::process_contender",
            ])
            .env("PW_TEST_INSTALLATION", &app)
            .status()
            .unwrap();
        assert!(status.success());
        drop(lease);
        await_release(&app, true);
    }
    #[test]
    fn symlinked_bundle_is_not_a_coordination_root() {
        let root = crate::test_support::TempDir::new("update-symlink-lease");
        let app = root.join("App.app");
        std::os::unix::fs::symlink(&*root, &app).unwrap();
        assert!(acquire_lease(&app, false, true).is_err());
    }
    #[test]
    fn separate_handles_coordinate_without_a_profile_directory() {
        let root = crate::test_support::TempDir::new("update-directory-lease");
        let app = root.join("App.app");
        seed_installation(&app);
        let first = acquire_lease(&app, false, true).unwrap();
        let second = acquire_lease(&app, false, true).unwrap();
        assert!(try_activation(&app).unwrap().is_none());
        drop(first);
        assert!(try_activation(&app).unwrap().is_none());
        drop(second);
        let exclusive = await_release(&app, true);
        assert!(acquire_lease(&app, false, true).is_err());
        let gate = acquire_gate(&app).unwrap();
        downgrade(&exclusive).unwrap();
        drop(gate);
        assert!(acquire_lease(&app, false, true).is_ok());
    }
    #[test]
    fn exchanged_bundle_keeps_exclusive_admission() {
        let root = crate::test_support::TempDir::new("update-exchange-admission");
        let app = root.join("App.app");
        let next = root.join("Next.app");
        seed_installation(&app);
        seed_installation(&next);
        let mut lease = try_activation(&app).unwrap().unwrap();
        exchange_coordinated(&mut lease, &app, &next).unwrap();
        assert!(acquire_lease(&app, false, true).is_err());
        await_release(&next, false);
        drop(lease);
        await_release(&app, false);
    }
    #[test]
    fn dropping_lease_releases_lock_even_with_inherited_descriptor_duplicate() {
        let root = crate::test_support::TempDir::new("update-lease-dup-drop");
        let lease = acquire_preparation_in(&root).unwrap();
        let inherited_dup = lease.0.try_clone().unwrap();
        assert_eq!(
            acquire_preparation_in(&root).err().map(|e| e.code),
            Some(Failure::InvalidTransition)
        );
        drop(lease);
        let reacquired = acquire_preparation_in(&root)
            .expect("preparation lease should release immediately on drop despite duplicated FD");
        drop(reacquired);
        drop(inherited_dup);
    }
}
