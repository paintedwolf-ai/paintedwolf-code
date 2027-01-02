//! Commit occurs after work is saved and the engine stops.
use super::journal::{write, Phase, Transaction};
use crate::update_service::{persistence, record_lock, Failure, UpdateError};
use std::path::Path;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum ActivationOrigin {
    Automatic,
    Explicit,
    CommittedRecovery,
}

pub struct Activation {
    pub(super) transaction: Transaction,
    pub(super) origin: ActivationOrigin,
    pub(super) _permit: tokio::sync::OwnedMutexGuard<()>,
}
impl Activation {
    pub fn commit(mut self) -> Result<(), UpdateError> {
        let prefs_dir = persistence::preferences_dir().ok();
        commit_with(
            &mut self.transaction,
            self.origin,
            prefs_dir.as_deref(),
            write,
            |transaction| helper_command(transaction).spawn().map(|_| ()),
        )
    }
}

/// Serializes automatic commit revalidation and journal commit under `preferences.lock`
/// (before `records.lock`), releasing `preferences.lock` before spawning the helper.
pub(super) fn commit_with<W, S>(
    transaction: &mut Transaction,
    origin: ActivationOrigin,
    prefs_dir: Option<&Path>,
    write_transaction: W,
    spawn_helper: S,
) -> Result<(), UpdateError>
where
    W: Fn(&Transaction) -> Result<(), UpdateError>,
    S: FnOnce(&Transaction) -> std::io::Result<()>,
{
    if origin == ActivationOrigin::Automatic {
        let Some(dir) = prefs_dir else {
            return Err(Failure::Cancelled.into());
        };
        let _pref_lock = record_lock::acquire(dir, persistence::PREFERENCES_LOCK_FILE)?;
        if !persistence::automatic_update_allowed_for_channel_in(
            dir,
            true,
            transaction.candidate.channel,
        ) {
            return Err(Failure::Cancelled.into());
        }
        transaction.phase = Phase::Committed;
        write_transaction(transaction)?;
        drop(_pref_lock);
    } else {
        transaction.phase = Phase::Committed;
        write_transaction(transaction)?;
    }
    // The application signature binds Info.plist; a loose copy cannot execute.
    // The parent retains the installation lease until this helper is running.
    if let Err(error) = spawn_helper(transaction) {
        return Err(record_spawn_failure(transaction, error, write_transaction));
    }
    Ok(())
}
pub(super) fn record_spawn_failure(
    t: &mut Transaction,
    error: std::io::Error,
    record: impl FnOnce(&Transaction) -> Result<(), UpdateError>,
) -> UpdateError {
    t.phase = Phase::Failed;
    t.error = Some(error.to_string());
    match record(t) {
        Ok(()) => UpdateError::new(Failure::ActivationFailed, error),
        Err(record) => UpdateError::new(Failure::RecoveryRequired, error).with_context(record),
    }
}

fn helper_command(transaction: &Transaction) -> std::process::Command {
    let mut command = std::process::Command::new(super::executable(&transaction.target));
    command
        .arg("--apply-update")
        .arg(&transaction.id)
        .arg(persistence::installation_id(&transaction.target))
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::null())
        .stderr(std::process::Stdio::null());
    command
}

#[cfg(all(test, target_os = "macos"))]
mod tests {
    use super::*;
    use crate::update_service::{InstallSource, Installation, NativeUpdateState, UpdateChannel};
    use std::sync::{
        atomic::{AtomicBool, Ordering},
        Arc,
    };

    fn prefs_with_channel(enabled: bool, channel: UpdateChannel) -> persistence::Preferences {
        persistence::Preferences {
            format_version: 2,
            automatic_updates_enabled: enabled,
            channel,
            rollout_bucket: 0,
        }
    }

    fn prefs(enabled: bool) -> persistence::Preferences {
        prefs_with_channel(enabled, UpdateChannel::Stable)
    }

    #[test]
    fn helper_executes_inside_the_signed_transaction_bundle() {
        let root = crate::test_support::TempDir::new("signed-update-helper");
        let transaction = super::super::tests::fixture(&root);
        let command = helper_command(&transaction);
        assert_eq!(command.get_program(), super::super::executable(&transaction.target).as_os_str());
        let arguments: Vec<_> = command.get_args().collect();
        assert_eq!(arguments, [
            std::ffi::OsStr::new("--apply-update"),
            std::ffi::OsStr::new(&transaction.id),
            std::ffi::OsStr::new(&persistence::installation_id(&transaction.target)),
        ]);
    }

    #[test]
    fn automatic_commit_refuses_disable_after_preparation_and_malformed_preferences() {
        let root = crate::test_support::TempDir::new("commit-late-disable");
        let prefs_dir = root.join("updates");
        std::fs::create_dir_all(&prefs_dir).unwrap();
        persistence::write_preferences(&prefs_dir, &prefs(false)).unwrap();

        let mut transaction = super::super::tests::fixture(&root);
        transaction.phase = Phase::Prepared;
        let wrote = AtomicBool::new(false);
        let spawned = AtomicBool::new(false);

        let err = commit_with(
            &mut transaction,
            ActivationOrigin::Automatic,
            Some(&prefs_dir),
            |_| {
                wrote.store(true, Ordering::SeqCst);
                Ok(())
            },
            |_| {
                spawned.store(true, Ordering::SeqCst);
                Ok(())
            },
        )
        .unwrap_err();
        assert_eq!(err.code, Failure::Cancelled);
        assert_eq!(transaction.phase, Phase::Prepared);
        assert!(!wrote.load(Ordering::SeqCst));
        assert!(!spawned.load(Ordering::SeqCst));

        // Late refusal does not misclassify an uncommitted transaction as Committed or Failed.
        let mut state = NativeUpdateState::new(
            "1.0.0".into(),
            UpdateChannel::Stable,
            InstallSource::DirectDownload,
        );
        state.candidate = Some(transaction.candidate.clone());
        state.staged_release_id = Some(transaction.candidate.release_id.clone());
        state.installation = Installation::AwaitingExit;
        super::super::state::resume_state(&mut state, Some(err), false);
        assert_eq!(state.installation, Installation::Staged);

        // Malformed present preferences also fail closed at commit time.
        std::fs::write(prefs_dir.join("preferences.json"), b"{corrupt").unwrap();
        let err = commit_with(
            &mut transaction,
            ActivationOrigin::Automatic,
            Some(&prefs_dir),
            |_| panic!("must not commit with malformed preferences"),
            |_| panic!("must not spawn with malformed preferences"),
        )
        .unwrap_err();
        assert_eq!(err.code, Failure::Cancelled);
        assert_eq!(transaction.phase, Phase::Prepared);
    }

    #[test]
    fn automatic_commit_holds_preference_lock_across_write_and_releases_before_spawn() {
        let root = crate::test_support::TempDir::new("commit-writer-ordering");
        let prefs_dir = root.join("updates");
        std::fs::create_dir_all(&prefs_dir).unwrap();
        persistence::write_preferences(&prefs_dir, &prefs(true)).unwrap();

        // 1. Direct lock probe proves preferences.lock is held across revalidation + journal commit
        //    write (blocking concurrent preference writers) and released before helper spawn.
        let mut tx_allowed = super::super::tests::fixture(&root);
        tx_allowed.phase = Phase::Prepared;
        let lock_held_during_write = Arc::new(AtomicBool::new(false));
        let lock_released_before_spawn = Arc::new(AtomicBool::new(false));
        let (in_write_tx, in_write_rx) = std::sync::mpsc::channel::<()>();
        let (release_write_tx, release_write_rx) = std::sync::mpsc::channel::<()>();
        let dir_for_commit = prefs_dir.clone();
        let dir_for_write = prefs_dir.clone();
        let dir_for_spawn = prefs_dir.clone();
        let held_flag = lock_held_during_write.clone();
        let released_flag = lock_released_before_spawn.clone();

        let commit_thread = std::thread::spawn(move || {
            commit_with(
                &mut tx_allowed,
                ActivationOrigin::Automatic,
                Some(&dir_for_commit),
                move |t| {
                    assert_eq!(t.phase, Phase::Committed);
                    let probe =
                        record_lock::open(&dir_for_write, persistence::PREFERENCES_LOCK_FILE)
                            .unwrap();
                    held_flag.store(
                        matches!(probe.try_lock(), Err(std::fs::TryLockError::WouldBlock)),
                        Ordering::SeqCst,
                    );
                    in_write_tx.send(()).unwrap();
                    release_write_rx.recv().unwrap();
                    Ok(())
                },
                move |_| {
                    let probe =
                        record_lock::open(&dir_for_spawn, persistence::PREFERENCES_LOCK_FILE)
                            .unwrap();
                    released_flag.store(probe.try_lock().is_ok(), Ordering::SeqCst);
                    Ok(())
                },
            )
            .unwrap();
        });

        // Deterministic barrier: commit_with is paused inside write_transaction holding preferences.lock.
        in_write_rx.recv().unwrap();
        let external_probe =
            record_lock::open(&prefs_dir, persistence::PREFERENCES_LOCK_FILE).unwrap();
        assert!(matches!(
            external_probe.try_lock(),
            Err(std::fs::TryLockError::WouldBlock)
        ));
        release_write_tx.send(()).unwrap();
        commit_thread.join().unwrap();
        assert!(lock_held_during_write.load(Ordering::SeqCst));
        assert!(lock_released_before_spawn.load(Ordering::SeqCst));

        // 2. Writer-before-commit: disabling under preferences.lock before commit causes refusal.
        {
            let _writer_lock =
                record_lock::acquire(&prefs_dir, persistence::PREFERENCES_LOCK_FILE).unwrap();
            persistence::write_preferences(&prefs_dir, &prefs(false)).unwrap();
        }
        let mut tx_after_disable = super::super::tests::fixture(&root);
        tx_after_disable.phase = Phase::Prepared;
        let err = commit_with(
            &mut tx_after_disable,
            ActivationOrigin::Automatic,
            Some(&prefs_dir),
            |_| panic!("must not commit after writer disables"),
            |_| panic!("must not spawn after writer disables"),
        )
        .unwrap_err();
        assert_eq!(err.code, Failure::Cancelled);
        assert_eq!(tx_after_disable.phase, Phase::Prepared);
    }

    #[test]
    fn commit_preserves_first_use_explicit_restart_and_committed_recovery() {
        let root = crate::test_support::TempDir::new("commit-controls");
        let empty_dir = root.join("first-use");
        std::fs::create_dir_all(&empty_dir).unwrap();

        // Legitimate first use (absent preferences file) allows automatic commit.
        let mut tx_first_use = super::super::tests::fixture(&root);
        tx_first_use.phase = Phase::Prepared;
        let spawned = AtomicBool::new(false);
        commit_with(
            &mut tx_first_use,
            ActivationOrigin::Automatic,
            Some(&empty_dir),
            |t| {
                assert_eq!(t.phase, Phase::Committed);
                Ok(())
            },
            |_| {
                spawned.store(true, Ordering::SeqCst);
                Ok(())
            },
        )
        .unwrap();
        assert!(spawned.load(Ordering::SeqCst));

        // Explicit restart and committed recovery proceed even when preferences are disabled or malformed.
        let disabled_dir = root.join("disabled");
        std::fs::create_dir_all(&disabled_dir).unwrap();
        persistence::write_preferences(&disabled_dir, &prefs(false)).unwrap();
        let malformed_dir = root.join("malformed");
        std::fs::create_dir_all(&malformed_dir).unwrap();
        std::fs::write(malformed_dir.join("preferences.json"), b"{corrupt").unwrap();

        for origin in [ActivationOrigin::Explicit, ActivationOrigin::CommittedRecovery] {
            for dir in [&disabled_dir, &malformed_dir] {
                let mut tx = super::super::tests::fixture(&root);
                tx.phase = if origin == ActivationOrigin::CommittedRecovery {
                    Phase::Committed
                } else {
                    Phase::Prepared
                };
                let spawned = AtomicBool::new(false);
                commit_with(
                    &mut tx,
                    origin,
                    Some(dir),
                    |t| {
                        assert_eq!(t.phase, Phase::Committed);
                        Ok(())
                    },
                    |_| {
                        spawned.store(true, Ordering::SeqCst);
                        Ok(())
                    },
                )
                .unwrap();
                assert!(spawned.load(Ordering::SeqCst));
            }
        }
    }

    #[test]
    fn automatic_commit_refuses_channel_switch_while_manual_and_recovery_proceed() {
        let root = crate::test_support::TempDir::new("commit-channel-switch");
        let prefs_dir = root.join("updates");
        std::fs::create_dir_all(&prefs_dir).unwrap();
        // Another installation switched the shared channel to Stable while Preview was prepared.
        persistence::write_preferences(
            &prefs_dir,
            &prefs_with_channel(true, UpdateChannel::Stable),
        )
        .unwrap();

        let mut preview_tx = super::super::tests::fixture(&root);
        preview_tx.phase = Phase::Prepared;
        preview_tx.candidate.channel = UpdateChannel::Preview;
        let wrote = AtomicBool::new(false);
        let spawned = AtomicBool::new(false);

        let err = commit_with(
            &mut preview_tx,
            ActivationOrigin::Automatic,
            Some(&prefs_dir),
            |_| {
                wrote.store(true, Ordering::SeqCst);
                Ok(())
            },
            |_| {
                spawned.store(true, Ordering::SeqCst);
                Ok(())
            },
        )
        .unwrap_err();
        assert_eq!(err.code, Failure::Cancelled);
        assert_eq!(preview_tx.phase, Phase::Prepared);
        assert!(!wrote.load(Ordering::SeqCst));
        assert!(!spawned.load(Ordering::SeqCst));

        // Control: explicit install and committed recovery stay allowed regardless of channel change.
        for origin in [ActivationOrigin::Explicit, ActivationOrigin::CommittedRecovery] {
            let mut tx = super::super::tests::fixture(&root);
            tx.candidate.channel = UpdateChannel::Preview;
            tx.phase = if origin == ActivationOrigin::CommittedRecovery {
                Phase::Committed
            } else {
                Phase::Prepared
            };
            let spawned = AtomicBool::new(false);
            commit_with(
                &mut tx,
                origin,
                Some(&prefs_dir),
                |t| {
                    assert_eq!(t.phase, Phase::Committed);
                    Ok(())
                },
                |_| {
                    spawned.store(true, Ordering::SeqCst);
                    Ok(())
                },
            )
            .unwrap();
            assert!(spawned.load(Ordering::SeqCst));
        }

        // Control: when stored channel still matches Preview, automatic commit proceeds.
        persistence::write_preferences(
            &prefs_dir,
            &prefs_with_channel(true, UpdateChannel::Preview),
        )
        .unwrap();
        let mut matching_tx = super::super::tests::fixture(&root);
        matching_tx.phase = Phase::Prepared;
        matching_tx.candidate.channel = UpdateChannel::Preview;
        let spawned = AtomicBool::new(false);
        commit_with(
            &mut matching_tx,
            ActivationOrigin::Automatic,
            Some(&prefs_dir),
            |t| {
                assert_eq!(t.phase, Phase::Committed);
                Ok(())
            },
            |_| {
                spawned.store(true, Ordering::SeqCst);
                Ok(())
            },
        )
        .unwrap();
        assert!(spawned.load(Ordering::SeqCst));
    }
}
