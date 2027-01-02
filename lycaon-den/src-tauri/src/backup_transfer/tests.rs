use super::*;
use std::io::{Read, Write};

fn chosen(path: &Path) -> SaveTarget {
    SaveTarget::observe(path).expect("choose destination")
}

#[tokio::test]
async fn reports_the_engine_error_envelope_message() {
    let listener = std::net::TcpListener::bind("127.0.0.1:0").expect("error listener");
    let address = listener.local_addr().expect("error address");
    let sender = std::thread::spawn(move || {
        let (mut socket, _) = listener.accept().expect("error connection");
        let mut request = [0u8; 4096];
        socket.read(&mut request).expect("error request");
        let body = br#"{"code":"backup_incompatible","message":"Archive schema does not match this app."}"#;
        write!(socket, "HTTP/1.1 409 Conflict\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n", body.len()).expect("error headers");
        socket.write_all(body).expect("error body");
    });
    let response = transfer_client()
        .expect("error client")
        .get(format!("http://{address}/restore"))
        .send()
        .await
        .expect("error response");
    assert_eq!(
        response_json(response).await.expect_err("restore refused"),
        "Archive schema does not match this app."
    );
    sender.join().expect("error sender");
}

#[tokio::test]
async fn generated_large_transfer_has_bounded_buffers_and_verified_bytes() {
    let length = std::env::var("PW_BACKUP_TRANSFER_STRESS_BYTES")
        .map(|value| value.parse::<u64>().expect("stress byte count"))
        .unwrap_or(8 << 20);
    assert!(length > 0 && length <= archive_limit());
    let dir = crate::test_support::TempDir::new("backup-scale");
    let target = dir.join("backup.zip");
    std::fs::write(&target, b"previous").expect("previous backup");
    let mut block = vec![0u8; BUFFER_BYTES];
    let mut state = 0xa17d_8f20_d497_730bu64;
    for byte in &mut block {
        state ^= state << 13;
        state ^= state >> 7;
        state ^= state << 17;
        *byte = state as u8;
    }
    let mut hash = Sha256::new();
    let mut remaining = length;
    while remaining > 0 {
        let count = remaining.min(block.len() as u64) as usize;
        hash.update(&block[..count]);
        remaining -= count as u64;
    }
    let expected = hex::encode(hash.finalize());
    let listener = std::net::TcpListener::bind("127.0.0.1:0").expect("scale listener");
    let address = listener.local_addr().expect("scale address");
    let digest_header = expected.clone();
    let sender = std::thread::spawn(move || {
        let (mut socket, _) = listener.accept().expect("scale accept");
        let mut request = [0u8; 4096];
        socket.read(&mut request).expect("scale request");
        write!(socket, "HTTP/1.1 200 OK\r\nContent-Length: {length}\r\nX-Backup-SHA256: {digest_header}\r\nConnection: close\r\n\r\n").expect("scale headers");
        let mut remaining = length;
        while remaining > 0 {
            let count = remaining.min(block.len() as u64) as usize;
            socket.write_all(&block[..count]).expect("scale body");
            remaining -= count as u64;
        }
    });
    let started = Instant::now();
    let response = transfer_client()
        .expect("scale client")
        .get(format!("http://{address}/archive"))
        .send()
        .await
        .expect("scale response");
    let mut observed_saving = false;
    receive_archive(response, &chosen(&target), &dir, |phase, count, _| {
        if phase == "saving" {
            assert_eq!(count, length);
            assert_eq!(
                std::fs::read(&target).expect("old backup before commit"),
                b"previous"
            );
            observed_saving = true;
        }
    })
    .await
    .expect("scale save");
    assert!(
        observed_saving,
        "saving phase must be observed while the previous destination file is still intact"
    );
    sender.join().expect("scale sender");
    assert_eq!(
        std::fs::metadata(&target).expect("saved metadata").len(),
        length
    );
    let mut file = std::fs::File::open(&target).expect("saved archive");
    let mut digest = Sha256::new();
    let mut buffer = [0u8; BUFFER_BYTES];
    loop {
        let count = file.read(&mut buffer).expect("verify bytes");
        if count == 0 {
            break;
        }
        digest.update(&buffer[..count]);
    }
    assert_eq!(hex::encode(digest.finalize()), expected);
    assert_eq!(
        std::fs::read_dir(&dir).expect("no temporary files").count(),
        2
    );
    if let Ok(report) = std::env::var("PW_BACKUP_TRANSFER_REPORT") {
        let mut usage: libc::rusage = unsafe { std::mem::zeroed() };
        assert_eq!(unsafe { libc::getrusage(libc::RUSAGE_SELF, &mut usage) }, 0);
        let peak_bytes = if cfg!(target_os = "macos") {
            usage.ru_maxrss as u64
        } else {
            usage.ru_maxrss as u64 * 1024
        };
        std::fs::write(report, serde_json::to_vec_pretty(&serde_json::json!({
            "bytes": length, "seconds_including_readback": started.elapsed().as_secs_f64(),
            "process_peak_resident_bytes": peak_bytes, "fixture_buffer_bytes": BUFFER_BYTES,
            "sha256": expected, "integrity_verified": true, "old_destination_preserved_until_commit": observed_saving
        })).expect("serialize report")).expect("write measurement");
        if length >= 1 << 30 {
            assert!(
                peak_bytes < 512 << 20,
                "large transfer used {peak_bytes} resident bytes"
            );
        }
    }
}

/// Serves body after the headers; with a hold, only once the hold is released or dropped.
fn server(length: u64, body: Vec<u8>, hold: Option<std::sync::mpsc::Receiver<()>>) -> String {
    let digest = hex::encode(Sha256::digest(&body));
    server_with_digest(length, body, hold, digest)
}

fn server_with_digest(
    length: u64,
    body: Vec<u8>,
    hold: Option<std::sync::mpsc::Receiver<()>>,
    digest: String,
) -> String {
    let listener = std::net::TcpListener::bind("127.0.0.1:0").expect("bind fixture");
    let address = listener.local_addr().expect("fixture address");
    std::thread::spawn(move || {
        let (mut socket, _) = listener.accept().expect("accept fixture");
        let mut request = [0u8; 4096];
        let _ = socket.read(&mut request);
        let _ = write!(
            socket,
            "HTTP/1.1 200 OK\r\nContent-Length: {length}\r\nX-Backup-SHA256: {digest}\r\nConnection: close\r\n\r\n"
        );
        if let Some(hold) = hold {
            let _ = hold.recv();
        }
        for chunk in body.chunks(BUFFER_BYTES) {
            if socket.write_all(chunk).is_err() {
                break;
            }
        }
    });
    format!("http://{address}/archive")
}

async fn response(
    length: u64,
    body: Vec<u8>,
    hold: Option<std::sync::mpsc::Receiver<()>>,
) -> reqwest::Response {
    transfer_client()
        .expect("fixture client")
        .get(server(length, body, hold))
        .send()
        .await
        .expect("fixture response")
}

#[tokio::test]
async fn streamed_archive_replaces_destination_only_when_complete() {
    let dir = crate::test_support::TempDir::new("backup-stream");
    let target = dir.join("backup.zip");
    std::fs::write(&target, b"previous").expect("seed previous");
    let body = vec![0x5a; 4 << 20];
    let response = response(body.len() as u64, body.clone(), None).await;
    let mut saved = false;
    receive_archive(response, &chosen(&target), &dir, |phase, count, total| {
        if phase == "saving" {
            assert_eq!(count, body.len() as u64);
            assert_eq!(total, Some(count));
            assert_eq!(
                std::fs::read(&target).expect("prior still present"),
                b"previous"
            );
            saved = true;
        }
    })
    .await
    .expect("save archive");
    assert!(saved);
    assert_eq!(std::fs::read(&target).expect("complete archive"), body);
    assert_eq!(std::fs::read_dir(&dir).expect("directory").count(), 2);
}

#[tokio::test]
async fn finished_download_keeps_a_file_created_after_the_choice() {
    let dir = crate::test_support::TempDir::new("backup-new-name-taken");
    let target = dir.join("backup.zip");
    let response = response(17, vec![1; 17], None).await;
    receive_archive(response, &chosen(&target), &dir, |phase, _, _| {
        if phase == "saving" {
            std::fs::write(&target, b"another program").expect("take the name");
        }
    })
    .await
    .expect_err("nobody agreed to replace this file");
    assert_eq!(std::fs::read(&target).expect("kept"), b"another program");
    assert_eq!(std::fs::read_dir(&dir).expect("directory").count(), 2);
}

#[tokio::test]
async fn interrupted_download_keeps_previous_file() {
    let dir = crate::test_support::TempDir::new("backup-truncated");
    let target = dir.join("backup.zip");
    std::fs::write(&target, b"previous").expect("seed previous");
    let response = response(1024, vec![0; 17], None).await;
    receive_archive(response, &chosen(&target), &dir, |_, _, _| {})
        .await
        .expect_err("truncation refused");
    assert_eq!(std::fs::read(&target).expect("prior intact"), b"previous");
    assert_eq!(std::fs::read_dir(&dir).expect("directory").count(), 2);
}

#[tokio::test]
async fn corrupt_complete_download_keeps_previous_file() {
    let dir = crate::test_support::TempDir::new("backup-integrity");
    let target = dir.join("backup.zip");
    std::fs::write(&target, b"previous").expect("seed previous");
    let response = transfer_client()
        .expect("integrity client")
        .get(server_with_digest(
            17,
            vec![1; 17],
            None,
            "0".repeat(64),
        ))
        .send()
        .await
        .expect("integrity response");
    assert!(matches!(
        receive_archive(response, &chosen(&target), &dir, |_, _, _| {})
            .await
            .expect_err("digest mismatch"),
        ReceiveArchiveError::IntegrityMismatch
    ));
    assert_eq!(std::fs::read(&target).expect("prior intact"), b"previous");
    assert_eq!(std::fs::read_dir(&dir).expect("directory").count(), 2);
}

#[tokio::test]
async fn cancelled_download_removes_partial_file() {
    let dir = crate::test_support::TempDir::new("backup-cancelled");
    let target = dir.join("backup.zip");
    std::fs::write(&target, b"previous").expect("seed previous");
    let (release, hold) = std::sync::mpsc::channel();
    let response = response(1024, vec![0; 1024], Some(hold)).await;
    let destination = chosen(&target);
    let mut receiving = Box::pin(receive_archive(response, &destination, &dir, |_, _, _| {}));
    // The body is held, so the download is in flight once its partial file exists.
    let partial = async {
        while !std::fs::read_dir(&dir).expect("directory").any(|entry| {
            let name = entry.expect("entry").file_name();
            let name = name.to_string_lossy();
            name.starts_with(".backup-") && name.ends_with(".tmp")
        }) {
            tokio::time::sleep(Duration::from_millis(5)).await;
        }
    };
    tokio::select! {
        result = &mut receiving => panic!("completed before cancellation: {result:?}"),
        _ = partial => {},
    }
    // Dropping the download is its cancellation.
    drop(receiving);
    drop(release);
    assert_eq!(std::fs::read(&target).expect("prior intact"), b"previous");
    assert_eq!(std::fs::read_dir(&dir).expect("directory").count(), 2);
}

#[tokio::test]
async fn oversized_archive_is_rejected_before_creating_a_file() {
    let dir = crate::test_support::TempDir::new("backup-size");
    let response = response(archive_limit() + 1, vec![], None).await;
    receive_archive(response, &chosen(&dir.join("backup.zip")), &dir, |_, _, _| {})
        .await
        .expect_err("size cap");
    assert_eq!(std::fs::read_dir(&dir).expect("directory").count(), 0);
}

fn fast_policy() -> crate::http_transport::retry::RetryPolicy {
    crate::http_transport::retry::RetryPolicy {
        max_attempts: 4,
        base_delay: Duration::from_millis(5),
        max_delay: Duration::from_millis(20),
        jitter: false,
    }
}

#[tokio::test]
async fn download_retries_503_and_mid_stream_truncation_preserving_bearer_auth() {
    use std::sync::atomic::{AtomicUsize, Ordering};
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    let dir = crate::test_support::TempDir::new("backup-retry-recover");
    let target = dir.join("backup.zip");
    std::fs::write(&target, b"previous").expect("seed previous");
    let body = vec![0x3c; 2048];
    let digest = hex::encode(Sha256::digest(&body));
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let hits = Arc::new(AtomicUsize::new(0));
    let hits_server = hits.clone();
    let body_server = body.clone();
    let server = tokio::spawn(async move {
        for attempt in 1..=3 {
            let (mut socket, _) = listener.accept().await.unwrap();
            hits_server.fetch_add(1, Ordering::SeqCst);
            let mut req = [0u8; 2048];
            let n = socket.read(&mut req).await.unwrap();
            let request_text = String::from_utf8_lossy(&req[..n]);
            assert!(
                request_text.contains("authorization: Bearer secret-token")
                    || request_text.contains("Authorization: Bearer secret-token"),
                "missing bearer token on attempt {attempt}: {request_text}"
            );
            match attempt {
                1 => {
                    let msg = br#"{"message":"Engine busy"}"#;
                    let header = format!(
                        "HTTP/1.1 503 Service Unavailable\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        msg.len()
                    );
                    let _ = socket.write_all(header.as_bytes()).await;
                    let _ = socket.write_all(msg).await;
                }
                2 => {
                    let header = format!(
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nX-Backup-SHA256: {digest}\r\nConnection: close\r\n\r\n",
                        body_server.len()
                    );
                    let _ = socket.write_all(header.as_bytes()).await;
                    let _ = socket.write_all(&body_server[..128]).await;
                }
                _ => {
                    let header = format!(
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nX-Backup-SHA256: {digest}\r\nConnection: close\r\n\r\n",
                        body_server.len()
                    );
                    let _ = socket.write_all(header.as_bytes()).await;
                    let _ = socket.write_all(&body_server).await;
                }
            }
        }
    });
    let client = transfer_client().expect("retry client");
    let result = download_archive_with_policy(
        &client,
        &format!("http://{addr}/v1/backup"),
        "secret-token",
        &chosen(&target),
        &dir,
        tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
        fast_policy(),
        |_, _, _| true,
    )
    .await
    .expect("recovers after 503 and short read");
    assert_eq!(result, serde_json::json!({"saved": true}));
    assert_eq!(hits.load(Ordering::SeqCst), 3);
    assert_eq!(std::fs::read(&target).unwrap(), body);
    assert_eq!(std::fs::read_dir(&dir).unwrap().count(), 2);
    server.await.unwrap();
}

#[tokio::test]
async fn download_fails_fast_on_409_and_checksum_mismatch() {
    use std::sync::atomic::{AtomicUsize, Ordering};
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    // 409 Conflict fails fast on attempt 1.
    let dir = crate::test_support::TempDir::new("backup-409");
    let target = dir.join("backup.zip");
    std::fs::write(&target, b"previous").expect("seed previous");
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let hits = Arc::new(AtomicUsize::new(0));
    let hits_server = hits.clone();
    let server = tokio::spawn(async move {
        if let Ok((mut socket, _)) = listener.accept().await {
            hits_server.fetch_add(1, Ordering::SeqCst);
            let mut req = [0u8; 1024];
            let _ = socket.read(&mut req).await;
            let msg = br#"{"message":"Backup locked"}"#;
            let header = format!(
                "HTTP/1.1 409 Conflict\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                msg.len()
            );
            let _ = socket.write_all(header.as_bytes()).await;
            let _ = socket.write_all(msg).await;
        }
    });
    let client = transfer_client().expect("409 client");
    let err = download_archive_with_policy(
        &client,
        &format!("http://{addr}/v1/backup"),
        "secret-token",
        &chosen(&target),
        &dir,
        tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
        fast_policy(),
        |_, _, _| true,
    )
    .await
    .unwrap_err();
    assert_eq!(err, "Backup locked");
    assert_eq!(hits.load(Ordering::SeqCst), 1);
    assert_eq!(std::fs::read(&target).unwrap(), b"previous");
    server.await.unwrap();

    // Checksum mismatch never retries.
    let dir = crate::test_support::TempDir::new("backup-bad-digest");
    let target = dir.join("backup.zip");
    std::fs::write(&target, b"previous").expect("seed previous");
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let hits = Arc::new(AtomicUsize::new(0));
    let hits_server = hits.clone();
    let server = tokio::spawn(async move {
        if let Ok((mut socket, _)) = listener.accept().await {
            hits_server.fetch_add(1, Ordering::SeqCst);
            let mut req = [0u8; 1024];
            let _ = socket.read(&mut req).await;
            let wrong_digest = "0".repeat(64);
            let header = format!(
                "HTTP/1.1 200 OK\r\nContent-Length: 16\r\nX-Backup-SHA256: {wrong_digest}\r\nConnection: close\r\n\r\n"
            );
            let _ = socket.write_all(header.as_bytes()).await;
            let _ = socket.write_all(&[1u8; 16]).await;
        }
    });
    let client = transfer_client().expect("digest client");
    let err = download_archive_with_policy(
        &client,
        &format!("http://{addr}/v1/backup"),
        "secret-token",
        &chosen(&target),
        &dir,
        tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
        fast_policy(),
        |_, _, _| true,
    )
    .await
    .unwrap_err();
    assert!(err.contains("integrity"));
    assert_eq!(hits.load(Ordering::SeqCst), 1);
    assert_eq!(std::fs::read(&target).unwrap(), b"previous");
    assert_eq!(std::fs::read_dir(&dir).unwrap().count(), 2);
    server.await.unwrap();
}

#[tokio::test]
async fn accepted_cancel_is_not_ignored_when_cancel_window_closes_before_poll() {
    let op = Operation::new("op-race".into(), "main".into());
    assert!(cancel_operation(&op));
    assert!(
        !op.close_cancel_window(),
        "closing cancel window after accepted cancel must fail"
    );
    assert!(
        !cancel_operation(&op),
        "duplicate cancel after accepted cancel must return false"
    );
    let result = run_cancellable(&op, async { Ok(serde_json::json!({"saved": true})) }).await;
    assert_eq!(
        result,
        Ok(serde_json::json!({"cancelled": true})),
        "cancel returned true so transfer must not ignore it"
    );
}

#[tokio::test]
async fn cancel_accepted_before_saving_keeps_the_previous_backup() {
    let dir = crate::test_support::TempDir::new("backup-cancel-saving");
    let target = dir.join("backup.zip");
    std::fs::write(&target, b"previous").expect("seed previous");
    let op = Operation::new("op-saving".into(), "main".into());
    assert!(cancel_operation(&op));
    // Without run_cancellable the finished download itself has to refuse.
    let error = download(
        &op,
        &transfer_client().expect("cancel client"),
        &server(17, vec![1; 17], None),
        "secret-token",
        &chosen(&target),
        &dir,
        |phase, _, _| assert_ne!(phase, "saving", "a cancelled backup reported saving"),
    )
    .await
    .expect_err("cancelled before saving");
    assert_eq!(error, "Backup download cancelled");
    assert_eq!(std::fs::read(&target).expect("prior intact"), b"previous");
    assert_eq!(std::fs::read_dir(&dir).expect("directory").count(), 2);
}

#[tokio::test]
async fn cancel_accepted_before_the_last_chunk_never_completes_the_upload() {
    let dir = crate::test_support::TempDir::new("backup-cancel-upload");
    let archive = dir.join("backup.zip");
    let total = BUFFER_BYTES + 17;
    std::fs::write(&archive, vec![1; total]).expect("archive to restore");
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}/restore", listener.local_addr().unwrap());
    // Answers a complete archive and returns how much of it arrived.
    let engine = tokio::spawn(async move {
        let (mut socket, _) = listener.accept().await.unwrap();
        let mut request = Vec::new();
        let mut buffer = [0u8; 4096];
        loop {
            let count = socket.read(&mut buffer).await.unwrap_or(0);
            request.extend_from_slice(&buffer[..count]);
            let body = request
                .windows(4)
                .position(|bytes| bytes == b"\r\n\r\n")
                .map_or(0, |end| request.len() - end - 4);
            if count == 0 {
                return body;
            }
            if body >= total {
                let _ = socket
                    .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
                    .await;
                return body;
            }
        }
    });
    let op = Arc::new(Operation::new("op-upload".into(), "main".into()));
    assert!(cancel_operation(&op));
    let client = transfer_client().expect("upload client");
    upload(&op, &client, &url, "secret-token", &archive, |_, _, _| {})
        .await
        .expect_err("cancelled before the last chunk");
    drop(client);
    let received = engine.await.expect("engine");
    assert!(received < total, "the engine received the whole archive");
}

#[tokio::test]
async fn cancel_after_window_closes_returns_false_and_allows_completion() {
    let op = Operation::new("op-closed".into(), "main".into());
    assert!(op.close_cancel_window());
    assert!(!op.is_cancellable());
    assert!(!cancel_operation(&op));
    let result = run_cancellable(&op, async { Ok(serde_json::json!({"saved": true})) }).await;
    assert_eq!(result, Ok(serde_json::json!({"saved": true})));
}

#[tokio::test]
async fn cancel_in_gap_before_wait_cancels_never_ending_transfer() {
    // Cancel issued before run_cancellable registers its waiter must still wake immediately.
    let op_before = Arc::new(Operation::new("op-before".into(), "main".into()));
    assert!(cancel_operation(&op_before));
    let res_before = run_cancellable(&op_before, std::future::pending()).await;
    assert_eq!(res_before, Ok(serde_json::json!({"cancelled": true})));

    // Cancel issued after run_cancellable begins polling a never-ending transfer must wake immediately.
    let op_during = Arc::new(Operation::new("op-during".into(), "main".into()));
    let op_task = op_during.clone();
    let handle = tokio::spawn(async move {
        run_cancellable(&op_task, std::future::pending()).await
    });
    tokio::task::yield_now().await;
    assert!(cancel_operation(&op_during));
    let res_during = handle.await.expect("task join");
    assert_eq!(res_during, Ok(serde_json::json!({"cancelled": true})));
}
