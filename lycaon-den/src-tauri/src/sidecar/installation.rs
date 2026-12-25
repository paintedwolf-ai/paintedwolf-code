//! Protected startup authenticates and pins the generation for engine admission.
//! Unprotected native packages refuse fresh child work when package replacement
//! changes the running desktop's installation.

use installed_manifest::{Manifest, DESKTOP};
use super::SidecarStartError;
use crate::linux_install::{Ownership, QueryReason};
use std::fs::File;
use std::path::Path;

const RESTART_GUIDANCE: &str = "The installed package changed while this desktop was running. Quit Painted Wolf Code, finish any package operation, then open it from the installed desktop launcher. Your saved credentials are preserved.";
const REINSTALL_GUIDANCE: &str = "Painted Wolf Code can't verify this installation. Quit, install the current package again, then open it. Your saved credentials are preserved.";
const UNKNOWN_OWNER_GUIDANCE: &str = "Painted Wolf Code could not confirm which package owns this installation, so it did not start new engine work. Wait for any package operation to finish, then try again. Your saved credentials are preserved.";

/// Why an installation is refused, by what the person can do about it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum Refusal {
    /// Another desktop is installed than the one that runs.
    Replaced,
    /// The running desktop is still the installed one, and its package does not verify.
    Unverifiable,
    /// The replacement check could not run, and a retry asks again.
    OwnershipUnknown(QueryReason),
}

impl Refusal {
    /// The advice depends on which desktop is installed now, not on what failed to verify.
    pub(super) fn now(root: &Path, running: &File) -> Self {
        if same_file(&root.join(DESKTOP), running) {
            Self::Unverifiable
        } else {
            Self::Replaced
        }
    }

    pub(super) fn guidance(self) -> &'static str {
        match self {
            Self::Replaced => RESTART_GUIDANCE,
            Self::Unverifiable => REINSTALL_GUIDANCE,
            Self::OwnershipUnknown(_) => UNKNOWN_OWNER_GUIDANCE,
        }
    }

    pub(super) fn custody_mode(self) -> &'static str {
        match self {
            Self::Replaced => "restart_required",
            Self::Unverifiable => "reinstall_required",
            Self::OwnershipUnknown(_) => "installation_unverified",
        }
    }

    pub(super) fn start_error(self) -> SidecarStartError {
        let guidance = self.guidance().to_owned();
        match self {
            Self::Replaced => SidecarStartError::DesktopRestartRequired(guidance),
            Self::Unverifiable => SidecarStartError::DesktopReinstallRequired(guidance),
            Self::OwnershipUnknown(_) => SidecarStartError::InstallationUnverified(guidance),
        }
    }
}

#[cfg(unix)]
fn same_file(installed: &Path, running: &File) -> bool {
    use std::os::unix::fs::MetadataExt;
    let (Ok(installed), Ok(running)) = (installed.metadata(), running.metadata()) else {
        return false;
    };
    (installed.dev(), installed.ino()) == (running.dev(), running.ino())
}

#[cfg(not(unix))]
fn same_file(_installed: &Path, _running: &File) -> bool {
    false
}

/// Use the selected protected generation, or verify a mutable native package
/// against the running desktop before admitting child work.
pub(super) fn ensure_current() -> Result<(), Refusal> {
    selected_generation_current(crate::protected_launch::generation(), || {
        if !cfg!(target_os = "linux") {
            return Ok(());
        }
        match crate::linux_generation::running() {
            Ok(Some(_)) => return Ok(()),
            Err(_) => return Err(Refusal::Unverifiable),
            Ok(None) => {}
        }
        admit(crate::linux_install::installed(), || {
            let root = Path::new(crate::linux_install::INSTALL_ROOT);
            verify_root(root, Path::new("/proc/self/exe"))
        })
    })
}

fn selected_generation_current(
    generation: Result<
        Option<crate::protected_launch::Generation>,
        crate::protected_launch::GenerationError,
    >,
    mutable_package: impl FnOnce() -> Result<(), Refusal>,
) -> Result<(), Refusal> {
    match generation.map_err(|_| Refusal::Unverifiable)? {
        Some(_) => Ok(()),
        None => mutable_package(),
    }
}

/// Unknown ownership fails closed: the replacement check cannot be skipped by a slow database.
fn admit(
    ownership: Ownership,
    verify_package: impl FnOnce() -> Result<(), Refusal>,
) -> Result<(), Refusal> {
    match ownership {
        Ownership::Package(_) => verify_package(),
        Ownership::Unpackaged => Ok(()),
        Ownership::Unknown(reason) => Err(Refusal::OwnershipUnknown(reason)),
    }
}

fn verify_root(root: &Path, running_exe: &Path) -> Result<(), Refusal> {
    let running = File::open(running_exe).map_err(|error| {
        eprintln!("Installation refused: running desktop unreadable: {error}");
        Refusal::Unverifiable
    })?;
    verify_running(root, &running).map_err(|cause| {
        eprintln!("Installation refused: {cause}");
        Refusal::now(root, &running)
    })
}

fn verify_running(root: &Path, running: &File) -> Result<(), String> {
    let manifest = File::open(root.join("manifest.json"))
        .map_err(|error| format!("manifest unreadable: {error}"))?;
    Manifest::from_file(&manifest, root)?.verify_running(running)
}

#[cfg(test)]
mod tests {
    use super::*;
    use installed_manifest::fixtures::{assert_reader_shares_the_limit, manifest_json};
    use crate::test_support::TempDir;
    use std::path::PathBuf;

    #[test]
    fn selected_protected_generation_never_uses_package_ownership_for_admission() {
        let generation = crate::protected_launch::Generation {
            logical_root: "/opt/selected-generation".into(),
        };
        assert_eq!(
            selected_generation_current(Ok(Some(generation)), || panic!("package query ran")),
            Ok(())
        );
        assert_eq!(
            selected_generation_current(
                Err(crate::protected_launch::GenerationError::FrameUnavailable),
                || panic!("package fallback ran")
            ),
            Err(Refusal::Unverifiable)
        );
    }

    #[test]
    fn unprotected_admission_preserves_mutable_package_refusals() {
        assert_eq!(selected_generation_current(Ok(None), || Ok(())), Ok(()));
        assert_eq!(
            selected_generation_current(Ok(None), || Err(Refusal::Replaced)),
            Err(Refusal::Replaced)
        );
    }

    fn manifest_for(root: &Path, image: &[u8]) -> serde_json::Value {
        let desktop = root.join(DESKTOP);
        manifest_json(root, std::env::consts::ARCH, &[(&desktop, image)], &[])
    }

    fn write_manifest(root: &Path, manifest: &serde_json::Value) {
        std::fs::write(root.join("manifest.json"), serde_json::to_vec(manifest).unwrap()).unwrap();
    }

    /// Installs like a package manager: a new file takes the desktop's name.
    fn install(root: &Path, image: &[u8]) -> PathBuf {
        std::fs::create_dir_all(root.join("bin")).unwrap();
        let desktop = root.join(DESKTOP);
        let unpacked = root.join("bin/unpacked");
        std::fs::write(&unpacked, image).unwrap();
        std::fs::rename(&unpacked, &desktop).unwrap();
        write_manifest(root, &manifest_for(root, image));
        desktop
    }

    #[test]
    fn fresh_install_with_sealed_manifest_starts_without_restart() {
        let dir = TempDir::new("fresh-install-v2");
        let desktop = install(dir.path(), b"fresh desktop image");
        assert_eq!(verify_root(dir.path(), &desktop), Ok(()));
    }

    #[test]
    fn every_manifest_size_the_package_may_have_is_admitted() {
        let dir = TempDir::new("installation-manifest-limit");
        let desktop = install(dir.path(), b"desktop");
        assert_reader_shares_the_limit(&dir.path().join("manifest.json"), || {
            verify_root(dir.path(), &desktop).is_ok()
        });
    }

    #[test]
    fn unknown_ownership_refuses_without_skipping_to_unpackaged_admission() {
        let refused = admit(Ownership::Unknown(QueryReason::TimedOut), || panic!("no package to verify"));
        assert_eq!(refused, Err(Refusal::OwnershipUnknown(QueryReason::TimedOut)));
        assert!(matches!(
            refused.unwrap_err().start_error(),
            SidecarStartError::InstallationUnverified(_)
        ));
        assert_eq!(admit(Ownership::Unpackaged, || panic!("no package to verify")), Ok(()));
    }

    #[cfg(unix)]
    #[test]
    fn the_advice_follows_which_desktop_is_installed_whatever_does_not_verify() {
        type Damage = fn(&Path);
        let damages: [(&str, Damage); 5] = [
            ("missing", |root| std::fs::remove_file(root.join("manifest.json")).unwrap()),
            ("not JSON", |root| std::fs::write(root.join("manifest.json"), b"{").unwrap()),
            ("too large", |root| {
                std::fs::write(root.join("manifest.json"), vec![b' '; (16 << 20) + 1]).unwrap()
            }),
            ("other architecture", |root| {
                let mut manifest = manifest_for(root, b"desktop A");
                manifest["architecture"] = serde_json::json!("other");
                write_manifest(root, &manifest);
            }),
            ("other desktop", |root| write_manifest(root, &manifest_for(root, b"other"))),
        ];
        for (name, damage) in damages {
            let dir = TempDir::new("installation-advice");
            let root = dir.path();
            let running = File::open(install(root, b"desktop A")).unwrap();
            damage(root);
            assert!(verify_running(root, &running).is_err(), "{name}");
            assert_eq!(Refusal::now(root, &running), Refusal::Unverifiable, "{name}");
            install(root, b"desktop B");
            damage(root);
            assert!(verify_running(root, &running).is_err(), "{name}");
            assert_eq!(Refusal::now(root, &running), Refusal::Replaced, "{name}");
        }
    }

    #[cfg(unix)]
    #[test]
    fn a_replaced_desktop_is_refused_until_the_installed_one_runs() {
        let dir = TempDir::new("package-replacement");
        let running = File::open(install(dir.path(), b"desktop A")).unwrap();
        let installed = File::open(install(dir.path(), b"desktop B")).unwrap();
        assert!(verify_running(dir.path(), &running).is_err());
        assert_eq!(Refusal::now(dir.path(), &running), Refusal::Replaced);
        assert_eq!(verify_running(dir.path(), &installed), Ok(()));
    }

    #[cfg(unix)]
    #[test]
    fn unknown_versions_and_mismatched_or_unsealed_payloads_are_refused() {
        let dir = TempDir::new("installation-shapes");
        let root = dir.path();
        let desktop = install(root, b"desktop");
        let base = manifest_for(root, b"desktop");
        let refused = |manifest: &serde_json::Value| {
            write_manifest(root, manifest);
            assert_eq!(verify_root(root, &desktop), Err(Refusal::Unverifiable));
        };
        for version in [0u32, 1, 3, 99] {
            let mut bad = base.clone();
            bad["format_version"] = serde_json::json!(version);
            refused(&bad);
            bad.as_object_mut().unwrap().remove("payload");
            refused(&bad);
        }
        for mutate in [
            |m: &mut serde_json::Value| {
                m.as_object_mut().unwrap().remove("payload");
            },
            |m: &mut serde_json::Value| {
                m["payload"] = serde_json::Value::Null;
            },
            |m: &mut serde_json::Value| {
                m["payload"] = serde_json::json!([]);
            },
            |m: &mut serde_json::Value| {
                m["payload"][1]["sha256"] = serde_json::json!("0".repeat(64));
            },
            |m: &mut serde_json::Value| {
                m["unknown_field"] = serde_json::json!(true);
            },
            |m: &mut serde_json::Value| {
                m["install_root"] = serde_json::json!("/other");
            },
        ] {
            let mut bad = base.clone();
            mutate(&mut bad);
            refused(&bad);
        }
    }

    #[cfg(unix)]
    #[test]
    fn protected_launch_view_keeps_running_across_host_package_upgrade() {
        let directory = TempDir::new("protected-launch-upgrade");
        let protected_view = directory.join("protected-opt");
        let host_mutable_root = directory.join("host-opt");
        let launched_desktop = install(&protected_view, b"generation A desktop");
        install(&host_mutable_root, b"generation A desktop");

        // Host upgrades `/opt/painted-wolf-code` in the host mount namespace to generation B,
        // while the protected desktop's private mount namespace keeps its `/opt/painted-wolf-code`
        // view bound to the immutable generation A directory it started from.
        install(&host_mutable_root, b"generation B desktop");

        assert_eq!(verify_root(&protected_view, &launched_desktop), Ok(()));
        assert_eq!(verify_root(&host_mutable_root, &launched_desktop), Err(Refusal::Replaced));
    }
}
