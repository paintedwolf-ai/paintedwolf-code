//! Capture bounded output from an attached desktop broker call.

use std::fs::File;
use std::io::{self, Read};
use std::os::fd::{AsRawFd, RawFd};
use std::os::unix::net::{UnixDatagram, UnixStream};
use std::process::Output;
use std::time::{Duration, Instant};

use super::{outcome, pair, send, Event, Request};

fn collect(mut stream: UnixStream, limit: usize) -> io::Result<Vec<u8>> {
    let mut bytes = Vec::new();
    stream
        .by_ref()
        .take(limit as u64 + 1)
        .read_to_end(&mut bytes)?;
    if bytes.len() > limit {
        return Err(io::Error::other(
            "external command output exceeds its limit",
        ));
    }
    Ok(bytes)
}

pub(in crate::external_launch) fn output(
    broker: RawFd,
    environment: &[String],
    argv: &[String],
    timeout: Duration,
    limit: usize,
) -> io::Result<Output> {
    let deadline = Instant::now() + timeout;
    let (local, remote) = pair()?;
    let channel = UnixDatagram::from(local);
    let null = File::open("/dev/null")?;
    let (out, out_write) = UnixStream::pair()?;
    let (err, err_write) = UnixStream::pair()?;
    out.set_read_timeout(Some(timeout))?;
    err.set_read_timeout(Some(timeout))?;
    let request = Request {
        version: 1,
        argv,
        environment,
        dir: "/",
        extra_files: 0,
    };
    let payload = serde_json::to_vec(&request).map_err(io::Error::other)?;
    send(
        broker,
        &payload,
        &[
            remote.as_raw_fd(),
            null.as_raw_fd(),
            out_write.as_raw_fd(),
            err_write.as_raw_fd(),
        ],
    )?;
    drop((remote, out_write, err_write));
    let stdout = std::thread::spawn(move || collect(out, limit));
    let stderr = std::thread::spawn(move || collect(err, limit));
    let mut events = Vec::new();
    let mut packet = [0; 4096];
    loop {
        let remaining = deadline
            .checked_duration_since(Instant::now())
            .filter(|remaining| !remaining.is_zero())
            .ok_or(io::ErrorKind::TimedOut)?;
        channel.set_read_timeout(Some(remaining))?;
        let length = match channel.recv(&mut packet) {
            Err(error) if error.kind() == io::ErrorKind::Interrupted => continue,
            Err(error) if error.kind() == io::ErrorKind::WouldBlock => {
                return Err(io::ErrorKind::TimedOut.into())
            }
            result => result?,
        };
        if length == 0 {
            break;
        }
        let event: Event = serde_json::from_slice(&packet[..length]).map_err(io::Error::other)?;
        let done = event.exited || !event.error.is_empty();
        events.push(event);
        if done {
            break;
        }
    }
    let status = outcome(&events)?;
    let stdout = stdout
        .join()
        .map_err(|_| io::Error::other("stdout capture failed"))??;
    let stderr = stderr
        .join()
        .map_err(|_| io::Error::other("stderr capture failed"))??;
    Ok(Output {
        status,
        stdout,
        stderr,
    })
}
