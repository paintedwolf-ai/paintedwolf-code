use installed_manifest::Manifest;
use std::{
    fs::{File, OpenOptions},
    io::{self, Read},
    os::unix::fs::{MetadataExt, OpenOptionsExt},
    path::Path,
};
const NAME: &str = "pw-desktop-settings";
pub(super) struct Image {
    file: File,
}
fn invalid() -> io::Error {
    io::Error::new(io::ErrorKind::InvalidData, "desktop settings image is not its installed manifest identity")
}
fn refused(cause: String) -> io::Error {
    io::Error::new(io::ErrorKind::InvalidData, cause)
}
fn open_unfollowed(path: &Path) -> io::Result<File> {
    OpenOptions::new().read(true).custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK).open(path)
}
fn secure(path: &Path, anchor: &Path, owner: u32) -> io::Result<()> {
    if !path.starts_with(anchor) {
        return Err(invalid());
    }
    for item in path.ancestors() {
        let info = std::fs::symlink_metadata(item)?;
        if (info.uid() != 0 && info.uid() != owner) || info.file_type().is_symlink() || info.mode() & 0o022 != 0 {
            return Err(invalid());
        }
        if item == anchor {
            return Ok(());
        }
    }
    Err(invalid())
}
impl Image {
    pub(super) fn open(shell: &Path) -> io::Result<Self> {
        Self::open_at(shell, Path::new("/"), 0)
    }
    fn open_at(shell: &Path, anchor: &Path, owner: u32) -> io::Result<Self> {
        let shell = shell.canonicalize()?;
        let root = shell.parent().and_then(Path::parent).ok_or_else(invalid)?;
        let path = root.join("bin").join(NAME);
        secure(&path, anchor, owner)?;
        let manifest_path = root.join("manifest.json");
        secure(&manifest_path, anchor, owner)?;
        let manifest = Manifest::from_file(&open_unfollowed(&manifest_path)?, root).map_err(refused)?;
        if manifest.architecture != std::env::consts::ARCH {
            return Err(refused(format!("manifest is for {}", manifest.architecture)));
        }
        let expected = manifest.executable(&path).ok_or_else(invalid)?;
        let file = open_unfollowed(&path)?;
        let before = file.metadata()?;
        if !before.is_file() || before.mode() & 0o111 == 0 || before.mode() & 0o6022 != 0 || before.len() != expected.size || before.len() > 16 << 20 {
            return Err(invalid());
        }
        let mut header = [0u8; 20];
        (&file).read_exact(&mut header)?;
        let machine = match std::env::consts::ARCH {
            "x86_64" => 62u16,
            "aarch64" => 183,
            _ => return Err(invalid()),
        };
        if &header[..4] != b"\x7fELF" || header[4] != 2 || header[5] != 1 || u16::from_le_bytes([header[18], header[19]]) != machine {
            return Err(invalid());
        }
        manifest.verify(&path, &file).map_err(refused)?;
        let after = file.metadata()?;
        if (before.dev(), before.ino(), before.len(), before.mtime(), before.mtime_nsec())
            != (after.dev(), after.ino(), after.len(), after.mtime(), after.mtime_nsec())
        {
            return Err(invalid());
        }
        Ok(Self { file })
    }
    /// The verified image, which the launcher executes by descriptor.
    pub(super) fn file(&self) -> &File {
        &self.file
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use installed_manifest::fixtures::{assert_reader_shares_the_limit, manifest_json};
    use serde_json::{json, Value};
    use std::{fs::Permissions, os::unix::fs::PermissionsExt, path::PathBuf, sync::atomic::{AtomicU64, Ordering}};

    struct Fixture {
        base: PathBuf,
        root: PathBuf,
        shell: PathBuf,
        elf: [u8; 64],
        uid: u32,
    }
    impl Fixture {
        fn new() -> Self {
            static NEXT: AtomicU64 = AtomicU64::new(0);
            let raw = std::env::temp_dir().join(format!("pw-observer-image-{}-{}", std::process::id(), NEXT.fetch_add(1, Ordering::Relaxed)));
            std::fs::create_dir_all(&raw).unwrap();
            let base = raw.canonicalize().unwrap();
            let root = base.join("opt/painted-wolf-code");
            let bin = root.join("bin");
            std::fs::create_dir_all(&bin).unwrap();
            for dir in [&base, &base.join("opt"), &root, &bin] {
                std::fs::set_permissions(dir, Permissions::from_mode(0o755)).unwrap();
            }
            let shell = bin.join("painted-wolf-code");
            std::fs::write(&shell, b"shell").unwrap();
            std::fs::set_permissions(&shell, Permissions::from_mode(0o755)).unwrap();
            let mut elf = [0u8; 64];
            elf[..6].copy_from_slice(b"\x7fELF\x02\x01");
            let machine: u16 = if std::env::consts::ARCH == "aarch64" { 183 } else { 62 };
            elf[18..20].copy_from_slice(&machine.to_le_bytes());
            let observer = bin.join(NAME);
            std::fs::write(&observer, elf).unwrap();
            std::fs::set_permissions(&observer, Permissions::from_mode(0o755)).unwrap();
            let fixture = Self { base, root, shell, elf, uid: unsafe { libc::geteuid() } };
            fixture.write_manifest(&fixture.manifest_v2());
            fixture
        }
        fn manifest_v2(&self) -> Value {
            let observer = self.root.join("bin").join(NAME);
            manifest_json(&self.root, std::env::consts::ARCH, &[(&observer, &self.elf)], &[])
        }
        fn write_manifest(&self, value: &Value) {
            let path = self.root.join("manifest.json");
            std::fs::write(&path, serde_json::to_vec(value).unwrap()).unwrap();
            std::fs::set_permissions(&path, Permissions::from_mode(0o644)).unwrap();
        }
        fn open(&self) -> io::Result<Image> {
            Image::open_at(&self.shell, &self.base, self.uid)
        }
    }
    impl Drop for Fixture {
        fn drop(&mut self) {
            let _ = std::fs::set_permissions(self.base.join("opt"), Permissions::from_mode(0o755));
            let _ = std::fs::remove_dir_all(&self.base);
        }
    }

    #[test]
    fn format_2_manifest_and_payload_seal_are_verified() {
        let fixture = Fixture::new();
        assert!(fixture.open().unwrap().file().metadata().is_ok());
        for mutate in [
            |m: &mut Value| { m["format_version"] = json!(1); },
            |m: &mut Value| { m["format_version"] = json!(1); m.as_object_mut().unwrap().remove("payload"); },
            |m: &mut Value| { m.as_object_mut().unwrap().remove("payload"); },
            |m: &mut Value| { m["payload"][1]["sha256"] = json!("0".repeat(64)); },
            |m: &mut Value| { m["payload"][1]["size"] = json!(1); },
            |m: &mut Value| { m["payload"][1]["mode"] = json!(0o644); },
            |m: &mut Value| { m["payload"][1]["mode"] = json!(0o775); },
            |m: &mut Value| { m["payload"] = json!([m["payload"][0].clone()]); },
        ] {
            let mut bad = fixture.manifest_v2();
            mutate(&mut bad);
            fixture.write_manifest(&bad);
            assert!(fixture.open().is_err());
        }
    }

    #[test]
    fn a_payload_no_package_can_have_is_refused() {
        let fixture = Fixture::new();
        for rows in [
            json!([{"path": "lib", "kind": "symlink", "mode": 0o777, "sha256": null, "size": null, "target": "missing"}]),
            json!([{"path": "lib", "kind": "symlink", "mode": 0o777, "sha256": null, "size": null, "target": "../outside"}]),
            json!([
                {"path": "a", "kind": "symlink", "mode": 0o777, "sha256": null, "size": null, "target": "b"},
                {"path": "b", "kind": "symlink", "mode": 0o777, "sha256": null, "size": null, "target": "a"}
            ]),
            json!([{"path": "lib/core", "kind": "file", "mode": 0o644, "sha256": "0".repeat(64), "size": 1, "target": null}]),
        ] {
            let mut bad = fixture.manifest_v2();
            bad["payload"].as_array_mut().unwrap().extend(rows.as_array().unwrap().clone());
            fixture.write_manifest(&bad);
            assert_eq!(fixture.open().err().map(|e| e.kind()), Some(io::ErrorKind::InvalidData), "{rows}");
        }
    }

    #[test]
    fn every_manifest_size_the_package_may_have_is_admitted() {
        let fixture = Fixture::new();
        assert_reader_shares_the_limit(&fixture.root.join("manifest.json"), || fixture.open().is_ok());
    }

    #[test]
    fn unknown_future_manifest_versions_are_refused() {
        let fixture = Fixture::new();
        for version in [0u8, 1, 3, 99] {
            let mut bad = fixture.manifest_v2();
            bad["format_version"] = json!(version);
            fixture.write_manifest(&bad);
            assert_eq!(fixture.open().err().unwrap().kind(), io::ErrorKind::InvalidData);
        }
    }

    #[test]
    fn sticky_writable_ancestors_are_refused() {
        let fixture = Fixture::new();
        let ancestor = fixture.base.join("opt");
        for mode in [0o1777, 0o1775] {
            std::fs::set_permissions(&ancestor, Permissions::from_mode(mode)).unwrap();
            assert_eq!(fixture.open().err().unwrap().kind(), io::ErrorKind::InvalidData);
        }
        std::fs::set_permissions(&ancestor, Permissions::from_mode(0o755)).unwrap();
        assert!(fixture.open().is_ok());
        assert!(Image::open_at(&fixture.shell, Path::new("/"), fixture.uid).is_err());
        assert!(Image::open(&fixture.shell).is_err());
    }
}

#[cfg(test)]
#[path = "image_producer_tests.rs"]
mod producer_contract_tests;
