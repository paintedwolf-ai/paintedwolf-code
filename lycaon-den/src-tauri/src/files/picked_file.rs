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

/// A chosen destination with what the person saw there, so that publishing
/// replaces only the file they agreed to replace.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SaveTarget {
    path: PathBuf,
    found: Option<FileStamp>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct FileStamp {
    entry: (u64, u64),
    length: u64,
    modified: Option<std::time::SystemTime>,
}

fn file_stamp(path: &Path) -> std::io::Result<Option<FileStamp>> {
    let metadata = match std::fs::symlink_metadata(path) {
        Ok(metadata) => metadata,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(error) => return Err(error),
    };
    #[cfg(unix)]
    let entry = {
        use std::os::unix::fs::MetadataExt;
        (metadata.dev(), metadata.ino())
    };
    #[cfg(not(unix))]
    let entry = (0, 0);
    Ok(Some(FileStamp {
        entry,
        length: metadata.len(),
        modified: metadata.modified().ok(),
    }))
}

impl SaveTarget {
    pub fn observe(path: &Path) -> std::io::Result<Self> {
        Ok(Self {
            path: path.to_path_buf(),
            found: file_stamp(path)?,
        })
    }

    pub fn path(&self) -> &Path {
        &self.path
    }

    /// Whether the person saw something at this name.
    #[cfg(target_os = "linux")]
    pub fn is_occupied(&self) -> bool {
        self.found.is_some()
    }

    /// Moves a complete file to the chosen name. A file that appeared or
    /// changed since the choice stays, and the person chooses again.
    pub fn publish(&self, temporary: &Path) -> std::io::Result<()> {
        let refused = || {
            std::io::Error::new(
                std::io::ErrorKind::AlreadyExists,
                "The chosen file was created or changed in the meantime. Choose where to save again.",
            )
        };
        if file_stamp(&self.path)? != self.found {
            return Err(refused());
        }
        if self.found.is_some() {
            return crate::atomic_file::replace(temporary, &self.path, true);
        }
        crate::atomic_file::publish_new(temporary, &self.path).map_err(|error| {
            if error.kind() == std::io::ErrorKind::AlreadyExists {
                refused()
            } else {
                error
            }
        })
    }
}

struct Grant {
    target: SaveTarget,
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

    fn mint_at(&mut self, target: SaveTarget, mode: GrantMode, now: Instant) -> String {
        self.entries
            .retain(|_, g| now.duration_since(g.minted) < GRANT_TTL);
        let mut bytes = [0u8; 32];
        rand::rng().fill_bytes(&mut bytes);
        let handle = URL_SAFE_NO_PAD.encode(bytes);
        self.entries.insert(
            handle.clone(),
            Grant {
                target,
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
    ) -> Result<SaveTarget, String> {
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
        Ok(grant.target)
    }
}

static GRANTS: LazyLock<Mutex<GrantTable>> = LazyLock::new(|| Mutex::new(GrantTable::new()));

/// Looks at a path the picker returned, for a panel that does not say what the
/// person saw there.
pub fn observe_choice(path: &Path) -> Result<SaveTarget, String> {
    SaveTarget::observe(path).map_err(|e| format!("Could not inspect the chosen file: {e}"))
}

pub fn mint(target: SaveTarget, mode: GrantMode) -> Result<String, String> {
    let mut table = GRANTS
        .lock()
        .map_err(|_| "file grant registry poisoned".to_string())?;
    Ok(table.mint_at(target, mode, Instant::now()))
}

pub fn redeem(handle: &str, mode: GrantMode) -> Result<SaveTarget, String> {
    let mut table = GRANTS
        .lock()
        .map_err(|_| "file grant registry poisoned".to_string())?;
    table.redeem_at(handle, mode, Instant::now())
}

/// Publishes a complete synced export, preserving the destination if writing fails.
pub fn save_atomic(target: &SaveTarget, mut source: impl std::io::Read) -> Result<(), String> {
    let parent = target
        .path()
        .parent()
        .ok_or("Export destination has no parent")?;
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
        target.publish(&temporary)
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

    fn chosen(path: &Path) -> SaveTarget {
        SaveTarget::observe(path).expect("choose destination")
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
        save_atomic(&chosen(&target), FailedRead).expect_err("source failure");
        assert_eq!(std::fs::read(&target).expect("read preserved"), b"original");
        assert_eq!(std::fs::read_dir(&dir).expect("directory").count(), 1);
        save_atomic(&chosen(&target), &b"complete"[..]).expect("complete export");
        assert_eq!(
            std::fs::read(&target).expect("read replacement"),
            b"complete"
        );
    }

    #[test]
    fn a_handle_redeems_once_to_the_picked_path() {
        let mut t = table();
        let now = Instant::now();
        let handle = t.mint_at(chosen(Path::new("/tmp/export.zip")), GrantMode::Write, now);

        assert_eq!(
            t.redeem_at(&handle, GrantMode::Write, now)
                .expect("redeem")
                .path(),
            Path::new("/tmp/export.zip")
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
        let read_handle = t.mint_at(chosen(Path::new("/tmp/backup.zip")), GrantMode::Read, now);
        t.redeem_at(&read_handle, GrantMode::Write, now)
            .expect_err("a read pick may not be written through");

        let write_handle = t.mint_at(chosen(Path::new("/tmp/out.zip")), GrantMode::Write, now);
        t.redeem_at(&write_handle, GrantMode::Read, now)
            .expect_err("a save pick may not be read out");
    }

    #[test]
    fn a_stale_grant_is_refused() {
        let mut t = table();
        let now = Instant::now();
        let handle = t.mint_at(chosen(Path::new("/tmp/export.zip")), GrantMode::Write, now);
        let later = now + GRANT_TTL + Duration::from_secs(1);
        t.redeem_at(&handle, GrantMode::Write, later)
            .expect_err("expired grant refused");
    }

    #[test]
    fn minting_sweeps_expired_entries() {
        let mut t = table();
        let now = Instant::now();
        let stale = t.mint_at(chosen(Path::new("/tmp/a.zip")), GrantMode::Write, now);
        let later = now + GRANT_TTL + Duration::from_secs(1);
        let _fresh = t.mint_at(chosen(Path::new("/tmp/b.zip")), GrantMode::Write, later);

        assert_eq!(t.entries.len(), 1, "stale entry swept on mint");
        t.redeem_at(&stale, GrantMode::Write, later)
            .expect_err("swept grant refused");
    }

    #[test]
    fn handles_are_unique_and_unguessable_in_shape() {
        let mut t = table();
        let now = Instant::now();
        let a = t.mint_at(chosen(Path::new("/tmp/a")), GrantMode::Read, now);
        let b = t.mint_at(chosen(Path::new("/tmp/b")), GrantMode::Read, now);
        assert_ne!(a, b);
        // 32 random bytes, URL-safe base64, unpadded.
        assert_eq!(a.len(), 43);
        assert!(a
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_'));
    }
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
    save_atomic(&redeem(grant, GrantMode::Write)?, bytes)
}

#[derive(Debug, serde::Serialize)]
pub(crate) struct PickedFileBytes {
    pub name: String,
    pub bytes: Vec<u8>,
}

/// Hard ceiling on a single redeemed read transfer to prevent unbounded memory allocation.
const MAX_PICKED_READ_BYTES: usize = 64 * 1024 * 1024;

/// Redeems an open-panel read grant and returns the selected regular file's exact bytes.
#[tauri::command]
pub(crate) fn read_picked_file(
    grant: String,
    max_bytes: usize,
) -> Result<PickedFileBytes, String> {
    use std::io::Read;
    let source = redeem(&grant, GrantMode::Read)?;
    let source = source.path();
    let name = source
        .file_name()
        .and_then(|n| n.to_str())
        .filter(|n| !n.is_empty())
        .ok_or_else(|| "The selected file has no valid name".to_string())?
        .to_string();
    let file =
        std::fs::File::open(source).map_err(|e| format!("Could not open selected file: {e}"))?;
    let meta = file
        .metadata()
        .map_err(|e| format!("Could not inspect selected file: {e}"))?;
    if !meta.is_file() {
        return Err("The selected location is not a regular file".to_string());
    }
    let limit = max_bytes.min(MAX_PICKED_READ_BYTES) as u64;
    if meta.len() > limit {
        return Err(format!("Selected file exceeds the {limit} byte limit"));
    }
    let mut bytes = Vec::with_capacity(meta.len().min(limit) as usize);
    file.take(limit.saturating_add(1))
        .read_to_end(&mut bytes)
        .map_err(|e| format!("Could not read selected file: {e}"))?;
    if (bytes.len() as u64) > limit {
        return Err(format!("Selected file exceeds the {limit} byte limit"));
    }
    Ok(PickedFileBytes { name, bytes })
}

#[cfg(test)]
mod command_tests {
    use super::*;
    use crate::test_support::TempDir;
    use std::fs;

    fn mint_path(path: &Path, mode: GrantMode) -> Result<String, String> {
        mint(observe_choice(path)?, mode)
    }

    #[test]
    fn byte_commands_refuse_an_unminted_grant() {
        save_to_grant("forged-handle", b"content")
            .expect_err("saving must refuse a handle it never minted");
    }

    #[test]
    fn a_write_grant_round_trips_and_does_not_replay() {
        let dir = TempDir::new("app-state-byte-commands");
        let target = dir.join("nested").join("export.bin");
        let grant = mint_path(&target, GrantMode::Write).expect("mint write grant");

        save_to_grant(&grant, b"payload").expect("save through grant");
        assert_eq!(fs::read(&target).expect("read back"), b"payload".to_vec());

        // A spent handle cannot write again.
        save_to_grant(&grant, b"second").expect_err("grant is single-use");
        assert_eq!(fs::read(&target).expect("unchanged"), b"payload".to_vec());
    }

    #[test]
    fn a_save_replaces_only_the_file_seen_at_the_choice() {
        let dir = TempDir::new("app-state-save-choice");
        let target = dir.join("export.bin");
        let save = |grant: &str| save_to_grant(grant, b"export");

        let grant = mint_path(&target, GrantMode::Write).expect("choose a new name");
        fs::write(&target, b"another program").expect("file created after the choice");
        save(&grant).expect_err("a file nobody agreed to replace");
        assert_eq!(fs::read(&target).expect("kept"), b"another program");

        let grant = mint_path(&target, GrantMode::Write).expect("choose the existing file");
        fs::write(&target, b"another program, edited").expect("edit after the choice");
        save(&grant).expect_err("a file that changed since the choice");
        assert_eq!(fs::read(&target).expect("kept"), b"another program, edited");
        assert_eq!(fs::read_dir(&dir).expect("directory").count(), 1);

        let grant = mint_path(&target, GrantMode::Write).expect("choose again");
        save(&grant).expect("replace the agreed file");
        assert_eq!(fs::read(&target).expect("replaced"), b"export");
    }

    #[test]
    fn a_read_grant_cannot_be_used_to_write() {
        let dir = TempDir::new("app-state-byte-commands-direction");
        let target = dir.join("readonly.bin");
        fs::write(&target, b"original").expect("seed file");

        let grant = mint_path(&target, GrantMode::Read).expect("mint read grant");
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

        let write_grant = mint_path(&target, GrantMode::Write).expect("mint write grant");
        read_picked_file(write_grant, 1024)
            .expect_err("a write grant may not be redeemed for read");

        let read_grant = mint_path(&target, GrantMode::Read).expect("mint read grant");
        let got = read_picked_file(read_grant.clone(), 1024).expect("read through grant");
        assert_eq!(got.name, "brief.md");
        assert_eq!(got.bytes, b"hello portal attachment");

        // Single-use: replay must be refused.
        read_picked_file(read_grant, 1024).expect_err("read grant is single-use");

        // Size limit enforced.
        let small_grant = mint_path(&target, GrantMode::Read).expect("mint read grant");
        read_picked_file(small_grant, 4).expect_err("must enforce max_bytes limit");

        // Directories refused even if somehow minted.
        let dir_grant = mint_path(&dir, GrantMode::Read).expect("mint dir grant");
        read_picked_file(dir_grant, 1024).expect_err("must refuse non-regular file");
    }
}
