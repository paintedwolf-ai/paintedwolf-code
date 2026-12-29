//! Streams archives between a picker-granted file and the authenticated local engine.

pub(crate) mod journal;

use std::path::Path;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use serde::Serialize;
use sha2::{Digest, Sha256};
use tauri::{Emitter, Manager};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::sync::Notify;

use crate::files::picked_file::{self, GrantMode};
use crate::sidecar::SidecarState;

fn archive_limit() -> u64 {
    static LIMIT: std::sync::LazyLock<u64> = std::sync::LazyLock::new(|| {
        let limits: serde_json::Value = serde_json::from_str(include_str!(
            "../../../lycaon/internal/backup/archive-limits.json"
        ))
        .expect("embedded backup limits");
        limits["compressed_bytes"]
            .as_u64()
            .filter(|value| *value > 0)
            .expect("positive archive limit")
    });
    *LIMIT
}

fn archive_limit_error() -> String {
    format!(
        "Choose a backup archive no larger than {} GiB",
        archive_limit() / (1 << 30)
    )
}
const BUFFER_BYTES: usize = 64 << 10;
const MAX_RESPONSE_BYTES: usize = 64 << 10;
const BACKUP_DOWNLOAD_TIMEOUT: Duration = Duration::from_secs(30 * 60);

#[derive(Default)]
pub struct BackupTransferState(Mutex<Option<Arc<Operation>>>);

struct ActiveTransfer<'a> {
    state: &'a BackupTransferState,
}

impl Drop for ActiveTransfer<'_> {
    fn drop(&mut self) {
        *self.state.0.lock().unwrap() = None;
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum CancelState {
    Open,
    Cancelled,
    Closed,
}

struct Operation {
    id: String,
    window_label: String,
    cancel: Notify,
    cancel_state: Mutex<CancelState>,
}

impl Operation {
    fn new(id: String, window_label: String) -> Self {
        Self {
            id,
            window_label,
            cancel: Notify::new(),
            cancel_state: Mutex::new(CancelState::Open),
        }
    }

    fn is_cancellable(&self) -> bool {
        *self.cancel_state.lock().unwrap() == CancelState::Open
    }

    fn is_cancelled(&self) -> bool {
        *self.cancel_state.lock().unwrap() == CancelState::Cancelled
    }

    fn request_cancel(&self) -> bool {
        let mut state = self.cancel_state.lock().unwrap();
        if *state != CancelState::Open {
            return false;
        }
        *state = CancelState::Cancelled;
        drop(state);
        self.cancel.notify_one();
        true
    }

    fn close_cancel_window(&self) -> bool {
        let mut state = self.cancel_state.lock().unwrap();
        if *state != CancelState::Open {
            return false;
        }
        *state = CancelState::Closed;
        true
    }
}

#[derive(Clone, Serialize)]
pub struct TransferProgress {
    id: String,
    phase: &'static str,
    bytes: u64,
    total: Option<u64>,
    cancellable: bool,
}

fn progress(
    window: &tauri::WebviewWindow,
    op: &Operation,
    phase: &'static str,
    bytes: u64,
    total: Option<u64>,
) {
    let _ = window.emit(
        "backup-transfer-progress",
        TransferProgress {
            id: op.id.clone(),
            phase,
            bytes,
            total,
            cancellable: op.is_cancellable(),
        },
    );
}

fn cancel_operation(op: &Operation) -> bool {
    op.request_cancel()
}

#[tauri::command]
pub fn cancel_backup_transfer(
    window: tauri::WebviewWindow,
    state: tauri::State<'_, BackupTransferState>,
    id: String,
) -> bool {
    let guard = state.0.lock().unwrap();
    let Some(op) = guard
        .as_ref()
        .filter(|op| op.id == id && op.window_label == window.label())
    else {
        return false;
    };
    cancel_operation(op)
}

async fn run_cancellable<F>(op: &Operation, work: F) -> Result<serde_json::Value, String>
where
    F: std::future::Future<Output = Result<serde_json::Value, String>>,
{
    tokio::pin!(work);
    tokio::select! {
        biased;
        _ = async {
            loop {
                let notified = op.cancel.notified();
                tokio::pin!(notified);
                notified.as_mut().enable();
                if op.is_cancelled() {
                    return;
                }
                notified.await;
            }
        } => Ok(serde_json::json!({"cancelled": true})),
        result = &mut work => {
            if op.is_cancelled() {
                Ok(serde_json::json!({"cancelled": true}))
            } else {
                result
            }
        }
    }
}

#[tauri::command]
pub async fn transfer_backup(
    window: tauri::WebviewWindow,
    state: tauri::State<'_, BackupTransferState>,
    id: String,
    grant: String,
    restore: bool,
) -> Result<serde_json::Value, String> {
    if id.len() > 128 || id.is_empty() {
        return Err("Invalid backup operation".into());
    }
    let op = Arc::new(Operation::new(id, window.label().to_string()));
    {
        let mut active = state.0.lock().unwrap();
        if active.is_some() {
            return Err("Another backup or restore is running".into());
        }
        *active = Some(op.clone());
    }
    let _active = ActiveTransfer { state: &state };
    run_cancellable(&op, transfer(&window, &op, grant, restore)).await
}

async fn transfer(
    window: &tauri::WebviewWindow,
    op: &Arc<Operation>,
    grant: String,
    restore: bool,
) -> Result<serde_json::Value, String> {
    let path = picked_file::redeem(
        &grant,
        if restore {
            GrantMode::Read
        } else {
            GrantMode::Write
        },
    )?;
    let info = crate::sidecar::commands::ipc_sidecar_info(
        window.app_handle().clone(),
        window.state::<SidecarState>(),
    )
    .await?
    .ok_or("The engine is unavailable")?;
    let client = transfer_client()?;
    let url = format!(
        "http://127.0.0.1:{}/v1/backup{}",
        info.port,
        if restore { "/restore" } else { "" }
    );
    if restore {
        upload(window, op, &client, &url, &info.api_token, &path).await
    } else {
        download(window, op, &client, &url, &info.api_token, &path).await
    }
}

fn transfer_client() -> Result<reqwest::Client, String> {
    crate::http_transport::client_builder()
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none())
        .connect_timeout(Duration::from_secs(10))
        .build()
        .map_err(|e| e.to_string())
}

async fn response_json(mut response: reqwest::Response) -> Result<serde_json::Value, String> {
    let success = response.status().is_success();
    let mut bytes = Vec::new();
    while let Some(chunk) = response.chunk().await.map_err(|e| e.to_string())? {
        if bytes.len() + chunk.len() > MAX_RESPONSE_BYTES {
            return Err("Engine response exceeds its limit".into());
        }
        bytes.extend_from_slice(&chunk);
    }
    let value: serde_json::Value =
        serde_json::from_slice(&bytes).map_err(|_| "Invalid engine response")?;
    if !success {
        return Err(value
            .get("message")
            .and_then(|v| v.as_str())
            .unwrap_or("Backup operation failed")
            .to_string());
    }
    Ok(value)
}

async fn upload(
    window: &tauri::WebviewWindow,
    op: &Arc<Operation>,
    client: &reqwest::Client,
    url: &str,
    token: &str,
    path: &Path,
) -> Result<serde_json::Value, String> {
    let file = tokio::fs::File::open(path)
        .await
        .map_err(|e| e.to_string())?;
    let metadata = file.metadata().await.map_err(|e| e.to_string())?;
    let total = metadata.len();
    if !metadata.is_file() || total == 0 || total > archive_limit() {
        return Err(archive_limit_error());
    }
    progress(window, op, "uploading", 0, Some(total));
    let window_copy = window.clone();
    let op_copy = op.clone();
    let stream = futures_util::stream::try_unfold(
        (file, 0u64, Instant::now()),
        move |(mut file, sent, mut last)| {
            let window = window_copy.clone();
            let op = op_copy.clone();
            async move {
                if sent == total {
                    return Ok::<_, std::io::Error>(None);
                }
                let mut buffer = vec![0; BUFFER_BYTES.min((total - sent) as usize)];
                let n = file.read(&mut buffer).await?;
                if n == 0 {
                    return Err(std::io::Error::new(
                        std::io::ErrorKind::UnexpectedEof,
                        "Backup file changed during upload",
                    ));
                }
                buffer.truncate(n);
                let sent = sent + n as u64;
                if sent == total {
                    if !op.close_cancel_window() {
                        return Err(std::io::Error::new(
                            std::io::ErrorKind::Interrupted,
                            "Backup upload cancelled",
                        ));
                    }
                    progress(&window, &op, "validating", sent, Some(total));
                } else if last.elapsed() >= Duration::from_millis(150) {
                    progress(&window, &op, "uploading", sent, Some(total));
                    last = Instant::now();
                }
                Ok(Some((buffer, (file, sent, last))))
            }
        },
    );
    let response = client
        .post(url)
        .bearer_auth(token)
        .header("Content-Type", "application/zip")
        .header("Content-Length", total)
        .body(reqwest::Body::wrap_stream(stream))
        .send()
        .await
        .map_err(|e| e.to_string())?;
    response_json(response).await
}

async fn download(
    window: &tauri::WebviewWindow,
    op: &Operation,
    client: &reqwest::Client,
    url: &str,
    token: &str,
    path: &Path,
) -> Result<serde_json::Value, String> {
    progress(window, op, "preparing", 0, None);
    let config = crate::config_dir::host_config_dir()?;
    download_archive_with_policy(
        client,
        url,
        token,
        path,
        &config,
        tokio::time::Instant::now() + BACKUP_DOWNLOAD_TIMEOUT,
        crate::http_transport::retry::RetryPolicy::default(),
        |phase, bytes, total| {
            if phase == "saving" && !op.close_cancel_window() {
                return false;
            }
            progress(window, op, phase, bytes, total);
            true
        },
    )
    .await
    .map_err(|e| e.to_string())
}

#[derive(Debug)]
enum ReceiveArchiveError {
    SizeLimitExceeded,
    MissingDigest,
    InvalidDestination,
    Incomplete,
    IntegrityMismatch,
    Message(String),
}

impl std::fmt::Display for ReceiveArchiveError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::SizeLimitExceeded => f.write_str(&archive_limit_error()),
            Self::MissingDigest => {
                f.write_str("The engine did not provide a backup integrity digest")
            }
            Self::InvalidDestination => f.write_str("Invalid backup destination"),
            Self::Incomplete => f.write_str("Backup download was incomplete"),
            Self::IntegrityMismatch => f.write_str("Backup download failed its integrity check"),
            Self::Message(msg) => f.write_str(msg),
        }
    }
}

async fn download_archive_with_policy(
    client: &reqwest::Client,
    url: &str,
    token: &str,
    path: &Path,
    config: &Path,
    deadline: tokio::time::Instant,
    policy: crate::http_transport::retry::RetryPolicy,
    report: impl FnMut(&'static str, u64, Option<u64>) -> bool,
) -> Result<serde_json::Value, String> {
    use crate::http_transport::retry::{
        is_transient_reqwest_error, is_transient_status, parse_retry_after, run_with_retry,
        AttemptError,
    };

    let report = std::sync::Mutex::new(report);
    tokio::time::timeout_at(
        deadline,
        run_with_retry(
            policy,
            deadline,
            || false,
            || "Backup download cancelled".to_string(),
            |_| async {
                let response = match client.get(url).bearer_auth(token).send().await {
                    Ok(response) => response,
                    Err(error) => {
                        let transient = is_transient_reqwest_error(&error);
                        return Err(if transient {
                            AttemptError::transient(error.to_string())
                        } else {
                            AttemptError::permanent(error.to_string())
                        });
                    }
                };
                let status = response.status();
                if !status.is_success() {
                    let retry_after =
                        parse_retry_after(response.headers(), std::time::SystemTime::now());
                    let transient = is_transient_status(status);
                    let message = match response_json(response).await {
                        Err(message) => message,
                        Ok(_) => format!("Backup operation failed (HTTP {status})"),
                    };
                    return Err(if transient {
                        AttemptError::transient_with_retry_after(message, retry_after)
                    } else {
                        AttemptError::permanent(message)
                    });
                }
                receive_archive_attempt(response, path, config, |phase, bytes, total| {
                    let mut report = report
                        .lock()
                        .unwrap_or_else(|poisoned| poisoned.into_inner());
                    report(phase, bytes, total)
                })
                .await
                .map_err(|err| match err {
                    AttemptError::Transient { error, retry_after } => AttemptError::Transient {
                        error: error.to_string(),
                        retry_after,
                    },
                    AttemptError::Permanent(error) => AttemptError::Permanent(error.to_string()),
                })
            },
        ),
    )
    .await
    .map_err(|_| "Backup download did not finish in time".to_string())?
}

#[cfg_attr(not(test), allow(dead_code))]
async fn receive_archive(
    response: reqwest::Response,
    path: &Path,
    config: &Path,
    mut report: impl FnMut(&'static str, u64, Option<u64>),
) -> Result<serde_json::Value, ReceiveArchiveError> {
    receive_archive_attempt(response, path, config, |phase, bytes, total| {
        report(phase, bytes, total);
        true
    })
    .await
    .map_err(crate::http_transport::retry::AttemptError::into_inner)
}

async fn receive_archive_attempt(
    mut response: reqwest::Response,
    path: &Path,
    config: &Path,
    mut report: impl FnMut(&'static str, u64, Option<u64>) -> bool,
) -> Result<serde_json::Value, crate::http_transport::retry::AttemptError<ReceiveArchiveError>> {
    use crate::http_transport::retry::{is_transient_reqwest_error, AttemptError};

    let total = response.content_length();
    if total.is_some_and(|n| n > archive_limit()) {
        return Err(AttemptError::permanent(
            ReceiveArchiveError::SizeLimitExceeded,
        ));
    }
    let expected_digest = response
        .headers()
        .get("X-Backup-SHA256")
        .and_then(|value| value.to_str().ok())
        .filter(|value| value.len() == 64 && value.bytes().all(|b| b.is_ascii_hexdigit()))
        .ok_or_else(|| AttemptError::permanent(ReceiveArchiveError::MissingDigest))?
        .to_ascii_lowercase();
    let mut digest = Sha256::new();
    let parent = path
        .parent()
        .ok_or_else(|| AttemptError::permanent(ReceiveArchiveError::InvalidDestination))?;
    let (temporary, opened) =
        crate::backup_transfer::journal::TemporaryArchive::create(config, parent)
            .map_err(|error| AttemptError::permanent(ReceiveArchiveError::Message(error.to_string())))?;
    let mut file = tokio::fs::File::from_std(opened);
    let mut received = 0;
    let mut last = Instant::now();
    while let Some(chunk) = match response.chunk().await {
        Ok(chunk) => chunk,
        Err(error) => {
            let transient = is_transient_reqwest_error(&error);
            let err = ReceiveArchiveError::Message(error.to_string());
            return Err(if transient {
                AttemptError::transient(err)
            } else {
                AttemptError::permanent(err)
            });
        }
    } {
        received += chunk.len() as u64;
        if received > archive_limit() {
            return Err(AttemptError::permanent(
                ReceiveArchiveError::SizeLimitExceeded,
            ));
        }
        file.write_all(&chunk)
            .await
            .map_err(|e| AttemptError::permanent(ReceiveArchiveError::Message(e.to_string())))?;
        digest.update(&chunk);
        if last.elapsed() >= Duration::from_millis(150) {
            let _ = report("downloading", received, total);
            last = Instant::now();
        }
    }
    if total.is_some_and(|n| received < n) {
        return Err(AttemptError::transient(ReceiveArchiveError::Incomplete));
    }
    if total.is_some_and(|n| received > n) {
        return Err(AttemptError::permanent(ReceiveArchiveError::Incomplete));
    }
    if hex::encode(digest.finalize()) != expected_digest {
        return Err(AttemptError::permanent(
            ReceiveArchiveError::IntegrityMismatch,
        ));
    }
    file.sync_all()
        .await
        .map_err(|e| AttemptError::permanent(ReceiveArchiveError::Message(e.to_string())))?;
    drop(file);
    if !report("saving", received, total) {
        return Err(AttemptError::permanent(ReceiveArchiveError::Message(
            "Backup download cancelled".into(),
        )));
    }
    crate::atomic_file::replace(temporary.path(), path, true)
        .map_err(|e| AttemptError::permanent(ReceiveArchiveError::Message(e.to_string())))?;
    Ok(serde_json::json!({"saved": true}))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::{Read, Write};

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
        receive_archive(response, &target, &dir, |phase, count, _| {
            if phase == "saving" {
                assert_eq!(count, length);
                assert_eq!(
                    std::fs::read(&target).expect("old backup before commit"),
                    b"previous"
                );
            }
        })
        .await
        .expect("scale save");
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
                "sha256": expected, "integrity_verified": true, "old_destination_preserved_until_commit": true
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
        receive_archive(response, &target, &dir, |phase, count, total| {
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
    async fn interrupted_download_keeps_previous_file() {
        let dir = crate::test_support::TempDir::new("backup-truncated");
        let target = dir.join("backup.zip");
        std::fs::write(&target, b"previous").expect("seed previous");
        let response = response(1024, vec![0; 17], None).await;
        receive_archive(response, &target, &dir, |_, _, _| {})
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
            receive_archive(response, &target, &dir, |_, _, _| {})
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
        let mut receiving = Box::pin(receive_archive(response, &target, &dir, |_, _, _| {}));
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
        receive_archive(response, &dir.join("backup.zip"), &dir, |_, _, _| {})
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
            &target,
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
            &target,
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
            &target,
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
        let res_before = tokio::time::timeout(
            Duration::from_secs(1),
            run_cancellable(&op_before, std::future::pending()),
        )
        .await
        .expect("cancel issued before wait must not hang");
        assert_eq!(res_before, Ok(serde_json::json!({"cancelled": true})));

        // Cancel issued after run_cancellable begins polling a never-ending transfer must wake immediately.
        let op_during = Arc::new(Operation::new("op-during".into(), "main".into()));
        let op_task = op_during.clone();
        let handle = tokio::spawn(async move {
            run_cancellable(&op_task, std::future::pending()).await
        });
        tokio::task::yield_now().await;
        assert!(cancel_operation(&op_during));
        let res_during = tokio::time::timeout(Duration::from_secs(1), handle)
            .await
            .expect("cancel issued during wait must not hang")
            .expect("task join");
        assert_eq!(res_during, Ok(serde_json::json!({"cancelled": true})));
    }
}
