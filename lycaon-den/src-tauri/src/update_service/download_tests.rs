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
