use super::*;
use installed_manifest::fixtures::{assert_reader_shares_the_limit, manifest_json};
use installed_manifest::DESKTOP;
use crate::test_support::{build_descriptor_program, TempDir};
use std::os::unix::fs::PermissionsExt;

fn fixture() -> (TempDir, PathBuf) {
    fixture_with_engine(|engine| std::fs::write(engine, b"installed engine image").unwrap())
}

fn fixture_with_engine(build_engine: impl FnOnce(&Path)) -> (TempDir, PathBuf) {
    let root = TempDir::new("captured-proxy-engine");
    std::fs::create_dir(root.join("bin")).unwrap();
    let desktop = root.join(DESKTOP);
    std::fs::write(&desktop, b"running desktop image").unwrap();
    build_engine(&root.join(ENGINE));
    for path in [&desktop, &root.join(ENGINE)] {
        std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o755)).unwrap();
    }
    seal(&root);
    let running = root.join("running");
    std::fs::hard_link(&desktop, &running).unwrap();
    (root, running)
}

/// Writes the manifest that describes the files as they are.
fn seal(root: &Path) {
    let (desktop, engine) = (root.join(DESKTOP), root.join(ENGINE));
    let (desktop_bytes, engine_bytes) =
        (std::fs::read(&desktop).unwrap(), std::fs::read(&engine).unwrap());
    let manifest = manifest_json(
        root,
        std::env::consts::ARCH,
        &[(&desktop, &desktop_bytes), (&engine, &engine_bytes)],
        &[],
    );
    write_manifest(root, &manifest);
}

fn read_manifest(root: &Path) -> serde_json::Value {
    serde_json::from_slice(&std::fs::read(root.join("manifest.json")).unwrap()).unwrap()
}

fn write_manifest(root: &Path, manifest: &serde_json::Value) {
    let path = root.join("manifest.json");
    std::fs::write(&path, serde_json::to_vec(manifest).unwrap()).unwrap();
    std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o644)).unwrap();
}

/// Installs like a package manager: a new file takes the name.
fn replace(path: &Path, bytes: &[u8]) {
    let unpacked = path.with_extension("unpacked");
    std::fs::write(&unpacked, bytes).unwrap();
    std::fs::set_permissions(&unpacked, std::fs::Permissions::from_mode(0o755)).unwrap();
    std::fs::rename(&unpacked, path).unwrap();
}

fn package(root: &Path, running: &Path) -> RetainedEngine {
    RetainedEngine::open_at(root, running, Some(unsafe { libc::geteuid() }))
}

fn refusal(engine: &RetainedEngine) -> Option<AdmissionError> {
    engine.command().err().map(|refused| refused.kind)
}

const REINSTALL: Option<AdmissionError> = Some(AdmissionError::Package(PackageRefusal::Unverifiable));
const RESTART: Option<AdmissionError> = Some(AdmissionError::Package(PackageRefusal::Replaced));

#[test]
fn every_manifest_size_the_package_may_have_is_admitted() {
    let (root, running) = fixture();
    assert_reader_shares_the_limit(&root.join("manifest.json"), || {
        refusal(&package(&root, &running)).is_none()
    });
}

#[test]
fn a_refused_installation_is_read_again_and_a_repaired_one_is_admitted() {
    let (root, running) = fixture();
    let sealed = read_manifest(&root);
    std::fs::remove_file(root.join("manifest.json")).unwrap();
    let engine = package(&root, &running);
    assert_eq!(refusal(&engine), REINSTALL);
    std::fs::write(root.join("manifest.json"), b"{}").unwrap();
    assert_eq!(refusal(&engine), REINSTALL);
    write_manifest(&root, &sealed);
    assert_eq!(refusal(&engine), None);
}

#[test]
fn the_advice_changes_once_another_desktop_is_installed() {
    let (root, running) = fixture();
    std::fs::write(root.join("manifest.json"), b"{}").unwrap();
    let engine = package(&root, &running);
    assert_eq!(refusal(&engine), REINSTALL);
    replace(&root.join(DESKTOP), b"next desktop image");
    seal(&root);
    assert_eq!(refusal(&engine), RESTART);
}

#[test]
fn other_manifest_shapes_are_refused() {
    let (root, running) = fixture();
    let base = read_manifest(&root);
    for version in [0, 1, 3, 99] {
        let mut manifest = base.clone();
        manifest["format_version"] = serde_json::json!(version);
        write_manifest(&root, &manifest);
        assert_eq!(refusal(&package(&root, &running)), REINSTALL, "format_version {version}");
    }
    let mut unsealed = base.clone();
    unsealed.as_object_mut().unwrap().remove("payload");
    let mut repeated = base.clone();
    let rows = repeated["executables"].as_array_mut().unwrap();
    rows.push(rows[0].clone());
    let mut foreign = base;
    foreign["architecture"] = serde_json::json!("other");
    for manifest in [unsealed, repeated, foreign] {
        write_manifest(&root, &manifest);
        assert_eq!(refusal(&package(&root, &running)), REINSTALL);
    }
}

#[test]
fn files_others_may_change_are_refused() {
    let (root, running) = fixture();
    for name in ["manifest.json", ENGINE] {
        let path = root.join(name);
        let mode = std::fs::metadata(&path).unwrap().permissions();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(mode.mode() | 0o022)).unwrap();
        assert_eq!(refusal(&package(&root, &running)), REINSTALL, "{name}");
        std::fs::set_permissions(&path, mode).unwrap();
    }
    let foreign_owner = Some(unsafe { libc::geteuid() } + 1);
    assert_eq!(refusal(&RetainedEngine::open_at(&root, &running, foreign_owner)), REINSTALL);
    assert_eq!(refusal(&package(&root, &running)), None);
}

#[test]
fn mismatched_running_desktop_or_engine_is_refused() {
    let (root, running) = fixture();
    std::fs::write(root.join(ENGINE), b"different engine").unwrap();
    assert_eq!(refusal(&package(&root, &running)), REINSTALL);
    let (root, running) = fixture();
    std::fs::write(&running, b"replacement desktop").unwrap();
    assert_eq!(refusal(&package(&root, &running)), REINSTALL);
}

#[test]
fn an_engine_changed_after_its_check_is_refused() {
    let (root, running) = fixture();
    let engine = package(&root, &running);
    assert_eq!(refusal(&engine), None);
    std::fs::write(root.join(ENGINE), b"in-place replacement").unwrap();
    assert_eq!(refusal(&engine), REINSTALL);
}

async fn answer(engine: &RetainedEngine, argument: &str) -> String {
    let output = engine.command().unwrap().command.arg(argument).output().await.unwrap();
    assert!(output.status.success(), "{}: {}", output.status, String::from_utf8_lossy(&output.stderr));
    String::from_utf8(output.stdout).unwrap()
}

#[tokio::test]
async fn a_handed_out_engine_starts_after_it_is_no_longer_retained() {
    let (root, running) = fixture_with_engine(build_descriptor_program);
    let engine = package(&root, &running);
    let mut handed_out = engine.command().unwrap();
    drop(engine);
    let output = handed_out.command.arg("held").output().await.unwrap();
    assert_eq!(output.stdout, b"held\n");
}

#[tokio::test]
async fn an_upgrade_before_or_after_the_first_check_leaves_the_retained_engine() {
    for checked_before in [true, false] {
        let (root, running) = fixture_with_engine(build_descriptor_program);
        let engine = package(&root, &running);
        if checked_before {
            assert_eq!(answer(&engine, "before").await, "before\n");
        }
        replace(&root.join(DESKTOP), b"next desktop image");
        replace(&root.join(ENGINE), b"next engine image");
        replace(&root.join("manifest.json"), b"{}");
        assert_eq!(answer(&engine, "after").await, "after\n");
    }
}

#[tokio::test]
async fn nix_layout_captures_its_running_generation_without_claiming_custody_authority() {
    let (root, running) = fixture_with_engine(build_descriptor_program);
    let mode = InstallationMode::Nix {
        root: root.path().to_path_buf(),
        output: root.path().to_path_buf(),
    };
    let engine = RetainedEngine::open(&mode, &running).unwrap();
    replace(&root.join(ENGINE), b"another profile generation");
    assert_eq!(answer(&engine, "nix-generation").await, "nix-generation\n");
    let refused = RetainedEngine::open(&mode, &running).unwrap();
    assert_eq!(refusal(&refused), Some(AdmissionError::NixGeneration));
    assert!(RetainedEngine::open(&InstallationMode::Developer, &running).is_none());
}
