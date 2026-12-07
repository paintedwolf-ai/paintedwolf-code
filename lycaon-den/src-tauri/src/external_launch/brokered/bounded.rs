//! Capture bounded output from an attached desktop broker call.

use std::fs::File;
use std::io::{self, Read};
use std::os::fd::{AsRawFd, RawFd};
use std::os::unix::net::{UnixDatagram, UnixStream};
use std::process::Output;
use std::time::{Duration, Instant};

use super::{outcome, pair, send_with_flags, Event, Request};

fn remaining(deadline: Instant) -> io::Result<Duration> {
    deadline
        .checked_duration_since(Instant::now())
        .filter(|remaining| !remaining.is_zero())
        .ok_or_else(|| io::ErrorKind::TimedOut.into())
}

fn collect(mut stream: UnixStream, deadline: Instant, limit: usize) -> io::Result<Vec<u8>> {
    let mut bytes = Vec::new();
    let mut chunk = [0; 1024];
    loop {
        stream.set_read_timeout(Some(remaining(deadline)?))?;
        match stream.read(&mut chunk) {
            Ok(0) => return Ok(bytes),
            Ok(n) if n <= limit - bytes.len() => bytes.extend_from_slice(&chunk[..n]),
            Ok(_) => {
                return Err(io::Error::other(
                    "external command output exceeds its limit",
                ))
            }
            Err(error) if error.kind() == io::ErrorKind::Interrupted => continue,
            Err(error) if error.kind() == io::ErrorKind::WouldBlock => {
                return Err(io::ErrorKind::TimedOut.into())
            }
            Err(error) => return Err(error),
        }
    }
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
    let request = Request {
        version: 1,
        argv,
        environment,
        dir: "/",
        extra_files: 0,
    };
    let payload = serde_json::to_vec(&request).map_err(io::Error::other)?;
    remaining(deadline)?;
    // A saturated request socket cannot delay the caller past its deadline.
    send_with_flags(
        broker,
        &payload,
        &[
            remote.as_raw_fd(),
            null.as_raw_fd(),
            out_write.as_raw_fd(),
            err_write.as_raw_fd(),
        ],
        libc::MSG_DONTWAIT,
    )?;
    drop((remote, out_write, err_write));
    finish(channel, out, err, deadline, limit)
}

fn finish(
    channel: UnixDatagram,
    out: UnixStream,
    err: UnixStream,
    deadline: Instant,
    limit: usize,
) -> io::Result<Output> {
    let stdout = std::thread::spawn(move || collect(out, deadline, limit));
    let stderr = std::thread::spawn(move || collect(err, deadline, limit));
    let mut events = Vec::new();
    let mut packet = [0; 4096];
    loop {
        channel.set_read_timeout(Some(remaining(deadline)?))?;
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

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Write;

    fn stream(bytes: &[u8]) -> UnixStream {
        let (reader, mut writer) = UnixStream::pair().unwrap();
        writer.write_all(bytes).unwrap();
        reader
    }

    #[test]
    fn captures_each_stream_and_preserves_exit_status() {
        let (client, server) = UnixDatagram::pair().unwrap();
        server.send(br#"{"started":7}"#).unwrap();
        server.send(br#"{"exited":true,"code":3}"#).unwrap();
        let result = finish(
            client,
            stream(b"path"),
            stream(b"reason"),
            Instant::now() + Duration::from_secs(1),
            6,
        )
        .unwrap();
        assert_eq!(result.status.code(), Some(3));
        assert_eq!(result.stdout, b"path");
        assert_eq!(result.stderr, b"reason");
    }

    #[test]
    fn refuses_an_oversized_stream_and_bounds_a_silent_attached_call() {
        let error =
            collect(stream(b"extra"), Instant::now() + Duration::from_secs(1), 4).unwrap_err();
        assert!(error.to_string().contains("output exceeds"));
        let (client, _server) = UnixDatagram::pair().unwrap();
        let error = finish(
            client,
            stream(b""),
            stream(b""),
            Instant::now() + Duration::from_millis(20),
            4,
        )
        .unwrap_err();
        assert_eq!(error.kind(), io::ErrorKind::TimedOut);
    }

    #[test]
    fn a_busy_broker_does_not_block_the_bounded_request() {
        let (client, _server) = pair().unwrap();
        let client = UnixDatagram::from(client);
        client.set_nonblocking(true).unwrap();
        let filled = (0..512).any(|_| match client.send(&[0; 16384]) {
            Ok(_) => false,
            Err(error) if error.kind() == io::ErrorKind::WouldBlock => true,
            Err(error) => panic!("failed to fill the broker fixture socket: {error}"),
        });
        assert!(filled);
        client.set_nonblocking(false).unwrap();
        client
            .set_write_timeout(Some(Duration::from_secs(2)))
            .unwrap();
        let started = Instant::now();
        let error = output(
            client.as_raw_fd(),
            &[],
            &["fixture".into()],
            Duration::from_millis(150),
            8192,
        )
        .unwrap_err();
        assert_eq!(error.kind(), io::ErrorKind::WouldBlock);
        assert!(started.elapsed() < Duration::from_secs(1));
    }
}
