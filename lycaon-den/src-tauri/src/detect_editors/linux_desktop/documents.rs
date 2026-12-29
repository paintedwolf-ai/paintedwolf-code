//! Exact-document grants for an explicitly selected external Flatpak editor.
//!
//! The document portal identifies its caller through `/proc/<pid>/root`, which
//! the non-dumpable release shell does not expose, so the shell never calls it.
//! The launcher's own `flatpak document-export` runs as a fresh executable,
//! which the portal can identify, and grants the app exactly one file or
//! folder for the session.

use std::ffi::OsString;
use std::io::Read;
use std::os::unix::ffi::OsStringExt;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::time::{Duration, Instant};

const TIMEOUT: Duration = Duration::from_secs(5);
const OUTPUT_LIMIT: usize = 8192;

/// A unique, session-only export. A launch failure removes the unused grant;
/// a successful launch retains it.
pub(crate) struct Export {
    pub(crate) path: PathBuf,
    flatpak: PathBuf,
    id: String,
    retained: bool,
}

impl Export {
    pub(crate) fn retain(mut self) {
        self.retained = true;
    }
}

impl Drop for Export {
    fn drop(&mut self) {
        if !self.retained {
            let mut command = Command::new(&self.flatpak);
            command.args(["document-unexport", "--doc-id", &self.id]);
            let _ = run(command, TIMEOUT);
        }
    }
}

#[derive(Debug, PartialEq, Eq)]
pub(crate) enum DocumentExportError {
    InvalidPath,
    Refused { stderr: String },
    TimedOut,
    Unavailable(String),
    InvalidOutput(String),
}

impl std::fmt::Display for DocumentExportError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::InvalidPath => f.write_str("The editor file has no absolute name."),
            Self::Refused { stderr } => {
                write!(f, "The document portal refused editor access: {stderr}")
            }
            Self::TimedOut => f.write_str("The document portal did not answer in time."),
            Self::Unavailable(msg) => write!(f, "Flatpak is unavailable: {msg}"),
            Self::InvalidOutput(msg) => f.write_str(msg),
        }
    }
}

/// Exports `path` to `app` with the same `flatpak` program the desktop entry runs.
pub(crate) fn export(
    flatpak: &Path,
    path: &Path,
    app: &str,
) -> Result<Export, DocumentExportError> {
    export_within(flatpak, path, app, TIMEOUT)
}

fn export_within(
    flatpak: &Path,
    path: &Path,
    app: &str,
    timeout: Duration,
) -> Result<Export, DocumentExportError> {
    if !path.is_absolute() || path.file_name().is_none() {
        return Err(DocumentExportError::InvalidPath);
    }
    let mut command = Command::new(flatpak);
    command
        .args(["document-export", "--unique", "--transient", "--allow-read", "--allow-write"])
        .arg(format!("--app={app}"))
        .arg("--")
        .arg(path);
    let output = run(command, timeout)?;
    if !output.success {
        return Err(DocumentExportError::Refused {
            stderr: String::from_utf8_lossy(&output.stderr).trim().to_owned(),
        });
    }
    let (exported, id) =
        exported_path(output.stdout, path).map_err(DocumentExportError::InvalidOutput)?;
    Ok(Export { path: exported, flatpak: flatpak.to_path_buf(), id, retained: false })
}

struct Output {
    success: bool,
    stdout: Vec<u8>,
    stderr: Vec<u8>,
}

/// Runs `command` to completion, stopping the child it started past `timeout`.
fn run(mut command: Command, timeout: Duration) -> Result<Output, DocumentExportError> {
    if let Some(result) = crate::external_launch::External::new(command.get_program())
        .args(command.get_args()).broker_output(timeout, OUTPUT_LIMIT) {
        let output = result.map_err(|error| match error.kind() {
            std::io::ErrorKind::TimedOut => DocumentExportError::TimedOut,
            _ => DocumentExportError::Unavailable(error.to_string()),
        })?;
        return Ok(Output { success: output.status.success(), stdout: output.stdout, stderr: output.stderr });
    }
    crate::child_credentials::prepare(&mut command);
    let child = command
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|error| DocumentExportError::Unavailable(error.to_string()))?;
    wait_with_pipes(child, timeout, Child::try_wait)
}

fn wait_with_pipes<F>(
    mut child: Child,
    timeout: Duration,
    mut try_wait: F,
) -> Result<Output, DocumentExportError>
where
    F: FnMut(&mut Child) -> std::io::Result<Option<std::process::ExitStatus>>,
{
    let stdout_rx = spawn_bounded_reader(child.stdout.take());
    let stderr_rx = spawn_bounded_reader(child.stderr.take());
    let deadline = Instant::now() + timeout;
    let status = loop {
        match try_wait(&mut child) {
            Ok(Some(status)) => break status,
            Ok(None) => {}
            Err(error) => {
                stop(&mut child);
                return Err(DocumentExportError::Unavailable(error.to_string()));
            }
        }
        if Instant::now() >= deadline {
            stop(&mut child);
            return Err(DocumentExportError::TimedOut);
        }
        std::thread::sleep(Duration::from_millis(10));
    };
    let stdout = recv_reader_until(stdout_rx, deadline)?;
    let stderr = recv_reader_until(stderr_rx, deadline)?;
    Ok(Output {
        success: status.success(),
        stdout,
        stderr,
    })
}

fn stop(child: &mut Child) {
    let _ = child.kill();
    let _ = child.wait();
}

fn spawn_bounded_reader<R: Read + Send + 'static>(
    stream: Option<R>,
) -> Option<std::sync::mpsc::Receiver<Vec<u8>>> {
    stream.map(|stream| {
        let (tx, rx) = std::sync::mpsc::channel();
        std::thread::spawn(move || {
            let _ = tx.send(drain_bounded(stream));
        });
        rx
    })
}

fn recv_reader_until(
    rx: Option<std::sync::mpsc::Receiver<Vec<u8>>>,
    deadline: Instant,
) -> Result<Vec<u8>, DocumentExportError> {
    let Some(rx) = rx else {
        return Ok(Vec::new());
    };
    let remaining = deadline.saturating_duration_since(Instant::now());
    match rx.recv_timeout(remaining) {
        Ok(bytes) => Ok(bytes),
        Err(std::sync::mpsc::RecvTimeoutError::Timeout) => Err(DocumentExportError::TimedOut),
        Err(std::sync::mpsc::RecvTimeoutError::Disconnected) => Ok(Vec::new()),
    }
}

fn drain_bounded(mut stream: impl Read) -> Vec<u8> {
    let mut bytes = Vec::new();
    let mut chunk = [0u8; 4096];
    loop {
        match stream.read(&mut chunk) {
            Ok(0) => break,
            Ok(n) => {
                let remaining = OUTPUT_LIMIT.saturating_sub(bytes.len());
                if remaining > 0 {
                    bytes.extend_from_slice(&chunk[..n.min(remaining)]);
                }
            }
            Err(error) if error.kind() == std::io::ErrorKind::Interrupted => continue,
            Err(_) => break,
        }
    }
    bytes
}

/// The export is `<mount>/<id>/<original name>`; anything else is refused.
fn exported_path(mut stdout: Vec<u8>, original: &Path) -> Result<(PathBuf, String), String> {
    if stdout.last() == Some(&b'\n') {
        stdout.pop();
    }
    if stdout.is_empty() || stdout.len() >= OUTPUT_LIMIT || stdout.contains(&b'\n') || stdout.contains(&0) {
        return Err("Invalid document portal export".into());
    }
    let exported = PathBuf::from(OsString::from_vec(stdout));
    let id = exported
        .parent()
        .and_then(Path::file_name)
        .and_then(|id| id.to_str())
        .ok_or("Invalid document portal identifier")?;
    if !exported.is_absolute()
        || exported.file_name() != original.file_name()
        || id.is_empty()
        || id.len() > 128
        || !id.bytes().all(|byte| byte.is_ascii_alphanumeric() || byte == b'_' || byte == b'-')
        || exported.parent().and_then(Path::parent).is_none_or(|mount| mount == Path::new("/"))
    {
        return Err("Invalid document portal export".into());
    }
    let id = id.to_string();
    Ok((exported, id))
}

#[cfg(test)]
mod tests;
