//! Preparation: stream the signed artifact, verify it, and build the replacement bundle.
use super::{
    emit, staging, Candidate, Failure, Installation, NativeUpdateState, Trust, UpdateError,
    UpdateService, DOWNLOAD_REQUEST_TIMEOUT,
};
use futures_util::StreamExt;
use std::{future::Future, path::Path, sync::atomic::Ordering, time::Duration};
use tauri::{AppHandle, Manager};
use tokio::io::AsyncWriteExt;

// Drop the cross-process lease before releasing the in-process mutex so the next waiter
// does not race against a still-open file lock.
struct PreparationPermit {
    #[cfg(target_os = "macos")]
    _lease: super::installer::InstallationLease,
    _guard: tokio::sync::OwnedMutexGuard<()>,
}

pub fn start_automatic(app: AppHandle) {
    tauri::async_runtime::spawn(async move {
        let _ = automatic(&app).await;
    });
}
pub async fn automatic(app: &AppHandle) -> Result<(), UpdateError> {
    let service = app.state::<UpdateService>();
    let release = {
        let mut inner = service.inner.lock().await;
        inner
            .state
            .refresh_capabilities(super::installer::supported());
        if !inner.state.automatic_updates_enabled
            || !inner.state.capabilities.can_download
            || !super::persistence::automatic_updates_allowed(inner.state.automatic_updates_enabled)
        {
            return Ok(());
        }
        let Some(release) = inner.state.candidate.as_ref().map(|c| c.release_id.clone()) else {
            return Ok(());
        };
        if inner.blocked_release.as_ref() == Some(&release) {
            return Ok(());
        }
        release
    };
    prepare(app, &release, false).await.map(|_| ())
}
#[tauri::command]
pub async fn download_update(
    app: AppHandle,
    expected_release_id: String,
) -> Result<NativeUpdateState, UpdateError> {
    prepare(&app, &expected_release_id, true).await
}
#[tauri::command]
pub async fn retry_update(
    app: AppHandle,
    expected_release_id: String,
) -> Result<NativeUpdateState, UpdateError> {
    {
        let service = app.state::<UpdateService>();
        let mut inner = service.inner.lock().await;
        if inner
            .state
            .candidate
            .as_ref()
            .map(|c| c.release_id.as_str())
            != Some(expected_release_id.as_str())
        {
            return Err(Failure::CandidateChanged.into());
        }
        staging::clear_rejected(&expected_release_id)?;
        inner.blocked_release = None;
    }
    super::transaction::clear_failed(&expected_release_id)?;
    prepare(&app, &expected_release_id, true).await
}
fn reserve_preparation_in(
    inner: &mut super::Inner,
    expected: &str,
    manual: bool,
    supported: bool,
    prefs_dir: Option<&Path>,
) -> Result<Option<Candidate>, UpdateError> {
    let candidate = inner
        .state
        .candidate
        .clone()
        .ok_or(Failure::CandidateMissing)?;
    if candidate.release_id != expected {
        return Err(Failure::CandidateChanged.into());
    }
    if inner.state.staged_release_id.as_deref() == Some(expected)
        || inner.state.installation.busy()
    {
        return Ok(None);
    }
    if !manual
        && (!inner.state.automatic_updates_enabled
            || !prefs_dir.is_some_and(|dir| {
                super::persistence::automatic_updates_allowed_in(
                    dir,
                    inner.state.automatic_updates_enabled,
                )
            }))
    {
        return Ok(None);
    }
    inner.state.refresh_capabilities(supported);
    if !inner.state.capabilities.can_download {
        return Err(match inner.state.install_source {
            super::InstallSource::HomebrewCask | super::InstallSource::SystemPackage => {
                Failure::PackageManaged.into()
            }
            super::InstallSource::PackageOwnershipUnknown => {
                Failure::PackageOwnershipUnknown.into()
            }
            _ => Failure::UnsupportedInstallation.into(),
        });
    }
    inner.manual_preparation = manual;
    inner.state.installation = Installation::Downloading;
    inner.state.downloaded_bytes = 0;
    inner.state.total_bytes = None;
    inner.state.last_error = None;
    Ok(Some(candidate))
}

async fn prepare(
    app: &AppHandle,
    expected: &str,
    manual: bool,
) -> Result<NativeUpdateState, UpdateError> {
    let service = app.state::<UpdateService>();
    let prefs_dir = super::persistence::preferences_dir().ok();
    let (candidate, generation) = {
        let mut inner = service.inner.lock().await;
        let Some(candidate) = reserve_preparation_in(
            &mut inner,
            expected,
            manual,
            super::installer::supported(),
            prefs_dir.as_deref(),
        )?
        else {
            return Ok(inner.state.clone());
        };
        emit(app, &mut inner.state);
        (
            candidate,
            service.preparation_generation.load(Ordering::Acquire),
        )
    };
    let progress = AppProgress {
        app,
        generation,
        emitted: std::sync::Mutex::new(std::time::Instant::now()),
    };
    let result = run_cancellable_preparation(&service, generation, acquire(app), |permit| async {
        let target = super::installer::bundle()?;
        let (identity, permit) =
            transfer_with_permit(&progress, &target, &candidate, &Trust::embedded(), permit)
                .await?;
        Ok::<_, UpdateError>(((target, identity), permit))
    })
    .await;
    let mut inner = service.inner.lock().await;
    if service.preparation_generation.load(Ordering::Acquire) != generation {
        return Ok(inner.state.clone());
    }
    let confirmed_at = inner.state.offer_confirmed_at;
    match result.and_then(|((target, identity), permit)| {
        staging::publish(&target, &candidate, identity, confirmed_at).map(|()| permit)
    }) {
        Ok(permit) => {
            inner.state.staged_release_id = Some(candidate.release_id.clone());
            inner.state.installation = Installation::Staged;
            inner.state.last_error = None;
            emit(app, &mut inner.state);
            drop(inner);
            let release = candidate.release_id;
            let keep_release = release.clone();
            let cleanup = tauri::async_runtime::spawn_blocking(move || {
                let _permit = permit;
                let mut keep = vec![keep_release];
                if let Some(id) = super::transaction::retained_release()? {
                    keep.push(id);
                }
                staging::cleanup(&keep)?;
                super::installer::cleanup_prepared(&super::installer::bundle()?, &keep)
            })
            .await
            .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))
            .and_then(|result| result);
            let mut inner = service.inner.lock().await;
            if inner.state.staged_release_id.as_deref() == Some(&release) {
                if let Err(error) = cleanup {
                    inner.state.last_error = Some(error);
                    emit(app, &mut inner.state);
                }
            }
            return Ok(inner.state.clone());
        }
        Err(mut error) => {
            if matches!(
                error.code,
                Failure::VerificationFailed
                    | Failure::UnsupportedInstallation
                    | Failure::InvalidRelease
            ) {
                if let Err(persist) = staging::reject(candidate.release_id.clone()) {
                    error = error.with_context(persist);
                }
                inner.blocked_release = Some(candidate.release_id);
            }
            inner.state.installation = Installation::Failed;
            inner.state.last_error = Some(error.clone());
            emit(app, &mut inner.state);
            Err(error)
        }
    }
}
/// What a running preparation reports, and whether it is still wanted.
pub trait Progress {
    /// False once a cancellation or a newer preparation replaced this one.
    fn current(&self) -> bool;
    fn phase(&self, phase: Installation) -> impl Future<Output = Result<(), UpdateError>> + Send;
    fn downloaded(&self, bytes: u64, total: Option<u64>) -> impl Future<Output = ()> + Send;
}
struct AppProgress<'a> {
    app: &'a AppHandle,
    generation: u64,
    emitted: std::sync::Mutex<std::time::Instant>,
}
impl Progress for AppProgress<'_> {
    fn current(&self) -> bool {
        let service = self.app.state::<UpdateService>();
        service.preparation_generation.load(Ordering::Acquire) == self.generation
    }
    async fn phase(&self, phase: Installation) -> Result<(), UpdateError> {
        let service = self.app.state::<UpdateService>();
        let mut inner = service.inner.lock().await;
        if !self.current() {
            return Err(Failure::Cancelled.into());
        }
        inner.state.installation = phase;
        emit(self.app, &mut inner.state);
        Ok(())
    }
    async fn downloaded(&self, bytes: u64, total: Option<u64>) {
        let service = self.app.state::<UpdateService>();
        let mut inner = service.inner.lock().await;
        inner.state.downloaded_bytes = bytes;
        inner.state.total_bytes = total;
        let due = {
            let mut emitted = self.emitted.lock().unwrap_or_else(|poisoned| poisoned.into_inner());
            let due = emitted.elapsed() >= Duration::from_millis(100);
            if due {
                *emitted = std::time::Instant::now();
            }
            due
        };
        if due {
            emit(self.app, &mut inner.state);
        }
    }
}
async fn run_cancellable_preparation<T, Acq, Work, WorkFut>(
    service: &UpdateService,
    generation: u64,
    acquire_permit: Acq,
    work: Work,
) -> Result<(T, PreparationPermit), UpdateError>
where
    Acq: Future<Output = Result<PreparationPermit, UpdateError>>,
    Work: FnOnce(PreparationPermit) -> WorkFut,
    WorkFut: Future<Output = Result<(T, PreparationPermit), UpdateError>>,
{
    let mut wake = service.wake.subscribe();
    tokio::select! {
        result = async {
            let permit = acquire_permit.await?;
            work(permit).await
        } => result,
        _ = wake.wait_for(|_| service.preparation_generation.load(Ordering::Acquire) != generation) => {
            Err(Failure::Cancelled.into())
        }
    }
}

async fn run_blocking_with_permit<T, F>(
    permit: PreparationPermit,
    work: F,
) -> Result<(T, PreparationPermit), UpdateError>
where
    T: Send + 'static,
    F: FnOnce() -> Result<T, UpdateError> + Send + 'static,
{
    let (result, permit) = tauri::async_runtime::spawn_blocking(move || {
        let result = work();
        (result, permit)
    })
    .await
    .map_err(|e| UpdateError::new(Failure::InstallFailed, e))?;
    Ok((result?, permit))
}

async fn acquire(app: &AppHandle) -> Result<PreparationPermit, UpdateError> {
    let service = app.state::<UpdateService>();
    let _guard = service.preparation.clone().lock_owned().await;
    #[cfg(target_os = "macos")]
    let _lease = tauri::async_runtime::spawn_blocking(super::installer::acquire_preparation)
        .await
        .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))??;
    Ok(PreparationPermit {
        #[cfg(target_os = "macos")]
        _lease,
        _guard,
    })
}
/// Downloads the candidate's artifact from the trusted origin into staging and prepares
/// the replacement bundle beside `target`. Nothing is published here.
pub async fn transfer(
    progress: &impl Progress,
    target: &Path,
    candidate: &Candidate,
    trust: &Trust,
) -> Result<super::installer::PreparedIdentity, UpdateError> {
    ensure_artifact_staged(progress, target, candidate, trust).await?;
    prepare_beside(target, candidate, trust).await
}

async fn transfer_with_permit(
    progress: &impl Progress,
    target: &Path,
    candidate: &Candidate,
    trust: &Trust,
    permit: PreparationPermit,
) -> Result<(super::installer::PreparedIdentity, PreparationPermit), UpdateError> {
    ensure_artifact_staged(progress, target, candidate, trust).await?;
    prepare_beside_with_permit(target, candidate, trust, permit).await
}

async fn ensure_artifact_staged(
    progress: &impl Progress,
    target: &Path,
    candidate: &Candidate,
    trust: &Trust,
) -> Result<(), UpdateError> {
    if !progress.current() {
        return Err(Failure::Cancelled.into());
    }
    super::installer::probe_destination(target)?;
    let dir = staging::root(candidate)?;
    crate::config_dir::ensure_private_dir(&dir)
        .map_err(|e| UpdateError::new(Failure::StateUnavailable, e))?;
    staging::clean_partials(candidate)?;
    if dir.join("artifact").is_file() {
        progress.phase(Installation::Preparing).await?;
        // Preparation verifies the cached archive before using any of its bytes.
        return Ok(());
    }
    let url = tauri::Url::parse(&candidate.artifact_url)
        .map_err(|e| UpdateError::new(Failure::InvalidRelease, e))?;
    if url.origin().ascii_serialization() != trust.origin {
        return Err(Failure::InvalidRelease.into());
    }
    download_artifact_with_policy(
        progress,
        &dir,
        url.as_str(),
        super::verification::limits().max_download_bytes,
        tokio::time::Instant::now() + DOWNLOAD_REQUEST_TIMEOUT,
        crate::http_transport::retry::RetryPolicy::default(),
    )
    .await?;
    progress.phase(Installation::Preparing).await
}

async fn download_artifact_with_policy(
    progress: &impl Progress,
    dir: &Path,
    url: &str,
    max_bytes: u64,
    deadline: tokio::time::Instant,
    policy: crate::http_transport::retry::RetryPolicy,
) -> Result<(), UpdateError> {
    use crate::http_transport::retry::{
        is_transient_reqwest_error, is_transient_status, parse_retry_after, run_with_retry,
        AttemptError,
    };

    let request_timeout = deadline
        .saturating_duration_since(tokio::time::Instant::now())
        .max(Duration::from_millis(1))
        .min(DOWNLOAD_REQUEST_TIMEOUT);
    let client = crate::http_transport::client_builder()
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none())
        .timeout(request_timeout)
        .connect_timeout(Duration::from_secs(30))
        .build()
        .map_err(|e| UpdateError::new(Failure::DownloadFailed, e))?;

    tokio::time::timeout_at(
        deadline,
        run_with_retry(
            policy,
            deadline,
            || !progress.current(),
            || Failure::Cancelled.into(),
            |_| async {
                if !progress.current() {
                    return Err(AttemptError::permanent(Failure::Cancelled.into()));
                }
                let partial = dir.join(format!("{}.partial", uuid::Uuid::new_v4()));
                let cleanup = Partial(partial.clone());
                let response = match client.get(url).send().await {
                    Ok(response) => response,
                    Err(error) => {
                        if !progress.current() {
                            return Err(AttemptError::permanent(Failure::Cancelled.into()));
                        }
                        let transient = is_transient_reqwest_error(&error);
                        let mapped = UpdateError::new(Failure::DownloadFailed, error);
                        return Err(if transient {
                            AttemptError::transient(mapped)
                        } else {
                            AttemptError::permanent(mapped)
                        });
                    }
                };
                let status = response.status();
                if !status.is_success() {
                    let error = UpdateError::new(
                        Failure::DownloadFailed,
                        format!("Artifact server returned HTTP {status}"),
                    );
                    return Err(if is_transient_status(status) {
                        let retry_after =
                            parse_retry_after(response.headers(), std::time::SystemTime::now());
                        AttemptError::transient_with_retry_after(error, retry_after)
                    } else {
                        AttemptError::permanent(error)
                    });
                }
                let total = response.content_length();
                if total.is_some_and(|n| n > max_bytes) {
                    return Err(AttemptError::permanent(Failure::InvalidRelease.into()));
                }
                super::installer::check_space(dir, total.unwrap_or(max_bytes))
                    .map_err(AttemptError::permanent)?;
                let mut file = tokio::fs::OpenOptions::new()
                    .create_new(true)
                    .write(true)
                    .open(&partial)
                    .await
                    .map_err(|e| {
                        AttemptError::permanent(UpdateError::new(Failure::DownloadFailed, e))
                    })?;
                let mut stream = response.bytes_stream();
                let mut downloaded = 0u64;
                while let Some(chunk) = stream.next().await {
                    let chunk = match chunk {
                        Ok(chunk) => chunk,
                        Err(error) => {
                            if !progress.current() {
                                return Err(AttemptError::permanent(Failure::Cancelled.into()));
                            }
                            let transient = is_transient_reqwest_error(&error);
                            let mapped = UpdateError::new(Failure::DownloadFailed, error);
                            return Err(if transient {
                                AttemptError::transient(mapped)
                            } else {
                                AttemptError::permanent(mapped)
                            });
                        }
                    };
                    downloaded += chunk.len() as u64;
                    if downloaded > max_bytes {
                        return Err(AttemptError::permanent(Failure::InvalidRelease.into()));
                    }
                    file.write_all(&chunk).await.map_err(|e| {
                        AttemptError::permanent(UpdateError::new(Failure::DownloadFailed, e))
                    })?;
                    if !progress.current() {
                        return Err(AttemptError::permanent(Failure::Cancelled.into()));
                    }
                    progress.downloaded(downloaded, total).await;
                }
                if total.is_some_and(|expected| downloaded < expected) {
                    return Err(AttemptError::transient(UpdateError::new(
                        Failure::DownloadFailed,
                        "Artifact download ended before its declared length",
                    )));
                }
                file.sync_all().await.map_err(|e| {
                    AttemptError::permanent(UpdateError::new(Failure::DownloadFailed, e))
                })?;
                drop(file);
                progress
                    .phase(Installation::Verifying)
                    .await
                    .map_err(AttemptError::permanent)?;
                crate::atomic_file::replace(&partial, &dir.join("artifact"), true).map_err(
                    |e| AttemptError::permanent(UpdateError::new(Failure::DownloadFailed, e)),
                )?;
                drop(cleanup);
                Ok(())
            },
        ),
    )
    .await
    .map_err(|_| {
        UpdateError::new(
            Failure::DownloadFailed,
            "The update download did not finish in time",
        )
    })?
}
async fn prepare_beside(
    target: &Path,
    candidate: &Candidate,
    trust: &Trust,
) -> Result<super::installer::PreparedIdentity, UpdateError> {
    let (target, release, trust) = (target.to_path_buf(), candidate.clone(), trust.clone());
    tauri::async_runtime::spawn_blocking(move || {
        super::installer::prepare_at(&target, &release, &trust)
    })
    .await
    .map_err(|e| UpdateError::new(Failure::InstallFailed, e))?
}

async fn prepare_beside_with_permit(
    target: &Path,
    candidate: &Candidate,
    trust: &Trust,
    permit: PreparationPermit,
) -> Result<(super::installer::PreparedIdentity, PreparationPermit), UpdateError> {
    let (target, release, trust) = (target.to_path_buf(), candidate.clone(), trust.clone());
    run_blocking_with_permit(permit, move || {
        super::installer::prepare_at(&target, &release, &trust)
    })
    .await
}
struct Partial(std::path::PathBuf);
impl Drop for Partial {
    fn drop(&mut self) {
        let _ = std::fs::remove_file(&self.0);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::{
        atomic::{AtomicBool, AtomicUsize, Ordering},
        Arc,
    };
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    struct TestProgress {
        active: Arc<AtomicBool>,
        cancel_after_first_chunk: bool,
        on_cancel: std::sync::Mutex<Option<tokio::sync::oneshot::Sender<()>>>,
    }

    impl TestProgress {
        fn active() -> Self {
            Self {
                active: Arc::new(AtomicBool::new(true)),
                cancel_after_first_chunk: false,
                on_cancel: std::sync::Mutex::new(None),
            }
        }
    }

    impl Progress for TestProgress {
        fn current(&self) -> bool {
            self.active.load(Ordering::SeqCst)
        }
        async fn phase(&self, _phase: Installation) -> Result<(), UpdateError> {
            if !self.current() {
                return Err(Failure::Cancelled.into());
            }
            Ok(())
        }
        async fn downloaded(&self, _bytes: u64, _total: Option<u64>) {
            if self.cancel_after_first_chunk {
                self.active.store(false, Ordering::SeqCst);
                if let Some(tx) = self
                    .on_cancel
                    .lock()
                    .unwrap_or_else(|poisoned| poisoned.into_inner())
                    .take()
                {
                    let _ = tx.send(());
                }
            }
        }
    }

    fn fast_policy() -> crate::http_transport::retry::RetryPolicy {
        crate::http_transport::retry::RetryPolicy {
            max_attempts: 4,
            base_delay: Duration::from_millis(5),
            max_delay: Duration::from_millis(20),
            jitter: false,
        }
    }

    fn partial_count(dir: &Path) -> usize {
        std::fs::read_dir(dir)
            .unwrap()
            .filter_map(|entry| entry.ok())
            .filter(|entry| {
                entry
                    .file_name()
                    .to_string_lossy()
                    .ends_with(".partial")
            })
            .count()
    }

    #[tokio::test]
    async fn download_retries_mid_stream_truncation_and_writes_atomic_artifact() {
        let dir = crate::test_support::TempDir::new("download-truncated-retry");
        std::fs::write(dir.join("artifact"), b"previous-artifact").unwrap();
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_server = hits.clone();
        let payload = vec![0xab; 1024];
        let payload_server = payload.clone();
        let artifact_path = dir.join("artifact");
        let server = tokio::spawn(async move {
            for attempt in 1..=2 {
                let (mut socket, _) = listener.accept().await.unwrap();
                hits_server.fetch_add(1, Ordering::SeqCst);
                let mut req = [0u8; 1024];
                let _ = socket.read(&mut req).await;
                if attempt == 2 {
                    assert_eq!(
                        std::fs::read(&artifact_path).unwrap(),
                        b"previous-artifact",
                        "truncated attempt must not overwrite existing artifact"
                    );
                }
                let header = format!(
                    "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    payload_server.len()
                );
                let _ = socket.write_all(header.as_bytes()).await;
                if attempt == 1 {
                    let _ = socket.write_all(&payload_server[..128]).await;
                } else {
                    let _ = socket.write_all(&payload_server).await;
                }
            }
        });
        download_artifact_with_policy(
            &TestProgress::active(),
            &dir,
            &format!("http://{addr}/release.tar.gz"),
            64 * 1024,
            tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
            fast_policy(),
        )
        .await
        .expect("recovers from mid-stream truncation");
        assert_eq!(hits.load(Ordering::SeqCst), 2);
        assert_eq!(std::fs::read(dir.join("artifact")).unwrap(), payload);
        assert_eq!(partial_count(&dir), 0);
        server.await.unwrap();
    }

    #[tokio::test]
    async fn download_retries_503_and_429_and_recovers() {
        let dir = crate::test_support::TempDir::new("download-status-retry");
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_server = hits.clone();
        let server = tokio::spawn(async move {
            for attempt in 1..=3 {
                let (mut socket, _) = listener.accept().await.unwrap();
                hits_server.fetch_add(1, Ordering::SeqCst);
                let mut req = [0u8; 1024];
                let _ = socket.read(&mut req).await;
                let resp = match attempt {
                    1 => "HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".to_string(),
                    2 => "HTTP/1.1 429 Too Many Requests\r\nRetry-After: 0\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".to_string(),
                    _ => "HTTP/1.1 200 OK\r\nContent-Length: 11\r\nConnection: close\r\n\r\nartifact-ok".to_string(),
                };
                let _ = socket.write_all(resp.as_bytes()).await;
            }
        });
        download_artifact_with_policy(
            &TestProgress::active(),
            &dir,
            &format!("http://{addr}/release.tar.gz"),
            64 * 1024,
            tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
            fast_policy(),
        )
        .await
        .expect("recovers after 503 and 429");
        assert_eq!(hits.load(Ordering::SeqCst), 3);
        assert_eq!(std::fs::read(dir.join("artifact")).unwrap(), b"artifact-ok");
        assert_eq!(partial_count(&dir), 0);
        server.await.unwrap();
    }

    #[tokio::test]
    async fn download_fails_fast_on_404_size_cap_and_cancellation() {
        // HTTP 404 fails fast on attempt 1; the server stays listening and would
        // return 200 OK on a second hit so any erroneous retry is observed.
        let dir = crate::test_support::TempDir::new("download-404");
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_server = hits.clone();
        let (stop_tx, mut stop_rx) = tokio::sync::oneshot::channel::<()>();
        let server = tokio::spawn(async move {
            loop {
                tokio::select! {
                    _ = &mut stop_rx => break,
                    accepted = listener.accept() => {
                        let Ok((mut socket, _)) = accepted else { break };
                        let attempt = hits_server.fetch_add(1, Ordering::SeqCst) + 1;
                        let mut req = [0u8; 1024];
                        let _ = socket.read(&mut req).await;
                        let resp: &[u8] = if attempt == 1 {
                            b"HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
                        } else {
                            b"HTTP/1.1 200 OK\r\nContent-Length: 11\r\nConnection: close\r\n\r\nartifact-ok"
                        };
                        let _ = socket.write_all(resp).await;
                    }
                }
            }
        });
        let err = download_artifact_with_policy(
            &TestProgress::active(),
            &dir,
            &format!("http://{addr}/release.tar.gz"),
            64 * 1024,
            tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
            fast_policy(),
        )
        .await
        .unwrap_err();
        let _ = stop_tx.send(());
        server.await.unwrap();
        assert_eq!(err.code, Failure::DownloadFailed);
        assert_eq!(hits.load(Ordering::SeqCst), 1);
        assert!(!dir.join("artifact").exists());
        assert_eq!(partial_count(&dir), 0);

        // Size cap exceeded fails fast on attempt 1 and cleans up .partial; the
        // server stays listening and would return a small 200 OK on a second hit.
        let dir = crate::test_support::TempDir::new("download-size-cap");
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_server = hits.clone();
        let (stop_tx, mut stop_rx) = tokio::sync::oneshot::channel::<()>();
        let server = tokio::spawn(async move {
            loop {
                tokio::select! {
                    _ = &mut stop_rx => break,
                    accepted = listener.accept() => {
                        let Ok((mut socket, _)) = accepted else { break };
                        let attempt = hits_server.fetch_add(1, Ordering::SeqCst) + 1;
                        let mut req = [0u8; 1024];
                        let _ = socket.read(&mut req).await;
                        let resp: &[u8] = if attempt == 1 {
                            b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n20\r\n0123456789abcdef0123456789abcdef\r\n0\r\n\r\n"
                        } else {
                            b"HTTP/1.1 200 OK\r\nContent-Length: 5\r\nConnection: close\r\n\r\nsmall"
                        };
                        let _ = socket.write_all(resp).await;
                    }
                }
            }
        });
        let err = download_artifact_with_policy(
            &TestProgress::active(),
            &dir,
            &format!("http://{addr}/release.tar.gz"),
            16,
            tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
            fast_policy(),
        )
        .await
        .unwrap_err();
        let _ = stop_tx.send(());
        server.await.unwrap();
        assert_eq!(err.code, Failure::InvalidRelease);
        assert_eq!(hits.load(Ordering::SeqCst), 1);
        assert!(!dir.join("artifact").exists());
        assert_eq!(partial_count(&dir), 0);

        // Cancellation fails fast on attempt 1 and cleans up .partial.
        let dir = crate::test_support::TempDir::new("download-cancelled");
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_server = hits.clone();
        let (release_tx, release_rx) = tokio::sync::oneshot::channel::<()>();
        let server = tokio::spawn(async move {
            if let Ok((mut socket, _)) = listener.accept().await {
                hits_server.fetch_add(1, Ordering::SeqCst);
                let mut req = [0u8; 1024];
                let _ = socket.read(&mut req).await;
                let _ = socket
                    .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 1024\r\nConnection: close\r\n\r\n")
                    .await;
                let _ = socket.write_all(&[0u8; 64]).await;
                let _ = release_rx.await;
                let _ = socket.write_all(&[0u8; 64]).await;
            }
        });
        let progress = TestProgress {
            active: Arc::new(AtomicBool::new(true)),
            cancel_after_first_chunk: true,
            on_cancel: std::sync::Mutex::new(Some(release_tx)),
        };
        let err = download_artifact_with_policy(
            &progress,
            &dir,
            &format!("http://{addr}/release.tar.gz"),
            64 * 1024,
            tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
            fast_policy(),
        )
        .await
        .unwrap_err();
        assert_eq!(err.code, Failure::Cancelled);
        assert_eq!(hits.load(Ordering::SeqCst), 1);
        assert!(!dir.join("artifact").exists());
        assert_eq!(partial_count(&dir), 0);
        server.await.unwrap();
    }

    #[tokio::test]
    async fn cancelled_extraction_holds_in_process_permit_and_lease_until_settlement() {
        let dir = crate::test_support::TempDir::new("preparation-permit-lifetime");
        let service = Arc::new(super::super::tests::service_for_test());

        for outcome_ok in [true, false] {
            let generation = service.preparation_generation.load(Ordering::Acquire);
            let (entered_tx, entered_rx) = tokio::sync::oneshot::channel::<()>();
            let (release_tx, release_rx) = std::sync::mpsc::channel::<()>();
            let service_for_task = service.clone();
            let dir_for_task = dir.to_path_buf();

            let task = tokio::spawn(async move {
                let acquire_dir = dir_for_task.clone();
                let acquire_service = service_for_task.clone();
                run_cancellable_preparation(
                    &service_for_task,
                    generation,
                    async move {
                        let _guard = acquire_service.preparation.clone().lock_owned().await;
                        #[cfg(target_os = "macos")]
                        let _lease =
                            super::super::installer::acquire_preparation_in(&acquire_dir)?;
                        Ok(PreparationPermit {
                            #[cfg(target_os = "macos")]
                            _lease,
                            _guard,
                        })
                    },
                    move |permit| {
                        run_blocking_with_permit(permit, move || {
                            let _ = entered_tx.send(());
                            let _ = release_rx.recv();
                            if outcome_ok {
                                Ok(())
                            } else {
                                Err(Failure::VerificationFailed.into())
                            }
                        })
                    },
                )
                .await
            });

            // Wait until the blocking extraction owns the permit inside spawn_blocking.
            entered_rx.await.unwrap();

            // Cancel through the production generation + wake channel.
            service
                .preparation_generation
                .fetch_add(1, Ordering::AcqRel);
            service.wake_scheduler();

            let Err(cancelled) = task.await.unwrap() else {
                panic!("expected cancelled preparation");
            };
            assert_eq!(cancelled.code, Failure::Cancelled);

            // Both the in-process permit and installation lease must remain held while extraction runs.
            assert!(
                service.preparation.try_lock().is_err(),
                "in-process preparation permit released before blocking extraction settled"
            );
            #[cfg(target_os = "macos")]
            assert_eq!(
                super::super::installer::acquire_preparation_in(&dir)
                    .err()
                    .map(|e| e.code),
                Some(Failure::InvalidTransition),
                "installation preparation lease released before blocking extraction settled"
            );

            // Let the blocking extraction settle and confirm both permit and lease release.
            release_tx.send(()).unwrap();
            let reacquired = service.preparation.clone().lock_owned().await;
            #[cfg(target_os = "macos")]
            {
                let lease = super::super::installer::acquire_preparation_in(&dir)
                    .expect("installation preparation lease should release after settlement");
                drop(lease);
            }
            drop(reacquired);
        }
    }

    #[tokio::test]
    async fn prepare_rechecks_stored_automatic_updates_setting_before_reserving_work() {
        let root = crate::test_support::TempDir::new("prepare-recheck-pref");
        let prefs_dir = root.join("updates");
        std::fs::create_dir_all(&prefs_dir).unwrap();
        super::super::persistence::write_preferences(
            &prefs_dir,
            &super::super::persistence::Preferences {
                format_version: 2,
                automatic_updates_enabled: false,
                channel: super::super::UpdateChannel::Stable,
                rollout_bucket: 0,
            },
        )
        .unwrap();

        let service = super::super::tests::service_for_test();
        let candidate = Candidate {
            release_id: "rel-2.0.0".into(),
            version: "2.0.0".into(),
            channel: super::super::UpdateChannel::Stable,
            platform: "macos-aarch64".into(),
            signing_generation: 1,
            artifact_url: "https://updates.example/rel-2.0.0.tar.gz".into(),
            artifact_signature: "sig".into(),
            notes: None,
            rollout_eligibility: super::super::RolloutEligibility::Eligible,
        };
        let mut inner = service.inner.lock().await;
        inner.state.automatic_updates_enabled = true;
        inner.state.install_source = super::super::InstallSource::DirectDownload;
        inner.state.candidate = Some(candidate.clone());

        // Automatic preparation skips when stored preferences were disabled after automatic().
        let reserved =
            reserve_preparation_in(&mut inner, &candidate.release_id, false, true, Some(&prefs_dir))
                .expect("automatic skip is not an error");
        assert!(reserved.is_none());
        assert_eq!(inner.state.installation, Installation::None);

        // Control: explicit manual download still reserves work even when automatic updates are off.
        let reserved_manual =
            reserve_preparation_in(&mut inner, &candidate.release_id, true, true, Some(&prefs_dir))
                .expect("manual download reserves work");
        assert_eq!(
            reserved_manual.as_ref().map(|c| c.release_id.as_str()),
            Some("rel-2.0.0")
        );
        assert_eq!(inner.state.installation, Installation::Downloading);
    }
}
