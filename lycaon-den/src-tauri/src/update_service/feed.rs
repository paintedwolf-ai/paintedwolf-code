//! Channel pointers are authenticated and replay-checked before their offers are accepted.
use super::{
    persistence, verification, Candidate, Failure, RolloutEligibility, Trust, UpdateChannel,
    UpdateError, CHECK_REQUEST_TIMEOUT,
};
use futures_util::StreamExt;
use serde::Deserialize;
use std::collections::BTreeMap;

const MAX_MANIFEST_BYTES: u64 = 1024 * 1024;
const MAX_SIGNATURE_BYTES: u64 = 16 * 1024;

/// The updater platform key of this build, matching `packaging/release-platforms.json`.
pub fn target() -> &'static str {
    match (std::env::consts::OS, std::env::consts::ARCH) {
        ("macos", "aarch64") => "darwin-aarch64",
        ("macos", "x86_64") => "darwin-x86_64",
        ("linux", "x86_64") => "linux-x86_64",
        ("linux", "aarch64") => "linux-aarch64",
        ("windows", "x86_64") => "windows-x86_64",
        _ => "unsupported",
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Manifest {
    version: String,
    notes: String,
    #[serde(default)]
    pub_date: String,
    platforms: BTreeMap<String, PlatformEntry>,
    update_keys: UpdateKeys,
    #[serde(default)]
    withdrawn: Option<bool>,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PlatformEntry {
    signature: String,
    url: String,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct UpdateKeys {
    signing_generation: u64,
    embedded_generation: u64,
    signing_key_fingerprint: String,
    embedded_key_fingerprint: String,
}

/// A release the feed currently offers to this build.
#[derive(Debug)]
pub struct Offer {
    pub candidate: Candidate,
    /// Seconds since the manifest's publication, when its date is well formed.
    pub published_age_secs: Option<u64>,
}

#[derive(Debug, Clone)]
pub enum FeedFailure {
    Transient(UpdateError),
    Rejected(UpdateError),
    State(UpdateError),
}
impl FeedFailure {
    pub fn error(self) -> UpdateError {
        match self {
            Self::Transient(error) | Self::State(error) => error,
            Self::Rejected(error) => UpdateError::new(Failure::FeedRejected, error),
        }
    }
}
impl From<UpdateError> for FeedFailure {
    fn from(error: UpdateError) -> Self {
        match error.code {
            Failure::CheckFailed => Self::Transient(error),
            Failure::InvalidRelease | Failure::InvalidVersion => Self::Rejected(error),
            _ => Self::State(error),
        }
    }
}

pub async fn fetch(
    channel: UpdateChannel,
    running_version: &str,
    trust: &Trust,
) -> Result<Option<Offer>, FeedFailure> {
    fetch_with_deadline(channel, running_version, trust, CHECK_REQUEST_TIMEOUT).await
}

pub async fn fetch_with_deadline(
    channel: UpdateChannel,
    running_version: &str,
    trust: &Trust,
    deadline: std::time::Duration,
) -> Result<Option<Offer>, FeedFailure> {
    let deadline = tokio::time::Instant::now() + deadline;
    let running = semver::Version::parse(running_version)
        .map_err(|e| UpdateError::new(Failure::InvalidVersion, e))?;
    let endpoint = trust.endpoint(channel);
    let (manifest, signature) = tokio::time::timeout_at(deadline, async {
        let manifest = fetch_bytes(&endpoint, MAX_MANIFEST_BYTES, deadline).await?;
        let signature =
            fetch_bytes(&format!("{endpoint}.sig"), MAX_SIGNATURE_BYTES, deadline).await?;
        Ok::<_, UpdateError>((manifest, signature))
    })
    .await
    .map_err(|_| {
        UpdateError::new(
            Failure::CheckFailed,
            "The update feed did not respond in time",
        )
    })??;
    let state = persistence::preferences_dir()?;
    tokio::time::timeout_at(
        deadline,
        accept_pointer(&manifest, &signature, channel, trust, &state, &running, super::now()),
    )
    .await
    .map_err(|_| UpdateError::new(Failure::StateUnavailable, "The update feed record is busy"))?
}

/// Verifies a fetched channel pointer against `trust`, records its timestamp in the replay
/// watermark under `state`, and interprets it for this build. A pointer that fails
/// verification never reaches the watermark.
pub async fn accept_pointer(
    manifest: &[u8],
    signature: &[u8],
    channel: UpdateChannel,
    trust: &Trust,
    state: &std::path::Path,
    running: &semver::Version,
    now: u64,
) -> Result<Option<Offer>, FeedFailure> {
    let signature = std::str::from_utf8(signature)
        .map_err(|e| UpdateError::new(Failure::InvalidRelease, e))?;
    let feed_name = trust.feed_name(channel);
    let comment = verification::verify_feed(manifest, signature, &trust.feed_key, &feed_name)
        .map_err(|e| UpdateError::new(Failure::InvalidRelease, e))?;
    super::feed_state::accept(state, &feed_name, comment.timestamp).await?;
    offer(
        manifest,
        &comment.version,
        channel,
        trust,
        running,
        now,
        super::installer::CHECK_ONLY,
    )
    .map_err(Into::into)
}

/// A feed read names only its static URL: no query and no identifying header.
fn feed_request(client: &reqwest::Client, url: &str) -> reqwest::RequestBuilder {
    client
        .get(url)
        .header("Cache-Control", "no-cache, no-store")
}

async fn fetch_bytes(
    url: &str,
    cap: u64,
    deadline: tokio::time::Instant,
) -> Result<Vec<u8>, UpdateError> {
    let client = crate::http_transport::update_client(url, CHECK_REQUEST_TIMEOUT)
        .await
        .map_err(|error| UpdateError::new(Failure::CheckFailed, error))?;
    fetch_bytes_with_client(
        &client,
        url,
        cap,
        deadline,
        crate::http_transport::retry::RetryPolicy::default(),
    )
    .await
}

async fn fetch_bytes_with_client(
    client: &reqwest::Client,
    url: &str,
    cap: u64,
    deadline: tokio::time::Instant,
    policy: crate::http_transport::retry::RetryPolicy,
) -> Result<Vec<u8>, UpdateError> {
    use crate::http_transport::retry::{
        is_transient_reqwest_error, is_transient_status, parse_retry_after, run_with_retry,
        AttemptError,
    };

    run_with_retry(
        policy,
        deadline,
        || false,
        || UpdateError::from(Failure::Cancelled),
        |_| async {
            let response = match feed_request(client, url).send().await {
                Ok(response) => response,
                Err(error) => {
                    let transient = is_transient_reqwest_error(&error);
                    let mapped = UpdateError::transport(error);
                    return Err(if transient {
                        AttemptError::transient(mapped)
                    } else {
                        AttemptError::permanent(mapped)
                    });
                }
            };
            let status = response.status();
            if !status.is_success() {
                let transient = is_transient_status(status);
                let code = if transient || status.is_server_error() {
                    Failure::CheckFailed
                } else {
                    Failure::InvalidRelease
                };
                let error = UpdateError::new(code, format!("{url} returned HTTP {status}"));
                return Err(if transient {
                    let retry_after =
                        parse_retry_after(response.headers(), std::time::SystemTime::now());
                    AttemptError::transient_with_retry_after(error, retry_after)
                } else {
                    AttemptError::permanent(error)
                });
            }
            let expected_len = response.content_length();
            if expected_len.is_some_and(|length| length > cap) {
                return Err(AttemptError::permanent(UpdateError::new(
                    Failure::InvalidRelease,
                    format!("{url} exceeds its size limit"),
                )));
            }
            let mut bytes = Vec::new();
            let mut stream = response.bytes_stream();
            while let Some(chunk) = stream.next().await {
                let chunk = match chunk {
                    Ok(chunk) => chunk,
                    Err(error) => {
                        let transient = is_transient_reqwest_error(&error);
                        let mapped = UpdateError::transport(error);
                        return Err(if transient {
                            AttemptError::transient(mapped)
                        } else {
                            AttemptError::permanent(mapped)
                        });
                    }
                };
                if bytes.len() as u64 + chunk.len() as u64 > cap {
                    return Err(AttemptError::permanent(UpdateError::new(
                        Failure::InvalidRelease,
                        format!("{url} exceeds its size limit"),
                    )));
                }
                bytes.extend_from_slice(&chunk);
            }
            if expected_len.is_some_and(|expected| (bytes.len() as u64) < expected) {
                return Err(AttemptError::transient(UpdateError::new(
                    Failure::CheckFailed,
                    format!("{url} ended before its declared length"),
                )));
            }
            Ok(bytes)
        },
    )
    .await
}

/// Interprets a verified manifest for this build. `now` is the unix time used for the rollout age.
/// A check-only build has no artifact in the feed and announces the version alone.
fn offer(
    manifest: &[u8],
    signed_version: &str,
    channel: UpdateChannel,
    trust: &Trust,
    running: &semver::Version,
    now: u64,
    check_only: bool,
) -> Result<Option<Offer>, UpdateError> {
    let generation = trust.generation;
    let manifest: Manifest = serde_json::from_slice(manifest)
        .map_err(|e| UpdateError::new(Failure::InvalidRelease, e))?;
    if manifest.version != signed_version {
        return Err(UpdateError::new(
            Failure::InvalidRelease,
            "Feed signature binds a different version than the manifest announces",
        ));
    }
    if manifest.update_keys.signing_generation != generation
        || manifest.update_keys.embedded_generation < generation
        || manifest.update_keys.embedded_generation > generation + 1
        || !persistence::hex_digest(&manifest.update_keys.signing_key_fingerprint)
        || !persistence::hex_digest(&manifest.update_keys.embedded_key_fingerprint)
    {
        return Err(UpdateError::new(
            Failure::InvalidRelease,
            "Feed names a key generation this build does not trust",
        ));
    }
    match manifest.withdrawn {
        Some(true) => return Ok(None),
        Some(false) => {
            return Err(UpdateError::new(
                Failure::InvalidRelease,
                "Feed carries an invalid withdrawal marker",
            ))
        }
        None => {}
    }
    let version = semver::Version::parse(&manifest.version)
        .map_err(|e| UpdateError::new(Failure::InvalidVersion, e))?;
    if channel == UpdateChannel::Stable && !version.pre.is_empty() {
        return Err(UpdateError::new(
            Failure::InvalidRelease,
            "The stable feed offered a prerelease",
        ));
    }
    if version <= *running {
        return Ok(None);
    }
    let platform = target();
    if manifest.notes.trim().is_empty() {
        return Err(UpdateError::new(
            Failure::InvalidRelease,
            "Feed entry is incomplete",
        ));
    }
    let (artifact_url, artifact_signature) = match manifest.platforms.get(platform) {
        None if check_only => (String::new(), String::new()),
        None => {
            return Err(UpdateError::new(
                Failure::InvalidRelease,
                format!("Feed has no artifact for {platform}"),
            ))
        }
        Some(entry) => {
            if !entry
                .url
                .strip_prefix(trust.origin.as_str())
                .is_some_and(|path| path.starts_with('/'))
            {
                return Err(UpdateError::new(
                    Failure::InvalidRelease,
                    "Feed artifact is not served by the release origin",
                ));
            }
            if entry.signature.trim().is_empty() {
                return Err(UpdateError::new(
                    Failure::InvalidRelease,
                    "Feed entry is incomplete",
                ));
            }
            (entry.url.clone(), entry.signature.clone())
        }
    };
    let mut candidate = Candidate {
        release_id: String::new(),
        version: manifest.version,
        channel,
        platform: platform.into(),
        signing_generation: generation,
        artifact_url,
        artifact_signature,
        notes: Some(manifest.notes),
        rollout_eligibility: RolloutEligibility::Eligible,
    };
    candidate.release_id = candidate.identity();
    let published_age_secs = parse_rfc3339(&manifest.pub_date)
        .map(|published| (now as i64).saturating_sub(published).max(0) as u64);
    Ok(Some(Offer {
        candidate,
        published_age_secs,
    }))
}

fn days_in_month(year: i64, month: u32) -> Option<u32> {
    let leap = (year % 4 == 0 && year % 100 != 0) || year % 400 == 0;
    match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => Some(31),
        4 | 6 | 9 | 11 => Some(30),
        2 => Some(if leap { 29 } else { 28 }),
        _ => None,
    }
}

/// Parses `YYYY-MM-DDThh:mm:ss[.frac](Z|±hh:mm)` into unix seconds.
pub(super) fn parse_rfc3339(value: &str) -> Option<i64> {
    let value = value.trim();
    let (date, rest) = value.split_once(['T', 't'])?;
    let mut date_parts = date.split('-');
    let year: i64 = date_parts.next()?.parse().ok()?;
    let month: u32 = date_parts.next()?.parse().ok()?;
    let day: u32 = date_parts.next()?.parse().ok()?;
    let max_day = days_in_month(year, month)?;
    if date_parts.next().is_some() || day == 0 || day > max_day {
        return None;
    }
    let offset_at = rest.find(['Z', 'z', '+', '-'])?;
    let (time, offset) = rest.split_at(offset_at);
    let time = match time.split_once('.') {
        Some((whole, frac)) => {
            if frac.is_empty() || !frac.bytes().all(|b| b.is_ascii_digit()) {
                return None;
            }
            whole
        }
        None => time,
    };
    let mut time_parts = time.split(':');
    let hour: i64 = time_parts.next()?.parse().ok()?;
    let minute: i64 = time_parts.next()?.parse().ok()?;
    let second: i64 = time_parts.next()?.parse().ok()?;
    if time_parts.next().is_some() || hour > 23 || minute > 59 || second > 60 {
        return None;
    }
    let offset_secs = match offset {
        "Z" | "z" => 0,
        _ => {
            let sign = if offset.starts_with('-') { -1 } else { 1 };
            let (oh, om) = offset[1..].split_once(':')?;
            let oh: i64 = oh.parse().ok()?;
            let om: i64 = om.parse().ok()?;
            if oh > 23 || om > 59 {
                return None;
            }
            sign * (oh * 3600 + om * 60)
        }
    };
    // Days from civil date (Howard Hinnant's algorithm).
    let y = if month <= 2 { year - 1 } else { year };
    let era = y.div_euclid(400);
    let yoe = y - era * 400;
    let mp = (i64::from(month) + 9) % 12;
    let doy = (153 * mp + 2) / 5 + i64::from(day) - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    let days = era * 146_097 + doe - 719_468;
    Some(days * 86_400 + hour * 3600 + minute * 60 + second - offset_secs)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::update_service::DOWNLOAD_ORIGIN;
    fn trust(generation: u64) -> Trust {
        Trust {
            generation,
            ..Trust::embedded()
        }
    }
    fn manifest(version: &str, extra: &str) -> Vec<u8> {
        format!(
            r#"{{"version":"{version}","notes":"Notes.","pub_date":"2026-02-01T00:00:00Z",
            "platforms":{{"{}":{{"signature":"sig","url":"{DOWNLOAD_ORIGIN}/releases/v{version}/app.tar.gz"}}}},
            "update_keys":{{"signing_generation":1,"embedded_generation":1,
            "signing_key_fingerprint":"{}","embedded_key_fingerprint":"{}"}}{extra}}}"#,
            target(),
            "a".repeat(64),
            "a".repeat(64)
        )
        .into_bytes()
    }
    fn running() -> semver::Version {
        semver::Version::parse("1.0.0").unwrap()
    }
    #[test]
    fn feed_requests_carry_no_identifying_header_or_query() {
        let client = crate::http_transport::client_builder().build().unwrap();
        for channel in [UpdateChannel::Stable, UpdateChannel::Preview] {
            let endpoint = Trust::embedded().endpoint(channel);
            for url in [endpoint.clone(), format!("{endpoint}.sig")] {
                let request = feed_request(&client, &url).build().unwrap();
                assert_eq!(request.method(), reqwest::Method::GET);
                assert_eq!(request.url().as_str(), url);
                assert_eq!(request.url().scheme(), "https");
                assert_eq!(request.url().host_str(), Some("downloads.paintedwolf.dev"));
                assert_eq!(request.url().query(), None);
                let headers: Vec<&str> =
                    request.headers().keys().map(|name| name.as_str()).collect();
                assert_eq!(headers, ["cache-control"]);
            }
        }
    }
    #[test]
    fn newer_signed_release_becomes_a_candidate_with_its_publication_age() {
        let published = parse_rfc3339("2026-02-01T00:00:00Z").unwrap() as u64;
        let offer = offer(
            &manifest("1.1.0", ""),
            "1.1.0",
            UpdateChannel::Stable,
            &trust(1),
            &running(),
            published + 3_600,
                false,
            )
        .unwrap()
        .unwrap();
        assert_eq!(offer.candidate.version, "1.1.0");
        assert_eq!(offer.published_age_secs, Some(3_600));
        assert!(offer.candidate.valid_identity());
        assert_eq!(offer.candidate.notes.as_deref(), Some("Notes."));
    }
    #[test]
    fn signed_version_manifest_version_and_running_version_are_reconciled() {
        assert_eq!(
            offer(
                &manifest("1.1.0", ""),
                "1.1.1",
                UpdateChannel::Stable,
                &trust(1),
                &running(),
                0,
                false,
            )
            .unwrap_err()
            .code,
            Failure::InvalidRelease
        );
        assert!(offer(
            &manifest("1.0.0", ""),
            "1.0.0",
            UpdateChannel::Stable,
            &trust(1),
            &running(),
            0,
                false,
            )
        .unwrap()
        .is_none());
        assert!(offer(
            &manifest("0.9.0", ""),
            "0.9.0",
            UpdateChannel::Stable,
            &trust(1),
            &running(),
            0,
                false,
            )
        .unwrap()
        .is_none());
    }
    #[test]
    fn withdrawn_prerelease_and_foreign_feeds_are_handled() {
        assert!(offer(
            &manifest("1.1.0", r#","withdrawn":true"#),
            "1.1.0",
            UpdateChannel::Stable,
            &trust(1),
            &running(),
            0,
                false,
            )
        .unwrap()
        .is_none());
        for (version, channel, generation) in [
            ("1.1.0-rc.1", UpdateChannel::Stable, 1),
            ("1.1.0", UpdateChannel::Stable, 2),
        ] {
            assert_eq!(
                offer(
                    &manifest(version, ""),
                    version,
                    channel,
                    &trust(generation),
                    &running(),
                    0,
                false,
            )
                .unwrap_err()
                .code,
                Failure::InvalidRelease
            );
        }
        assert!(offer(
            &manifest("1.1.0-rc.1", ""),
            "1.1.0-rc.1",
            UpdateChannel::Preview,
            &trust(1),
            &running(),
            0,
                false,
            )
        .unwrap()
        .is_some());
        let foreign = String::from_utf8(manifest("1.1.0", ""))
            .unwrap()
            .replace(DOWNLOAD_ORIGIN, "https://example.test");
        assert_eq!(
            offer(
                foreign.as_bytes(),
                "1.1.0",
                UpdateChannel::Stable,
                &trust(1),
                &running(),
                0,
                false,
            )
            .unwrap_err()
            .code,
            Failure::InvalidRelease
        );
    }
    #[test]
    fn check_only_builds_read_the_version_without_an_artifact() {
        let foreign = String::from_utf8(manifest("1.1.0", ""))
            .unwrap()
            .replace(target(), "other-platform");
        let stable = UpdateChannel::Stable;
        assert_eq!(
            offer(foreign.as_bytes(), "1.1.0", stable, &trust(1), &running(), 0, false)
                .unwrap_err()
                .code,
            Failure::InvalidRelease
        );
        let offered = offer(foreign.as_bytes(), "1.1.0", stable, &trust(1), &running(), 0, true)
            .unwrap()
            .unwrap();
        assert_eq!(offered.candidate.version, "1.1.0");
        assert!(offered.candidate.artifact_url.is_empty());
        assert!(offered.candidate.artifact_signature.is_empty());
        assert!(offered.candidate.valid_identity());
        // A present artifact entry is still validated for check-only builds.
        let bad_origin = String::from_utf8(manifest("1.1.0", ""))
            .unwrap()
            .replace(DOWNLOAD_ORIGIN, "https://example.test");
        assert!(offer(bad_origin.as_bytes(), "1.1.0", stable, &trust(1), &running(), 0, true).is_err());
        assert!(offer(&manifest("1.0.0", ""), "1.0.0", stable, &trust(1), &running(), 0, true)
            .unwrap()
            .is_none());
    }
    #[test]
    fn rfc3339_dates_convert_to_unix_seconds() {
        assert_eq!(parse_rfc3339("1970-01-01T00:00:00Z"), Some(0));
        assert_eq!(parse_rfc3339("2026-02-01T00:00:00Z"), Some(1_769_904_000));
        assert_eq!(
            parse_rfc3339("2026-02-01T02:30:00.250+02:30"),
            Some(1_769_904_000)
        );
        assert_eq!(
            parse_rfc3339("2026-01-31T23:00:00-01:00"),
            Some(1_769_904_000)
        );
        // Valid leap day is accepted.
        assert_eq!(parse_rfc3339("2024-02-29T00:00:00Z"), Some(1_709_164_800));
        assert_eq!(parse_rfc3339("2000-02-29T00:00:00Z"), Some(951_782_400));
        // Invalid calendar days (including day 0) and non-leap February 29 are rejected.
        assert_eq!(parse_rfc3339("2026-02-00T00:00:00Z"), None);
        assert_eq!(parse_rfc3339("2025-02-29T00:00:00Z"), None);
        assert_eq!(parse_rfc3339("2025-02-31T00:00:00Z"), None);
        assert_eq!(parse_rfc3339("2025-04-31T00:00:00Z"), None);
        assert_eq!(parse_rfc3339("1900-02-29T00:00:00Z"), None);
        // Malformed or nonnumeric fractional seconds are rejected.
        assert_eq!(parse_rfc3339("2026-02-01T00:00:00.abcZ"), None);
        assert_eq!(parse_rfc3339("2026-02-01T00:00:00.Z"), None);
        assert_eq!(parse_rfc3339("2026-02-01T00:00:00.1.2Z"), None);
        assert_eq!(parse_rfc3339("2026-02-01"), None);
        assert_eq!(parse_rfc3339("2026-13-01T00:00:00Z"), None);

        // Offer age falls back to None (unknown) on invalid pub_date and computes age on valid leap day.
        let invalid_pub = String::from_utf8(manifest("1.1.0", ""))
            .unwrap()
            .replace("2026-02-01T00:00:00Z", "2025-02-31T00:00:00Z");
        let offered_invalid = offer(
            invalid_pub.as_bytes(),
            "1.1.0",
            UpdateChannel::Stable,
            &trust(1),
            &running(),
            1_770_000_000,
            false,
        )
        .unwrap()
        .unwrap();
        assert_eq!(offered_invalid.published_age_secs, None);

        let leap_pub = String::from_utf8(manifest("1.1.0", ""))
            .unwrap()
            .replace("2026-02-01T00:00:00Z", "2024-02-29T00:00:00Z");
        let offered_leap = offer(
            leap_pub.as_bytes(),
            "1.1.0",
            UpdateChannel::Stable,
            &trust(1),
            &running(),
            1_709_164_800 + 3600,
            false,
        )
        .unwrap()
        .unwrap();
        assert_eq!(offered_leap.published_age_secs, Some(3600));
    }
    #[test]
    fn build_target_matches_the_release_platform_catalog() {
        let catalog: serde_json::Value =
            serde_json::from_str(include_str!("../../../../packaging/release-platforms.json"))
                .unwrap();
        let expected_goos = match std::env::consts::OS {
            "macos" => "darwin",
            other => other,
        };
        let expected_arch = std::env::consts::ARCH;
        let matching: Vec<&str> = catalog["platforms"]
            .as_array()
            .unwrap()
            .iter()
            .filter(|row| {
                row["goos"].as_str() == Some(expected_goos)
                    && row["artifact_arch"].as_str() == Some(expected_arch)
            })
            .map(|row| row["updater_key"].as_str().unwrap())
            .collect();
        assert_eq!(
            matching,
            vec![target()],
            "target() {} must uniquely match catalog row for {expected_goos}/{expected_arch}",
            target()
        );
    }

    fn fast_policy() -> crate::http_transport::retry::RetryPolicy {
        crate::http_transport::retry::RetryPolicy {
            max_attempts: 4,
            base_delay: std::time::Duration::from_millis(5),
            max_delay: std::time::Duration::from_millis(20),
            jitter: false,
        }
    }

    fn test_client() -> reqwest::Client {
        crate::http_transport::client_builder()
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .build()
            .unwrap()
    }

    #[tokio::test]
    async fn fetch_bytes_retries_503_and_429_and_recovers() {
        use std::sync::{
            atomic::{AtomicUsize, Ordering},
            Arc,
        };
        use tokio::io::{AsyncReadExt, AsyncWriteExt};

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_server = hits.clone();
        let server = tokio::spawn(async move {
            for attempt in 1..=3 {
                let (mut socket, _) = listener.accept().await.unwrap();
                hits_server.fetch_add(1, Ordering::SeqCst);
                let mut req = [0u8; 1024];
                let _ = socket.read(&mut req).await;
                let resp = match attempt {
                    1 => "HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".to_string(),
                    2 => "HTTP/1.1 429 Too Many Requests\r\nRetry-After: 0\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".to_string(),
                    _ => "HTTP/1.1 200 OK\r\nContent-Length: 7\r\nConnection: close\r\n\r\nfeed-ok".to_string(),
                };
                let _ = socket.write_all(resp.as_bytes()).await;
            }
        });
        let bytes = fetch_bytes_with_client(
            &test_client(),
            &format!("http://{addr}/latest.json"),
            MAX_MANIFEST_BYTES,
            tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
            fast_policy(),
        )
        .await
        .expect("recovers after transient 503 and 429");
        assert_eq!(bytes, b"feed-ok");
        assert_eq!(hits.load(Ordering::SeqCst), 3);
        server.await.unwrap();
    }

    #[tokio::test]
    async fn fetch_bytes_retries_mid_stream_truncation_and_recovers() {
        use std::sync::{
            atomic::{AtomicUsize, Ordering},
            Arc,
        };
        use tokio::io::{AsyncReadExt, AsyncWriteExt};

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_server = hits.clone();
        let body = vec![b'm'; 128];
        let body_server = body.clone();
        let server = tokio::spawn(async move {
            for attempt in 1..=2 {
                let (mut socket, _) = listener.accept().await.unwrap();
                hits_server.fetch_add(1, Ordering::SeqCst);
                let mut req = [0u8; 1024];
                let _ = socket.read(&mut req).await;
                let header = format!(
                    "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    body_server.len()
                );
                let _ = socket.write_all(header.as_bytes()).await;
                if attempt == 1 {
                    let _ = socket.write_all(&body_server[..20]).await;
                } else {
                    let _ = socket.write_all(&body_server).await;
                }
            }
        });
        let bytes = fetch_bytes_with_client(
            &test_client(),
            &format!("http://{addr}/latest.json"),
            MAX_MANIFEST_BYTES,
            tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
            fast_policy(),
        )
        .await
        .expect("recovers after mid-stream truncation");
        assert_eq!(bytes, body);
        assert_eq!(hits.load(Ordering::SeqCst), 2);
        server.await.unwrap();
    }

    #[tokio::test]
    async fn fetch_bytes_fails_fast_on_404_size_cap_and_unbounded_retry_after() {
        use std::sync::{
            atomic::{AtomicUsize, Ordering},
            Arc,
        };
        use tokio::io::{AsyncReadExt, AsyncWriteExt};

        // 404 fails fast on attempt 1.
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_server = hits.clone();
        let server = tokio::spawn(async move {
            if let Ok((mut socket, _)) = listener.accept().await {
                hits_server.fetch_add(1, Ordering::SeqCst);
                let mut req = [0u8; 1024];
                let _ = socket.read(&mut req).await;
                let _ = socket
                    .write_all(b"HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
                    .await;
            }
        });
        let err = fetch_bytes_with_client(
            &test_client(),
            &format!("http://{addr}/latest.json"),
            MAX_MANIFEST_BYTES,
            tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
            fast_policy(),
        )
        .await
        .unwrap_err();
        assert_eq!(err.code, Failure::InvalidRelease);
        assert_eq!(hits.load(Ordering::SeqCst), 1);
        server.await.unwrap();

        // Oversized payload fails fast on attempt 1.
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_server = hits.clone();
        let server = tokio::spawn(async move {
            if let Ok((mut socket, _)) = listener.accept().await {
                hits_server.fetch_add(1, Ordering::SeqCst);
                let mut req = [0u8; 1024];
                let _ = socket.read(&mut req).await;
                let _ = socket
                    .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 64\r\nConnection: close\r\n\r\n")
                    .await;
            }
        });
        let err = fetch_bytes_with_client(
            &test_client(),
            &format!("http://{addr}/latest.json"),
            16,
            tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
            fast_policy(),
        )
        .await
        .unwrap_err();
        assert_eq!(err.code, Failure::InvalidRelease);
        assert_eq!(hits.load(Ordering::SeqCst), 1);
        server.await.unwrap();

        // Retry-After exceeding remaining deadline stops immediately on attempt 1.
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_server = hits.clone();
        let server = tokio::spawn(async move {
            if let Ok((mut socket, _)) = listener.accept().await {
                hits_server.fetch_add(1, Ordering::SeqCst);
                let mut req = [0u8; 1024];
                let _ = socket.read(&mut req).await;
                let _ = socket
                    .write_all(b"HTTP/1.1 429 Too Many Requests\r\nRetry-After: 999999999999999999999999999\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
                    .await;
            }
        });
        let err = fetch_bytes_with_client(
            &test_client(),
            &format!("http://{addr}/latest.json"),
            MAX_MANIFEST_BYTES,
            tokio::time::Instant::now() + crate::test_support::NO_DEADLINE,
            fast_policy(),
        )
        .await
        .unwrap_err();
        assert_eq!(err.code, Failure::CheckFailed);
        assert_eq!(hits.load(Ordering::SeqCst), 1);
        server.await.unwrap();
    }
}
