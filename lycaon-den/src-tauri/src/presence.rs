//! Native user presence for values a person stored.
//!
//! The engine issues a challenge whose signed payload names its purpose and
//! subject. This module asks the operating system to verify the person and
//! signs only a payload whose purpose and subject match the command that
//! asked, so neither command can sign for the other and the webview never
//! handles a payload or a signature.

use std::time::Duration;

use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::Engine;
use serde::{Deserialize, Serialize};
use tauri::Manager;

use crate::sidecar::SidecarState;

#[cfg(target_os = "macos")]
mod macos;
#[cfg(target_os = "windows")]
mod windows;
#[cfg(target_os = "linux")]
mod linux;
#[cfg(any(
    test,
    not(any(target_os = "macos", target_os = "windows", target_os = "linux"))
))]
mod unsupported;

#[cfg(target_os = "macos")]
use macos as platform;
#[cfg(target_os = "windows")]
use windows as platform;
#[cfg(target_os = "linux")]
use linux as platform;
#[cfg(not(any(target_os = "macos", target_os = "windows", target_os = "linux")))]
use unsupported as platform;

mod observation;

const HTTP_TIMEOUT: Duration = Duration::from_secs(10);

#[derive(Debug, Deserialize)]
struct Challenge {
    challenge_id: String,
    proof_payload: String,
    prompt: String,
}

/// The fields this shell checks before signing a challenge payload.
#[derive(Debug, Deserialize)]
struct SignedPayload {
    protocol: String,
    purpose: String,
    window_label: String,
    subject: serde_json::Value,
}

/// What a command expects the engine to have bound.
struct Expectation<'a> {
    purpose: &'static str,
    subject: &'a [(&'static str, &'a str)],
}

/// Plaintext stays out of debug output.
#[derive(Deserialize, Serialize)]
pub struct ManagedSecretReveal {
    secret_value: String,
    version: i64,
    revealed_at: String,
    remask_after_ms: i64,
}

impl Drop for ManagedSecretReveal {
    fn drop(&mut self) {
        // SAFETY: zero bytes are valid UTF-8, so the string stays well-formed.
        unsafe { self.secret_value.as_mut_vec() }.fill(0);
    }
}

#[derive(Debug, Deserialize)]
struct HostError {
    code: String,
    message: String,
    title: Option<String>,
    suggested_action: Option<String>,
    #[serde(default)]
    actions: Vec<String>,
    scope: Option<String>,
    resolution: Option<String>,
}

#[derive(Debug, Serialize)]
pub struct PresenceCommandError {
    code: String,
    message: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    title: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    suggested_action: Option<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    actions: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    scope: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    resolution: Option<String>,
}

/// Why the person was not confirmed. Each platform maps what its
/// authentication API reports; one that cannot tell a dismissed prompt from
/// refused credentials reports `NotConfirmed`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum PresenceDenial {
    /// The person, the system or the app dismissed the prompt.
    #[cfg_attr(not(any(target_os = "macos", target_os = "windows")), allow(dead_code))]
    Canceled,
    /// The prompt ended without valid credentials.
    #[cfg_attr(not(any(target_os = "macos", target_os = "windows")), allow(dead_code))]
    NotRecognized,
    /// The prompt ended unconfirmed and the platform does not say why.
    #[cfg_attr(not(any(target_os = "macos", target_os = "windows", target_os = "linux")), allow(dead_code))]
    NotConfirmed,
    /// The prompt did not finish within the confirmation window.
    #[cfg_attr(not(any(target_os = "macos", target_os = "linux")), allow(dead_code))]
    TimedOut,
    /// This computer's policy refuses the presence check.
    #[cfg_attr(not(any(target_os = "windows", target_os = "linux")), allow(dead_code))]
    PolicyRefused,
    /// The device locked or suspended during confirmation.
    DeviceLocked,
    /// The originating window stopped being active.
    WindowInactive,
}

impl PresenceDenial {
    fn message(self) -> &'static str {
        match self {
            Self::Canceled => "Authentication was canceled.",
            Self::NotRecognized => "Authentication did not succeed.",
            Self::NotConfirmed => "Authentication was canceled or did not succeed.",
            Self::TimedOut => "Authentication did not finish in time.",
            Self::PolicyRefused => "This computer's policy refuses the presence check.",
            Self::DeviceLocked => "The device locked or suspended during confirmation. Try again.",
            Self::WindowInactive => {
                "The originating window is no longer active. Return to it and try again."
            }
        }
    }
}

impl PresenceCommandError {
    fn unavailable(message: impl Into<String>) -> Self {
        Self {
            code: "presence_unavailable".into(),
            message: message.into(),
            title: Some("Confirmation is unavailable".into()),
            suggested_action: Some(
                "Restart the installed app with its bundled engine and try again.".into(),
            ),
            actions: Vec::new(),
            scope: Some("project".into()),
            resolution: None,
        }
    }

    fn with_suggested_action(mut self, action: impl Into<String>) -> Self {
        self.suggested_action = Some(action.into());
        self
    }

    fn denied(denial: PresenceDenial) -> Self {
        Self {
            code: "presence_denied".into(),
            message: denial.message().into(),
            title: Some("You were not confirmed".into()),
            suggested_action: Some("Try again and complete the operating-system prompt.".into()),
            actions: Vec::new(),
            scope: Some("project".into()),
            resolution: None,
        }
    }

    fn failed(message: impl Into<String>) -> Self {
        Self {
            code: "presence_failed".into(),
            message: message.into(),
            title: Some("This could not be confirmed".into()),
            suggested_action: Some(
                "Try again. If it keeps happening, report it from Settings → Advanced → Diagnostics."
                    .into(),
            ),
            actions: Vec::new(),
            scope: Some("project".into()),
            resolution: None,
        }
    }
}

impl From<HostError> for PresenceCommandError {
    fn from(host: HostError) -> Self {
        Self {
            code: host.code,
            message: host.message,
            title: host.title,
            suggested_action: host.suggested_action,
            actions: host.actions,
            scope: host.scope,
            resolution: host.resolution,
        }
    }
}

#[tauri::command(rename = "reveal_managed_secret")]
pub async fn ipc_reveal_managed_secret(
    window: tauri::Window,
    project_id: String,
    secret_id: String,
) -> Result<ManagedSecretReveal, PresenceCommandError> {
    let app = window.app_handle().clone();
    tauri::async_runtime::spawn_blocking(move || {
        let state = app.state::<SidecarState>();
        reveal_managed_secret(&state, &window, &project_id, &secret_id)
    })
    .await
    .map_err(|error| PresenceCommandError::failed(format!("reveal task join: {error}")))?
}

/// Approves one checkpoint option that sends values a person stored. While
/// the chat is locked the operating system confirms the person first, which
/// unlocks the chat; while it is unlocked the option is answered directly.
/// Returns the engine's checkpoint answer.
#[tauri::command(rename = "resolve_checkpoint_with_presence")]
pub async fn ipc_resolve_checkpoint_with_presence(
    window: tauri::Window,
    session_id: String,
    checkpoint_id: String,
    option_id: String,
    path_rungs: Option<Vec<usize>>,
) -> Result<serde_json::Value, PresenceCommandError> {
    let app = window.app_handle().clone();
    tauri::async_runtime::spawn_blocking(move || {
        let state = app.state::<SidecarState>();
        resolve_checkpoint_with_presence(
            &state,
            &window,
            &session_id,
            &checkpoint_id,
            &option_id,
            path_rungs.as_deref(),
        )
    })
    .await
    .map_err(|error| PresenceCommandError::failed(format!("approval task join: {error}")))?
}

fn reveal_managed_secret(
    state: &SidecarState,
    window: &tauri::Window,
    project_id: &str,
    secret_id: &str,
) -> Result<ManagedSecretReveal, PresenceCommandError> {
    let project_id = parse_uuid(project_id)?;
    let secret_id = parse_uuid(secret_id)?;
    let engine = EngineClient::connect(state)?;
    let begin_url = format!(
        "{}/v1/projects/{project_id}/secrets/{secret_id}/reveal-challenges",
        engine.base
    );
    attest_and_send(
        state,
        window,
        &engine,
        &begin_url,
        serde_json::json!({"window_label": window.label()}),
        Expectation {
            purpose: "reveal",
            subject: &[
                ("project_id", project_id.as_str()),
                ("secret_id", secret_id.as_str()),
            ],
        },
        |challenge, authenticator, signature| {
            (
                format!("{begin_url}/{}/complete", challenge.challenge_id),
                serde_json::json!({"authenticator": authenticator, "signature": signature}),
            )
        },
    )
}

fn checkpoint_approve_body(
    option_id: &str,
    path_rungs: Option<&[usize]>,
    presence: Option<(&str, &str, &str)>,
) -> serde_json::Value {
    let mut body = serde_json::Map::new();
    body.insert("kind".into(), serde_json::json!("tool_approval"));
    body.insert("action".into(), serde_json::json!("approve"));
    body.insert("option_id".into(), serde_json::json!(option_id));
    if let Some(rungs) = path_rungs.filter(|rungs| !rungs.is_empty()) {
        body.insert("path_rungs".into(), serde_json::json!(rungs));
    }
    if let Some((challenge_id, authenticator, signature)) = presence {
        body.insert(
            "presence".into(),
            serde_json::json!({
                "challenge_id": challenge_id,
                "authenticator": authenticator,
                "signature": signature,
            }),
        );
    }
    serde_json::Value::Object(body)
}

fn resolve_checkpoint_with_presence(
    state: &SidecarState,
    window: &tauri::Window,
    session_id: &str,
    checkpoint_id: &str,
    option_id: &str,
    path_rungs: Option<&[usize]>,
) -> Result<serde_json::Value, PresenceCommandError> {
    let session_id = parse_uuid(session_id)?;
    let checkpoint_id = parse_uuid(checkpoint_id)?;
    let option_id = parse_option_id(option_id)?;
    let engine = EngineClient::connect(state)?;
    let checkpoint_url = format!(
        "{}/v1/sessions/{session_id}/checkpoints/{checkpoint_id}",
        engine.base
    );
    let attested = attest_and_send(
        state,
        window,
        &engine,
        &format!("{checkpoint_url}/unlock-challenges"),
        serde_json::json!({"option_id": option_id, "window_label": window.label()}),
        Expectation {
            purpose: "unlock",
            subject: &[
                ("session_id", session_id.as_str()),
                ("checkpoint_id", checkpoint_id.as_str()),
                ("option_id", option_id.as_str()),
            ],
        },
        |challenge, authenticator, signature| {
            (
                checkpoint_url.clone(),
                checkpoint_approve_body(
                    option_id.as_str(),
                    path_rungs,
                    Some((challenge.challenge_id.as_str(), authenticator, signature)),
                ),
            )
        },
    );
    match attested {
        // The chat is already unlocked, so the option is an ordinary choice.
        Err(error) if error.code == "presence_not_required" => send_json(
            engine.agent.post(&checkpoint_url),
            &engine.api_token,
            checkpoint_approve_body(option_id.as_str(), path_rungs, None),
        ),
        other => other,
    }
}

/// Public correlation facts for this confirmation, never the proof payload.
#[derive(Serialize)]
struct ConfirmationChallenge<'a> {
    challenge_id: &'a str,
    purpose: &'a str,
    window_label: &'a str,
    step_away_generation: u64,
}

/// The app-started engine and a client bound to it.
struct EngineClient {
    agent: ureq::Agent,
    base: String,
    api_token: String,
}

impl EngineClient {
    fn connect(state: &SidecarState) -> Result<Self, PresenceCommandError> {
        let sidecar = state.cached_info().ok_or_else(|| {
            if crate::sidecar::attach_only_requested() {
                return PresenceCommandError::unavailable(
                    "Development attach mode cannot confirm you because this app did not start and bind the engine's native proof key.",
                )
                .with_suggested_action(
                    "Run `./task den:app -- --debug` and launch that app with a scratch LYCAON_CONFIG_DIR; release provisioning is not required.",
                );
            }
            PresenceCommandError::unavailable(
                "The app-started engine is not running, so it cannot confirm you.",
            )
        })?;
        let agent = ureq::AgentBuilder::new()
            .timeout_connect(HTTP_TIMEOUT)
            .timeout_read(HTTP_TIMEOUT)
            .timeout_write(HTTP_TIMEOUT)
            .build();
        Ok(Self {
            agent,
            base: format!("http://127.0.0.1:{}", sidecar.port),
            api_token: sidecar.api_token,
        })
    }
}

/// Begins a challenge, checks what it binds, confirms the person, signs, and
/// sends the completion `complete` builds from the signed challenge.
fn attest_and_send<T, F>(
    state: &SidecarState,
    window: &tauri::Window,
    engine: &EngineClient,
    begin_url: &str,
    begin_body: serde_json::Value,
    expect: Expectation<'_>,
    complete: F,
) -> Result<T, PresenceCommandError>
where
    T: for<'de> Deserialize<'de>,
    F: FnOnce(&Challenge, &str, &str) -> (String, serde_json::Value),
{
    attest_and_send_with(
        state,
        window.label(),
        engine,
        begin_url,
        begin_body,
        expect,
        || require_active_window(window),
        |prompt, binding| {
            let authenticator = platform::verify_user_presence(window, prompt, binding)?;
            // Closing the native prompt can delay focus returning to this window.
            let deadline = std::time::Instant::now() + Duration::from_millis(500);
            while !window.is_focused().unwrap_or(false) && std::time::Instant::now() < deadline {
                std::thread::sleep(Duration::from_millis(20));
            }
            Ok(authenticator)
        },
        complete,
    )
}

#[allow(clippy::too_many_arguments)]
fn attest_and_send_with<T, F, A, V>(
    state: &SidecarState,
    window_label: &str,
    engine: &EngineClient,
    begin_url: &str,
    begin_body: serde_json::Value,
    expect: Expectation<'_>,
    mut check_active_window: A,
    verify_presence: V,
    complete: F,
) -> Result<T, PresenceCommandError>
where
    T: for<'de> Deserialize<'de>,
    F: FnOnce(&Challenge, &str, &str) -> (String, serde_json::Value),
    A: FnMut() -> Result<(), PresenceCommandError>,
    V: FnOnce(&str, &ConfirmationChallenge<'_>) -> Result<&'static str, PresenceCommandError>,
{
    let _gate = state
        .presence_gate
        .lock()
        .map_err(|_| PresenceCommandError::failed("confirmation lock is unavailable"))?;
    let step_away = crate::vault_lock::confirmation_generation();
    check_active_window()?;
    let challenge: Challenge =
        send_json(engine.agent.post(begin_url), &engine.api_token, begin_body)?;
    check_payload(&challenge.proof_payload, window_label, &expect)?;
    let binding = ConfirmationChallenge {
        challenge_id: &challenge.challenge_id,
        purpose: expect.purpose,
        window_label,
        step_away_generation: step_away,
    };
    observation::challenge(&binding);
    let authenticator = verify_presence(&challenge.prompt, &binding).map_err(|error| {
        observation::refused(&binding, &error, false);
        error
    })?;
    check_active_window().map_err(|error| {
        observation::refused(&binding, &error, false);
        error
    })?;
    require_challenge_confirmation(&binding).map_err(|denial| {
        let error = PresenceCommandError::denied(denial);
        observation::refused(&binding, &error, true);
        error
    })?;
    observation::confirmed(&binding, authenticator);
    let signature = state.sign_presence(&challenge.proof_payload, authenticator);
    let (url, body) = complete(&challenge, authenticator, &signature);
    let result = send_json(engine.agent.post(&url), &engine.api_token, body)?;
    check_active_window()?;
    require_challenge_confirmation(&binding).map_err(PresenceCommandError::denied)?;
    Ok(result)
}

/// Refuses to sign a payload that binds anything but what the command asked.
fn check_payload(
    encoded: &str,
    window_label: &str,
    expect: &Expectation<'_>,
) -> Result<(), PresenceCommandError> {
    let invalid =
        || PresenceCommandError::failed("the engine issued a challenge this app will not sign");
    let raw = URL_SAFE_NO_PAD.decode(encoded).map_err(|_| invalid())?;
    let payload: SignedPayload = serde_json::from_slice(&raw).map_err(|_| invalid())?;
    if payload.protocol != "painted-wolf-presence-v1"
        || payload.purpose != expect.purpose
        || payload.window_label != window_label
    {
        return Err(invalid());
    }
    for (field, want) in expect.subject {
        if payload.subject.get(*field).and_then(|value| value.as_str()) != Some(*want) {
            return Err(invalid());
        }
    }
    Ok(())
}

fn require_current_confirmation(generation: u64) -> Result<(), PresenceDenial> {
    if crate::vault_lock::confirmation_unchanged(generation) {
        return Ok(());
    }
    Err(PresenceDenial::DeviceLocked)
}

fn require_challenge_confirmation(binding: &ConfirmationChallenge<'_>) -> Result<(), PresenceDenial> {
    require_current_confirmation(binding.step_away_generation).map_err(|denial| {
        observation::invalidated(binding, crate::vault_lock::confirmation_generation());
        denial
    })
}

fn require_active_window(window: &tauri::Window) -> Result<(), PresenceCommandError> {
    if let Some(reason) = platform::confirmation_refusal() {
        return Err(PresenceCommandError::unavailable(reason));
    }
    if window.is_visible().unwrap_or(false)
        && window.is_focused().unwrap_or(false)
        && !window.is_minimized().unwrap_or(true)
    {
        return Ok(());
    }
    Err(PresenceCommandError::denied(PresenceDenial::WindowInactive))
}

fn parse_uuid(raw: &str) -> Result<String, PresenceCommandError> {
    uuid::Uuid::parse_str(raw.trim())
        .map(|value| value.to_string())
        .map_err(|_| PresenceCommandError::failed("the confirmation target is invalid"))
}

fn parse_option_id(raw: &str) -> Result<String, PresenceCommandError> {
    let raw = raw.trim();
    let valid = !raw.is_empty()
        && raw.len() <= 256
        && raw
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | '.' | ':' | '-'));
    if valid {
        Ok(raw.to_string())
    } else {
        Err(PresenceCommandError::failed(
            "the approval option is invalid",
        ))
    }
}

fn send_json<T: for<'de> Deserialize<'de>>(
    request: ureq::Request,
    api_token: &str,
    body: serde_json::Value,
) -> Result<T, PresenceCommandError> {
    let encoded = serde_json::to_string(&body)
        .map_err(|_| PresenceCommandError::failed("could not encode the request"))?;
    let response = request
        .set("Authorization", &format!("Bearer {api_token}"))
        .set("Content-Type", "application/json")
        .send_string(&encoded);
    match response {
        Ok(response) => response
            .into_string()
            .ok()
            .and_then(|raw| serde_json::from_str::<T>(&raw).ok())
            .ok_or_else(|| PresenceCommandError::failed("the engine returned an invalid response")),
        Err(ureq::Error::Status(_, response)) => {
            let host = response
                .into_string()
                .ok()
                .and_then(|raw| serde_json::from_str::<HostError>(&raw).ok());
            Err(match host {
                Some(host) => host.into(),
                None => PresenceCommandError::failed("the engine refused the request"),
            })
        }
        Err(_) => Err(PresenceCommandError::unavailable(
            "The engine became unavailable while confirming you.",
        )),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn payload(purpose: &str, window: &str, subject: serde_json::Value) -> String {
        URL_SAFE_NO_PAD.encode(
            serde_json::to_vec(&serde_json::json!({
                "protocol": "painted-wolf-presence-v1",
                "purpose": purpose,
                "challenge_id": "00000000-0000-4000-8000-000000000001",
                "nonce": "n",
                "window_label": window,
                "expires_at": "2026-10-01T00:00:00Z",
                "subject": subject,
            }))
            .unwrap(),
        )
    }

    #[test]
    fn target_ids_must_be_uuids() {
        assert!(parse_uuid("00000000-0000-4000-8000-000000000001").is_ok());
        assert!(parse_uuid("../secrets/another").is_err());
    }

    #[test]
    fn option_ids_keep_the_wire_alphabet() {
        assert!(parse_option_id("lease:chat-1").is_ok());
        assert!(parse_option_id("../checkpoints").is_err());
        assert!(parse_option_id("").is_err());
    }

    #[test]
    fn an_unlock_payload_signs_only_for_its_checkpoint_and_option() {
        let unlock = Expectation {
            purpose: "unlock",
            subject: &[
                ("session_id", "s1"),
                ("checkpoint_id", "c1"),
                ("option_id", "o1"),
            ],
        };
        let good = payload(
            "unlock",
            "main",
            serde_json::json!({"session_id": "s1", "checkpoint_id": "c1", "option_id": "o1"}),
        );
        assert!(check_payload(&good, "main", &unlock).is_ok());
        let other_session = payload(
            "unlock",
            "main",
            serde_json::json!({"session_id": "s2", "checkpoint_id": "c1", "option_id": "o1"}),
        );
        assert!(check_payload(&other_session, "main", &unlock).is_err());
        let other_option = payload(
            "unlock",
            "main",
            serde_json::json!({"session_id": "s1", "checkpoint_id": "c1", "option_id": "o2"}),
        );
        assert!(check_payload(&other_option, "main", &unlock).is_err());
        assert!(check_payload(&good, "other-window", &unlock).is_err());
    }

    #[test]
    fn a_reveal_payload_never_signs_as_an_unlock() {
        let unlock = Expectation {
            purpose: "unlock",
            subject: &[("checkpoint_id", "c1")],
        };
        let reveal = payload("reveal", "main", serde_json::json!({"checkpoint_id": "c1"}));
        assert!(check_payload(&reveal, "main", &unlock).is_err());
        assert!(check_payload("not-base64!", "main", &unlock).is_err());
    }

    #[test]
    fn host_notice_actions_reach_the_frontend() {
        let host: HostError = serde_json::from_str(
            r#"{"code":"no_model","message":"No model","actions":["open_ai_providers","prompt_retry"]}"#,
        )
        .unwrap();
        let wire = serde_json::to_value(PresenceCommandError::from(host)).unwrap();
        assert_eq!(
            wire["actions"],
            serde_json::json!(["open_ai_providers", "prompt_retry"])
        );
        assert!(wire.get("action").is_none());
    }

    #[test]
    fn a_host_error_without_actions_carries_none() {
        let host: HostError =
            serde_json::from_str(r#"{"code":"presence_denied","message":"No"}"#).unwrap();
        let wire = serde_json::to_value(PresenceCommandError::from(host)).unwrap();
        assert!(wire.get("actions").is_none());
    }
    #[test]
    fn stepping_away_during_confirmation_refuses_the_native_proof() {
        use crate::test_support::read_http_request;
        use std::io::Write;
        use std::sync::{
            atomic::{AtomicUsize, Ordering},
            Arc,
        };

        let run_case = |lock_during_prompt: bool| -> (Result<serde_json::Value, PresenceCommandError>, usize) {
            let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            let addr = listener.local_addr().unwrap();
            let proof_payload = payload(
                "unlock",
                "main",
                serde_json::json!({"session_id": "s1", "checkpoint_id": "c1", "option_id": "o1"}),
            );
            let expected_requests = if lock_during_prompt { 1 } else { 2 };
            let completions = Arc::new(AtomicUsize::new(0));
            let completions_server = Arc::clone(&completions);
            let server = std::thread::spawn(move || {
                for step in 0..expected_requests {
                    let (mut stream, _) = listener.accept().unwrap();
                    let req = read_http_request(&mut stream);
                    let body = if step == 0 {
                        assert!(req.starts_with("POST /begin "), "unexpected begin: {req}");
                        serde_json::json!({
                            "challenge_id": "10000000-0000-4000-8000-000000000001",
                            "proof_payload": proof_payload,
                            "prompt": "Confirm unlock",
                        })
                        .to_string()
                    } else {
                        assert!(req.starts_with("POST /complete "), "unexpected complete: {req}");
                        completions_server.fetch_add(1, Ordering::SeqCst);
                        r#"{"status":"approved"}"#.to_string()
                    };
                    let resp = format!(
                        "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                        body.len(),
                        body
                    );
                    stream.write_all(resp.as_bytes()).unwrap();
                }
            });

            let state = SidecarState::new();
            let engine = EngineClient {
                agent: ureq::AgentBuilder::new()
                    .timeout_connect(Duration::from_secs(5))
                    .timeout_read(Duration::from_secs(5))
                    .timeout_write(Duration::from_secs(5))
                    .build(),
                base: format!("http://{addr}"),
                api_token: "test-token".into(),
            };
            let result = attest_and_send_with::<serde_json::Value, _, _, _>(
                &state,
                "main",
                &engine,
                &format!("{}/begin", engine.base),
                serde_json::json!({"option_id": "o1", "window_label": "main"}),
                Expectation {
                    purpose: "unlock",
                    subject: &[
                        ("session_id", "s1"),
                        ("checkpoint_id", "c1"),
                        ("option_id", "o1"),
                    ],
                },
                || Ok(()),
                |_prompt, _binding| {
                    if lock_during_prompt {
                        crate::vault_lock::lock_now(&state, crate::vault_lock::LockReason::Sleep);
                    }
                    Ok("test-auth")
                },
                |challenge, authenticator, signature| {
                    (
                        format!("{}/complete", engine.base),
                        serde_json::json!({
                            "challenge_id": challenge.challenge_id,
                            "authenticator": authenticator,
                            "signature": signature,
                        }),
                    )
                },
            );
            // An early refusal leaves the engine waiting for a completion, so
            // it must fail here and not wait for the engine to finish.
            assert_eq!(
                result.is_err(),
                lock_during_prompt,
                "unexpected confirmation result: {result:?}"
            );
            server.join().unwrap();
            (result, completions.load(Ordering::SeqCst))
        };

        // Session unchanged during confirmation: completion is signed and sent.
        let (ok_res, ok_completions) = run_case(false);
        assert_eq!(ok_res.unwrap(), serde_json::json!({"status": "approved"}));
        assert_eq!(ok_completions, 1);

        // Session locks during confirmation: orchestration refuses before completion is sent.
        let (err_res, err_completions) = run_case(true);
        let err = err_res.unwrap_err();
        assert_eq!(err.code, "presence_denied");
        assert_eq!(err.message, PresenceDenial::DeviceLocked.message());
        assert_eq!(err_completions, 0);

        // Window gone after the question: nothing is completed and WindowInactive refusal is returned.
        {
            let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            let addr = listener.local_addr().unwrap();
            let proof_payload = payload(
                "unlock",
                "main",
                serde_json::json!({"session_id": "s1", "checkpoint_id": "c1", "option_id": "o1"}),
            );
            let completions = Arc::new(AtomicUsize::new(0));
            let server = std::thread::spawn(move || {
                let (mut stream, _) = listener.accept().unwrap();
                read_http_request(&mut stream);
                let body = serde_json::json!({
                    "challenge_id": "10000000-0000-4000-8000-000000000002",
                    "proof_payload": proof_payload,
                    "prompt": "Confirm unlock",
                })
                .to_string();
                let resp = format!(
                    "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                    body.len(),
                    body
                );
                stream.write_all(resp.as_bytes()).unwrap();
            });
            let state = SidecarState::new();
            let engine = EngineClient {
                agent: ureq::AgentBuilder::new()
                    .timeout_connect(Duration::from_secs(5))
                    .timeout_read(Duration::from_secs(5))
                    .timeout_write(Duration::from_secs(5))
                    .build(),
                base: format!("http://{addr}"),
                api_token: "test-token".into(),
            };
            let mut active_checks = 0usize;
            let err = attest_and_send_with::<serde_json::Value, _, _, _>(
                &state,
                "main",
                &engine,
                &format!("{}/begin", engine.base),
                serde_json::json!({"option_id": "o1", "window_label": "main"}),
                Expectation {
                    purpose: "unlock",
                    subject: &[
                        ("session_id", "s1"),
                        ("checkpoint_id", "c1"),
                        ("option_id", "o1"),
                    ],
                },
                || {
                    active_checks += 1;
                    if active_checks == 1 {
                        Ok(())
                    } else {
                        Err(PresenceCommandError::denied(PresenceDenial::WindowInactive))
                    }
                },
                |_prompt, _binding| Ok("test-auth"),
                |_challenge, _auth, _sig| {
                    completions.fetch_add(1, Ordering::SeqCst);
                    (format!("{}/complete", engine.base), serde_json::json!({}))
                },
            )
            .unwrap_err();
            assert_eq!(err.code, "presence_denied");
            assert_eq!(err.message, PresenceDenial::WindowInactive.message());
            server.join().unwrap();
            assert_eq!(completions.load(Ordering::SeqCst), 0);
        }

        // Wrong challenge content: no confirmation question is asked and nothing is completed.
        {
            let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            let addr = listener.local_addr().unwrap();
            let wrong_payload = payload(
                "unlock",
                "main",
                serde_json::json!({"session_id": "s1", "checkpoint_id": "c1", "option_id": "wrong-opt"}),
            );
            let server = std::thread::spawn(move || {
                let (mut stream, _) = listener.accept().unwrap();
                read_http_request(&mut stream);
                let body = serde_json::json!({
                    "challenge_id": "10000000-0000-4000-8000-000000000003",
                    "proof_payload": wrong_payload,
                    "prompt": "Confirm unlock",
                })
                .to_string();
                let resp = format!(
                    "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                    body.len(),
                    body
                );
                stream.write_all(resp.as_bytes()).unwrap();
            });
            let state = SidecarState::new();
            let engine = EngineClient {
                agent: ureq::AgentBuilder::new()
                    .timeout_connect(Duration::from_secs(5))
                    .timeout_read(Duration::from_secs(5))
                    .timeout_write(Duration::from_secs(5))
                    .build(),
                base: format!("http://{addr}"),
                api_token: "test-token".into(),
            };
            let mut asked = false;
            let err = attest_and_send_with::<serde_json::Value, _, _, _>(
                &state,
                "main",
                &engine,
                &format!("{}/begin", engine.base),
                serde_json::json!({"option_id": "o1", "window_label": "main"}),
                Expectation {
                    purpose: "unlock",
                    subject: &[
                        ("session_id", "s1"),
                        ("checkpoint_id", "c1"),
                        ("option_id", "o1"),
                    ],
                },
                || Ok(()),
                |_prompt, _binding| {
                    asked = true;
                    Ok("test-auth")
                },
                |_challenge, _auth, _sig| {
                    panic!("completion must not be built when challenge payload is invalid")
                },
            )
            .unwrap_err();
            assert_eq!(err.code, "presence_failed");
            server.join().unwrap();
            assert!(!asked, "wrong challenge content must not prompt the user");
        }
    }

    #[test]
    fn checkpoint_approve_body_carries_path_rungs_for_attested_and_fallback_branches() {
        let attested = checkpoint_approve_body(
            "approve-chat",
            Some(&[1, 0]),
            Some(("ch-1", "macos_biometric", "sig-1")),
        );
        assert_eq!(attested["option_id"], serde_json::json!("approve-chat"));
        assert_eq!(attested["path_rungs"], serde_json::json!([1, 0]));
        assert_eq!(attested["presence"]["challenge_id"], serde_json::json!("ch-1"));

        let fallback = checkpoint_approve_body("approve-chat", Some(&[2]), None);
        assert_eq!(fallback["option_id"], serde_json::json!("approve-chat"));
        assert_eq!(fallback["path_rungs"], serde_json::json!([2]));
        assert!(fallback.get("presence").is_none());

        let without_rungs = checkpoint_approve_body("approve-chat", None, None);
        assert!(without_rungs.get("path_rungs").is_none());

        let empty_rungs = checkpoint_approve_body("approve-chat", Some(&[]), None);
        assert!(empty_rungs.get("path_rungs").is_none());
    }
}
