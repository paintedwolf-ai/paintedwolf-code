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

use crate::files::picked_file::{self, GrantMode, SaveTarget};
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
    let target = picked_file::redeem(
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
    let report = {
        let window = window.clone();
        let op = op.clone();
        move |phase: &'static str, bytes: u64, total: Option<u64>| {
            progress(&window, &op, phase, bytes, total);
        }
    };
    if restore {
        upload(op, &client, &url, &info.api_token, target.path(), report).await
    } else {
        let config = crate::config_dir::host_config_dir()?;
        download(op, &client, &url, &info.api_token, &target, &config, report).await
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
        let said: Vec<&str> = ["message", "suggested_action"]
            .iter()
            .filter_map(|field| value.get(field)?.as_str())
            .filter(|text| !text.is_empty())
            .collect();
        return Err(if said.is_empty() {
            "Backup operation failed".into()
        } else {
            said.join(" ")
        });
    }
    Ok(value)
}

async fn upload(
    op: &Arc<Operation>,
    client: &reqwest::Client,
    url: &str,
    token: &str,
    path: &Path,
    report: impl Fn(&'static str, u64, Option<u64>) + Clone + Send + Sync + 'static,
) -> Result<serde_json::Value, String> {
    let file = tokio::fs::File::open(path)
        .await
        .map_err(|e| e.to_string())?;
    let metadata = file.metadata().await.map_err(|e| e.to_string())?;
    let total = metadata.len();
    if !metadata.is_file() || total == 0 || total > archive_limit() {
        return Err(archive_limit_error());
    }
    report("uploading", 0, Some(total));
    let op_copy = op.clone();
    let stream = futures_util::stream::try_unfold(
        (file, 0u64, Instant::now()),
        move |(mut file, sent, mut last)| {
            let report = report.clone();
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
                    report("validating", sent, Some(total));
                } else if last.elapsed() >= Duration::from_millis(150) {
                    report("uploading", sent, Some(total));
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
    op: &Operation,
    client: &reqwest::Client,
    url: &str,
    token: &str,
    target: &SaveTarget,
    config: &Path,
    report: impl Fn(&'static str, u64, Option<u64>),
) -> Result<serde_json::Value, String> {
    report("preparing", 0, None);
    download_archive_with_policy(
        client,
        url,
        token,
        target,
        config,
        tokio::time::Instant::now() + BACKUP_DOWNLOAD_TIMEOUT,
        crate::http_transport::retry::RetryPolicy::default(),
        |phase, bytes, total| {
            if phase == "saving" && !op.close_cancel_window() {
                return false;
            }
            report(phase, bytes, total);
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
    target: &SaveTarget,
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
                receive_archive_attempt(response, target, config, |phase, bytes, total| {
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
    target: &SaveTarget,
    config: &Path,
    mut report: impl FnMut(&'static str, u64, Option<u64>),
) -> Result<serde_json::Value, ReceiveArchiveError> {
    receive_archive_attempt(response, target, config, |phase, bytes, total| {
        report(phase, bytes, total);
        true
    })
    .await
    .map_err(crate::http_transport::retry::AttemptError::into_inner)
}

async fn receive_archive_attempt(
    mut response: reqwest::Response,
    target: &SaveTarget,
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
    let parent = target
        .path()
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
    target
        .publish(temporary.path())
        .map_err(|e| AttemptError::permanent(ReceiveArchiveError::Message(e.to_string())))?;
    Ok(serde_json::json!({"saved": true}))
}

#[cfg(test)]
mod tests;
