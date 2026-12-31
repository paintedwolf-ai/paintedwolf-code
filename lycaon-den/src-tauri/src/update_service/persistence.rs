//! Device preferences and records scoped to each installed application.
use super::{Failure, InstallSource, UpdateChannel, UpdateError};
use serde::{de::DeserializeOwned, Deserialize, Serialize};
use std::{
    fs,
    io::Write,
    path::{Path, PathBuf},
};
const INSTALL_SOURCE_FILE: &str = "install-source.json";
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct InstallSourceReceipt {
    install_source: InstallSourceReceiptKind,
    release_channel: UpdateChannel,
}
#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum InstallSourceReceiptKind {
    HomebrewCask,
}
pub(super) fn read_install_source(
    dir: &Path,
) -> Result<(InstallSource, Option<UpdateChannel>), UpdateError> {
    let raw = match fs::read(dir.join(INSTALL_SOURCE_FILE)) {
        Ok(raw) => raw,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
            return Ok((InstallSource::DirectDownload, None));
        }
        Err(err) => return Err(UpdateError::new(Failure::InstallSourceUnavailable, err)),
    };
    let receipt: InstallSourceReceipt = serde_json::from_slice(&raw)
        .map_err(|err| UpdateError::new(Failure::InstallSourceUnavailable, err))?;
    match receipt.install_source {
        InstallSourceReceiptKind::HomebrewCask => {
            Ok((InstallSource::HomebrewCask, Some(receipt.release_channel)))
        }
    }
}

/// How this installation was put on the device and what that means for updates.
pub(super) struct InstallFacts {
    pub source: InstallSource,
    pub channel: Option<UpdateChannel>,
    pub package: Option<crate::linux_install::InstalledPackage>,
    pub error: Option<UpdateError>,
}

pub(super) fn detect_install_source() -> InstallFacts {
    if cfg!(target_os = "linux") {
        return linux_install_facts(crate::linux_install::installed());
    }
    let Some(dir) = crate::config_dir::host_config_dir().ok() else {
        return InstallFacts {
            source: InstallSource::Unknown,
            channel: None,
            package: None,
            error: Some(UpdateError::from(Failure::StateUnavailable)),
        };
    };
    match read_install_source(&dir) {
        Ok((source, channel)) => InstallFacts {
            source,
            channel,
            package: None,
            error: None,
        },
        Err(err) => InstallFacts {
            source: InstallSource::Unknown,
            channel: None,
            package: None,
            error: Some(err),
        },
    }
}

pub(super) fn linux_install_facts(ownership: crate::linux_install::Ownership) -> InstallFacts {
    use crate::linux_install::Ownership;
    let (source, package) = match ownership {
        Ownership::Package(package) => (InstallSource::SystemPackage, Some(package.clone())),
        Ownership::Unpackaged => (InstallSource::Unpackaged, None),
        Ownership::Unknown(_) => (InstallSource::PackageOwnershipUnknown, None),
    };
    InstallFacts { source, channel: None, package, error: None }
}

pub(super) fn write_json_atomic<T: Serialize>(
    dir: &Path,
    file_name: &str,
    temp_name: &str,
    value: &T,
    failure: Failure,
) -> Result<(), UpdateError> {
    crate::config_dir::ensure_private_dir(dir).map_err(|err| UpdateError::new(failure, err))?;
    let path = dir.join(file_name);
    let tmp = dir.join(format!("{temp_name}-{}", uuid::Uuid::new_v4()));
    let result = (|| {
        let raw = serde_json::to_vec_pretty(value).map_err(|err| UpdateError::new(failure, err))?;
        let mut file = fs::OpenOptions::new()
            .create_new(true)
            .write(true)
            .open(&tmp)
            .map_err(|err| UpdateError::new(failure, err))?;
        file.write_all(&raw)
            .map_err(|err| UpdateError::new(failure, err))?;
        file.sync_all()
            .map_err(|err| UpdateError::new(failure, err))?;
        drop(file);
        crate::atomic_file::replace(&tmp, &path, true).map_err(|err| UpdateError::new(failure, err))
    })();
    if result.is_err() {
        let _ = fs::remove_file(tmp);
    }
    result
}

/// Reads a JSON record; a missing file is `None` and an unreadable or unknown shape is refused unchanged.
pub(super) fn read_json<T: DeserializeOwned>(
    path: &Path,
    failure: Failure,
    valid: impl FnOnce(&T) -> bool,
) -> Result<Option<T>, UpdateError> {
    let raw = match fs::read(path) {
        Ok(raw) => raw,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(err) => return Err(UpdateError::new(failure, err)),
    };
    let value: T = serde_json::from_slice(&raw).map_err(|err| UpdateError::new(failure, err))?;
    if !valid(&value) {
        return Err(UpdateError::new(
            failure,
            format!("Record has an unsupported shape: {}", path.display()),
        ));
    }
    Ok(Some(value))
}

/// Reads an ephemeral record, moving an unreadable one aside so the service rebuilds it.
pub(super) fn read_or_quarantine<T: DeserializeOwned>(
    path: &Path,
    failure: Failure,
    valid: impl FnOnce(&T) -> bool,
) -> Result<Option<T>, UpdateError> {
    match read_json(path, failure, valid) {
        Ok(value) => Ok(value),
        Err(error) => {
            let stem = path
                .file_stem()
                .and_then(|stem| stem.to_str())
                .unwrap_or("record");
            let quarantine =
                path.with_file_name(format!("{stem}-quarantined-{}.json", uuid::Uuid::new_v4()));
            crate::atomic_file::replace(path, &quarantine, true).map_err(|moved| {
                error.with_context(format!(
                    "Record: {}. Could not preserve the incompatible record: {moved}",
                    path.display()
                ))
            })?;
            Ok(None)
        }
    }
}

pub(super) fn remove_if_present(path: &Path, failure: Failure) -> Result<(), UpdateError> {
    match fs::remove_file(path) {
        Ok(()) => Ok(()),
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(err) => Err(UpdateError::new(failure, err)),
    }
}

pub(super) fn hex_digest(value: &str) -> bool {
    value.len() == 64 && value.bytes().all(|byte| byte.is_ascii_hexdigit())
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Preferences {
    pub format_version: u8,
    pub automatic_updates_enabled: bool,
    pub channel: UpdateChannel,
    pub rollout_bucket: u8,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct LegacyPreferences {
    checks_enabled: bool,
    channel: UpdateChannel,
    rollout_bucket: u8,
}
/// Device-wide update records shared by every installation.
pub fn preferences_dir() -> Result<PathBuf, UpdateError> {
    crate::config_dir::host_config_dir().ok()
        .map(|p| p.join("updates"))
        .ok_or_else(|| Failure::StateUnavailable.into())
}
static HELPER_INSTALLATION: std::sync::OnceLock<String> = std::sync::OnceLock::new();
pub fn installation_id(target: &Path) -> String {
    use sha2::{Digest, Sha256};
    hex::encode(Sha256::digest(target.as_os_str().as_encoded_bytes()))
}
pub fn helper_installation(id: &str) -> Result<(), UpdateError> {
    if !hex_digest(id) {
        return Err(Failure::InvalidTransition.into());
    }
    HELPER_INSTALLATION
        .set(id.into())
        .map_err(|_| Failure::InvalidTransition.into())
}
/// Records that belong to one installed application path.
pub fn update_dir() -> Result<PathBuf, UpdateError> {
    let id = match HELPER_INSTALLATION.get() {
        Some(id) => id.clone(),
        None => installation_id(&super::installer::bundle().or_else(|_| {
            std::env::current_exe().map_err(|e| UpdateError::new(Failure::StateUnavailable, e))
        })?),
    };
    Ok(preferences_dir()?.join("installations").join(id))
}

pub(super) const PREFERENCES_LOCK_FILE: &str = "preferences.lock";

pub fn write_preferences(dir: &Path, preferences: &Preferences) -> Result<(), UpdateError> {
    write_json_atomic(
        dir,
        "preferences.json",
        "preferences.tmp",
        preferences,
        Failure::PreferencesUnavailable,
    )
}

/// Reads durable device preferences without creating a file.
/// Returns `Ok(None)` only when neither current nor legacy preferences exist (legitimate first use).
pub fn read_durable_preferences(dir: &Path) -> Result<Option<Preferences>, UpdateError> {
    let path = dir.join("preferences.json");
    let preferences = match fs::read(&path) {
        Ok(raw) => serde_json::from_slice::<Preferences>(&raw)
            .map_err(|e| UpdateError::new(Failure::PreferencesUnavailable, e))?,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            let legacy = dir
                .parent()
                .ok_or(Failure::StateUnavailable)?
                .join("update-preferences.json");
            match fs::read(&legacy) {
                Ok(raw) => {
                    let old: LegacyPreferences = serde_json::from_slice(&raw)
                        .map_err(|e| UpdateError::new(Failure::PreferencesUnavailable, e))?;
                    Preferences {
                        format_version: 2,
                        automatic_updates_enabled: old.checks_enabled,
                        channel: old.channel,
                        rollout_bucket: old.rollout_bucket,
                    }
                }
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(None),
                Err(e) => return Err(UpdateError::new(Failure::PreferencesUnavailable, e)),
            }
        }
        Err(e) => return Err(UpdateError::new(Failure::PreferencesUnavailable, e)),
    };
    validate_preferences(&preferences)?;
    Ok(Some(preferences))
}

/// Authoritative check for automatic update application against durable preferences.
/// Fails closed when present preferences are unreadable or malformed, while preserving first use.
pub fn automatic_updates_allowed_in(dir: &Path, in_memory_enabled: bool) -> bool {
    match read_durable_preferences(dir) {
        Ok(Some(preferences)) => preferences.automatic_updates_enabled,
        Ok(None) => in_memory_enabled,
        Err(_) => false,
    }
}

/// Authoritative check for automatic update handoff against durable preferences.
/// Requires automatic updates to remain enabled and the stored channel to match the candidate.
/// Fails closed when present preferences are unreadable or malformed, while preserving first use.
pub fn automatic_update_allowed_for_channel_in(
    dir: &Path,
    in_memory_enabled: bool,
    candidate_channel: UpdateChannel,
) -> bool {
    match read_durable_preferences(dir) {
        Ok(Some(preferences)) => {
            preferences.automatic_updates_enabled && preferences.channel == candidate_channel
        }
        Ok(None) => in_memory_enabled,
        Err(_) => false,
    }
}

pub fn automatic_updates_allowed(in_memory_enabled: bool) -> bool {
    preferences_dir()
        .ok()
        .is_some_and(|dir| automatic_updates_allowed_in(&dir, in_memory_enabled))
}

/// Applies a partial preference update under the cross-process lock without losing concurrent edits.
pub async fn update_preferences_in(
    dir: &Path,
    fallback: &Preferences,
    enabled: Option<bool>,
    channel: Option<UpdateChannel>,
) -> Result<Preferences, UpdateError> {
    let _lock = super::record_lock::acquire_async(dir, PREFERENCES_LOCK_FILE).await?;
    let mut preferences = read_durable_preferences(dir)?.unwrap_or_else(|| fallback.clone());
    if let Some(value) = enabled {
        preferences.automatic_updates_enabled = value;
    }
    if let Some(value) = channel {
        preferences.channel = value;
    }
    validate_preferences(&preferences)?;
    write_preferences(dir, &preferences)?;
    Ok(preferences)
}

pub fn load_preferences(
    dir: &Path,
    channel: UpdateChannel,
    bucket: u8,
) -> Result<Preferences, UpdateError> {
    let _lock = super::record_lock::acquire(dir, PREFERENCES_LOCK_FILE)?;
    let path = dir.join("preferences.json");
    let preferences = match fs::read(&path) {
        Ok(raw) => serde_json::from_slice::<Preferences>(&raw)
            .map_err(|e| UpdateError::new(Failure::PreferencesUnavailable, e))?,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            let legacy = dir
                .parent()
                .ok_or(Failure::StateUnavailable)?
                .join("update-preferences.json");
            let value = match fs::read(&legacy) {
                Ok(raw) => {
                    let old: LegacyPreferences = serde_json::from_slice(&raw)
                        .map_err(|e| UpdateError::new(Failure::PreferencesUnavailable, e))?;
                    Preferences {
                        format_version: 2,
                        automatic_updates_enabled: old.checks_enabled,
                        channel: old.channel,
                        rollout_bucket: old.rollout_bucket,
                    }
                }
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => Preferences {
                    format_version: 2,
                    automatic_updates_enabled: true,
                    channel,
                    rollout_bucket: bucket,
                },
                Err(e) => return Err(UpdateError::new(Failure::PreferencesUnavailable, e)),
            };
            validate_preferences(&value)?;
            write_preferences(dir, &value)?;
            if legacy.exists() {
                fs::remove_file(legacy)
                    .map_err(|e| UpdateError::new(Failure::PreferencesUnavailable, e))?;
            }
            value
        }
        Err(e) => return Err(UpdateError::new(Failure::PreferencesUnavailable, e)),
    };
    validate_preferences(&preferences)?;
    Ok(preferences)
}
fn validate_preferences(p: &Preferences) -> Result<(), UpdateError> {
    if p.format_version != 2 || p.rollout_bucket >= 100 {
        return Err(Failure::PreferencesUnavailable.into());
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::test_support::TempDir;
    #[test]
    fn installation_namespaces_are_path_bound_and_stable() {
        let a = Path::new("/Applications/Painted Wolf Code.app");
        let b = Path::new("/Users/person/Applications/Painted Wolf Code.app");
        assert_eq!(installation_id(a), installation_id(a));
        assert_ne!(installation_id(a), installation_id(b));
        assert_eq!(installation_id(a).len(), 64);
    }
    #[test]
    fn released_preferences_migrate_without_changing_choices() {
        for enabled in [false, true] {
            let root = TempDir::new("update-preferences-migration");
            fs::write(
                root.join("update-preferences.json"),
                format!(
                    r#"{{"checks_enabled":{enabled},"channel":"preview","rollout_bucket":79}}"#
                ),
            )
            .unwrap();
            let dir = root.join("updates");
            let p = load_preferences(&dir, UpdateChannel::Stable, 1).unwrap();
            assert_eq!(p.automatic_updates_enabled, enabled);
            assert_eq!(p.channel, UpdateChannel::Preview);
            assert_eq!(p.rollout_bucket, 79);
            assert!(!root.join("update-preferences.json").exists());
            assert_eq!(
                load_preferences(&dir, UpdateChannel::Stable, 2)
                    .unwrap()
                    .rollout_bucket,
                79
            );
        }
    }
    #[test]
    fn unknown_preferences_are_not_rewritten() {
        let root = TempDir::new("update-preferences-unknown");
        let bytes = br#"{"format_version":99,"automatic_updates_enabled":true,"channel":"stable","rollout_bucket":0}"#;
        fs::write(root.join("preferences.json"), bytes).unwrap();
        assert!(load_preferences(&root, UpdateChannel::Stable, 0).is_err());
        assert_eq!(fs::read(root.join("preferences.json")).unwrap(), bytes);
    }
    // The paused clock moves only when every task waits, so the sleeps below end after the lock was tried.
    #[tokio::test(start_paused = true)]
    async fn concurrent_partial_preference_updates_preserve_both_fields_without_loss() {
        let root = TempDir::new("update-preferences-concurrent");
        let initial = Preferences {
            format_version: 2,
            automatic_updates_enabled: true,
            channel: UpdateChannel::Stable,
            rollout_bucket: 37,
        };
        write_preferences(&root, &initial).unwrap();

        // Hold preferences.lock so both concurrent writers genuinely contend on the lock.
        let held_lock = super::super::record_lock::acquire(&root, PREFERENCES_LOCK_FILE).unwrap();
        let dir_a = root.to_path_buf();
        let dir_b = root.to_path_buf();
        let stale_a = initial.clone();
        let stale_b = initial.clone();
        let task_a = tokio::spawn(async move {
            update_preferences_in(&dir_a, &stale_a, Some(false), None).await
        });
        let task_b = tokio::spawn(async move {
            update_preferences_in(&dir_b, &stale_b, None, Some(UpdateChannel::Preview)).await
        });
        tokio::time::sleep(std::time::Duration::from_millis(60)).await;
        assert!(
            !task_a.is_finished() && !task_b.is_finished(),
            "preference updates must block while preferences.lock is held"
        );
        drop(held_lock);

        let (res_a, res_b) = tokio::time::timeout(std::time::Duration::from_secs(5), async {
            tokio::join!(task_a, task_b)
        })
        .await
        .expect("contended preference updates must finish after lock release");
        res_a.unwrap().unwrap();
        res_b.unwrap().unwrap();
        let final_prefs = read_durable_preferences(&root).unwrap().unwrap();
        assert!(!final_prefs.automatic_updates_enabled);
        assert_eq!(final_prefs.channel, UpdateChannel::Preview);
        assert_eq!(final_prefs.rollout_bucket, 37);

        // Contend a setting change directly against a journal commit holding preferences.lock.
        let commit_dir = root.to_path_buf();
        let (in_commit_tx, in_commit_rx) = std::sync::mpsc::channel::<()>();
        let (release_commit_tx, release_commit_rx) = std::sync::mpsc::channel::<()>();
        let commit_thread = std::thread::spawn(move || {
            let _lock =
                super::super::record_lock::acquire(&commit_dir, PREFERENCES_LOCK_FILE).unwrap();
            in_commit_tx.send(()).unwrap();
            release_commit_rx.recv().unwrap();
        });
        in_commit_rx.recv().unwrap();

        let dir_c = root.to_path_buf();
        let stale_c = final_prefs.clone();
        let task_c = tokio::spawn(async move {
            update_preferences_in(&dir_c, &stale_c, Some(true), None).await
        });
        tokio::time::sleep(std::time::Duration::from_millis(60)).await;
        assert!(
            !task_c.is_finished(),
            "setting change must wait while commit holds preferences.lock"
        );
        release_commit_tx.send(()).unwrap();
        commit_thread.join().unwrap();
        let updated = tokio::time::timeout(std::time::Duration::from_secs(5), task_c)
            .await
            .expect("setting change must complete after commit releases lock")
            .unwrap()
            .unwrap();
        assert!(updated.automatic_updates_enabled);
        assert_eq!(updated.channel, UpdateChannel::Preview);
    }
    #[tokio::test]
    async fn automatic_updates_allowed_fails_closed_on_malformed_or_unreadable_and_preserves_first_use() {
        let root = TempDir::new("update-preferences-durable-check");
        let dir = root.join("updates");
        fs::create_dir_all(&dir).unwrap();
        // Legitimate first use: no preferences file exists yet.
        assert!(automatic_updates_allowed_in(&dir, true));
        assert!(!automatic_updates_allowed_in(&dir, false));

        // Durable disable overrides stale in-memory enabled state.
        let disabled = Preferences {
            format_version: 2,
            automatic_updates_enabled: false,
            channel: UpdateChannel::Stable,
            rollout_bucket: 12,
        };
        write_preferences(&dir, &disabled).unwrap();
        assert!(!automatic_updates_allowed_in(&dir, true));

        // Malformed present preferences fail closed and are not overwritten by partial updates.
        let malformed = b"{not-valid-json";
        fs::write(dir.join("preferences.json"), malformed).unwrap();
        assert!(!automatic_updates_allowed_in(&dir, true));
        assert!(update_preferences_in(&dir, &disabled, Some(true), None).await.is_err());
        assert_eq!(fs::read(dir.join("preferences.json")).unwrap(), malformed);

        // Unreadable preferences path (directory in place of file) also fails closed.
        fs::remove_file(dir.join("preferences.json")).unwrap();
        fs::create_dir(dir.join("preferences.json")).unwrap();
        assert!(!automatic_updates_allowed_in(&dir, true));
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct LegacyJournal {
    to_version: String,
    phase: LegacyPhase,
}
#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum LegacyPhase {
    Installing,
    RestartRequired,
}
pub fn reconcile_legacy(dir: &Path, running: &str) -> Result<(), UpdateError> {
    let path = dir
        .parent()
        .ok_or(Failure::StateUnavailable)?
        .join("update-state.json");
    let raw = match fs::read(&path) {
        Ok(raw) => raw,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        Err(e) => return Err(UpdateError::new(Failure::JournalUnavailable, e)),
    };
    let journal: LegacyJournal = serde_json::from_slice(&raw)
        .map_err(|e| UpdateError::new(Failure::JournalUnavailable, e))?;
    let target = semver::Version::parse(&journal.to_version)
        .map_err(|e| UpdateError::new(Failure::JournalUnavailable, e))?;
    let running = semver::Version::parse(running)
        .map_err(|e| UpdateError::new(Failure::InvalidVersion, e))?;
    if running < target {
        return Err(match journal.phase {
            LegacyPhase::Installing | LegacyPhase::RestartRequired => Failure::Interrupted.into(),
        });
    }
    fs::remove_file(path).map_err(|e| UpdateError::new(Failure::JournalUnavailable, e))
}
#[cfg(test)]
mod legacy_tests {
    use super::*;
    #[test]
    fn released_journal_only_completes_when_target_runs() {
        let root = crate::test_support::TempDir::new("legacy-update");
        let dir = root.join("updates");
        for phase in ["installing", "restart_required"] {
            let raw = format!(r#"{{"to_version":"1.1.0","phase":"{phase}"}}"#);
            fs::write(root.join("update-state.json"), &raw).unwrap();
            assert!(reconcile_legacy(&dir, "1.0.1").is_err());
            assert_eq!(
                fs::read_to_string(root.join("update-state.json")).unwrap(),
                raw
            );
            reconcile_legacy(&dir, "1.1.1").unwrap();
            assert!(!root.join("update-state.json").exists());
        }
    }
    #[test]
    fn unrecognized_legacy_journal_survives_refusal() {
        let root = crate::test_support::TempDir::new("legacy-update-unknown");
        let path = root.join("update-state.json");
        fs::write(&path, r#"{"to_version":"1.0.0","phase":"unknown"}"#).unwrap();
        assert!(reconcile_legacy(&root.join("updates"), "2.0.0").is_err());
        assert!(path.exists());
    }
}
