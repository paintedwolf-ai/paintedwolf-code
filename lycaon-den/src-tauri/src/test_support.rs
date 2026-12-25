//! Shared test helpers.

#[cfg(target_os = "linux")]
pub mod private_display;

use std::fs;
use std::path::{Path, PathBuf};
use std::process;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Duration;

/// A bound for product calls that require one, past the end of any run, so it
/// never decides a verdict.
pub const NO_DEADLINE: Duration = Duration::from_secs(1 << 32);

/// A child process that ends with the value that holds it.
#[cfg(unix)]
pub(crate) struct OwnedChild(pub(crate) process::Child);

#[cfg(unix)]
impl Drop for OwnedChild {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

#[cfg(target_os = "linux")]
impl OwnedChild {
    /// Starts a server that reads no input. The kernel ends it with the test
    /// thread that starts it, so a killed test run leaves no server behind.
    pub(crate) fn server(command: &mut process::Command) -> std::io::Result<Self> {
        use std::os::unix::process::CommandExt;
        let test = process::id();
        // SAFETY: prctl and getppid are async-signal-safe and touch only the child.
        unsafe {
            command.pre_exec(move || {
                if libc::prctl(libc::PR_SET_PDEATHSIG, libc::SIGKILL) < 0 {
                    return Err(std::io::Error::last_os_error());
                }
                // The test may have ended before the request above took effect.
                if libc::getppid() as u32 != test {
                    return Err(std::io::ErrorKind::BrokenPipe.into());
                }
                Ok(())
            });
        }
        command.spawn().map(Self)
    }
}

/// Passes `input` to a command whose standard streams the product sets, and
/// returns the path its program reads it at. A program that reads until the
/// test's end of the pipe closes cannot outlive the test.
#[cfg(unix)]
pub(crate) fn pass_input(command: &mut process::Command, input: &std::io::PipeReader) -> String {
    use std::os::fd::AsRawFd;
    use std::os::unix::process::CommandExt;
    let input = input.try_clone().expect("duplicate the held input");
    let path = format!("/dev/fd/{}", input.as_raw_fd());
    // SAFETY: fcntl is async-signal-safe and changes only the child's descriptor.
    unsafe {
        command.pre_exec(move || {
            if libc::fcntl(input.as_raw_fd(), libc::F_SETFD, 0) < 0 {
                return Err(std::io::Error::last_os_error());
            }
            Ok(())
        });
    }
    path
}

/// Separates directories created by one process.
static NEXT_ID: AtomicU64 = AtomicU64::new(0);

/// A temp directory isolated to one test and removed when dropped.
pub struct TempDir {
    path: PathBuf,
}

impl TempDir {
    /// Creates a unique labeled directory.
    pub fn new(label: &str) -> Self {
        Self::within(&std::env::temp_dir(), label)
    }

    /// Creates a unique labeled directory for Unix sockets directly under `/tmp`:
    /// socket paths are limited to 108 bytes, which a long `TMPDIR` would exceed.
    #[cfg(target_os = "linux")]
    pub fn for_sockets(label: &str) -> Self {
        Self::within(Path::new("/tmp"), label)
    }

    fn within(base: &Path, label: &str) -> Self {
        let path = base.join(format!(
            "paintedwolf-{label}-{}-{}",
            process::id(),
            NEXT_ID.fetch_add(1, Ordering::Relaxed)
        ));
        let _ = fs::remove_dir_all(&path);
        fs::create_dir_all(&path).expect("create temp dir");
        Self { path }
    }

    pub fn path(&self) -> &Path {
        &self.path
    }
}

impl AsRef<Path> for TempDir {
    fn as_ref(&self) -> &Path {
        &self.path
    }
}

impl std::ops::Deref for TempDir {
    type Target = Path;

    fn deref(&self) -> &Self::Target {
        &self.path
    }
}

impl Drop for TempDir {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.path);
    }
}

/// Builds a descriptor-executable fixture independent of the host's utilities.
#[cfg(target_os = "linux")]
pub(crate) fn build_descriptor_program(destination: &Path) {
    let source = TempDir::new("descriptor-program");
    let source_path = source.join("descriptor_program.rs");
    fs::write(
        &source_path,
        include_bytes!("test_support/descriptor_program.rs"),
    )
    .expect("write descriptor fixture source");
    let compiler = std::env::var_os("RUSTC").unwrap_or_else(|| "rustc".into());
    let output = process::Command::new(compiler)
        .arg(source_path)
        .args(["-C", "strip=symbols", "-o"])
        .arg(destination)
        .output()
        .expect("run the Rust compiler for the descriptor fixture");
    assert!(
        output.status.success(),
        "compile descriptor fixture: {}",
        String::from_utf8_lossy(&output.stderr)
    );
}

#[cfg(test)]
mod tests {
    use super::TempDir;

    #[test]
    fn directories_are_unique_and_removed_on_drop() {
        let first = TempDir::new("lifecycle");
        let second = TempDir::new("lifecycle");
        assert_ne!(first.path(), second.path());
        let first_path = first.path().to_path_buf();
        assert!(first_path.is_dir());

        drop(first);

        assert!(!first_path.exists());
        assert!(second.path().is_dir());
    }
}
