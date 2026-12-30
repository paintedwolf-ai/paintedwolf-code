//! A healthy engine confirms startup before the previous bundle is removed.
#[cfg(target_os = "macos")]
use super::activation::installed_candidate_matches;
use super::journal::{read, write, Phase};
use crate::update_service::{
    emit,
    installer::{self, executable, hash},
    staging, Failure, Installation, UpdateError, UpdateService,
};
use std::path::Path;
use std::time::Duration;
use tauri::{AppHandle, Manager};

fn cleanup_confirmed_with<FForget, FRemove>(
    phase: Phase,
    release_id: &str,
    previous: &Path,
    ready_prepared_bundle: Option<&Path>,
    mut forget_ready: FForget,
    mut remove_previous: FRemove,
) -> Result<(), UpdateError>
where
    FForget: FnMut(&str) -> Result<(), UpdateError>,
    FRemove: FnMut(&Path) -> Result<(), UpdateError>,
{
    if phase != Phase::StartupConfirmed {
        return Ok(());
    }
    forget_ready(release_id)?;
    if ready_prepared_bundle.is_some_and(|staged| staged == previous) {
        return Ok(());
    }
    remove_previous(previous)
}

async fn cleanup_confirmed_transaction(
    release_id: String,
    previous: std::path::PathBuf,
) -> Result<(), UpdateError> {
    tauri::async_runtime::spawn_blocking(move || {
        let ready_bundle = staging::read_ready()?
            .filter(|ready| ready.candidate.release_id != release_id)
            .map(|ready| ready.prepared_bundle);
        cleanup_confirmed_with(
            Phase::StartupConfirmed,
            &release_id,
            &previous,
            ready_bundle.as_deref(),
            staging::forget_ready_for,
            |path| {
                if path.exists() && !installer::current_user_installation(path) {
                    return Err(Failure::VerificationFailed.into());
                }
                installer::remove_installation(path)
            },
        )
    })
    .await
    .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))?
}

pub async fn confirm_startup(
    app: &AppHandle,
    info: &crate::sidecar::SidecarInfo,
) -> Result<(), UpdateError> {
    let Some(mut t) = read()? else {
        return Ok(());
    };
    let matches_running = t.candidate.version == env!("PAINTED_WOLF_VERSION")
        && info.generation != 0
        && installer::bundle().is_ok_and(|bundle| bundle == t.target)
        && hash(&executable(&t.target))? == t.next_hash;
    if !matches_running {
        return Ok(());
    }
    if t.phase == Phase::StartupConfirmed {
        let service = app.state::<UpdateService>();
        let mut inner = service.inner.lock().await;
        if inner.state.installation == Installation::AwaitingStartup {
            inner.state.installation = Installation::None;
            emit(app, &mut inner.state);
        }
        drop(inner);
        return cleanup_confirmed_transaction(t.candidate.release_id, t.prepared_bundle).await;
    }
    if t.phase == Phase::Activated {
        let client = crate::http_transport::client_builder()
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .timeout(Duration::from_secs(3))
            .build()
            .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))?;
        let response = client
            .get(format!("http://127.0.0.1:{}/health", info.port))
            .send()
            .await
            .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))?;
        if !response.status().is_success() {
            return Ok(());
        }
        let bytes = response
            .bytes()
            .await
            .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))?;
        let health: serde_json::Value = serde_json::from_slice(&bytes)
            .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))?;
        if health.get("status").and_then(|value| value.as_str()) != Some("ok") {
            return Ok(());
        }
        #[cfg(target_os = "macos")]
        {
            let transaction = t.clone();
            tauri::async_runtime::spawn_blocking(move || {
                if !installed_candidate_matches(&transaction)? {
                    return Err(Failure::VerificationFailed.into());
                }
                installer::verify_bundle(&transaction.target)
            })
            .await
            .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))??;
        }
        let service = app.state::<UpdateService>();
        let mut inner = service.inner.lock().await;
        if !read()?.is_some_and(|current| current.id == t.id && current.phase == Phase::Activated) {
            return Ok(());
        }
        t.phase = Phase::StartupConfirmed;
        write(&t)?;
        if inner.state.installation == Installation::AwaitingStartup {
            inner.state.installation = Installation::None;
            emit(app, &mut inner.state);
        }
        drop(inner);
        cleanup_confirmed_transaction(t.candidate.release_id, t.prepared_bundle).await?;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;

    #[test]
    fn retries_cleanup_for_startup_confirmed_transaction_without_removing_newer_staging() {
        let old_release = "rel-100";
        let old_bundle = PathBuf::from("/tmp/old-prepared-bundle");
        let newer_bundle = PathBuf::from("/tmp/newer-staged-bundle");

        // First attempt after StartupConfirmed fails during bundle removal.
        let mut forgotten = Vec::new();
        let mut removed = Vec::new();
        let err = cleanup_confirmed_with(
            Phase::StartupConfirmed,
            old_release,
            &old_bundle,
            Some(&newer_bundle),
            |id| {
                forgotten.push(id.to_string());
                Ok(())
            },
            |_| Err(UpdateError::new(Failure::InstallFailed, "busy")),
        )
        .expect_err("first cleanup failure propagates");
        assert_eq!(err.code, Failure::InstallFailed);
        assert_eq!(forgotten, vec![old_release]);
        assert!(removed.is_empty());

        // Second attempt for the same StartupConfirmed transaction retries and succeeds,
        // forgetting only old_release and removing only old_bundle while keeping newer_bundle.
        cleanup_confirmed_with(
            Phase::StartupConfirmed,
            old_release,
            &old_bundle,
            Some(&newer_bundle),
            |id| {
                forgotten.push(id.to_string());
                Ok(())
            },
            |path| {
                removed.push(path.to_path_buf());
                Ok(())
            },
        )
        .expect("retry cleanup succeeds");
        assert_eq!(forgotten, vec![old_release, old_release]);
        assert_eq!(removed, vec![old_bundle.clone()]);

        // If a newer staging record somehow references the same path, do not delete it.
        let mut removed_on_collision = Vec::new();
        cleanup_confirmed_with(
            Phase::StartupConfirmed,
            old_release,
            &old_bundle,
            Some(&old_bundle),
            |_| Ok(()),
            |path| {
                removed_on_collision.push(path.to_path_buf());
                Ok(())
            },
        )
        .expect("colliding newer staging is preserved");
        assert!(removed_on_collision.is_empty());
    }
}
