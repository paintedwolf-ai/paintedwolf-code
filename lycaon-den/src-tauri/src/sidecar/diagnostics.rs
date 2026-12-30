use super::layout::{bundled_engine_layout, resolve_lycaon_binary};
use super::process::GRACEFUL_STOP_POLL;
use std::io::Read;
use std::path::Path;
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

pub(super) const DIAGNOSTICS_TIMEOUT: Duration = Duration::from_secs(60);

pub(super) fn startup_diagnostics_command(bin: &Path, config_dir: &Path) -> Command {
    let mut command = Command::new(bin);
    command
        .args(["diagnostics", "startup-diagnostics"])
        .env("LYCAON_CONFIG_DIR", config_dir)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null());
    if let Some(layout) = bundled_engine_layout() {
        command.env("LYCAON_ENGINE_ROOT", layout.engine_root);
    }
    command
}

fn read_diagnostics_stream<R: Read>(mut reader: R) -> Result<Vec<u8>, String> {
    let mut buf = Vec::new();
    reader
        .read_to_end(&mut buf)
        .map_err(|e| format!("read startup diagnostics: {e}"))?;
    Ok(buf)
}

pub fn export_startup_diagnostics() -> Result<Vec<u8>, String> {
    let bin = resolve_lycaon_binary()?;
    let image = crate::linux_generation::capture_helper(&bin)?;
    let config_dir = crate::config_dir::host_config_dir()?;
    let mut command = startup_diagnostics_command(&image.path, &config_dir);
    let mut child = command
        .spawn()
        .map_err(|e| format!("run startup diagnostics: {e}"))?;
    let stdout = child
        .stdout
        .take()
        .ok_or_else(|| "startup diagnostics stdout unavailable".to_string())?;
    let reader = std::thread::spawn(move || read_diagnostics_stream(stdout));
    let deadline = Instant::now() + DIAGNOSTICS_TIMEOUT;
    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status,
            Ok(None) => {
                if Instant::now() >= deadline {
                    let _ = child.kill();
                    let _ = child.wait();
                    let _ = reader.join();
                    return Err("startup diagnostics timed out".to_string());
                }
                std::thread::sleep(GRACEFUL_STOP_POLL);
            }
            Err(e) => {
                let _ = child.kill();
                let _ = child.wait();
                let _ = reader.join();
                return Err(format!("wait startup diagnostics: {e}"));
            }
        }
    };
    let bundle = reader
        .join()
        .map_err(|_| "startup diagnostics reader panicked".to_string())??;
    if !status.success() {
        return Err("startup diagnostics command failed".to_string());
    }
    if bundle.is_empty() {
        return Err("startup diagnostics command returned no bundle".to_string());
    }
    Ok(bundle)
}

#[cfg(test)]
mod tests {
    use super::*;

    struct TruncatedReader {
        emitted: bool,
    }

    impl Read for TruncatedReader {
        fn read(&mut self, buf: &mut [u8]) -> std::io::Result<usize> {
            if !self.emitted {
                self.emitted = true;
                let partial = b"PK\x03\x04partial";
                let n = partial.len().min(buf.len());
                buf[..n].copy_from_slice(&partial[..n]);
                return Ok(n);
            }
            Err(std::io::Error::new(
                std::io::ErrorKind::BrokenPipe,
                "truncated archive stream",
            ))
        }
    }

    #[test]
    fn read_diagnostics_stream_propagates_read_error_instead_of_returning_partial_bytes() {
        let err = read_diagnostics_stream(TruncatedReader { emitted: false })
            .expect_err("truncated read must return an error");
        assert!(err.contains("truncated archive stream"), "{err}");

        let ok = read_diagnostics_stream(std::io::Cursor::new(b"complete-bundle"))
            .expect("complete stream succeeds");
        assert_eq!(ok, b"complete-bundle");
    }
}
