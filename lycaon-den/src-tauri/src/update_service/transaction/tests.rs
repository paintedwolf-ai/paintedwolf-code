use super::admission::require_running_version;
use super::*;
use super::{
    activation::activate_using,
    admission::{should_reopen_after_wait, superseded},
    handoff::record_spawn_failure,
    state::resume_state,
};
use std::fs;
pub(super) fn fixture(root: &Path) -> Transaction {
    let mut candidate = super::super::tests::candidate("1.1.0");
    candidate.platform = super::super::feed::target().into();
    candidate.release_id = candidate.identity();
    let target = root.join("Painted Wolf Code.app");
    let staged = installer::prepared_path(&target, &candidate).unwrap();
    for (bundle, contents) in [(&target, "old engine"), (&staged, "new engine")] {
        let exe = executable(bundle);
        fs::create_dir_all(exe.parent().unwrap()).unwrap();
        fs::write(exe, contents).unwrap();
    }
    Transaction {
        format_version: 2,
        prepared_bundle: staged.clone(),
        id: uuid::Uuid::new_v4().to_string(),
        candidate,
        previous_hash: hash(&executable(&target)).unwrap(),
        next_hash: hash(&executable(&staged)).unwrap(),
        next_bundle_hash: installer::bundle_hash(&staged).unwrap(),
        target,
        phase: Phase::Committed,
        relaunch: false,
        recovery_relaunch_attempted: false,
        error: None,
    }
}
fn fresh_state() -> super::super::NativeUpdateState {
    super::super::NativeUpdateState::new(
        "1.0.0".into(),
        super::super::UpdateChannel::Stable,
        super::super::InstallSource::DirectDownload,
    )
}
#[test]
fn a_waiting_helper_never_revives_revoked_or_completed_relaunch_intent() {
    let root = crate::test_support::TempDir::new("update-helper-relaunch");
    let mut t = fixture(&root);
    let id = t.id.clone();
    t.relaunch = true;
    assert!(should_reopen_after_wait(&t, &id));
    assert!(!should_reopen_after_wait(&t, "superseded-helper"));
    t.relaunch = false;
    assert!(!should_reopen_after_wait(&t, &id));
    t.relaunch = true;
    for phase in [
        Phase::Prepared,
        Phase::Activated,
        Phase::StartupConfirmed,
        Phase::Failed,
    ] {
        t.phase = phase;
        assert!(!should_reopen_after_wait(&t, &id));
    }
}
#[test]
fn external_reinstall_retires_unconfirmed_activation_even_when_returning_to_previous_version() {
    let root = crate::test_support::TempDir::new("update-reinstall");
    let mut t = fixture(&root);
    assert!(!superseded(&t).unwrap());
    t.phase = Phase::Activated;
    assert!(superseded(&t).unwrap());
    fs::write(executable(&t.target), "new engine").unwrap();
    assert!(!superseded(&t).unwrap());
    fs::write(executable(&t.target), "external signed replacement").unwrap();
    assert!(superseded(&t).unwrap());
}
#[test]
fn a_committed_journal_is_reused_only_for_its_own_installation_and_release() {
    let root = crate::test_support::TempDir::new("update-committed-reuse");
    let t = fixture(&root);
    committed_reuse(&t, &t.target, None).unwrap();
    committed_reuse(&t, &t.target, Some(&t.candidate.release_id)).unwrap();
    assert_eq!(
        committed_reuse(&t, &t.target, Some("other"))
            .unwrap_err()
            .code,
        Failure::CandidateChanged
    );
    assert_eq!(
        committed_reuse(&t, &root.join("Elsewhere.app"), None)
            .unwrap_err()
            .code,
        Failure::InvalidTransition
    );
    let mut prepared = t.clone();
    prepared.phase = Phase::Prepared;
    assert!(committed_reuse(&prepared, &t.target, None).is_err());
}
#[test]
fn a_recently_confirmed_offer_survives_an_unreachable_feed() {
    let now = 1_000_000;
    assert!(offer_is_fresh(Some(now - 3_600), now));
    assert!(offer_is_fresh(Some(now - OFFER_FRESHNESS.as_secs()), now));
    assert!(!offer_is_fresh(
        Some(now - OFFER_FRESHNESS.as_secs() - 1),
        now
    ));
    assert!(!offer_is_fresh(None, now));
    assert!(!offer_is_fresh(Some(now + 1), now));
}
#[test]
fn failed_spawn_with_failed_record_requires_recovery_instead_of_retry() {
    let root = crate::test_support::TempDir::new("update-spawn-record-failure");
    let mut transaction = fixture(&root);
    let error = record_spawn_failure(
        &mut transaction,
        std::io::Error::other("spawn failed"),
        |attempt| {
            assert_eq!(attempt.phase, Phase::Failed);
            Err(Failure::JournalUnavailable.into())
        },
    );
    assert_eq!(error.code, Failure::RecoveryRequired);
    let mut state = fresh_state();
    state.candidate = Some(transaction.candidate.clone());
    state.staged_release_id = Some(transaction.candidate.release_id);
    state.installation = Installation::AwaitingExit;
    resume_state(&mut state, Some(error), true);
    state.refresh_capabilities(true);
    assert_eq!(state.installation, Installation::RecoveryRequired);
    assert!(!state.capabilities.can_check);
    assert!(!state.capabilities.can_download);
    assert!(!state.capabilities.can_restart_to_update);
    assert!(!state.capabilities.can_install_automatically);
}
#[test]
fn resumed_state_follows_the_journal_and_the_failure() {
    let candidate = super::super::tests::candidate("1.1.0");
    for (failure, committed, installation, restart, download) in [
        (
            Some(Failure::ActivationFailed),
            false,
            Installation::Failed,
            false,
            true,
        ),
        (
            Some(Failure::EngineStopFailed),
            false,
            Installation::Staged,
            true,
            false,
        ),
        (
            Some(Failure::Cancelled),
            false,
            Installation::Staged,
            true,
            false,
        ),
        (
            Some(Failure::Cancelled),
            true,
            Installation::Committed,
            true,
            false,
        ),
        (None, true, Installation::Committed, true, false),
    ] {
        let mut state = fresh_state();
        state.staged_release_id = Some(candidate.release_id.clone());
        state.candidate = Some(candidate.clone());
        state.installation = Installation::AwaitingExit;
        resume_state(&mut state, failure.map(UpdateError::from), committed);
        state.refresh_capabilities(true);
        assert_eq!(state.installation, installation);
        assert_eq!(state.capabilities.can_restart_to_update, restart);
        assert_eq!(state.capabilities.can_download, download);
        assert_eq!(state.last_error.map(|error| error.code), failure);
    }
}
#[test]
fn recovery_after_exchange_never_exchanges_the_old_bundle_back() {
    let root = crate::test_support::TempDir::new("update-crash-after-swap");
    let mut t = fixture(&root);
    let before = t.clone();
    assert!(activate_using(
        &mut t,
        |_, _| Ok(()),
        swap_directories,
        |_| Err(Failure::JournalUnavailable.into())
    )
    .is_err());
    assert_eq!(t.phase, Phase::Activated);
    let mut recovered = before;
    activate_using(
        &mut recovered,
        |_, _| panic!("already activated"),
        |_, _| panic!("must never roll back"),
        |_| Ok(()),
    )
    .unwrap();
    assert_eq!(recovered.phase, Phase::Activated);
    assert_eq!(
        hash(&executable(&recovered.target)).unwrap(),
        recovered.next_hash
    );
    assert_eq!(
        hash(&executable(
            &installer::prepared_path(&recovered.target, &recovered.candidate).unwrap()
        ))
        .unwrap(),
        recovered.previous_hash
    );
}
#[test]
fn failed_exchange_leaves_current_bundle_and_committed_intent() {
    let root = crate::test_support::TempDir::new("update-failed-swap");
    let mut t = fixture(&root);
    assert!(activate_using(
        &mut t,
        |_, _| Ok(()),
        |_, _| Err(Failure::ActivationFailed.into()),
        |_| panic!("not activated")
    )
    .is_err());
    assert_eq!(t.phase, Phase::Committed);
    assert_eq!(hash(&executable(&t.target)).unwrap(), t.previous_hash);
}
#[test]
fn externally_replaced_installation_is_never_overwritten() {
    let root = crate::test_support::TempDir::new("update-external-replacement");
    let mut t = fixture(&root);
    fs::write(executable(&t.target), "different installation").unwrap();
    let error = activate_using(
        &mut t,
        |_, _| panic!("unknown installation"),
        |_, _| panic!("no exchange"),
        |_| panic!("no receipt"),
    )
    .unwrap_err();
    assert_eq!(error.code, Failure::CandidateChanged);
}
// These recovery tests do not require an atomic exchange.
fn swap_directories(left: &Path, right: &Path) -> Result<(), UpdateError> {
    let parked = left.with_extension("parked");
    fs::rename(left, &parked)
        .and_then(|_| fs::rename(right, left))
        .and_then(|_| fs::rename(&parked, right))
        .map_err(|e| UpdateError::new(Failure::ActivationFailed, e))
}
#[test]
fn launch_refuses_a_binary_whose_installed_bundle_has_changed() {
    let root = crate::test_support::TempDir::new("update-launch-version");
    fs::create_dir_all(root.join("Contents/Resources")).unwrap();
    let version = root.join(installer::PRODUCT_VERSION_RESOURCE);
    fs::write(&version, env!("PAINTED_WOLF_VERSION")).unwrap();
    require_running_version(&root).unwrap();
    fs::write(&version, "99.0.0").unwrap();
    assert_eq!(
        require_running_version(&root).unwrap_err().code,
        Failure::CandidateChanged
    );
}

fn change_resources(path: &Path) {
    fs::write(
        path.join("unexpected-resource"),
        "changed after preparation",
    )
    .unwrap();
}

#[test]
fn activation_requires_the_whole_prepared_bundle_to_match_its_receipt() {
    let root = crate::test_support::TempDir::new("update-prepared-bundle-changed");
    let mut t = fixture(&root);
    let prepared = t.prepared_bundle.clone();
    let error = activate_using(
        &mut t,
        |_, _| {
            change_resources(&prepared);
            Ok(())
        },
        |_, _| panic!("changed bundle must not be installed"),
        |_| panic!("changed bundle must not be recorded as activated"),
    )
    .unwrap_err();
    assert_eq!(error.code, Failure::VerificationFailed);
    assert_eq!(t.phase, Phase::Committed);
    assert_eq!(hash(&executable(&t.target)).unwrap(), t.previous_hash);
}

#[test]
fn recovery_requires_the_whole_installed_bundle_to_match_its_receipt() {
    let root = crate::test_support::TempDir::new("update-installed-bundle-changed");
    let mut t = fixture(&root);
    swap_directories(&t.target, &t.prepared_bundle).unwrap();
    change_resources(&t.target);
    let error = activate_using(
        &mut t,
        |_, _| panic!("matching executable must not trigger preparation"),
        |_, _| panic!("recovery must not exchange the previous bundle back"),
        |_| panic!("changed bundle must not be recorded as activated"),
    )
    .unwrap_err();
    assert_eq!(error.code, Failure::VerificationFailed);
    assert_eq!(t.phase, Phase::Committed);
    assert_eq!(hash(&executable(&t.target)).unwrap(), t.next_hash);
}

#[test]
fn automatic_handoff_respects_durable_disable_while_preserving_explicit_and_committed() {
    use super::super::UpdateChannel;

    let root = crate::test_support::TempDir::new("update-handoff-durable-pref");
    let dir = root.join("updates");
    fs::create_dir_all(&dir).unwrap();
    // Legitimate first use (absent preferences) permits automatic handoff when enabled in memory.
    assert!(automatic_handoff_allowed(false, true, UpdateChannel::Stable, Some(&dir)));
    assert!(!automatic_handoff_allowed(false, false, UpdateChannel::Stable, Some(&dir)));
    assert!(!automatic_handoff_allowed(false, true, UpdateChannel::Stable, None));

    // Intervening disable in shared profile blocks automatic handoff even with stale in-memory true.
    persistence::write_preferences(
        &dir,
        &persistence::Preferences {
            format_version: 2,
            automatic_updates_enabled: false,
            channel: UpdateChannel::Stable,
            rollout_bucket: 0,
        },
    )
    .unwrap();
    assert!(!automatic_handoff_allowed(false, true, UpdateChannel::Stable, Some(&dir)));
    // Explicit manual restart is still allowed.
    assert!(automatic_handoff_allowed(true, false, UpdateChannel::Stable, Some(&dir)));

    // Channel switch to Stable blocks an automatic Preview handoff while allowing Stable and explicit installs.
    persistence::write_preferences(
        &dir,
        &persistence::Preferences {
            format_version: 2,
            automatic_updates_enabled: true,
            channel: UpdateChannel::Stable,
            rollout_bucket: 0,
        },
    )
    .unwrap();
    assert!(!automatic_handoff_allowed(false, true, UpdateChannel::Preview, Some(&dir)));
    assert!(automatic_handoff_allowed(false, true, UpdateChannel::Stable, Some(&dir)));
    assert!(automatic_handoff_allowed(true, true, UpdateChannel::Preview, Some(&dir)));

    // Malformed present preferences fail closed for automatic handoff, not explicit restart or committed recovery.
    fs::write(dir.join("preferences.json"), b"{bad-json").unwrap();
    assert!(!automatic_handoff_allowed(false, true, UpdateChannel::Stable, Some(&dir)));
    assert!(automatic_handoff_allowed(true, false, UpdateChannel::Stable, Some(&dir)));
    let committed = fixture(&root);
    committed_reuse(&committed, &committed.target, None).unwrap();
}

#[tokio::test]
async fn recheck_withdrawn_after_channel_change_leaves_new_candidate_and_staged_files_intact() {
    use super::super::UpdateChannel;
    use std::sync::{Arc, Mutex as StdMutex};

    let service = Arc::new(UpdateService::new(
        "1.0.0".into(),
        Launch {
            lease: None,
            install_at_startup: false,
            error: None,
        },
    ));
    let mut old_candidate = super::super::tests::candidate("1.1.0");
    old_candidate.channel = UpdateChannel::Stable;
    old_candidate.release_id = old_candidate.identity();
    let mut new_candidate = super::super::tests::candidate("1.2.0-rc.1");
    new_candidate.channel = UpdateChannel::Preview;
    new_candidate.release_id = new_candidate.identity();

    let generation = {
        let mut inner = service.inner.lock().await;
        inner.state.channel = UpdateChannel::Stable;
        inner.state.candidate = Some(old_candidate.clone());
        inner.state.staged_release_id = Some(old_candidate.release_id.clone());
        inner.state.installation = Installation::Staged;
        inner.state.offer_confirmed_at = Some(100);
        service
            .generation
            .load(std::sync::atomic::Ordering::Acquire)
    };

    let (tx, rx) = tokio::sync::oneshot::channel::<Recheck>();
    let forgotten = Arc::new(StdMutex::new(Vec::<String>::new()));
    let forgotten_in_task = forgotten.clone();
    let service_in_task = service.clone();
    let old_for_task = old_candidate.clone();
    let task = tokio::spawn(async move {
        apply_recheck_with(
            &service_in_task,
            &old_for_task,
            generation,
            Some(100),
            200,
            true,
            async move { rx.await.unwrap() },
            |_, _| Ok(()),
            move |id| {
                forgotten_in_task.lock().unwrap().push(id.to_string());
                Ok(())
            },
            |_| Ok(()),
            |_| {},
        )
        .await
    });

    // While the old offer's recheck is held, the user switches channel and a new offer is staged.
    {
        let mut inner = service.inner.lock().await;
        service.cancel(&mut inner.state);
        inner.state.channel = UpdateChannel::Preview;
        inner.state.candidate = Some(new_candidate.clone());
        inner.state.staged_release_id = Some(new_candidate.release_id.clone());
        inner.state.installation = Installation::Staged;
        inner.state.offer_confirmed_at = Some(150);
    }

    tx.send(Recheck::Withdrawn).unwrap();
    let err = task.await.unwrap().unwrap_err();
    assert_eq!(err.code, Failure::CandidateChanged);
    assert!(forgotten.lock().unwrap().is_empty());

    let inner = service.inner.lock().await;
    assert_eq!(
        inner.state.candidate.as_ref().map(|c| c.release_id.as_str()),
        Some(new_candidate.release_id.as_str())
    );
    assert_eq!(
        inner.state.staged_release_id.as_deref(),
        Some(new_candidate.release_id.as_str())
    );
    assert_eq!(inner.state.installation, Installation::Staged);
    assert_eq!(inner.state.offer_confirmed_at, Some(150));
}

#[tokio::test]
async fn recheck_confirmed_after_channel_change_does_not_overwrite_new_offer_confirmation() {
    use super::super::UpdateChannel;
    use std::sync::{Arc, Mutex as StdMutex};

    let service = Arc::new(UpdateService::new(
        "1.0.0".into(),
        Launch {
            lease: None,
            install_at_startup: false,
            error: None,
        },
    ));
    let mut old_candidate = super::super::tests::candidate("1.1.0");
    old_candidate.channel = UpdateChannel::Stable;
    old_candidate.release_id = old_candidate.identity();
    let mut new_candidate = super::super::tests::candidate("1.2.0-rc.1");
    new_candidate.channel = UpdateChannel::Preview;
    new_candidate.release_id = new_candidate.identity();

    let generation = {
        let mut inner = service.inner.lock().await;
        inner.state.channel = UpdateChannel::Stable;
        inner.state.candidate = Some(old_candidate.clone());
        inner.state.staged_release_id = Some(old_candidate.release_id.clone());
        inner.state.installation = Installation::Staged;
        inner.state.offer_confirmed_at = Some(100);
        service
            .generation
            .load(std::sync::atomic::Ordering::Acquire)
    };

    let (tx, rx) = tokio::sync::oneshot::channel::<Recheck>();
    let confirmed_files = Arc::new(StdMutex::new(Vec::<(String, u64)>::new()));
    let confirmed_in_task = confirmed_files.clone();
    let service_in_task = service.clone();
    let old_for_task = old_candidate.clone();
    let task = tokio::spawn(async move {
        apply_recheck_with(
            &service_in_task,
            &old_for_task,
            generation,
            Some(100),
            200,
            true,
            async move { rx.await.unwrap() },
            move |id, at| {
                confirmed_in_task.lock().unwrap().push((id.to_string(), at));
                Ok(())
            },
            |_| Ok(()),
            |_| Ok(()),
            |_| {},
        )
        .await
    });

    // While the old offer's recheck is held, the user switches channel and a new offer is staged.
    {
        let mut inner = service.inner.lock().await;
        service.cancel(&mut inner.state);
        inner.state.channel = UpdateChannel::Preview;
        inner.state.candidate = Some(new_candidate.clone());
        inner.state.staged_release_id = Some(new_candidate.release_id.clone());
        inner.state.installation = Installation::Staged;
        inner.state.offer_confirmed_at = Some(500);
    }

    tx.send(Recheck::Confirmed).unwrap();
    let err = task.await.unwrap().unwrap_err();
    assert_eq!(err.code, Failure::CandidateChanged);
    assert!(confirmed_files.lock().unwrap().is_empty());

    let inner = service.inner.lock().await;
    assert_eq!(inner.state.offer_confirmed_at, Some(500));
    assert_eq!(
        inner.state.candidate.as_ref().map(|c| c.release_id.as_str()),
        Some(new_candidate.release_id.as_str())
    );
}

#[test]
fn automatic_exit_checks_capability_before_candidate_and_channel() {
    use super::super::UpdateChannel;

    let root = crate::test_support::TempDir::new("update-exit-capability-order");
    let dir = root.join("updates");
    fs::create_dir_all(&dir).unwrap();
    persistence::write_preferences(
        &dir,
        &persistence::Preferences {
            format_version: 2,
            automatic_updates_enabled: true,
            channel: UpdateChannel::Stable,
            rollout_bucket: 0,
        },
    )
    .unwrap();

    // 1. No offer on automatic quit returns Ok(None) and preserves state and last_error.
    let mut empty = fresh_state();
    empty.automatic_updates_enabled = true;
    empty.last_error = Some(Failure::CheckFailed.into());
    let before_installation = empty.installation;
    let before_error = empty.last_error.clone();
    assert!(select_exit_candidate(&mut empty, false, true, Some(&dir))
        .unwrap()
        .is_none());
    assert_eq!(empty.installation, before_installation);
    assert_eq!(empty.last_error, before_error);

    // 2. Waiting staged update on matching channel with confirmation still installs automatically.
    let mut staged = fresh_state();
    let mut stable = super::super::tests::candidate("1.1.0");
    stable.channel = UpdateChannel::Stable;
    stable.release_id = stable.identity();
    staged.automatic_updates_enabled = true;
    staged.installation = Installation::Staged;
    staged.staged_release_id = Some(stable.release_id.clone());
    staged.candidate = Some(stable.clone());
    staged.offer_confirmed_at = Some(1_700_000_000);
    let selected = select_exit_candidate(&mut staged, false, true, Some(&dir))
        .unwrap()
        .expect("matching staged candidate should proceed");
    assert_eq!(selected.release_id, stable.release_id);

    // 3. Staged update on matching channel without confirmation is refused automatically.
    let mut unconfirmed_staged = fresh_state();
    unconfirmed_staged.automatic_updates_enabled = true;
    unconfirmed_staged.installation = Installation::Staged;
    unconfirmed_staged.staged_release_id = Some(stable.release_id.clone());
    unconfirmed_staged.candidate = Some(stable);
    unconfirmed_staged.offer_confirmed_at = None;
    assert!(
        select_exit_candidate(&mut unconfirmed_staged, false, true, Some(&dir))
            .unwrap()
            .is_none()
    );

    // 4. Staged update for a changed channel (even when confirmed) is still refused automatically.
    let mut preview_staged = fresh_state();
    let mut preview = super::super::tests::candidate("1.2.0-rc.1");
    preview.channel = UpdateChannel::Preview;
    preview.release_id = preview.identity();
    preview_staged.automatic_updates_enabled = true;
    preview_staged.installation = Installation::Staged;
    preview_staged.staged_release_id = Some(preview.release_id.clone());
    preview_staged.candidate = Some(preview);
    preview_staged.offer_confirmed_at = Some(1_700_000_000);
    assert!(
        select_exit_candidate(&mut preview_staged, false, true, Some(&dir))
            .unwrap()
            .is_none()
    );
}

#[tokio::test]
async fn feed_rejected_clears_memory_confirmation_even_when_invalidate_write_fails() {
    use super::super::UpdateChannel;
    use std::sync::Arc;

    let service = Arc::new(UpdateService::new(
        "1.0.0".into(),
        Launch {
            lease: None,
            install_at_startup: false,
            error: None,
        },
    ));
    let mut candidate = super::super::tests::candidate("1.1.0");
    candidate.channel = UpdateChannel::Stable;
    candidate.release_id = candidate.identity();

    let generation = {
        let mut inner = service.inner.lock().await;
        inner.state.channel = UpdateChannel::Stable;
        inner.state.candidate = Some(candidate.clone());
        inner.state.staged_release_id = Some(candidate.release_id.clone());
        inner.state.installation = Installation::Staged;
        inner.state.offer_confirmed_at = Some(100);
        service
            .generation
            .load(std::sync::atomic::Ordering::Acquire)
    };

    // First recheck is refused with FeedRejected and invalidation file write fails:
    // the write error is returned AND in-memory offer_confirmed_at is still cleared.
    let err = apply_recheck_with(
        &service,
        &candidate,
        generation,
        Some(100),
        200,
        false,
        async { Recheck::Refused(Failure::FeedRejected.into()) },
        |_, _| Ok(()),
        |_| Ok(()),
        |_| Err(Failure::JournalUnavailable.into()),
        |_| {},
    )
    .await
    .unwrap_err();
    assert_eq!(err.code, Failure::JournalUnavailable);

    let confirmed_after = service.inner.lock().await.state.offer_confirmed_at;
    assert_eq!(confirmed_after, None);

    // Subsequent offline attempt without network must NOT proceed to install.
    let offline_outcome = apply_recheck_with(
        &service,
        &candidate,
        generation,
        confirmed_after,
        250,
        false,
        async { Recheck::Unavailable(Failure::CheckFailed.into()) },
        |_, _| Ok(()),
        |_| Ok(()),
        |_| Ok(()),
        |_| {},
    )
    .await
    .unwrap();
    assert_eq!(offline_outcome, RecheckOutcome::Defer);
}
