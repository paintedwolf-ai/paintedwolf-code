use super::layout::{bundled_engine_layout, resolve_lycaon_binary};
use super::process::{api_token_max_bytes, GRACEFUL_STOP_POLL};
use super::{attach_only_requested, SidecarInfo};
use serde::Deserialize;
use std::fs;
use std::io::Read;
use std::path::Path;
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

pub(super) const HEALTH_POLL_INTERVAL: Duration = Duration::from_millis(100);
pub(super) const TOKEN_PRINT_TIMEOUT: Duration = Duration::from_secs(5);

#[derive(Debug, Deserialize)]
pub(super) struct DaemonManifest {
    pub(super) host: String,
    pub(super) port: u16,
    pub(super) pid: i32,
}

pub(super) fn token_print_command(bin: &Path, config_dir: &Path) -> Command {
    let mut command = Command::new(bin);
    command
        .args(["token", "print"])
        .env("LYCAON_CONFIG_DIR", config_dir)
        .env_remove("LYCAON_API_TOKEN")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null());
    if let Some(layout) = bundled_engine_layout() {
        command.env("LYCAON_ENGINE_ROOT", layout.engine_root);
    }
    command
}

#[cfg(unix)]
fn terminate_helper_process_group(child: &mut std::process::Child) {
    let pgid = child.id() as i32;
    if pgid > 0 {
        // SAFETY: child was spawned with process_group(0), so pgid is the
        // helper's dedicated process group and never affects unrelated processes.
        unsafe {
            let _ = libc::kill(-pgid, libc::SIGKILL);
        }
    }
    let _ = child.kill();
    let _ = child.wait();
}

struct HelperProcessGuard(std::process::Child);

impl Drop for HelperProcessGuard {
    fn drop(&mut self) {
        #[cfg(unix)]
        terminate_helper_process_group(&mut self.0);
        #[cfg(not(unix))]
        {
            let _ = self.0.kill();
            let _ = self.0.wait();
        }
    }
}

#[derive(Debug, PartialEq, Eq)]
pub(super) enum TokenPrintError {
    SpawnFailed(String),
    StdoutUnavailable,
    #[cfg(unix)]
    FcntlGetFlagsFailed(String),
    #[cfg(unix)]
    FcntlSetFlagsFailed(String),
    #[cfg(unix)]
    #[allow(dead_code)]
    SetupFailed(String),
    ReadStdoutFailed(String),
    WaitFailed(String),
    TimedOut,
    NonZeroExit { code: Option<i32> },
    NonUtf8,
    EmptyToken,
    InvalidToken,
}

impl std::fmt::Display for TokenPrintError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::SpawnFailed(msg) => write!(f, "run daemon token print: {msg}"),
            Self::StdoutUnavailable => f.write_str("daemon token print stdout unavailable"),
            #[cfg(unix)]
            Self::FcntlGetFlagsFailed(msg) => {
                write!(f, "fcntl F_GETFL on daemon token print stdout failed: {msg}")
            }
            #[cfg(unix)]
            Self::FcntlSetFlagsFailed(msg) => write!(
                f,
                "fcntl F_SETFL O_NONBLOCK on daemon token print stdout failed: {msg}"
            ),
            #[cfg(unix)]
            Self::SetupFailed(msg) => f.write_str(msg),
            Self::ReadStdoutFailed(msg) => write!(f, "read daemon token print stdout: {msg}"),
            Self::WaitFailed(msg) => write!(f, "wait daemon token print: {msg}"),
            Self::TimedOut => f.write_str("daemon token print timed out"),
            Self::NonZeroExit { code: Some(code) } => {
                write!(f, "daemon token print failed (exit {code})")
            }
            Self::NonZeroExit { code: None } => {
                f.write_str("daemon token print terminated by signal")
            }
            Self::NonUtf8 => f.write_str("daemon token print returned non-UTF-8 output"),
            Self::EmptyToken => f.write_str("empty daemon token from token print"),
            Self::InvalidToken => f.write_str("invalid daemon token from token print"),
        }
    }
}

#[cfg(unix)]
pub(super) fn set_fd_nonblocking(fd: std::os::fd::RawFd) -> Result<(), TokenPrintError> {
    // SAFETY: fcntl F_GETFL/F_SETFL on an integer fd returns -1 on error.
    unsafe {
        let flags = libc::fcntl(fd, libc::F_GETFL);
        if flags < 0 {
            return Err(TokenPrintError::FcntlGetFlagsFailed(
                std::io::Error::last_os_error().to_string(),
            ));
        }
        if libc::fcntl(fd, libc::F_SETFL, flags | libc::O_NONBLOCK) < 0 {
            return Err(TokenPrintError::FcntlSetFlagsFailed(
                std::io::Error::last_os_error().to_string(),
            ));
        }
    }
    Ok(())
}

#[cfg(unix)]
fn drain_nonblocking_stdout(
    stdout: &mut std::process::ChildStdout,
    buf: &mut Vec<u8>,
    max_bytes: usize,
) -> Result<bool, TokenPrintError> {
    let mut chunk = [0u8; 256];
    loop {
        let remaining = max_bytes.saturating_sub(buf.len());
        if remaining == 0 {
            return Ok(true);
        }
        let limit = remaining.min(chunk.len());
        match stdout.read(&mut chunk[..limit]) {
            Ok(0) => return Ok(true),
            Ok(n) => buf.extend_from_slice(&chunk[..n]),
            Err(e) if e.kind() == std::io::ErrorKind::Interrupted => continue,
            Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => return Ok(false),
            Err(e) => return Err(TokenPrintError::ReadStdoutFailed(e.to_string())),
        }
    }
}

pub(super) fn run_token_print_command(
    command: Command,
    timeout: Duration,
) -> Result<String, TokenPrintError> {
    #[cfg(unix)]
    {
        use std::os::fd::AsRawFd;
        run_token_print_command_with(
            command,
            timeout,
            |stdout| set_fd_nonblocking(stdout.as_raw_fd()),
            drain_nonblocking_stdout,
        )
    }
    #[cfg(not(unix))]
    {
        run_token_print_command_bounded_fallback(command, timeout)
    }
}

#[cfg_attr(unix, allow(dead_code))]
pub(super) fn run_token_print_command_bounded_fallback(
    mut command: Command,
    timeout: Duration,
) -> Result<String, TokenPrintError> {
    command
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null());
    let mut guard = HelperProcessGuard(
        command
            .spawn()
            .map_err(|e| TokenPrintError::SpawnFailed(e.to_string()))?,
    );
    let stdout = guard
        .0
        .stdout
        .take()
        .ok_or(TokenPrintError::StdoutUnavailable)?;
    let max_capture = (api_token_max_bytes() + 64) as u64;
    let (tx, rx) = std::sync::mpsc::sync_channel(1);
    std::thread::spawn(move || {
        let mut buf = Vec::with_capacity(128);
        let res = stdout.take(max_capture).read_to_end(&mut buf).map(|_| buf);
        let _ = tx.send(res);
    });

    let deadline = Instant::now() + timeout;
    let status = loop {
        match guard.0.try_wait() {
            Ok(Some(status)) => break status,
            Ok(None) => {
                if Instant::now() >= deadline {
                    return Err(TokenPrintError::TimedOut);
                }
                std::thread::sleep(GRACEFUL_STOP_POLL);
            }
            Err(e) => return Err(TokenPrintError::WaitFailed(e.to_string())),
        }
    };
    let rem = deadline
        .saturating_duration_since(Instant::now())
        .max(Duration::from_millis(50));
    let stdout_bytes = rx
        .recv_timeout(rem)
        .map_err(|_| TokenPrintError::TimedOut)?
        .map_err(|e| TokenPrintError::ReadStdoutFailed(e.to_string()))?;
    drop(guard);
    validate_printed_token(status, stdout_bytes)
}

#[cfg(unix)]
pub(super) fn run_token_print_command_with<S, D>(
    mut command: Command,
    timeout: Duration,
    setup_nonblocking: S,
    mut drain_stdout: D,
) -> Result<String, TokenPrintError>
where
    S: FnOnce(&std::process::ChildStdout) -> Result<(), TokenPrintError>,
    D: FnMut(&mut std::process::ChildStdout, &mut Vec<u8>, usize) -> Result<bool, TokenPrintError>,
{
    use std::os::unix::process::CommandExt;
    command
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .process_group(0);
    let mut guard = HelperProcessGuard(
        command
            .spawn()
            .map_err(|e| TokenPrintError::SpawnFailed(e.to_string()))?,
    );
    let mut stdout = guard
        .0
        .stdout
        .take()
        .ok_or(TokenPrintError::StdoutUnavailable)?;
    setup_nonblocking(&stdout)?;

    let max_capture = api_token_max_bytes() + 64;
    let mut stdout_bytes = Vec::with_capacity(128);
    let deadline = Instant::now() + timeout;
    let status = loop {
        let _ = drain_stdout(&mut stdout, &mut stdout_bytes, max_capture)?;
        match guard.0.try_wait() {
            Ok(Some(status)) => {
                let _ = drain_stdout(&mut stdout, &mut stdout_bytes, max_capture)?;
                break status;
            }
            Ok(None) => {
                if Instant::now() >= deadline {
                    return Err(TokenPrintError::TimedOut);
                }
                std::thread::sleep(GRACEFUL_STOP_POLL);
            }
            Err(e) => {
                return Err(TokenPrintError::WaitFailed(e.to_string()));
            }
        }
    };
    drop(stdout);
    drop(guard);
    validate_printed_token(status, stdout_bytes)
}

fn validate_printed_token(
    status: std::process::ExitStatus,
    stdout_bytes: Vec<u8>,
) -> Result<String, TokenPrintError> {
    if !status.success() {
        return Err(TokenPrintError::NonZeroExit {
            code: status.code(),
        });
    }
    let raw = String::from_utf8(stdout_bytes).map_err(|_| TokenPrintError::NonUtf8)?;
    let token = raw.trim().to_string();
    if token.is_empty() {
        return Err(TokenPrintError::EmptyToken);
    }
    if token.len() > api_token_max_bytes() || token.chars().any(char::is_whitespace) {
        return Err(TokenPrintError::InvalidToken);
    }
    Ok(token)
}

pub(super) fn resolve_external_daemon_token_with<F>(
    env_token: Option<&str>,
    fallback: F,
) -> Result<String, String>
where
    F: FnOnce() -> Result<String, String>,
{
    if let Some(raw) = env_token {
        let token = raw.trim();
        if !token.is_empty() {
            return Ok(token.to_string());
        }
    }
    fallback()
}

pub(super) fn resolve_external_daemon_token(dir: &Path) -> Result<String, String> {
    let env_token = std::env::var("LYCAON_API_TOKEN").ok();
    resolve_external_daemon_token_with(env_token.as_deref(), || {
        let bin = resolve_lycaon_binary()?;
        let image = crate::linux_generation::capture_helper(&bin)?;
        let command = token_print_command(&image.path, dir);
        run_token_print_command(command, TOKEN_PRINT_TIMEOUT).map_err(|e| e.to_string())
    })
}

pub(super) fn is_pid_alive(pid: i32) -> bool {
    if pid <= 0 {
        return false;
    }
    #[cfg(unix)]
    {
        unsafe { libc::kill(pid, 0) == 0 }
    }
    #[cfg(not(unix))]
    {
        use windows_sys::Win32::Foundation::{CloseHandle, STILL_ACTIVE};
        use windows_sys::Win32::System::Threading::{
            GetExitCodeProcess, OpenProcess, PROCESS_QUERY_LIMITED_INFORMATION,
        };

        // SAFETY: the handle is queried and closed within this block.
        unsafe {
            let handle = OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, 0, pid as u32);
            if handle.is_null() {
                return false;
            }
            let mut exit_code = 0;
            let queried = GetExitCodeProcess(handle, &mut exit_code) != 0;
            let _ = CloseHandle(handle);
            queried && exit_code == STILL_ACTIVE as u32
        }
    }
}

pub fn attach_existing_daemon() -> Result<Option<SidecarInfo>, String> {
    attach_existing_daemon_in(&crate::config_dir::host_config_dir()?)
}

pub(super) fn attach_existing_daemon_in(dir: &Path) -> Result<Option<SidecarInfo>, String> {
    let manifest_path = dir.join("daemon.json");
    let raw = match fs::read_to_string(&manifest_path) {
        Ok(v) => v,
        Err(_) => return Ok(None),
    };
    let manifest: DaemonManifest =
        serde_json::from_str(&raw).map_err(|e| format!("parse daemon.json: {e}"))?;
    if !is_pid_alive(manifest.pid) {
        if attach_only_requested() {
            let host = if manifest.host.trim().is_empty() {
                "127.0.0.1".to_string()
            } else {
                manifest.host.clone()
            };
            if poll_health_on_host(&host, manifest.port).is_ok() {
                let api_token = resolve_external_daemon_token(dir)?;
                return Ok(Some(SidecarInfo {
                    port: manifest.port,
                    api_token,
                    generation: 0,
                }));
            }
        }
        return Ok(None);
    }
    if manifest.port == 0 {
        return Ok(None);
    }
    let host = if manifest.host.trim().is_empty() {
        "127.0.0.1".to_string()
    } else {
        manifest.host
    };
    poll_health_on_host(&host, manifest.port)?;
    let api_token = resolve_external_daemon_token(dir)?;
    Ok(Some(SidecarInfo {
        port: manifest.port,
        api_token,
        generation: 0,
    }))
}

pub(super) fn poll_health_on_host(host: &str, port: u16) -> Result<(), String> {
    let deadline = Instant::now() + Duration::from_secs(2);
    let url = format!("http://{host}:{port}/health");
    while let Some(remaining) = deadline.checked_duration_since(Instant::now()) {
        if remaining.is_zero() {
            break;
        }
        if let Ok(resp) = ureq::get(&url).timeout(remaining).call() {
            if resp.status() == 200 {
                return Ok(());
            }
        }
        let sleep_for = HEALTH_POLL_INTERVAL.min(deadline.saturating_duration_since(Instant::now()));
        if sleep_for.is_zero() {
            break;
        }
        std::thread::sleep(sleep_for);
    }
    Err(format!("daemon health failed for {host}:{port}"))
}

#[cfg(test)]
#[path = "daemon_tests.rs"]
mod daemon_tests;
