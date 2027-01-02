//! Fixed OS read interfaces share one deadline, output cap and cancellation scope.
use super::QueryReason;
#[cfg(target_os = "linux")]
use std::{io::Read, process::{Command, Stdio}};
use std::{process::Child, sync::{Arc, atomic::{AtomicBool, Ordering}}, time::{Duration, Instant}};

pub(in crate::linux_install) struct Output {
    pub code: i32,
    pub stdout: String,
}

pub(in crate::linux_install) trait Reader {
    fn read(&mut self, program: &str, args: &[&str]) -> Result<Output, QueryReason>;
}

pub(super) struct OsReader {
    deadline: Instant,
    cancelled: Arc<AtomicBool>,
    #[cfg(all(test, target_os = "linux"))]
    test_broker: Option<std::os::fd::RawFd>,
}

impl OsReader {
    pub fn new(timeout: Duration, cancelled: Arc<AtomicBool>) -> Self {
        Self {
            deadline: Instant::now() + timeout,
            cancelled,
            #[cfg(all(test, target_os = "linux"))]
            test_broker: None,
        }
    }
    #[cfg(all(test, target_os = "linux"))]
    pub(super) fn with_broker(timeout: Duration, cancelled: Arc<AtomicBool>, broker: std::os::fd::RawFd) -> Self {
        Self { deadline: Instant::now() + timeout, cancelled, test_broker: Some(broker) }
    }
    fn check(&self) -> Result<(), QueryReason> {
        if self.cancelled.load(Ordering::Acquire) { return Err(QueryReason::Cancelled); }
        if Instant::now() >= self.deadline { return Err(QueryReason::TimedOut); }
        Ok(())
    }
    #[cfg(target_os = "linux")]
    fn broker_fd(&self) -> Option<std::os::fd::RawFd> {
        #[cfg(test)]
        if self.test_broker.is_some() {
            return self.test_broker;
        }
        crate::protected_launch::broker()
    }
    #[cfg(target_os = "linux")]
    fn read_via_broker(&self, broker: std::os::fd::RawFd, program: &str, args: &[&str]) -> Result<Output, QueryReason> {
        use crate::external_launch::brokered::{self, Event, Request, ERROR_CODE_NOT_FOUND};
        use std::os::fd::AsRawFd;

        const OUTPUT_LIMIT: usize = 64 * 1024;
        self.check()?;
        let (channel, remote) = brokered::pair().map_err(|_| QueryReason::QueryFailed)?;
        let (stdout_read, stdout_write) = brokered::pipe().map_err(|_| QueryReason::QueryFailed)?;
        let null = std::fs::File::open("/dev/null").map_err(|_| QueryReason::QueryFailed)?;
        let argv: Vec<String> = std::iter::once(program).chain(args.iter().copied()).map(str::to_owned).collect();
        let environment = ["PATH=/usr/bin:/bin:/usr/sbin:/sbin".to_owned(), "LC_ALL=C".to_owned()];
        let request = Request { version: 1, argv: &argv, environment: &environment, dir: "/", extra_files: 0 };
        let payload = serde_json::to_vec(&request).map_err(|_| QueryReason::QueryFailed)?;
        let fds = [remote.as_raw_fd(), null.as_raw_fd(), stdout_write.as_raw_fd(), null.as_raw_fd()];
        loop {
            self.check()?;
            match brokered::send_with_flags(broker, &payload, &fds, libc::MSG_DONTWAIT) {
                Ok(()) => break,
                Err(e) if e.kind() == std::io::ErrorKind::Interrupted => continue,
                Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {
                    std::thread::sleep(Duration::from_millis(5));
                }
                Err(_) => return Err(QueryReason::QueryFailed),
            }
        }
        drop((remote, stdout_write, null));

        let mut stdout = std::fs::File::from(stdout_read);
        if unsafe { libc::fcntl(stdout.as_raw_fd(), libc::F_SETFL, libc::O_NONBLOCK) } < 0 {
            return Err(QueryReason::QueryFailed);
        }

        // Dropping `channel` on any early return (timeout, cancellation, output limit, error)
        // closes the call channel immediately so the broker ends the process group.
        let mut bytes = Vec::new();
        let mut stdout_eof = false;
        let mut started = false;
        let mut exit_code: Option<i32> = None;
        let mut packet = [0u8; 4096];
        loop {
            self.check()?;
            while !stdout_eof {
                let mut buffer = [0u8; 4096];
                match stdout.read(&mut buffer) {
                    Ok(0) => stdout_eof = true,
                    Ok(n) => {
                        if bytes.len() + n > OUTPUT_LIMIT {
                            return Err(QueryReason::OutputLimit);
                        }
                        bytes.extend_from_slice(&buffer[..n]);
                    }
                    Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => break,
                    Err(e) if e.kind() == std::io::ErrorKind::Interrupted => continue,
                    Err(_) => return Err(QueryReason::QueryFailed),
                }
            }
            while exit_code.is_none() {
                let read = unsafe {
                    libc::recv(channel.as_raw_fd(), packet.as_mut_ptr().cast(), packet.len(), libc::MSG_DONTWAIT)
                };
                if read < 0 {
                    let error = std::io::Error::last_os_error();
                    match error.kind() {
                        std::io::ErrorKind::WouldBlock => break,
                        std::io::ErrorKind::Interrupted => continue,
                        _ => return Err(QueryReason::QueryFailed),
                    }
                }
                if read == 0 {
                    return Err(QueryReason::QueryFailed);
                }
                let event: Event = serde_json::from_slice(&packet[..read as usize])
                    .map_err(|_| QueryReason::InvalidResponse)?;
                if !event.error.is_empty() {
                    if event.error_code == ERROR_CODE_NOT_FOUND {
                        return Err(QueryReason::AdapterUnavailable);
                    }
                    return Err(QueryReason::QueryFailed);
                }
                if event.started > 0 {
                    started = true;
                } else if event.exited {
                    if !started {
                        return Err(QueryReason::QueryFailed);
                    }
                    exit_code = Some(if event.signal != 0 { -1 } else { event.code });
                }
            }
            if stdout_eof {
                if let Some(code) = exit_code {
                    return Ok(Output {
                        code,
                        stdout: String::from_utf8(bytes).map_err(|_| QueryReason::InvalidResponse)?,
                    });
                }
            }
            let remaining = self.deadline.saturating_duration_since(Instant::now());
            if remaining.is_zero() {
                return Err(QueryReason::TimedOut);
            }
            let wait_ms = remaining.min(Duration::from_millis(10)).as_millis().clamp(1, 10) as libc::c_int;
            let mut pollfds = [
                libc::pollfd { fd: if exit_code.is_none() { channel.as_raw_fd() } else { -1 }, events: libc::POLLIN, revents: 0 },
                libc::pollfd { fd: if !stdout_eof { stdout.as_raw_fd() } else { -1 }, events: libc::POLLIN, revents: 0 },
            ];
            let rc = unsafe { libc::poll(pollfds.as_mut_ptr(), pollfds.len() as libc::nfds_t, wait_ms) };
            if rc < 0 && std::io::Error::last_os_error().kind() != std::io::ErrorKind::Interrupted {
                return Err(QueryReason::QueryFailed);
            }
        }
    }
}

struct OwnedChild(Child, bool);
impl Drop for OwnedChild {
    fn drop(&mut self) {
        // Only this newly created process group belongs to the query.
        if !self.1 {
            #[cfg(target_os = "linux")]
            unsafe { libc::kill(-(self.0.id() as i32), libc::SIGKILL); }
            let _ = self.0.kill();
            let _ = self.0.wait();
        }
    }
}

impl Reader for OsReader {
    fn read(&mut self, program: &str, args: &[&str]) -> Result<Output, QueryReason> {
        self.check()?;
        #[cfg(not(target_os = "linux"))]
        { let _ = (program, args); Err(QueryReason::AdapterUnavailable) }
        #[cfg(target_os = "linux")]
        {
            if let Some(broker) = self.broker_fd() {
                return self.read_via_broker(broker, program, args);
            }
            use std::os::{fd::AsRawFd, unix::process::CommandExt};
            let mut command = Command::new(program);
            command.args(args).env_clear()
                .env("PATH", "/usr/bin:/bin:/usr/sbin:/sbin").env("LC_ALL", "C")
                .current_dir("/")
                .stdin(Stdio::null()).stdout(Stdio::piped()).stderr(Stdio::null())
                .process_group(0);
            crate::child_credentials::prepare(&mut command);
            let child = command.spawn().map_err(|e| if e.kind() == std::io::ErrorKind::NotFound {
                    QueryReason::AdapterUnavailable
                } else { QueryReason::QueryFailed })?;
            let mut child = OwnedChild(child, false);
            let mut stdout = child.0.stdout.take().ok_or(QueryReason::QueryFailed)?;
            let fd = stdout.as_raw_fd();
            if unsafe { libc::fcntl(fd, libc::F_SETFL, libc::O_NONBLOCK) } < 0 {
                return Err(QueryReason::QueryFailed);
            }
            let mut bytes = Vec::new();
            let mut eof = false;
            loop {
                self.check()?;
                let mut buffer = [0u8; 4096];
                match stdout.read(&mut buffer) {
                    Ok(0) => eof = true,
                    Ok(n) => {
                        if bytes.len() + n > 64 * 1024 { return Err(QueryReason::OutputLimit); }
                        bytes.extend_from_slice(&buffer[..n]);
                    }
                    Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {},
                    Err(e) if e.kind() == std::io::ErrorKind::Interrupted => continue,
                    Err(_) => return Err(QueryReason::QueryFailed),
                }
                if eof {
                    // Keep the leader unreaped until its process group is cleaned up,
                    // so a recycled PID cannot identify an unrelated process group.
                    let mut info: libc::siginfo_t = unsafe { std::mem::zeroed() };
                    if unsafe { libc::waitid(libc::P_PID, child.0.id(), &mut info, libc::WEXITED | libc::WNOHANG | libc::WNOWAIT) } < 0 {
                        return Err(QueryReason::QueryFailed);
                    }
                    if unsafe { info.si_pid() } != 0 {
                        unsafe { libc::kill(-(child.0.id() as i32), libc::SIGKILL); }
                        let status = child.0.wait().map_err(|_| QueryReason::QueryFailed)?;
                        child.1 = true;
                        return Ok(Output { code: status.code().unwrap_or(-1), stdout: String::from_utf8(bytes).map_err(|_| QueryReason::InvalidResponse)? });
                    }
                }
                std::thread::sleep(Duration::from_millis(5));
            }
        }
    }
}

pub(super) fn success(reader: &mut impl Reader, program: &str, args: &[&str]) -> Result<String, QueryReason> {
    let output = reader.read(program, args)?;
    if output.code != 0 { return Err(QueryReason::QueryFailed); }
    Ok(output.stdout)
}

pub(super) fn field(value: &str) -> bool {
    !value.is_empty() && value.len() <= 4096 && !value.chars().any(char::is_control)
}
