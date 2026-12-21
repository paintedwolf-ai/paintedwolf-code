//! Bounded transient retry policy for replayable HTTP downloads.

use std::error::Error as StdError;
use std::future::Future;
use std::io;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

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
    if has_non_retryable_source(error) {
        return false;
    }
    if error.is_timeout() || error.is_connect() || error.is_body() {
        return true;
    }
    has_transient_io_source(error)
}

fn has_non_retryable_source(error: &dyn StdError) -> bool {
    let mut current: Option<&dyn StdError> = Some(error);
    while let Some(err) = current {
        if err.downcast_ref::<rustls::Error>().is_some() {
            return true;
        }
        if let Some(io_err) = err.downcast_ref::<io::Error>() {
            if matches!(
                io_err.kind(),
                io::ErrorKind::InvalidData
                    | io::ErrorKind::InvalidInput
                    | io::ErrorKind::PermissionDenied
                    | io::ErrorKind::Unsupported
            ) {
                return true;
            }
        }
        current = err.source();
    }
    false
}

fn has_transient_io_source(error: &dyn StdError) -> bool {
    let mut current: Option<&dyn StdError> = Some(error);
    while let Some(err) = current {
        if let Some(io_err) = err.downcast_ref::<io::Error>() {
            if matches!(
                io_err.kind(),
                io::ErrorKind::ConnectionReset
                    | io::ErrorKind::ConnectionAborted
                    | io::ErrorKind::ConnectionRefused
                    | io::ErrorKind::BrokenPipe
                    | io::ErrorKind::TimedOut
                    | io::ErrorKind::UnexpectedEof
                    | io::ErrorKind::Interrupted
                    | io::ErrorKind::WouldBlock
                    | io::ErrorKind::NotConnected
            ) {
                return true;
            }
        }
        current = err.source();
    }
    false
}

/// Parses an HTTP `Retry-After` header (delay-seconds or IMF-fixdate).
pub(crate) fn parse_retry_after(headers: &HeaderMap, now: SystemTime) -> Option<Duration> {
    let raw = headers.get(RETRY_AFTER)?.to_str().ok()?.trim();
    if raw.is_empty() {
        return None;
    }
    if let Ok(secs) = raw.parse::<u64>() {
        return Some(Duration::from_secs(secs));
    }
    let target_unix = parse_imf_fixdate(raw)?;
    let now_unix = now.duration_since(UNIX_EPOCH).ok()?.as_secs() as i64;
    let delta = target_unix.saturating_sub(now_unix).max(0) as u64;
    Some(Duration::from_secs(delta))
}

/// Parses RFC 9110 IMF-fixdate (`Sun, 06 Nov 1994 08:49:37 GMT`) into unix seconds.
fn parse_imf_fixdate(value: &str) -> Option<i64> {
    let mut parts = value.split_ascii_whitespace();
    let _dow = parts.next()?;
    let day: u32 = parts.next()?.parse().ok()?;
    let month = match parts.next()? {
        "Jan" => 1u32,
        "Feb" => 2,
        "Mar" => 3,
        "Apr" => 4,
        "May" => 5,
        "Jun" => 6,
        "Jul" => 7,
        "Aug" => 8,
        "Sep" => 9,
        "Oct" => 10,
        "Nov" => 11,
        "Dec" => 12,
        _ => return None,
    };
    let year: i64 = parts.next()?.parse().ok()?;
    let time = parts.next()?;
    let zone = parts.next()?;
    if parts.next().is_some() || zone != "GMT" || !(1..=31).contains(&day) || year < 1970 {
        return None;
    }
    let mut time_parts = time.split(':');
    let hour: i64 = time_parts.next()?.parse().ok()?;
    let minute: i64 = time_parts.next()?.parse().ok()?;
    let second: i64 = time_parts.next()?.parse().ok()?;
    if time_parts.next().is_some() || hour > 23 || minute > 59 || second > 60 {
        return None;
    }
    let y = if month <= 2 { year - 1 } else { year };
    let era = y.div_euclid(400);
    let yoe = y - era * 400;
    let mp = (i64::from(month) + 9) % 12;
    let doy = (153 * mp + 2) / 5 + i64::from(day) - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    let days = era * 146_097 + doe - 719_468;
    Some(days * 86_400 + hour * 3600 + minute * 60 + second)
}

fn compute_backoff(policy: RetryPolicy, attempt: usize) -> Duration {
    let shift = attempt.saturating_sub(1).min(30) as u32;
    let multiplier = 1u32 << shift;
    let base = policy
        .base_delay
        .saturating_mul(multiplier)
        .min(policy.max_delay);
    if !policy.jitter || base.is_zero() {
        return base;
    }
    let full_ms = base.as_millis().min(u64::MAX as u128) as u64;
    if full_ms <= 1 {
        return base;
    }
    let half_ms = full_ms / 2;
    let jittered_ms = rand::rng().random_range(half_ms..=full_ms);
    Duration::from_millis(jittered_ms)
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
                    Some(server_delay) => {
                        if server_delay >= remaining {
                            return Err(error);
                        }
                        server_delay
                    }
                    None => {
                        let backoff = compute_backoff(policy, attempt);
                        if backoff >= remaining {
                            return Err(error);
                        }
                        backoff
                    }
                };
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
    }

    #[tokio::test]
    async fn retry_after_exceeding_remaining_budget_stops_immediately() {
        let attempts = Arc::new(AtomicUsize::new(0));
        let counter = attempts.clone();
        let started = Instant::now();
        let result: Result<(), &str> = run_with_retry(
            RetryPolicy {
                max_attempts: 4,
                base_delay: Duration::from_millis(5),
                max_delay: Duration::from_millis(50),
                jitter: false,
            },
            Instant::now() + Duration::from_secs(2),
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
        .await;
        assert_eq!(result, Err("rate-limited"));
        assert_eq!(attempts.load(Ordering::SeqCst), 1);
        assert!(started.elapsed() < Duration::from_millis(250));
    }

    #[tokio::test]
    async fn cancellation_during_backoff_stops_retry_promptly() {
        let cancelled = Arc::new(AtomicBool::new(false));
        let cancel_flag = cancelled.clone();
        let attempts = Arc::new(AtomicUsize::new(0));
        let counter = attempts.clone();
        tokio::spawn(async move {
            tokio::time::sleep(Duration::from_millis(30)).await;
            cancel_flag.store(true, Ordering::SeqCst);
        });
        let started = Instant::now();
        let result: Result<(), &str> = run_with_retry(
            RetryPolicy {
                max_attempts: 4,
                base_delay: Duration::from_secs(5),
                max_delay: Duration::from_secs(10),
                jitter: false,
            },
            Instant::now() + Duration::from_secs(30),
            || cancelled.load(Ordering::SeqCst),
            || "cancelled",
            move |_| {
                let counter = counter.clone();
                async move {
                    counter.fetch_add(1, Ordering::SeqCst);
                    Err(AttemptError::transient("temporary"))
                }
            },
        )
        .await;
        assert_eq!(result, Err("cancelled"));
        assert_eq!(attempts.load(Ordering::SeqCst), 1);
        assert!(started.elapsed() < Duration::from_millis(500));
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
                let mut buf = [0u8; 512];
                let _ = socket.read(&mut buf).await;
                // Fatal TLS alert: bad_certificate (level=2, desc=42).
                let _ = socket.write_all(&[0x15, 0x03, 0x03, 0x00, 0x02, 0x02, 0x2a]).await;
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
            Instant::now() + Duration::from_secs(10),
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
        assert_eq!(attempts.load(Ordering::SeqCst), 1);
        assert_eq!(accepted.load(Ordering::SeqCst), 1);
        server.await.unwrap();
    }
}
