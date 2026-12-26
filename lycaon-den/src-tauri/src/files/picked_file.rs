//! Single-use transfer grants for paths selected in native panels.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::{LazyLock, Mutex};
use std::time::{Duration, Instant};

use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::Engine;
use rand::Rng;

/// Bounds how long a handle left in renderer state stays redeemable.
const GRANT_TTL: Duration = Duration::from_secs(5 * 60);

/// Each selection authorizes one transfer direction.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum GrantMode {
    Read,
    Write,
}

impl GrantMode {
    fn describe(self) -> &'static str {
        match self {
            GrantMode::Read => "read",
            GrantMode::Write => "write",
        }
    }
}

struct Grant {
    path: PathBuf,
    mode: GrantMode,
    minted: Instant,
}

/// Redeeming removes the entry, so one pick authorizes one transfer.
struct GrantTable {
    entries: HashMap<String, Grant>,
}

impl GrantTable {
    fn new() -> Self {
        Self {
            entries: HashMap::new(),
        }
    }

    fn mint_at(&mut self, path: &Path, mode: GrantMode, now: Instant) -> String {
        self.entries
            .retain(|_, g| now.duration_since(g.minted) < GRANT_TTL);
        let mut bytes = [0u8; 32];
        rand::rng().fill_bytes(&mut bytes);
        let handle = URL_SAFE_NO_PAD.encode(bytes);
        self.entries.insert(
            handle.clone(),
            Grant {
                path: path.to_path_buf(),
                mode,
                minted: now,
            },
        );
        handle
    }

    fn redeem_at(
        &mut self,
        handle: &str,
        mode: GrantMode,
        now: Instant,
    ) -> Result<PathBuf, String> {
        let Some(grant) = self.entries.remove(handle) else {
            return Err("this file selection is no longer available".to_string());
        };
        if now.duration_since(grant.minted) >= GRANT_TTL {
            return Err("this file selection has expired; choose the file again".to_string());
        }
        if grant.mode != mode {
            return Err(format!(
                "this file selection does not permit {}",
                mode.describe()
            ));
        }
        Ok(grant.path)
    }
}

static GRANTS: LazyLock<Mutex<GrantTable>> = LazyLock::new(|| Mutex::new(GrantTable::new()));

pub fn mint(path: &Path, mode: GrantMode) -> Result<String, String> {
    let mut table = GRANTS
        .lock()
        .map_err(|_| "file grant registry poisoned".to_string())?;
    Ok(table.mint_at(path, mode, Instant::now()))
}

pub fn redeem(handle: &str, mode: GrantMode) -> Result<PathBuf, String> {
    let mut table = GRANTS
        .lock()
        .map_err(|_| "file grant registry poisoned".to_string())?;
    table.redeem_at(handle, mode, Instant::now())
}

/// Publishes a complete synced export, preserving the destination if writing fails.
pub fn save_atomic(path: &Path, mut source: impl std::io::Read) -> Result<(), String> {
    let parent = path.parent().ok_or("Export destination has no parent")?;
    std::fs::create_dir_all(parent).map_err(|e| e.to_string())?;
    let temporary = parent.join(format!(".export-{}.tmp", uuid::Uuid::new_v4()));
    let result = (|| -> std::io::Result<()> {
        let mut options = std::fs::OpenOptions::new();
        options.create_new(true).write(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            options.mode(0o600);
        }
        let mut file = options.open(&temporary)?;
        std::io::copy(&mut source, &mut file)?;
        file.sync_all()?;
        drop(file);
        crate::atomic_file::replace(&temporary, path, true)?;
        Ok(())
    })();
    let _ = std::fs::remove_file(temporary);
    result.map_err(|e| e.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn table() -> GrantTable {
        GrantTable::new()
    }

    #[test]
    fn failed_export_preserves_existing_destination_and_removes_temporary_file() {
        struct FailedRead;
        impl std::io::Read for FailedRead {
            fn read(&mut self, _: &mut [u8]) -> std::io::Result<usize> {
                Err(std::io::Error::other("interrupted source"))
            }
        }
        let dir = crate::test_support::TempDir::new("export-interruption");
        let target = dir.join("saved.txt");
        std::fs::write(&target, b"original").expect("seed destination");
        save_atomic(&target, FailedRead).expect_err("source failure");
        assert_eq!(std::fs::read(&target).expect("read preserved"), b"original");
        assert_eq!(std::fs::read_dir(&dir).expect("directory").count(), 1);
        save_atomic(&target, &b"complete"[..]).expect("complete export");
        assert_eq!(
            std::fs::read(&target).expect("read replacement"),
            b"complete"
        );
    }

    #[test]
    fn a_handle_redeems_once_to_the_picked_path() {
        let mut t = table();
        let now = Instant::now();
        let handle = t.mint_at(Path::new("/tmp/export.zip"), GrantMode::Write, now);

        assert_eq!(
            t.redeem_at(&handle, GrantMode::Write, now).expect("redeem"),
            PathBuf::from("/tmp/export.zip")
        );
        t.redeem_at(&handle, GrantMode::Write, now)
            .expect_err("second redemption refused");
    }

    #[test]
    fn an_unknown_handle_is_refused() {
        let mut t = table();
        t.redeem_at("not-a-handle", GrantMode::Write, Instant::now())
            .expect_err("unknown handle refused");
    }

    #[test]
    fn a_grant_does_not_cross_direction() {
        let mut t = table();
        let now = Instant::now();
        let read_handle = t.mint_at(Path::new("/tmp/backup.zip"), GrantMode::Read, now);
        t.redeem_at(&read_handle, GrantMode::Write, now)
            .expect_err("a read pick may not be written through");

        let write_handle = t.mint_at(Path::new("/tmp/out.zip"), GrantMode::Write, now);
        t.redeem_at(&write_handle, GrantMode::Read, now)
            .expect_err("a save pick may not be read out");
    }

    #[test]
    fn a_stale_grant_is_refused() {
        let mut t = table();
        let now = Instant::now();
        let handle = t.mint_at(Path::new("/tmp/export.zip"), GrantMode::Write, now);
        let later = now + GRANT_TTL + Duration::from_secs(1);
        t.redeem_at(&handle, GrantMode::Write, later)
            .expect_err("expired grant refused");
    }

    #[test]
    fn minting_sweeps_expired_entries() {
        let mut t = table();
        let now = Instant::now();
        let stale = t.mint_at(Path::new("/tmp/a.zip"), GrantMode::Write, now);
        let later = now + GRANT_TTL + Duration::from_secs(1);
        let _fresh = t.mint_at(Path::new("/tmp/b.zip"), GrantMode::Write, later);

        assert_eq!(t.entries.len(), 1, "stale entry swept on mint");
        t.redeem_at(&stale, GrantMode::Write, later)
            .expect_err("swept grant refused");
    }

    #[test]
    fn handles_are_unique_and_unguessable_in_shape() {
        let mut t = table();
        let now = Instant::now();
        let a = t.mint_at(Path::new("/tmp/a"), GrantMode::Read, now);
        let b = t.mint_at(Path::new("/tmp/b"), GrantMode::Read, now);
        assert_ne!(a, b);
        // 32 random bytes, URL-safe base64, unpadded.
        assert_eq!(a.len(), 43);
        assert!(a
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_'));
    }
}

/// Consume a canceled or failed review's grant without writing its target.
#[tauri::command]
pub(crate) fn discard_save_grant(grant: String) -> Result<(), String> {
    redeem(&grant, GrantMode::Write).map(|_| ())
}

const GRANT_HEADER: &str = "x-save-grant";

/// Writes the raw request body to the destination its save-panel grant names.
#[tauri::command]
pub(crate) async fn save_bytes(request: tauri::ipc::Request<'_>) -> Result<(), String> {
    let grant = request
        .headers()
        .get(GRANT_HEADER)
        .and_then(|value| value.to_str().ok())
        .ok_or("Missing save grant.")?
        .to_owned();
    let tauri::ipc::InvokeBody::Raw(bytes) = request.body() else {
        return Err("Export bytes must be sent raw.".into());
    };
    let bytes = bytes.clone();
    tauri::async_runtime::spawn_blocking(move || save_to_grant(&grant, &bytes))
        .await
        .map_err(|e| e.to_string())?
}

fn save_to_grant(grant: &str, bytes: &[u8]) -> Result<(), String> {
    let dest = redeem(grant, GrantMode::Write)?;
    save_atomic(&dest, bytes)
}

#[derive(Debug, serde::Serialize)]
pub(crate) struct PickedFileBytes {
    pub name: String,
    pub bytes: Vec<u8>,
}

#[derive(Debug, serde::Serialize)]
pub(crate) struct PickedFileError {
    pub code: &'static str,
    pub message: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub limit_bytes: Option<u64>,
}

impl PickedFileError {
    fn read_failed(message: impl Into<String>) -> Self {
        Self {
            code: "read_failed",
            message: message.into(),
            limit_bytes: None,
        }
    }

    fn too_large(limit: u64) -> Self {
        Self {
            code: "too_large",
            message: format!("Selected file exceeds the {limit} byte limit"),
            limit_bytes: Some(limit),
        }
    }
}

/// Hard ceiling on a single redeemed read transfer to prevent unbounded memory allocation.
const MAX_PICKED_READ_BYTES: usize = 64 * 1024 * 1024;

/// Redeems an open-panel read grant and returns the selected regular file's exact bytes.
#[tauri::command]
pub(crate) fn read_picked_file(
    grant: String,
    max_bytes: usize,
) -> Result<PickedFileBytes, PickedFileError> {
    use std::io::Read;
    let source = redeem(&grant, GrantMode::Read).map_err(PickedFileError::read_failed)?;
    let name = source
        .file_name()
        .and_then(|n| n.to_str())
        .filter(|n| !n.is_empty())
        .ok_or_else(|| PickedFileError::read_failed("The selected file has no valid name"))?
        .to_string();
    let file = std::fs::File::open(&source)
        .map_err(|e| PickedFileError::read_failed(format!("Could not open selected file: {e}")))?;
    let meta = file
        .metadata()
        .map_err(|e| PickedFileError::read_failed(format!("Could not inspect selected file: {e}")))?;
    if !meta.is_file() {
        return Err(PickedFileError::read_failed(
            "The selected location is not a regular file",
        ));
    }
    let limit = max_bytes.min(MAX_PICKED_READ_BYTES) as u64;
    if meta.len() > limit {
        return Err(PickedFileError::too_large(limit));
    }
    let mut bytes = Vec::with_capacity(meta.len().min(limit) as usize);
    file.take(limit.saturating_add(1))
        .read_to_end(&mut bytes)
        .map_err(|e| PickedFileError::read_failed(format!("Could not read selected file: {e}")))?;
    if (bytes.len() as u64) > limit {
        return Err(PickedFileError::too_large(limit));
    }
    Ok(PickedFileBytes { name, bytes })
}

#[cfg(test)]
mod command_tests {
    use super::*;
    use crate::test_support::TempDir;
    use std::fs;

    #[test]
    fn byte_commands_refuse_an_unminted_grant() {
        save_to_grant("forged-handle", b"content")
            .expect_err("saving must refuse a handle it never minted");
    }

    #[test]
    fn discarded_save_cannot_later_write() {
        let dir = TempDir::new("app-state-cancel-save");
        let target = dir.join("export.bin");
        let grant = mint(&target, GrantMode::Write).expect("mint");
        discard_save_grant(grant.clone()).expect("discard unused grant");
        save_to_grant(&grant, b"unexpected").expect_err("spent");
        assert!(!target.exists());
    }

    #[test]
    fn a_write_grant_round_trips_and_does_not_replay() {
        let dir = TempDir::new("app-state-byte-commands");
        let target = dir.join("nested").join("export.bin");
        let grant = mint(&target, GrantMode::Write).expect("mint write grant");

        save_to_grant(&grant, b"payload").expect("save through grant");
        assert_eq!(fs::read(&target).expect("read back"), b"payload".to_vec());

        // A spent handle cannot write again.
        save_to_grant(&grant, b"second").expect_err("grant is single-use");
        assert_eq!(fs::read(&target).expect("unchanged"), b"payload".to_vec());
    }

    #[test]
    fn a_read_grant_cannot_be_used_to_write() {
        let dir = TempDir::new("app-state-byte-commands-direction");
        let target = dir.join("readonly.bin");
        fs::write(&target, b"original").expect("seed file");

        let grant = mint(&target, GrantMode::Read).expect("mint read grant");
        save_to_grant(&grant, b"overwritten")
            .expect_err("a read pick may not be written through");
        assert_eq!(fs::read(&target).expect("unchanged"), b"original".to_vec());
    }

    #[test]
    fn a_read_grant_round_trips_once_enforces_limit_and_refuses_write_grant_or_dir() {
        let dir = TempDir::new("app-state-read-picked");
        let target = dir.join("brief.md");
        fs::write(&target, b"hello portal attachment").expect("seed file");

        read_picked_file("forged-read-grant".into(), 1024)
            .expect_err("must refuse unminted grant");

        let write_grant = mint(&target, GrantMode::Write).expect("mint write grant");
        read_picked_file(write_grant, 1024)
            .expect_err("a write grant may not be redeemed for read");

        let read_grant = mint(&target, GrantMode::Read).expect("mint read grant");
        let got = read_picked_file(read_grant.clone(), 1024).expect("read through grant");
        assert_eq!(got.name, "brief.md");
        assert_eq!(got.bytes, b"hello portal attachment");

        // Single-use: replay must be refused.
        read_picked_file(read_grant, 1024).expect_err("read grant is single-use");

        // Size limit enforced with typed error.
        let small_grant = mint(&target, GrantMode::Read).expect("mint read grant");
        let too_large =
            read_picked_file(small_grant, 4).expect_err("must enforce max_bytes limit");
        assert_eq!(too_large.code, "too_large");
        assert_eq!(too_large.limit_bytes, Some(4));

        // Directories refused even if somehow minted.
        let dir_grant = mint(&dir, GrantMode::Read).expect("mint dir grant");
        read_picked_file(dir_grant, 1024).expect_err("must refuse non-regular file");
    }
}
