//! The vendored glib crate holds exactly the bytes its provenance records: the
//! crates.io source with the declared backport applied.

use std::fs;
use std::path::{Path, PathBuf};

use serde_json::Value;
use sha2::{Digest, Sha256};

const CRATE_DIR: &str = "glib-0.18.5";
const PROVENANCE: &str = "glib-0.18.5-provenance.json";

fn vendor_dir() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("vendor")
}

fn hex(bytes: &[u8]) -> String {
    Sha256::digest(bytes).iter().map(|b| format!("{b:02x}")).collect()
}

fn file_digest(path: &Path) -> String {
    hex(&fs::read(path).unwrap_or_else(|e| panic!("read {}: {e}", path.display())))
}

fn collect_files(dir: &Path, root: &Path, files: &mut Vec<String>) {
    for entry in fs::read_dir(dir).unwrap_or_else(|e| panic!("read {}: {e}", dir.display())) {
        let entry = entry.unwrap();
        let path = entry.path();
        let kind = entry.file_type().unwrap();
        assert!(!kind.is_symlink(), "{} is a symlink; vendored sources hold regular files", path.display());
        if kind.is_dir() {
            collect_files(&path, root, files);
        } else {
            let relative = path.strip_prefix(root).unwrap().to_string_lossy().replace('\\', "/");
            files.push(format!("./{relative}"));
        }
    }
}

/// Digest of `sha256sum` lines for every file in byte-sorted path order, the
/// same tree digest `scripts/vendor-zxcvbn-passwords.sh` records.
fn tree_digest(root: &Path) -> String {
    let mut files = Vec::new();
    collect_files(root, root, &mut files);
    files.sort();
    let listing: String = files
        .iter()
        .map(|file| format!("{}  {file}\n", file_digest(&root.join(&file[2..]))))
        .collect();
    hex(listing.as_bytes())
}

#[test]
fn vendored_glib_matches_its_provenance() {
    let vendor = vendor_dir();
    let provenance: Value = serde_json::from_str(&fs::read_to_string(vendor.join(PROVENANCE)).unwrap()).unwrap();
    let field = |name: &str| {
        provenance[name]
            .as_str()
            .unwrap_or_else(|| panic!("{PROVENANCE} has no {name}"))
            .to_string()
    };
    let crate_dir = vendor.join(CRATE_DIR);
    let checks = [
        ("tree_sha256", tree_digest(&crate_dir)),
        ("patched_variant_iter_sha256", file_digest(&crate_dir.join("src/variant_iter.rs"))),
        ("patch_sha256", file_digest(&vendor.join(field("patch_file")))),
    ];
    let drift: Vec<String> = checks
        .iter()
        .filter(|(name, actual)| field(name) != *actual)
        .map(|(name, actual)| format!("{name}: recorded {}, found {actual}", field(name)))
        .collect();
    assert!(
        drift.is_empty(),
        "vendor/{CRATE_DIR} no longer matches {PROVENANCE}; vendored sources change only by \
         re-vendoring the crates.io archive and reapplying the recorded patch, then updating the digests.\n  {}",
        drift.join("\n  ")
    );

    // Verify Cargo.lock resolves glib 0.18.5 from the local vendored path (no crates.io source),
    // while allowing newer glib (e.g. 0.22.x) from crates.io.
    let manifest_dir = Path::new(env!("CARGO_MANIFEST_DIR"));
    let cargo_lock = fs::read_to_string(manifest_dir.join("Cargo.lock")).unwrap();
    let mut saw_vendored_018 = false;
    for block in cargo_lock.split("\n[[package]]\n") {
        let mut name = None;
        let mut version = None;
        let mut source = None;
        for line in block.lines() {
            if let Some(v) = line.strip_prefix("name = ") {
                name = Some(v.trim_matches('"'));
            } else if let Some(v) = line.strip_prefix("version = ") {
                version = Some(v.trim_matches('"'));
            } else if let Some(v) = line.strip_prefix("source = ") {
                source = Some(v.trim_matches('"'));
            }
        }
        if name == Some("glib") {
            if let Some(ver) = version {
                if ver.starts_with("0.18.") {
                    assert_eq!(ver, "0.18.5", "unexpected glib 0.18.x version {ver}");
                    assert!(
                        source.is_none(),
                        "glib {ver} must resolve from vendored path, not {source:?}"
                    );
                    saw_vendored_018 = true;
                }
            }
        }
    }
    assert!(
        saw_vendored_018,
        "Cargo.lock must contain path-resolved glib 0.18.5"
    );
}

#[cfg(target_os = "linux")]
#[test]
fn vendored_glib_variant_str_iter_reads_all_items() {
    use gtk::glib::Variant;
    let items = ["alpha", "beta", "gamma"];
    let variant = Variant::from(&items[..]);
    let collected: Vec<&str> = variant
        .array_iter_str()
        .expect("string array GVariant")
        .collect();
    assert_eq!(collected, items);
}
