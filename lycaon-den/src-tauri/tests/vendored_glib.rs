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
}
