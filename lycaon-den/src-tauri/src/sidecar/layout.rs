use std::path::{Path, PathBuf};
use std::sync::OnceLock;
use tauri::Manager;

pub(super) const BUNDLED_SIDECAR_NAME: &str = "pw";
pub(super) const BUNDLED_ENGINE_RESOURCES_DIR: &str = "engine-root";
pub(super) const BUNDLED_ENGINE_MARKER: &str = "schemas/oar/oar.schema.json";

#[derive(Clone)]
pub(super) struct BundledEngineLayout {
    pub(super) binary: PathBuf,
    pub(super) engine_root: PathBuf,
}

static BUNDLED_ENGINE_LAYOUT: OnceLock<Option<BundledEngineLayout>> = OnceLock::new();

pub(super) fn bundled_sidecar_name(target_os: &str) -> &'static str {
    if target_os == "windows" {
        "pw.exe"
    } else {
        BUNDLED_SIDECAR_NAME
    }
}

pub(crate) fn bundled_sidecar_path(executable: &Path, target_os: &str) -> Option<PathBuf> {
    let directory = executable.parent()?;
    if target_os == "macos" {
        Some(
            directory
                .parent()?
                .join("Helpers/Painted Wolf Code engine.app/Contents/MacOS/pw"),
        )
    } else {
        Some(directory.join(bundled_sidecar_name(target_os)))
    }
}

pub(super) fn bundled_engine_layout_from(
    executable: &Path,
    resource_dir: &Path,
    target_os: &str,
) -> Option<BundledEngineLayout> {
    let binary = bundled_sidecar_path(executable, target_os)?;
    if !binary.is_file() {
        return None;
    }
    let engine_root = resource_dir.join(BUNDLED_ENGINE_RESOURCES_DIR);
    if !engine_root.join(BUNDLED_ENGINE_MARKER).is_file() {
        return None;
    }
    Some(BundledEngineLayout {
        binary,
        engine_root,
    })
}

/// The engine the Linux package installed under its root.
pub(super) fn linux_package_engine_layout(install_root: &Path) -> Option<BundledEngineLayout> {
    let layout = crate::linux_install::package_layout(install_root)?;
    Some(BundledEngineLayout {
        binary: layout.engine,
        engine_root: layout.engine_root,
    })
}

pub(crate) fn setup_bundled_engine_layout(
    app: &tauri::AppHandle,
) -> Result<(), crate::protected_launch::GenerationError> {
    let layout = select_layout(crate::protected_launch::generation(), || {
        unprotected_engine_layout(app)
    })?;
    let _ = BUNDLED_ENGINE_LAYOUT.set(layout);
    #[cfg(target_os = "linux")]
    super::captured_engine::setup();
    Ok(())
}

fn select_layout(
    generation: Result<
        Option<crate::protected_launch::Generation>,
        crate::protected_launch::GenerationError,
    >,
    unprotected: impl FnOnce() -> Option<BundledEngineLayout>,
) -> Result<Option<BundledEngineLayout>, crate::protected_launch::GenerationError> {
    match generation? {
        Some(generation) => linux_package_engine_layout(&generation.logical_root)
            .map(Some)
            .ok_or(crate::protected_launch::GenerationError::LayoutUnavailable),
        None => Ok(unprotected()),
    }
}

fn unprotected_engine_layout(app: &tauri::AppHandle) -> Option<BundledEngineLayout> {
    if let Ok(Some(generation)) = crate::linux_generation::running() {
        // Whoever runs the engine verifies it then, with capture_helper.
        generation
            .engine_root()
            .ok()
            .map(|engine_root| BundledEngineLayout {
                binary: generation.root.join("bin/pw"),
                engine_root,
            })
    } else {
        std::env::current_exe()
            .ok()
            .and_then(|exe| {
                app.path()
                    .resource_dir()
                    .ok()
                    .map(|resources| (exe, resources))
            })
            .and_then(|(exe, resources)| {
                bundled_engine_layout_from(&exe, &resources, std::env::consts::OS)
            })
    }
}

/// Package ownership is resolved per use, so a database that has not answered yet
/// selects no engine rather than falling back to the bundle-resource layout.
pub(super) fn bundled_engine_layout() -> Option<BundledEngineLayout> {
    if matches!(crate::protected_launch::generation(), Ok(Some(_))) {
        return BUNDLED_ENGINE_LAYOUT.get().cloned().flatten();
    }
    use crate::linux_install::{Ownership, PackageFamily};
    match crate::linux_install::installed() {
        Ownership::Package(package) if package.family != PackageFamily::Nix => {
            linux_package_engine_layout(Path::new(crate::linux_install::INSTALL_ROOT))
        }
        Ownership::Package(_) | Ownership::Unpackaged => BUNDLED_ENGINE_LAYOUT.get().cloned().flatten(),
        Ownership::Unknown(_) => None,
    }
}

pub(super) fn resolve_lycaon_binary() -> Result<PathBuf, String> {
    if let Some(generation) = crate::linux_generation::running()? {
        generation.engine_root()?;
        return Ok(generation.root.join("bin/pw"));
    }
    if let Some(layout) = bundled_engine_layout() {
        return Ok(layout.binary);
    }
    #[cfg(debug_assertions)]
    {
        if let Ok(raw) = std::env::var("LYCAON_SIDECAR_BIN") {
            let path = PathBuf::from(raw.trim());
            if path.is_file() {
                return Ok(path);
            }
            return Err(format!("LYCAON_SIDECAR_BIN not found: {}", path.display()));
        }
        if let Ok(path) = which::which("lycaon") {
            return Ok(path);
        }
    }
    Err("bundled engine helper not found in the app".into())
}

#[cfg(test)]
mod protected_tests {
    use super::*;
    use crate::protected_launch::{Generation, GenerationError};

    #[test]
    fn protected_layout_uses_selected_generation_without_package_discovery() {
        let root = crate::test_support::TempDir::new("protected-engine-layout");
        std::fs::create_dir_all(root.join("bin")).unwrap();
        std::fs::create_dir_all(root.join("engine-root/schemas/oar")).unwrap();
        for path in [
            "bin/pw",
            "bin/pw-logs",
            "engine-root/schemas/oar/oar.schema.json",
        ] {
            std::fs::write(root.join(path), b"fixture").unwrap();
        }
        let selected = Generation {
            logical_root: root.to_path_buf(),
        };
        let layout = select_layout(Ok(Some(selected)), || panic!("package discovery ran"))
            .unwrap()
            .unwrap();
        assert_eq!(layout.binary, root.join("bin/pw"));
        assert_eq!(layout.engine_root, root.join("engine-root"));
    }

    #[test]
    fn protected_refusal_never_tries_resources_or_development_discovery() {
        assert!(matches!(
            select_layout(Err(GenerationError::FrameUnavailable), || panic!(
                "fallback ran"
            )),
            Err(GenerationError::FrameUnavailable)
        ));
        let root = crate::test_support::TempDir::new("missing-protected-engine");
        assert!(matches!(
            select_layout(
                Ok(Some(Generation {
                    logical_root: root.to_path_buf()
                })),
                || panic!("fallback ran")
            ),
            Err(GenerationError::LayoutUnavailable)
        ));
    }

    #[test]
    fn unprotected_launch_keeps_existing_discovery_result() {
        let layout = select_layout(Ok(None), || {
            Some(BundledEngineLayout {
                binary: "/development/pw".into(),
                engine_root: "/development/engine-root".into(),
            })
        })
        .unwrap()
        .unwrap();
        assert_eq!(layout.binary, Path::new("/development/pw"));
        assert!(select_layout(Ok(None), || None).unwrap().is_none());
    }
}
