//! Exit preparation binds a confirmed offer to a durable install transaction.
use super::{
    emit, feed, installer, persistence, staging, Candidate, Failure, Installation, UpdateError,
    UpdateService,
};
use std::{path::Path, time::Duration};
use tauri::{AppHandle, Manager};
#[cfg(target_os = "macos")]
mod activation;
mod admission;
mod confirmation;
mod handoff;
mod journal;
mod state;
#[cfg(all(test, target_os = "macos"))]
mod tests;

pub use admission::{launch, run_helper, Launch, Lease};
pub use confirmation::confirm_startup;
pub use handoff::Activation;
use handoff::ActivationOrigin;
use installer::{executable, hash};
use journal::{read, write, Phase, Transaction};
pub use state::{clear_failed, recovery_guidance, resume};
pub(super) use state::{restore, retained_release};

const OFFER_FRESHNESS: Duration = Duration::from_secs(24 * 60 * 60);
const RECHECK_DEADLINE: Duration = Duration::from_secs(3);

fn require_direct_download() -> Result<(), UpdateError> {
    let facts = persistence::detect_install_source();
    if let Some(error) = facts.error {
        return Err(error);
    }
    match facts.source {
        super::InstallSource::DirectDownload => {}
        super::InstallSource::PackageOwnershipUnknown => return Err(Failure::PackageOwnershipUnknown.into()),
        _ => return Err(Failure::PackageManaged.into()),
    }
    Ok(())
}
fn committed_reuse(
    t: &Transaction,
    target: &Path,
    expected: Option<&str>,
) -> Result<(), UpdateError> {
    if t.phase != Phase::Committed || t.target != target {
        return Err(Failure::InvalidTransition.into());
    }
    if expected.is_some_and(|id| id != t.candidate.release_id) {
        return Err(Failure::CandidateChanged.into());
    }
    Ok(())
}
#[derive(Debug)]
enum Recheck {
    Confirmed,
    Withdrawn,
    Unavailable(UpdateError),
    Refused(UpdateError),
}
#[derive(Debug, PartialEq, Eq)]
enum RecheckOutcome {
    Proceed { offline: bool },
    Defer,
}
fn same_candidate(
    service: &UpdateService,
    inner: &super::Inner,
    candidate: &Candidate,
    generation: u64,
) -> bool {
    service.current(generation)
        && inner
            .state
            .candidate
            .as_ref()
            .is_some_and(|current| current.release_id == candidate.release_id)
        && inner.state.staged_release_id.as_deref() == Some(candidate.release_id.as_str())
}
#[allow(clippy::too_many_arguments)]
async fn apply_recheck_with<F, C, W, I, E>(
    service: &UpdateService,
    candidate: &Candidate,
    generation: u64,
    confirmed_at: Option<u64>,
    now: u64,
    explicit: bool,
    recheck_future: F,
    confirm_file: C,
    forget_file: W,
    invalidate_file: I,
    on_emit: E,
) -> Result<RecheckOutcome, UpdateError>
where
    F: std::future::Future<Output = Recheck>,
    C: FnOnce(&str, u64) -> Result<(), UpdateError>,
    W: FnOnce(&str) -> Result<(), UpdateError>,
    I: FnOnce(&str) -> Result<(), UpdateError>,
    E: FnOnce(&mut super::NativeUpdateState),
{
    match recheck_future.await {
        Recheck::Confirmed => {
            let mut inner = service.inner.lock().await;
            if !same_candidate(service, &inner, candidate, generation) {
                return Err(Failure::CandidateChanged.into());
            }
            confirm_file(&candidate.release_id, now)?;
            inner.state.offer_confirmed_at = Some(now);
            Ok(RecheckOutcome::Proceed { offline: false })
        }
        Recheck::Withdrawn => {
            let mut inner = service.inner.lock().await;
            if !same_candidate(service, &inner, candidate, generation) {
                return Err(Failure::CandidateChanged.into());
            }
            let error = forget_file(&candidate.release_id).err();
            inner.state.candidate = None;
            inner.state.installation = Installation::None;
            inner.state.staged_release_id = None;
            inner.state.offer_confirmed_at = None;
            inner.state.discovery = super::Discovery::Idle;
            inner.state.last_error = Some(
                error
                    .clone()
                    .unwrap_or_else(|| Failure::ReleaseWithdrawn.into()),
            );
            on_emit(&mut inner.state);
            if let Some(error) = error {
                return Err(error);
            }
            Err(Failure::ReleaseWithdrawn.into())
        }
        // A recently confirmed offer installs offline; otherwise automatic paths defer quietly.
        Recheck::Unavailable(error) if !offer_is_fresh(confirmed_at, now) => {
            if explicit {
                Err(error)
            } else {
                Ok(RecheckOutcome::Defer)
            }
        }
        Recheck::Unavailable(_) => Ok(RecheckOutcome::Proceed { offline: true }),
        Recheck::Refused(error) => {
            if error.code == Failure::FeedRejected {
                let mut inner = service.inner.lock().await;
                if !same_candidate(service, &inner, candidate, generation) {
                    return Err(Failure::CandidateChanged.into());
                }
                inner.state.offer_confirmed_at = None;
                invalidate_file(&candidate.release_id)?;
            }
            Err(error)
        }
    }
}
async fn recheck(candidate: &Candidate, running: &str) -> Recheck {
    match feed::fetch_with_deadline(candidate.channel, running, &super::Trust::embedded(), RECHECK_DEADLINE).await {
        Err(feed::FeedFailure::Transient(error)) => Recheck::Unavailable(error),
        Err(error) => Recheck::Refused(error.error()),
        Ok(Some(offer)) if offer.candidate.release_id == candidate.release_id => Recheck::Confirmed,
        Ok(_) => Recheck::Withdrawn,
    }
}
/// Offline installation requires a confirmation within the freshness window.
fn offer_is_fresh(confirmed_at: Option<u64>, now: u64) -> bool {
    confirmed_at
        .and_then(|at| now.checked_sub(at))
        .is_some_and(|age| age <= OFFER_FRESHNESS.as_secs())
}
fn automatic_handoff_allowed(
    explicit: bool,
    in_memory_enabled: bool,
    candidate_channel: super::UpdateChannel,
    dir: Option<&Path>,
) -> bool {
    explicit
        || dir.is_some_and(|dir| {
            persistence::automatic_update_allowed_for_channel_in(
                dir,
                in_memory_enabled,
                candidate_channel,
            )
        })
}
fn select_exit_candidate(
    state: &mut super::NativeUpdateState,
    explicit: bool,
    supported: bool,
    preferences_dir: Option<&Path>,
) -> Result<Option<Candidate>, UpdateError> {
    state.refresh_capabilities(supported);
    let capability_ok = if explicit {
        state.capabilities.can_restart_to_update
    } else {
        state.capabilities.can_install_automatically
    };
    if !capability_ok {
        return Ok(None);
    }
    let candidate = state
        .candidate
        .clone()
        .ok_or(Failure::CandidateMissing)?;
    if !explicit
        && !automatic_handoff_allowed(
            false,
            state.automatic_updates_enabled,
            candidate.channel,
            preferences_dir,
        )
    {
        return Ok(None);
    }
    Ok(Some(candidate))
}
pub async fn prepare_exit(
    app: &AppHandle,
    expected: Option<&str>,
    relaunch: bool,
) -> Result<Option<Activation>, UpdateError> {
    let service = app.state::<UpdateService>();
    let permit = service
        .activation
        .clone()
        .try_lock_owned()
        .map_err(|_| UpdateError::from(Failure::InvalidTransition))?;
    // Committed intent takes precedence over new offers.
    if let Some(committed) = read()?.filter(|t| t.phase == Phase::Committed) {
        return resume_committed(app, committed, expected, relaunch, permit)
            .await
            .map(Some);
    }
    let explicit = expected.is_some();
    let (candidate, running, confirmed_at, generation) = {
        let mut inner = service.inner.lock().await;
        let Some(candidate) = select_exit_candidate(
            &mut inner.state,
            explicit,
            installer::supported(),
            persistence::preferences_dir().ok().as_deref(),
        )?
        else {
            return Ok(None);
        };
        (
            candidate,
            inner.state.running_version.clone(),
            inner.state.offer_confirmed_at,
            service
                .generation
                .load(std::sync::atomic::Ordering::Acquire),
        )
    };
    if expected.is_some_and(|id| id != candidate.release_id) {
        return Err(Failure::CandidateChanged.into());
    }
    require_direct_download()?;
    let now = super::now();
    let offline = match apply_recheck_with(
        &service,
        &candidate,
        generation,
        confirmed_at,
        now,
        explicit,
        recheck(&candidate, &running),
        staging::confirm_offer,
        staging::forget_ready_for,
        staging::invalidate_confirmation_for,
        |state| emit(app, state),
    )
    .await?
    {
        RecheckOutcome::Proceed { offline } => offline,
        RecheckOutcome::Defer => return Ok(None),
    };
    let inner = service.inner.lock().await;
    if !same_candidate(&service, &inner, &candidate, generation)
        || !automatic_handoff_allowed(
            explicit,
            inner.state.automatic_updates_enabled,
            candidate.channel,
            persistence::preferences_dir().ok().as_deref(),
        )
    {
        return Ok(None);
    }
    drop(inner);
    let release = candidate.clone();
    let prepared_result = tauri::async_runtime::spawn_blocking(move || {
        let candidate = release;
        let target = installer::bundle()?;
        let ready = staging::read_ready()?.ok_or(Failure::CandidateMissing)?;
        if offline && !offer_is_fresh(ready.offer_confirmed_at, super::now()) {
            return Err(Failure::CheckFailed.into());
        }
        if ready.candidate.release_id != candidate.release_id
            || hash(&executable(&ready.prepared_bundle))? != ready.executable_hash
        {
            return Err(Failure::VerificationFailed.into());
        }
        let t = Transaction {
            format_version: 2,
            prepared_bundle: ready.prepared_bundle,
            id: uuid::Uuid::new_v4().to_string(),
            candidate: candidate.clone(),
            previous_hash: hash(&executable(&target))?,
            next_hash: ready.executable_hash,
            next_bundle_hash: ready.bundle_hash,
            target,
            phase: Phase::Prepared,
            relaunch,
            recovery_relaunch_attempted: false,
            error: None,
        };
        Ok::<_, UpdateError>(t)
    })
    .await
    .map_err(|e| UpdateError::new(Failure::InstallFailed, e))?;
    let mut inner = service.inner.lock().await;
    if !service.current(generation)
        || inner.state.staged_release_id.as_ref() != Some(&candidate.release_id)
        || !automatic_handoff_allowed(
            explicit,
            inner.state.automatic_updates_enabled,
            candidate.channel,
            persistence::preferences_dir().ok().as_deref(),
        )
    {
        return Ok(None);
    }
    let t = match prepared_result {
        Ok(result) => result,
        Err(error) => {
            let error = invalidate_preparation(&mut inner, &candidate, error);
            emit(app, &mut inner.state);
            return Err(error);
        }
    };
    if let Some(previous) = read()? {
        if previous.phase == Phase::Activated
            && (previous.target != t.target || t.previous_hash != previous.next_hash)
        {
            return Err(Failure::InvalidTransition.into());
        }
        journal::archive_receipt(&previous)?;
    }
    write(&t)?;
    service.cancel(&mut inner.state);
    inner.state.installation = Installation::AwaitingExit;
    emit(app, &mut inner.state);
    Ok(Some(Activation {
        transaction: t,
        origin: if explicit {
            ActivationOrigin::Explicit
        } else {
            ActivationOrigin::Automatic
        },
        _permit: permit,
    }))
}
async fn resume_committed(
    app: &AppHandle,
    mut t: Transaction,
    expected: Option<&str>,
    relaunch: bool,
    permit: tokio::sync::OwnedMutexGuard<()>,
) -> Result<Activation, UpdateError> {
    let service = app.state::<UpdateService>();
    committed_reuse(&t, &installer::bundle()?, expected)?;
    require_direct_download()?;
    if t.relaunch != relaunch {
        t.relaunch = relaunch;
        write(&t)?;
    }
    let mut inner = service.inner.lock().await;
    service.cancel(&mut inner.state);
    inner.state.staged_release_id = Some(t.candidate.release_id.clone());
    inner.state.candidate = Some(t.candidate.clone());
    inner.state.installation = Installation::AwaitingExit;
    emit(app, &mut inner.state);
    Ok(Activation {
        transaction: t,
        origin: ActivationOrigin::CommittedRecovery,
        _permit: permit,
    })
}
fn invalidate_preparation(
    inner: &mut super::Inner,
    candidate: &Candidate,
    mut error: UpdateError,
) -> UpdateError {
    let permanent = matches!(
        error.code,
        Failure::VerificationFailed | Failure::InvalidRelease
    );
    let invalidated = staging::forget_ready().and_then(|()| {
        if permanent {
            staging::reject(candidate.release_id.clone())
        } else {
            Ok(())
        }
    });
    if let Err(failure) = invalidated {
        error = error.with_context(failure);
    }
    inner.state.staged_release_id = None;
    inner.state.installation = Installation::Failed;
    inner.state.last_error = Some(error.clone());
    inner.blocked_release = permanent.then(|| candidate.release_id.clone());
    error
}
#[tauri::command]
pub async fn restart_to_update(
    app: AppHandle,
    expected_release_id: String,
) -> Result<(), UpdateError> {
    {
        let service = app.state::<UpdateService>();
        let inner = service.inner.lock().await;
        if inner.state.staged_release_id.as_deref() != Some(&expected_release_id) {
            return Err(Failure::CandidateChanged.into());
        }
    }
    match crate::app_exit::install_update(&app, Some(&expected_release_id), false).await {
        Ok(true) => Ok(()),
        Ok(false) => Err(Failure::InvalidTransition.into()),
        Err(error) => {
            resume(&app, Some(error.clone())).await;
            app.state::<UpdateService>().finish_startup(&app).await;
            Err(error)
        }
    }
}
