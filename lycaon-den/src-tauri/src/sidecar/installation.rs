//! Protected startup authenticates and pins the generation for engine admission.
//! Unprotected native packages refuse fresh child work when package replacement
//! changes the running desktop's installation.

use installed_manifest::{Manifest, DESKTOP};
use super::SidecarStartError;
use crate::linux_install::Ownership;
use std::fs::File;
use std::path::Path;

/// What the person can do about an installed package that does not verify.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum PackageRefusal {
    /// Another desktop is installed than the one that runs.
    Replaced,
    /// The running desktop is the installed one. Its package is damaged, or a package
    /// operation has replaced only some of its files.
    Unverifiable,
}

/// Why no engine may start.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum Refusal {
    Package(PackageRefusal),
    /// The replacement check could not run, and a retry asks again.
    OwnershipUnknown,
}

/// Den says what to do from the kind. The cause is for the engine log.
#[derive(Debug, PartialEq, Eq)]
pub(super) struct Refused<Kind> {
    pub(super) kind: Kind,
    pub(super) cause: String,
}

impl PackageRefusal {
    /// The advice depends on which desktop is installed now, not on what failed to verify.
    pub(super) fn now(root: &Path, running: &File) -> Self {
        if same_file(&root.join(DESKTOP), running) {
            Self::Unverifiable
        } else {
            Self::Replaced
        }
    }
}

impl Refusal {
    pub(super) fn custody_mode(self) -> &'static str {
        match self {
            Self::Package(PackageRefusal::Replaced) => "restart_required",
            Self::Package(PackageRefusal::Unverifiable) => "reinstall_required",
            Self::OwnershipUnknown => "installation_unverified",
        }
    }
}

impl Refused<Refusal> {
    fn unverifiable(cause: String) -> Self {
        Self { kind: Refusal::Package(PackageRefusal::Unverifiable), cause }
    }

    pub(super) fn start_error(self) -> SidecarStartError {
        match self.kind {
            Refusal::Package(PackageRefusal::Replaced) => SidecarStartError::DesktopRestartRequired(self.cause),
            Refusal::Package(PackageRefusal::Unverifiable) => SidecarStartError::DesktopReinstallRequired(self.cause),
            Refusal::OwnershipUnknown => SidecarStartError::InstallationUnverified(self.cause),
        }
    }
}

/// The person is told what to do; the engine log keeps the reason.
pub(crate) fn record_refusal(cause: &str) {
    if let Some(path) = super::logging::engine_log_path() {
        let line = format!("--- installation refused: {cause} ---\n");
        let _ = crate::diagnostic_log::append(&path, line.as_bytes());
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
pub(super) fn ensure_current() -> Result<(), Refused<Refusal>> {
    selected_generation_current(crate::protected_launch::generation(), || {
        if !cfg!(target_os = "linux") {
            return Ok(());
        }
        match crate::linux_generation::running() {
            Ok(Some(_)) => return Ok(()),
            Err(cause) => return Err(Refused::unverifiable(cause)),
            Ok(None) => {}
        }
        admit(crate::linux_install::installed(), || {
            let root = Path::new(crate::linux_install::INSTALL_ROOT);
            verify_root(root, Path::new("/proc/self/exe"))
        })
    })
    .inspect_err(|refused| record_refusal(&refused.cause))
}

fn selected_generation_current(
    generation: Result<
        Option<crate::protected_launch::Generation>,
        crate::protected_launch::GenerationError,
    >,
    mutable_package: impl FnOnce() -> Result<(), Refused<Refusal>>,
) -> Result<(), Refused<Refusal>> {
    match generation.map_err(|error| Refused::unverifiable(error.to_string()))? {
        Some(_) => Ok(()),
        None => mutable_package(),
    }
}

/// Unknown ownership fails closed: the replacement check cannot be skipped by a slow database.
fn admit(
    ownership: Ownership,
    verify_package: impl FnOnce() -> Result<(), Refused<PackageRefusal>>,
) -> Result<(), Refused<Refusal>> {
    match ownership {
        Ownership::Package(_) => verify_package().map_err(|refused| Refused {
            kind: Refusal::Package(refused.kind),
            cause: refused.cause,
        }),
        Ownership::Unpackaged => Ok(()),
        Ownership::Unknown(reason) => Err(Refused {
            kind: Refusal::OwnershipUnknown,
            cause: format!("package ownership unknown: {reason:?}"),
        }),
    }
}

fn verify_root(root: &Path, running_exe: &Path) -> Result<(), Refused<PackageRefusal>> {
    let running = File::open(running_exe).map_err(|error| Refused {
        kind: PackageRefusal::Unverifiable,
        cause: format!("running desktop unreadable: {error}"),
    })?;
    verify_running(root, &running).map_err(|cause| Refused {
        kind: PackageRefusal::now(root, &running),
        cause,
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
    use crate::linux_install::QueryReason;
    use installed_manifest::fixtures::{assert_reader_shares_the_limit, manifest_json, oversized};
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
            advice(selected_generation_current(
                Err(crate::protected_launch::GenerationError::FrameUnavailable),
                || panic!("package fallback ran")
            )),
            Some(Refusal::Package(PackageRefusal::Unverifiable))
        );
    }

    #[test]
    fn unprotected_admission_preserves_mutable_package_refusals() {
        assert_eq!(selected_generation_current(Ok(None), || Ok(())), Ok(()));
        for kind in [PackageRefusal::Replaced, PackageRefusal::Unverifiable].map(Refusal::Package) {
            let refused = || Err(Refused { kind, cause: "refused".into() });
            assert_eq!(advice(selected_generation_current(Ok(None), refused)), Some(kind));
        }
    }

    fn advice<Kind>(result: Result<(), Refused<Kind>>) -> Option<Kind> {
        result.err().map(|refused| refused.kind)
    }

    fn manifest_for(root: &Path, image: &[u8]) -> serde_json::Value {
        let desktop = root.join(DESKTOP);
        manifest_json(root, std::env::consts::ARCH, &[(&desktop, image)], &[])
    }

    fn write_manifest(root: &Path, manifest: &serde_json::Value) {
        std::fs::write(root.join("manifest.json"), serde_json::to_vec(manifest).unwrap()).unwrap();
    }

    /// Installs like a package manager: a new file takes the desktop's name.
    fn install_desktop(root: &Path, image: &[u8]) -> PathBuf {
        std::fs::create_dir_all(root.join("bin")).unwrap();
        let desktop = root.join(DESKTOP);
        let unpacked = root.join("bin/unpacked");
        std::fs::write(&unpacked, image).unwrap();
        std::fs::rename(&unpacked, &desktop).unwrap();
        desktop
    }

    fn install(root: &Path, image: &[u8]) -> PathBuf {
        let desktop = install_desktop(root, image);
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
        let refused = admit(Ownership::Unknown(QueryReason::TimedOut), || panic!("no package to verify"))
            .unwrap_err();
        assert_eq!(refused.kind, Refusal::OwnershipUnknown);
        assert!(matches!(
            refused.start_error(),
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
                std::fs::write(root.join("manifest.json"), oversized()).unwrap()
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
            assert_eq!(PackageRefusal::now(root, &running), PackageRefusal::Unverifiable, "{name}");
            install(root, b"desktop B");
            damage(root);
            assert!(verify_running(root, &running).is_err(), "{name}");
            assert_eq!(PackageRefusal::now(root, &running), PackageRefusal::Replaced, "{name}");
        }
    }

    #[cfg(unix)]
    #[test]
    fn a_half_replaced_package_is_refused_alike_whichever_file_came_first() {
        let dir = TempDir::new("half-replaced-package");
        let root = dir.path();
        let admission = |running: &File| {
            verify_running(root, running).map_err(|_| PackageRefusal::now(root, running))
        };
        let opened = || File::open(root.join(DESKTOP)).unwrap();

        // The new manifest is there, the new desktop is not.
        install(root, b"desktop A");
        let old = opened();
        write_manifest(root, &manifest_for(root, b"desktop B"));
        assert_eq!(admission(&old), Err(PackageRefusal::Unverifiable));
        install_desktop(root, b"desktop B");
        assert_eq!(admission(&old), Err(PackageRefusal::Replaced));
        assert_eq!(admission(&opened()), Ok(()));

        // The new desktop is there and was opened, the new manifest is not.
        install_desktop(root, b"desktop C");
        let new = opened();
        assert_eq!(admission(&new), Err(PackageRefusal::Unverifiable));
        write_manifest(root, &manifest_for(root, b"desktop C"));
        assert_eq!(admission(&new), Ok(()));
    }

    #[cfg(unix)]
    #[test]
    fn a_replaced_desktop_is_refused_until_the_installed_one_runs() {
        let dir = TempDir::new("package-replacement");
        let running = File::open(install(dir.path(), b"desktop A")).unwrap();
        let installed = File::open(install(dir.path(), b"desktop B")).unwrap();
        assert!(verify_running(dir.path(), &running).is_err());
        assert_eq!(PackageRefusal::now(dir.path(), &running), PackageRefusal::Replaced);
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
            assert_eq!(advice(verify_root(root, &desktop)), Some(PackageRefusal::Unverifiable));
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
        assert_eq!(
            advice(verify_root(&host_mutable_root, &launched_desktop)),
            Some(PackageRefusal::Replaced)
        );
    }
}
