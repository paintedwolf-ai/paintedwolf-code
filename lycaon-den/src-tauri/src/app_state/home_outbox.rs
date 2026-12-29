//! Durable Home submissions. One manifest is replaced atomically under an
//! interprocess lock; attachment bytes are published before the manifest marks
//! them ready, and unreferenced bytes are swept by reachability from it.

use crate::atomic_file;
use serde::Serialize;
use serde_json::Value;
use std::collections::HashSet;
use std::fs;
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::time::UNIX_EPOCH;

const DIRECTORY: &str = "home-starts";
const MANIFEST: &str = "manifest.json";
const LOCK: &str = "home-starts.lock";
const BLOBS: &str = "blobs";
const ITEM_HEADER: &str = "x-home-item";
const MAX_MANIFEST_BYTES: u64 = 16 * 1024 * 1024;
const MAX_BLOB_BYTES: u64 = 512 * 1024 * 1024;

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CommitOutcome {
    committed: bool,
    manifest: Option<Value>,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Fingerprint {
    size: u64,
    modified_ms: u64,
}

fn root() -> Result<PathBuf, String> {
    let base = crate::config_dir::host_config_dir().map_err(|_| "Home storage is unavailable.".to_string())?;
    Ok(base.join(DIRECTORY))
}

fn private_file(path: &Path) -> std::io::Result<fs::File> {
    let mut options = fs::OpenOptions::new();
    options.write(true).create(true).truncate(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    options.open(path)
}

// Every reader and writer, in every app process, holds this lock.
fn lock(root: &Path) -> Result<fs::File, String> {
    crate::config_dir::ensure_private_dir(root).map_err(|e| e.to_string())?;
    let mut options = fs::OpenOptions::new();
    options.read(true).write(true).create(true).truncate(false);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    let file = options.open(root.join(LOCK)).map_err(|e| e.to_string())?;
    file.lock().map_err(|e| e.to_string())?;
    Ok(file)
}

fn valid_item_id(id: &str) -> bool {
    id.len() == 36 && id.chars().all(|c| c.is_ascii_hexdigit() || c == '-')
}

fn read_manifest(root: &Path) -> Result<Option<Value>, String> {
    let path = root.join(MANIFEST);
    let file = match fs::File::open(&path) {
        Ok(file) => file,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(error) => return Err(error.to_string()),
    };
    let mut raw = Vec::new();
    file.take(MAX_MANIFEST_BYTES + 1)
        .read_to_end(&mut raw)
        .map_err(|e| e.to_string())?;
    if raw.len() as u64 > MAX_MANIFEST_BYTES {
        return Err("Saved Home ideas exceed their storage limit.".into());
    }
    let value: Value = serde_json::from_slice(&raw)
        .map_err(|_| "Saved Home ideas have an unknown format; they were left untouched.".to_string())?;
    if value.get("format").and_then(Value::as_u64) != Some(1) {
        return Err("Saved Home ideas have an unknown format; they were left untouched.".into());
    }
    Ok(Some(value))
}

fn revision(manifest: &Option<Value>) -> u64 {
    manifest
        .as_ref()
        .and_then(|value| value.get("revision"))
        .and_then(Value::as_u64)
        .unwrap_or(0)
}

fn publish(path: &Path, bytes: &[u8]) -> Result<(), String> {
    let tmp = path.with_extension("tmp");
    let result = (|| -> std::io::Result<()> {
        let mut file = private_file(&tmp)?;
        file.write_all(bytes)?;
        file.sync_all()?;
        atomic_file::replace(&tmp, path, true)
    })();
    if result.is_err() {
        let _ = fs::remove_file(&tmp);
    }
    result.map_err(|e| e.to_string())
}

pub(crate) fn read_at(root: &Path) -> Result<Option<Value>, String> {
    let _lock = lock(root)?;
    read_manifest(root)
}

pub(crate) fn commit_at(root: &Path, mut manifest: Value, expected: u64) -> Result<CommitOutcome, String> {
    let _lock = lock(root)?;
    let current = read_manifest(root)?;
    if revision(&current) != expected {
        return Ok(CommitOutcome { committed: false, manifest: current });
    }
    let object = manifest
        .as_object_mut()
        .ok_or("A Home manifest must be an object.")?;
    object.insert("format".into(), Value::from(1));
    object.insert("revision".into(), Value::from(expected + 1));
    let bytes = serde_json::to_vec(&manifest).map_err(|e| e.to_string())?;
    if bytes.len() as u64 > MAX_MANIFEST_BYTES {
        return Err("Saved Home ideas exceed their storage limit.".into());
    }
    publish(&root.join(MANIFEST), &bytes)?;
    Ok(CommitOutcome { committed: true, manifest: Some(manifest) })
}

pub(crate) fn put_blob_at(root: &Path, item_id: &str, bytes: &[u8]) -> Result<(), String> {
    if !valid_item_id(item_id) {
        return Err("Invalid Home attachment identity.".into());
    }
    if bytes.len() as u64 > MAX_BLOB_BYTES {
        return Err("This attachment is too large to keep for recovery.".into());
    }
    let _lock = lock(root)?;
    let blobs = root.join(BLOBS);
    crate::config_dir::ensure_private_dir(&blobs).map_err(|e| e.to_string())?;
    publish(&blobs.join(item_id), bytes)
}

pub(crate) fn read_blob_at(root: &Path, item_id: &str) -> Result<Option<Vec<u8>>, String> {
    if !valid_item_id(item_id) {
        return Err("Invalid Home attachment identity.".into());
    }
    let _lock = lock(root)?;
    match fs::read(root.join(BLOBS).join(item_id)) {
        Ok(bytes) => Ok(Some(bytes)),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(error) => Err(error.to_string()),
    }
}

/// Removes unreachable bytes only while the caller's reachability snapshot is current.
pub(crate) fn sweep_at(
    root: &Path,
    keep: &HashSet<String>,
    expected_revision: u64,
) -> Result<usize, String> {
    let _lock = lock(root)?;
    if revision(&read_manifest(root)?) != expected_revision {
        return Ok(0);
    }
    let entries = match fs::read_dir(root.join(BLOBS)) {
        Ok(entries) => entries,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(0),
        Err(error) => return Err(error.to_string()),
    };
    let mut removed = 0;
    for entry in entries {
        let entry = entry.map_err(|e| e.to_string())?;
        let name = entry.file_name().to_string_lossy().into_owned();
        if keep.contains(&name) {
            continue;
        }
        if fs::remove_file(entry.path()).is_ok() {
            removed += 1;
        }
    }
    Ok(removed)
}

pub(crate) fn fingerprint_of(path: &Path) -> Option<Fingerprint> {
    let info = fs::metadata(path).ok().filter(|info| info.is_file())?;
    let modified_ms = info
        .modified()
        .ok()
        .and_then(|time| time.duration_since(UNIX_EPOCH).ok())
        .map(|elapsed| elapsed.as_millis() as u64)
        .unwrap_or(0);
    Some(Fingerprint { size: info.len(), modified_ms })
}

#[tauri::command]
pub async fn read_home_outbox() -> Result<Option<Value>, String> {
    tauri::async_runtime::spawn_blocking(|| root().and_then(|root| read_at(&root)))
        .await
        .map_err(|e| e.to_string())?
}

#[tauri::command]
pub async fn commit_home_outbox(manifest: Value, expected_revision: u64) -> Result<CommitOutcome, String> {
    tauri::async_runtime::spawn_blocking(move || root().and_then(|root| commit_at(&root, manifest, expected_revision)))
        .await
        .map_err(|e| e.to_string())?
}

#[tauri::command]
pub async fn put_home_outbox_blob(request: tauri::ipc::Request<'_>) -> Result<(), String> {
    let item_id = request
        .headers()
        .get(ITEM_HEADER)
        .and_then(|value| value.to_str().ok())
        .ok_or("Missing Home attachment identity.")?
        .to_owned();
    let tauri::ipc::InvokeBody::Raw(bytes) = request.body() else {
        return Err("Home attachment bytes must be sent raw.".into());
    };
    let bytes = bytes.clone();
    tauri::async_runtime::spawn_blocking(move || root().and_then(|root| put_blob_at(&root, &item_id, &bytes)))
        .await
        .map_err(|e| e.to_string())?
}

/// Why an attachment copy could not be read.
#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case", tag = "code", content = "message")]
pub enum BlobReadError {
    /// No copy is stored for the item.
    Missing,
    /// Storage refused the read.
    Storage(String),
}

fn read_blob_or_refusal(root: &Path, item_id: &str) -> Result<Vec<u8>, BlobReadError> {
    read_blob_at(root, item_id).map_err(BlobReadError::Storage)?.ok_or(BlobReadError::Missing)
}

#[tauri::command]
pub async fn read_home_outbox_blob(item_id: String) -> Result<tauri::ipc::Response, BlobReadError> {
    tauri::async_runtime::spawn_blocking(move || {
        root().map_err(BlobReadError::Storage).and_then(|root| read_blob_or_refusal(&root, &item_id))
    })
        .await
        .map_err(|e| BlobReadError::Storage(e.to_string()))?
        .map(tauri::ipc::Response::new)
}

#[tauri::command]
pub async fn sweep_home_outbox(
    reachable_ids: HashSet<String>,
    expected_revision: u64,
) -> Result<usize, String> {
    tauri::async_runtime::spawn_blocking(move || {
        root().and_then(|root| sweep_at(&root, &reachable_ids, expected_revision))
    })
        .await
        .map_err(|e| e.to_string())?
}

#[tauri::command]
pub async fn fingerprint_home_path(path: String) -> Result<Option<Fingerprint>, String> {
    tauri::async_runtime::spawn_blocking(move || Ok(fingerprint_of(Path::new(&path))))
        .await
        .map_err(|e| e.to_string())?
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::test_support::TempDir;
    use serde_json::json;

    const ITEM: &str = "0b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c11";

    #[test]
    fn commits_only_against_the_revision_it_read() {
        let dir = TempDir::new("home-outbox-commit");
        let root = dir.join("home");
        let first = commit_at(&root, json!({"launches": []}), 0).expect("first commit");
        assert!(first.committed);
        let stale = commit_at(&root, json!({"launches": [{"launchId": "x"}]}), 0).expect("stale commit");
        assert!(!stale.committed);
        assert_eq!(stale.manifest.and_then(|m| m["revision"].as_u64()), Some(1));
        let next = commit_at(&root, json!({"launches": []}), 1).expect("next commit");
        assert!(next.committed);
        assert_eq!(read_at(&root).expect("read").and_then(|m| m["revision"].as_u64()), Some(2));
    }

    #[test]
    fn refuses_an_unknown_manifest_without_touching_it() {
        let dir = TempDir::new("home-outbox-format");
        let root = dir.join("home");
        fs::create_dir_all(&root).expect("mkdir");
        fs::write(root.join(MANIFEST), br#"{"format":9,"revision":3}"#).expect("write");
        assert!(read_at(&root).is_err());
        assert!(commit_at(&root, json!({}), 3).is_err());
        assert_eq!(fs::read(root.join(MANIFEST)).expect("read"), br#"{"format":9,"revision":3}"#);
    }

    #[test]
    fn sweeps_bytes_no_record_names() {
        let dir = TempDir::new("home-outbox-sweep");
        let root = dir.join("home");
        let orphan = "1b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c11";
        put_blob_at(&root, ITEM, b"kept").expect("put kept");
        put_blob_at(&root, orphan, b"orphan").expect("put orphan");
        commit_at(
            &root,
            json!({"launches": [{"chips": [{"kind": "bytes", "itemId": ITEM}, {"kind": "path", "itemId": orphan}]}]}),
            0,
        )
        .expect("commit");
        let first = HashSet::from([ITEM.to_owned()]);
        let newer = commit_at(
            &root,
            json!({"launches": [{"chips": [{"kind": "bytes", "itemId": ITEM}, {"kind": "bytes", "itemId": orphan}]}]}),
            1,
        ).expect("second window commit");
        assert!(newer.committed);
        assert_eq!(sweep_at(&root, &first, 1).expect("stale sweep"), 0);
        assert_eq!(read_blob_at(&root, orphan).expect("stale sweep kept bytes"), Some(b"orphan".to_vec()));
        let both = HashSet::from([ITEM.to_owned(), orphan.to_owned()]);
        assert_eq!(sweep_at(&root, &both, 2).expect("current sweep"), 0);
        commit_at(
            &root,
            json!({"launches": [{"chips": [{"kind": "bytes", "itemId": ITEM}]}]}),
            2,
        ).expect("remove attachment");
        assert_eq!(sweep_at(&root, &first, 3).expect("current sweep after removal"), 1);
        assert_eq!(read_blob_at(&root, ITEM).expect("read kept"), Some(b"kept".to_vec()));
        assert_eq!(read_blob_at(&root, orphan).expect("read orphan"), None);
    }

    #[test]
    fn refuses_item_ids_that_could_leave_the_store() {
        let dir = TempDir::new("home-outbox-ids");
        let root = dir.join("home");
        assert!(put_blob_at(&root, "../manifest.json", b"x").is_err());
        assert!(read_blob_at(&root, "..").is_err());
    }

    #[test]
    fn blob_reads_refuse_a_missing_copy_apart_from_storage_failures() {
        let dir = TempDir::new("home-outbox-blob-read");
        let root = dir.join("home");
        let absent = "1c7f9d2f-7d1e-4cc5-8a7b-1f4e3c0b8d22";
        put_blob_at(&root, ITEM, b"kept").expect("put");
        assert_eq!(read_blob_or_refusal(&root, ITEM), Ok(b"kept".to_vec()));
        let code = |item: &str| {
            let refusal = read_blob_or_refusal(&root, item).expect_err("refused");
            serde_json::to_value(refusal).expect("serialize")["code"].clone()
        };
        assert_eq!(code(absent), json!("missing"));
        fs::create_dir_all(root.join(BLOBS).join(absent)).expect("directory in place of a copy");
        assert_eq!(code(absent), json!("storage"));
        assert_eq!(code(".."), json!("storage"));
    }

    #[test]
    fn fingerprints_files_but_not_folders() {
        let dir = TempDir::new("home-outbox-fingerprint");
        let file = dir.join("idea.txt");
        fs::write(&file, b"twelve bytes").expect("write");
        assert_eq!(fingerprint_of(&file).map(|f| f.size), Some(12));
        assert!(fingerprint_of(&dir.join("missing")).is_none());
        assert!(fingerprint_of(dir.path()).is_none());
    }

    #[test]
    fn atomic_replacement_preserves_sole_blob_across_sweep_and_stale_revision_refusal() {
        let dir = TempDir::new("home-outbox-atomic-replace");
        let root = dir.join("home");
        let orphan = "2b6f8c1e-6c0d-4bb4-9f6a-0f3e2b9a7c22";
        put_blob_at(&root, ITEM, b"sole-copy").expect("put sole blob");
        put_blob_at(&root, orphan, b"orphan-copy").expect("put orphan blob");

        let seeded = commit_at(
            &root,
            json!({
                "launches": [{
                    "launchId": "old-launch",
                    "chips": [{"kind": "bytes", "itemId": ITEM}]
                }]
            }),
            0,
        )
        .expect("seed old launch");
        assert!(seeded.committed);

        // Stale CAS replacement against revision 0 is refused and leaves old reachable manifest intact.
        let stale_replace = commit_at(
            &root,
            json!({
                "launches": [{
                    "launchId": "stale-launch",
                    "chips": [{"kind": "bytes", "itemId": ITEM}]
                }],
                "forgotten": ["old-launch"]
            }),
            0,
        )
        .expect("stale replace outcome");
        assert!(!stale_replace.committed);
        let current = read_at(&root).expect("read after stale").expect("manifest");
        assert_eq!(current["revision"].as_u64(), Some(1));
        assert_eq!(current["launches"][0]["launchId"].as_str(), Some("old-launch"));

        // Atomic replacement transfers reachability to new-launch in one CAS commit (rev 1 -> rev 2).
        let replaced = commit_at(
            &root,
            json!({
                "launches": [{
                    "launchId": "new-launch",
                    "chips": [{"kind": "bytes", "itemId": ITEM}]
                }],
                "forgotten": ["old-launch"]
            }),
            1,
        )
        .expect("atomic replace");
        assert!(replaced.committed);

        // Stale sweep against rev 1 is refused.
        assert_eq!(sweep_at(&root, &HashSet::new(), 1).expect("stale sweep"), 0);
        assert_eq!(read_blob_at(&root, ITEM).expect("kept after stale sweep"), Some(b"sole-copy".to_vec()));

        // Current sweep at rev 2 keeps reused sole blob and reclaims unreferenced orphan.
        let keep = HashSet::from([ITEM.to_owned()]);
        assert_eq!(sweep_at(&root, &keep, 2).expect("current sweep"), 1);
        assert_eq!(read_blob_at(&root, ITEM).expect("sole blob preserved"), Some(b"sole-copy".to_vec()));
        assert_eq!(read_blob_at(&root, orphan).expect("orphan swept"), None);

        // Legitimate discard without replacement reclaims the sole blob at rev 3.
        let discarded = commit_at(
            &root,
            json!({
                "launches": [],
                "forgotten": ["old-launch", "new-launch"]
            }),
            2,
        )
        .expect("true discard");
        assert!(discarded.committed);
        assert_eq!(sweep_at(&root, &HashSet::new(), 3).expect("discard sweep"), 1);
        assert_eq!(read_blob_at(&root, ITEM).expect("sole blob swept on true discard"), None);
    }
}
