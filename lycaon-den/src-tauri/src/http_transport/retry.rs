//! Bounded transient retry policy for replayable HTTP downloads.

use std::error::Error as StdError;
use std::future::Future;
use std::io;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use chrono::DateTime;
use rand::RngExt;
use reqwest::header::{HeaderMap, RETRY_AFTER};
use reqwest::StatusCode;
use tokio::time::Instant;

pub(crate) const DEFAULT_MAX_ATTEMPTS: usize = 4;
pub(crate) const DEFAULT_BASE_DELAY: Duration = Duration::from_millis(250);
pub(crate) const DEFAULT_MAX_DELAY: Duration = Duration::from_secs(10);
const CANCEL_POLL_INTERVAL: Duration = Duration::from_millis(50);

#[derive(Debug, Clone, Copy)]
pub(crate) struct RetryPolicy {
    pub max_attempts: usize,
    pub base_delay: Duration,
    pub max_delay: Duration,
    pub jitter: bool,
}

impl Default for RetryPolicy {
    fn default() -> Self {
        Self {
            max_attempts: DEFAULT_MAX_ATTEMPTS,
            base_delay: DEFAULT_BASE_DELAY,
            max_delay: DEFAULT_MAX_DELAY,
            jitter: true,
        }
    }
}

/// Classification of a single download attempt failure.
pub(crate) enum AttemptError<E> {
    Transient {
        error: E,
        retry_after: Option<Duration>,
    },
    Permanent(E),
}

impl<E> AttemptError<E> {
    pub(crate) fn transient(error: E) -> Self {
        Self::Transient {
            error,
            retry_after: None,
        }
    }

    pub(crate) fn transient_with_retry_after(error: E, retry_after: Option<Duration>) -> Self {
        Self::Transient { error, retry_after }
    }

    pub(crate) fn permanent(error: E) -> Self {
        Self::Permanent(error)
    }

    pub(crate) fn into_inner(self) -> E {
        match self {
            Self::Transient { error, .. } | Self::Permanent(error) => error,
        }
    }
}

pub(crate) fn is_transient_status(status: StatusCode) -> bool {
    matches!(status.as_u16(), 408 | 429 | 500 | 502 | 503 | 504)
}

/// Returns true only for transient transport errors.
/// Certificate, trust, TLS protocol, builder, redirect, and non-transient status errors fail fast.
pub(crate) fn is_transient_reqwest_error(error: &reqwest::Error) -> bool {
    if error.is_builder() || error.is_redirect() {
        return false;
    }
    if let Some(status) = error.status() {
        return is_transient_status(status);
    }
    match classify_error_chain(error) {
        Some(false) => false,
        Some(true) => true,
        None => error.is_timeout() || error.is_connect() || error.is_body(),
    }
}

/// Walks an error chain including `io::Error::get_ref()` (since `io::Error::source()`
/// skips the immediate custom inner error). Returns `Some(false)` on non-retryable
/// TLS/protocol/data errors, `Some(true)` on transient I/O errors, or `None` otherwise.
fn classify_error_chain(err: &(dyn StdError + 'static)) -> Option<bool> {
    if err.downcast_ref::<rustls::Error>().is_some() {
        return Some(false);
    }
    let mut transient_io = false;
    if let Some(io_err) = err.downcast_ref::<io::Error>() {
        if let Some(inner) = io_err.get_ref() {
            if classify_error_chain(inner) == Some(false) {
                return Some(false);
            }
        }
        match io_err.kind() {
            io::ErrorKind::InvalidData
            | io::ErrorKind::InvalidInput
            | io::ErrorKind::PermissionDenied
            | io::ErrorKind::Unsupported => return Some(false),
            io::ErrorKind::ConnectionReset
            | io::ErrorKind::ConnectionAborted
            | io::ErrorKind::ConnectionRefused
            | io::ErrorKind::BrokenPipe
            | io::ErrorKind::TimedOut
            | io::ErrorKind::UnexpectedEof
            | io::ErrorKind::Interrupted
            | io::ErrorKind::WouldBlock
            | io::ErrorKind::NotConnected => transient_io = true,
            _ => {}
        }
    }
    if let Some(source) = err.source() {
        match classify_error_chain(source) {
            Some(false) => return Some(false),
            Some(true) => transient_io = true,
            None => {}
        }
    }
    transient_io.then_some(true)
}

/// Parses an HTTP `Retry-After` header (delay-seconds or RFC 2822 / IMF-fixdate).
pub(crate) fn parse_retry_after(headers: &HeaderMap, now: SystemTime) -> Option<Duration> {
    let raw = headers.get(RETRY_AFTER)?.to_str().ok()?.trim();
    if raw.is_empty() {
        return None;
    }
    if raw.bytes().all(|b| b.is_ascii_digit()) {
        // Oversized valid integers saturate to u64::MAX so they always exceed remaining budget.
        let secs = raw.parse::<u64>().unwrap_or(u64::MAX);
        return Some(Duration::from_secs(secs));
    }
    let target_unix = DateTime::parse_from_rfc2822(raw).ok()?.timestamp();
    let now_unix = now.duration_since(UNIX_EPOCH).ok()?.as_secs() as i64;
    let delta = target_unix.saturating_sub(now_unix).max(0) as u64;
    Some(Duration::from_secs(delta))
}

fn compute_backoff(policy: RetryPolicy, attempt: usize) -> Duration {
    let shift = attempt.saturating_sub(1).min(30) as u32;
    let base = policy
        .base_delay
        .saturating_mul(1u32 << shift)
        .min(policy.max_delay);
    if !policy.jitter || base.is_zero() {
        return base;
    }
    let full_ms = base.as_millis().min(u64::MAX as u128) as u64;
    if full_ms <= 1 {
        return base;
    }
    Duration::from_millis(rand::rng().random_range((full_ms / 2)..=full_ms))
}

async fn sleep_cancellable(delay: Duration, is_cancelled: &mut impl FnMut() -> bool) -> bool {
    if delay.is_zero() {
        return !is_cancelled();
    }
    let wake_at = Instant::now() + delay;
    loop {
        if is_cancelled() {
            return false;
        }
        let now = Instant::now();
        if now >= wake_at {
            return true;
        }
        let step = (wake_at - now).min(CANCEL_POLL_INTERVAL);
        tokio::time::sleep(step).await;
    }
}

/// Runs `op` up to `policy.max_attempts` times within `deadline`.
/// Honors `Retry-After`, stopping immediately if the delay cannot fit within the remaining budget.
pub(crate) async fn run_with_retry<T, E, F, Fut, C, CancelErr>(
    policy: RetryPolicy,
    deadline: Instant,
    mut is_cancelled: C,
    mut cancelled_error: CancelErr,
    mut op: F,
) -> Result<T, E>
where
    F: FnMut(usize) -> Fut,
    Fut: Future<Output = Result<T, AttemptError<E>>>,
    C: FnMut() -> bool,
    CancelErr: FnMut() -> E,
{
    let max_attempts = policy.max_attempts.max(1);
    for attempt in 1..=max_attempts {
        if is_cancelled() {
            return Err(cancelled_error());
        }
        match op(attempt).await {
            Ok(value) => return Ok(value),
            Err(AttemptError::Permanent(error)) => return Err(error),
            Err(AttemptError::Transient { error, retry_after }) => {
                if attempt >= max_attempts {
                    return Err(error);
                }
                if is_cancelled() {
                    return Err(cancelled_error());
                }
                let remaining = deadline.saturating_duration_since(Instant::now());
                if remaining.is_zero() {
                    return Err(error);
                }
                let delay = match retry_after {
                    Some(server_delay) => server_delay,
                    None => compute_backoff(policy, attempt),
                };
                if delay >= remaining {
                    return Err(error);
                }
                if !sleep_cancellable(delay, &mut is_cancelled).await {
                    return Err(cancelled_error());
                }
            }
        }
    }
    unreachable!("max_attempts is at least 1")
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::{
        atomic::{AtomicBool, AtomicUsize, Ordering},
        Arc,
    };
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    #[test]
    fn classifies_transient_and_terminal_status_codes() {
        for status in [
            StatusCode::REQUEST_TIMEOUT,
            StatusCode::TOO_MANY_REQUESTS,
            StatusCode::INTERNAL_SERVER_ERROR,
            StatusCode::BAD_GATEWAY,
            StatusCode::SERVICE_UNAVAILABLE,
            StatusCode::GATEWAY_TIMEOUT,
        ] {
            assert!(is_transient_status(status), "{status} should be transient");
        }
        for status in [
            StatusCode::OK,
            StatusCode::MOVED_PERMANENTLY,
            StatusCode::FOUND,
            StatusCode::BAD_REQUEST,
            StatusCode::UNAUTHORIZED,
            StatusCode::FORBIDDEN,
            StatusCode::NOT_FOUND,
            StatusCode::CONFLICT,
            StatusCode::GONE,
            StatusCode::NOT_IMPLEMENTED,
        ] {
            assert!(!is_transient_status(status), "{status} should fail fast");
        }
    }

    #[test]
    fn parses_retry_after_seconds_and_http_dates() {
        let mut headers = HeaderMap::new();
        headers.insert(RETRY_AFTER, "5".parse().unwrap());
        assert_eq!(
            parse_retry_after(&headers, UNIX_EPOCH),
            Some(Duration::from_secs(5))
        );

        let now = UNIX_EPOCH + Duration::from_secs(1_769_904_000); // 2026-02-01T00:00:00Z
        headers.insert(RETRY_AFTER, "Sun, 01 Feb 2026 00:00:45 GMT".parse().unwrap());
        assert_eq!(
            parse_retry_after(&headers, now),
            Some(Duration::from_secs(45))
        );

        headers.insert(RETRY_AFTER, "Sat, 31 Jan 2026 23:59:00 GMT".parse().unwrap());
        assert_eq!(parse_retry_after(&headers, now), Some(Duration::ZERO));

        headers.insert(RETRY_AFTER, "not-a-date".parse().unwrap());
        assert_eq!(parse_retry_after(&headers, now), None);

        headers.insert(
            RETRY_AFTER,
            "999999999999999999999999999999999".parse().unwrap(),
        );
        assert_eq!(
            parse_retry_after(&headers, now),
            Some(Duration::from_secs(u64::MAX))
        );
    }

    #[tokio::test(start_paused = true)]
    async fn oversized_retry_after_integer_stops_immediately_without_wrapping() {
        use futures_util::FutureExt;

        let mut headers = HeaderMap::new();
        headers.insert(
            RETRY_AFTER,
            "999999999999999999999999999999999".parse().unwrap(),
        );
        let retry_after = parse_retry_after(&headers, UNIX_EPOCH);
        assert_eq!(retry_after, Some(Duration::from_secs(u64::MAX)));

        let attempts = Arc::new(AtomicUsize::new(0));
        let counter = attempts.clone();
        let deadline = Instant::now() + Duration::from_secs(30);
        let result: Option<Result<(), &str>> = run_with_retry(
            RetryPolicy {
                max_attempts: 4,
                base_delay: Duration::from_millis(5),
                max_delay: Duration::from_millis(50),
                jitter: false,
            },
            deadline,
            || false,
            || "cancelled",
            move |_| {
                let counter = counter.clone();
                async move {
                    counter.fetch_add(1, Ordering::SeqCst);
                    Err(AttemptError::transient_with_retry_after(
                        "rate-limited",
                        retry_after,
                    ))
                }
            },
        )
        .now_or_never();
        assert_eq!(result, Some(Err("rate-limited")));
        assert_eq!(attempts.load(Ordering::SeqCst), 1);
    }

    #[tokio::test(start_paused = true)]
    async fn retry_after_exceeding_remaining_budget_stops_immediately() {
        use futures_util::FutureExt;

        let attempts = Arc::new(AtomicUsize::new(0));
        let counter = attempts.clone();
        let deadline = Instant::now() + Duration::from_secs(2);
        let result: Option<Result<(), &str>> = run_with_retry(
            RetryPolicy {
                max_attempts: 4,
                base_delay: Duration::from_millis(5),
                max_delay: Duration::from_millis(50),
                jitter: false,
            },
            deadline,
            || false,
            || "cancelled",
            move |_| {
                let counter = counter.clone();
                async move {
                    counter.fetch_add(1, Ordering::SeqCst);
                    Err(AttemptError::transient_with_retry_after(
                        "rate-limited",
                        Some(Duration::from_secs(60)),
                    ))
                }
            },
        )
        .now_or_never();
        assert_eq!(result, Some(Err("rate-limited")));
        assert_eq!(attempts.load(Ordering::SeqCst), 1);
    }

    #[tokio::test(start_paused = true)]
    async fn retry_after_within_budget_waits_requested_delay_and_retries() {
        let attempts = Arc::new(AtomicUsize::new(0));
        let counter = attempts.clone();
        let entered_backoff = Arc::new(tokio::sync::Notify::new());
        let signal_backoff = entered_backoff.clone();
        let start = Instant::now();
        let second_attempt_at = Arc::new(std::sync::Mutex::new(None));
        let record_second = second_attempt_at.clone();
        let deadline = start + Duration::from_secs(30);
        let handle = tokio::spawn(async move {
            run_with_retry(
                RetryPolicy {
                    max_attempts: 4,
                    base_delay: Duration::from_millis(5),
                    max_delay: Duration::from_millis(50),
                    jitter: false,
                },
                deadline,
                || false,
                || "cancelled",
                move |attempt| {
                    let counter = counter.clone();
                    let signal_backoff = signal_backoff.clone();
                    let record_second = record_second.clone();
                    async move {
                        counter.fetch_add(1, Ordering::SeqCst);
                        if attempt == 1 {
                            signal_backoff.notify_one();
                            Err(AttemptError::transient_with_retry_after(
                                "rate-limited",
                                Some(Duration::from_secs(3)),
                            ))
                        } else {
                            *record_second.lock().unwrap() = Some(Instant::now());
                            Ok("recovered")
                        }
                    }
                },
            )
            .await
        });
        entered_backoff.notified().await;
        tokio::time::advance(Duration::from_secs(2)).await;
        assert_eq!(attempts.load(Ordering::SeqCst), 1);
        tokio::time::advance(Duration::from_secs(1)).await;
        assert_eq!(handle.await.unwrap(), Ok("recovered"));
        assert_eq!(attempts.load(Ordering::SeqCst), 2);
        assert_eq!(
            second_attempt_at.lock().unwrap().unwrap().duration_since(start),
            Duration::from_secs(3),
            "second attempt must run at the exact Retry-After delay"
        );
    }

    #[tokio::test(start_paused = true)]
    async fn cancellation_during_backoff_stops_before_second_attempt() {
        let cancelled = Arc::new(AtomicBool::new(false));
        let cancel_flag = cancelled.clone();
        let entered_backoff = Arc::new(tokio::sync::Notify::new());
        let signal_backoff = entered_backoff.clone();
        let attempts = Arc::new(AtomicUsize::new(0));
        let counter = attempts.clone();
        let start = Instant::now();
        let deadline = start + Duration::from_secs(30);

        let handle = tokio::spawn(async move {
            run_with_retry(
                RetryPolicy {
                    max_attempts: 4,
                    base_delay: Duration::from_secs(5),
                    max_delay: Duration::from_secs(10),
                    jitter: false,
                },
                deadline,
                || cancelled.load(Ordering::SeqCst),
                || "cancelled",
                move |_| {
                    let counter = counter.clone();
                    let signal_backoff = signal_backoff.clone();
                    async move {
                        counter.fetch_add(1, Ordering::SeqCst);
                        signal_backoff.notify_one();
                        Err::<(), _>(AttemptError::transient("temporary"))
                    }
                },
            )
            .await
        });

        entered_backoff.notified().await;
        tokio::time::advance(Duration::from_millis(25)).await;
        cancel_flag.store(true, Ordering::SeqCst);
        tokio::time::advance(CANCEL_POLL_INTERVAL).await;
        assert_eq!(handle.await.unwrap(), Err("cancelled"));
        let stopped = Instant::now();
        assert_eq!(attempts.load(Ordering::SeqCst), 1);
        let waited = stopped - start;
        assert!(
            waited < Duration::from_secs(1),
            "cancellation must complete during backoff, not after full 5s delay (waited {waited:?})"
        );
    }

    #[tokio::test]
    async fn tls_alert_errors_fail_fast_without_retry() {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        let accepted = Arc::new(AtomicUsize::new(0));
        let accepted_server = accepted.clone();
        let server = tokio::spawn(async move {
            if let Ok((mut socket, _)) = listener.accept().await {
                accepted_server.fetch_add(1, Ordering::SeqCst);
                // Drain the full TLS ClientHello record so closing does not emit TCP RST.
                let mut record_header = [0u8; 5];
                if socket.read_exact(&mut record_header).await.is_ok() {
                    let payload_len = u16::from_be_bytes([record_header[3], record_header[4]]) as usize;
                    let mut payload = vec![0u8; payload_len];
                    let _ = socket.read_exact(&mut payload).await;
                }
                // Fatal TLS alert: bad_certificate (level=2, desc=42).
                let _ = socket
                    .write_all(&[0x15, 0x03, 0x03, 0x00, 0x02, 0x02, 0x2a])
                    .await;
                let _ = socket.shutdown().await;
                let mut eof = [0u8; 64];
                let _ = socket.read(&mut eof).await;
            }
        });
        let client = crate::http_transport::client_builder()
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .build()
            .unwrap();
        let url = format!("https://{address}/artifact");
        let attempts = Arc::new(AtomicUsize::new(0));
        let counter = attempts.clone();
        let result: Result<(), reqwest::Error> = run_with_retry(
            RetryPolicy {
                max_attempts: 4,
                base_delay: Duration::from_millis(5),
                max_delay: Duration::from_millis(20),
                jitter: false,
            },
            Instant::now() + crate::test_support::NO_DEADLINE,
            || false,
            || unreachable!("not cancelled"),
            move |_| {
                let client = client.clone();
                let url = url.clone();
                let counter = counter.clone();
                async move {
                    counter.fetch_add(1, Ordering::SeqCst);
                    match client.get(&url).send().await {
                        Ok(_) => Ok(()),
                        Err(error) if is_transient_reqwest_error(&error) => {
                            Err(AttemptError::transient(error))
                        }
                        Err(error) => Err(AttemptError::permanent(error)),
                    }
                }
            },
        )
        .await;
        assert!(result.is_err());
        assert_eq!(
            attempts.load(Ordering::SeqCst),
            1,
            "TLS alert must fail fast: {result:?}"
        );
        assert_eq!(accepted.load(Ordering::SeqCst), 1);
        server.await.unwrap();
    }
}
