//! Manifests for the tests of the programs that read one.
use super::{FORMAT_VERSION, LIMITS, PACKAGE_NAME};
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;
use std::path::Path;

/// One byte more than the limit admits.
pub fn oversized() -> Vec<u8> {
    vec![b' '; LIMITS.max_bytes as usize + 1]
}

/// The file list of a released package, in bytes.
const RELEASED_MANIFEST_BYTES: u64 = 6_085_686;

/// Pads the manifest at `path` to a released size, the limit and one byte beyond it, and
/// checks which of them a reader admits.
pub fn assert_reader_shares_the_limit(path: &Path, mut admitted: impl FnMut() -> bool) {
    let raw = std::fs::read(path).unwrap();
    for (size, expected) in [
        (RELEASED_MANIFEST_BYTES, true),
        (LIMITS.max_bytes, true),
        (LIMITS.max_bytes + 1, false),
    ] {
        let mut padded = raw.clone();
        padded.resize(size as usize, b' ');
        std::fs::write(path, padded).unwrap();
        assert_eq!(admitted(), expected, "manifest of {size} bytes");
    }
}

pub fn manifest_json(
    root: &Path,
    architecture: &str,
    executables: &[(&Path, &[u8])],
    extra_files: &[(&str, &[u8], u32)],
) -> serde_json::Value {
    let mut exec_rows = Vec::new();
    let mut payload_rows: BTreeMap<String, serde_json::Value> = BTreeMap::new();
    let add_parents = |rel: &str, map: &mut BTreeMap<String, serde_json::Value>| {
        let mut parent = Path::new(rel).parent();
        while let Some(dir) = parent {
            let s = dir.to_str().unwrap_or("");
            if s.is_empty() {
                break;
            }
            map.entry(s.to_string()).or_insert_with(|| {
                serde_json::json!({"path": s, "kind": "directory", "mode": 0o755, "sha256": null, "size": null, "target": null})
            });
            parent = dir.parent();
        }
    };
    for (path, bytes) in executables {
        let (sha256, size) = (hex::encode(Sha256::digest(bytes)), bytes.len() as u64);
        exec_rows.push(serde_json::json!({"path": path, "sha256": sha256, "size": size}));
        if let Ok(rel) = path.strip_prefix(root) {
            let rel_str = rel.to_str().unwrap().replace('\\', "/");
            add_parents(&rel_str, &mut payload_rows);
            payload_rows.insert(
                rel_str.clone(),
                serde_json::json!({"path": rel_str, "kind": "file", "mode": 0o755, "sha256": sha256, "size": size, "target": null}),
            );
        }
    }
    for (rel_str, bytes, mode) in extra_files {
        add_parents(rel_str, &mut payload_rows);
        let sha256 = hex::encode(Sha256::digest(bytes));
        payload_rows.insert(
            (*rel_str).to_string(),
            serde_json::json!({"path": rel_str, "kind": "file", "mode": mode, "sha256": sha256, "size": bytes.len() as u64, "target": null}),
        );
    }
    if payload_rows.is_empty() {
        payload_rows.insert(
            "bin".to_string(),
            serde_json::json!({"path": "bin", "kind": "directory", "mode": 0o755, "sha256": null, "size": null, "target": null}),
        );
    }
    let payload: Vec<_> = payload_rows.into_values().collect();
    serde_json::json!({
        "format_version": FORMAT_VERSION, "package": PACKAGE_NAME, "version": "1.0.2",
        "architecture": architecture, "install_root": root, "executables": exec_rows, "payload": payload
    })
}
